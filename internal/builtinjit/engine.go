package builtinjit

import (
	"errors"
	"fmt"
	"text/scanner"

	"kaede/internal/kcc/jitir"
)

// Mode selects the script frontend. Both frontends lower into one native
// image, with identical timeout, event and executable-memory policies.
type Mode string

const (
	Builtin Mode = "builtin"
	KCC     Mode = "kcc"
	Auto    Mode = "auto"
	Hybrid  Mode = "hybrid"
)

func (m Mode) Valid() bool {
	return m == Builtin || m == KCC || m == Auto || m == Hybrid
}

type Options struct {
	Mode       Mode
	Frontend   jitir.Frontend
	MemorySafe bool
	Stats      *Stats
}

type Stats struct {
	Mode      Mode `json:"mode"`
	Engine    Mode `json:"engine"`
	KCC       int  `json:"kcc"`
	Builtin   int  `json:"builtin"`
	Fallbacks int  `json:"fallbacks"`
}

type selection struct {
	mode     Mode
	frontend jitir.Frontend
	stats    Stats
	retry    error // First unsupported definition already examined by auto.
	regions  bool
}

// Automatic selection prefers one frontend for the entire input. Reuse
// the already checked prefix if neither frontend accepts the whole file.
// A memory error, a lowering error or any failure after execution is final.
func (s *Session) selectEngine(source string, interactive bool, opt Options) (*compiler, error) {
	if opt.Mode == "" {
		opt.Mode = Builtin
	}
	if !opt.Mode.Valid() || opt.Mode == Builtin && opt.MemorySafe || opt.Mode != Builtin && opt.Frontend == nil {
		return nil, fmt.Errorf("invalid built-in JIT configuration %q", opt.Mode)
	}
	c, regions := s.start(source, opt.Mode != Builtin, interactive)
	if opt.Mode == Builtin && opt.Stats == nil {
		return c, c.unit(nil)
	}
	p := selection{mode: opt.Mode, frontend: opt.Frontend, stats: Stats{Mode: opt.Mode}, regions: regions}
	if opt.MemorySafe {
		p.mode = KCC
	}
	tokens := c.tokens
	err := c.unit(&p)
	if err != nil && p.mode == Auto && errors.Is(err, jitir.ErrUnsupported) {
		c, err = s.retryBuiltin(c, tokens, &p, err)
	}
	if err != nil {
		return nil, err
	}
	if len(c.pending) != 0 {
		return nil, c.unresolvedBorrow()
	}
	c.mixed = p.stats.Builtin > 0 && p.stats.KCC > 0
	if opt.Stats != nil {
		switch {
		case c.mixed:
			p.stats.Engine = Hybrid
		case p.stats.Builtin > 0 || p.mode == Builtin:
			p.stats.Engine = Builtin
		default:
			p.stats.Engine = KCC
		}
		*opt.Stats = p.stats
	}
	return c, nil
}

// Keep retry snapshots and diagnostics off the stack during a successful
// parse. Only Auto may retry an unsupported definition.
func (s *Session) retryBuiltin(c *compiler, tokens []token, p *selection, err error) (*compiler, error) {
	interactive := c.interactive
	// checkedBody leaves the compiler untouched on rejection. If the
	// first definition was unsupported, reuse the empty snapshot.
	legacy := c
	if p.stats.KCC != 0 {
		legacy = s.snapshot(tokens, interactive)
	}
	whole := selection{mode: Builtin, stats: Stats{Mode: Auto, Fallbacks: 1}}
	if legacy.acceptsBuiltin(&whole) {
		*p = whole
		return legacy, nil
	}
	if legacy == c {
		c = s.snapshot(tokens, interactive)
	}
	p.mode, p.retry = Hybrid, err
	return c, c.unit(p)
}

func (c *compiler) unresolvedBorrow() error {
	var first token
	for _, t := range c.pending {
		if first.line == 0 || t.line < first.line || t.line == first.line && t.column < first.column {
			first = t
		}
	}
	return fmt.Errorf("%d:%d: %w: %s needs a verifiable caller to establish the range and lifetime of the borrow", first.line, first.column, jitir.ErrUnproven, first.s)
}

// Only a source diagnostic can rule out the complete builtin plan. Never
// recover an internal failure or run code to decide which plan to select.
func (c *compiler) acceptsBuiltin(p *selection) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			if _, diagnostic := v.(*CompileError); !diagnostic {
				panic(v)
			}
			ok = false
		}
	}()
	return c.unit(p) == nil
}

// Hybrid can switch only at a definition boundary. Reads, writes and
// borrows of a function always belong to the same analysis.
func (p *selection) compileUnit(c *compiler) (done bool, err error) {
	block := c.interactive && !startsJITFunction(c.tokens)
	end := len(c.tokens) - 1
	if block {
		end = c.blockEnd()
	}
	if p.mode != Builtin {
		var body *jitir.Body
		var checked bool
		cause := p.retry
		p.retry = nil
		if cause == nil {
			body, checked, cause = c.checkedBody(p, block, end)
		}
		if cause == nil {
			c.addChecked(body, block, checked)
			p.stats.KCC++
			return body.Name == "main", nil
		}
		if p.mode != Hybrid || !errors.Is(cause, jitir.ErrUnsupported) {
			return false, cause
		}
		// Preserve the useful KCC diagnostic if the legacy grammar cannot
		// represent this definition either (e.g. an unsupported borrow).
		defer func() {
			if v := recover(); v != nil {
				d, ok := v.(*CompileError)
				if !ok {
					panic(v)
				}
				err = fmt.Errorf("%w\n  builtin: %w", cause, d)
			}
		}()
		p.stats.Fallbacks++
	}
	p.stats.Builtin++
	if block {
		// A failed probe covers the entire group. Do not reparse its tail
		// after every single legacy statement.
		remaining := len(c.tokens) - end
		for len(c.tokens) > remaining {
			c.statement(true)
		}
		return false, nil
	}
	return c.builtinUnit(), nil
}

func startsJITFunction(tokens []token) bool {
	if tokens[0].s == "extern" {
		return true
	}
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		switch t.s {
		case "const", "static", "signed", "unsigned", "int", "long", "bool", "double", "void", "*", "&":
			continue
		case "std":
			if i+2 >= len(tokens) || tokens[i+1].s != "::" {
				return false
			}
			switch tokens[i+2].s {
			case "size_t", "int32_t", "uint32_t", "int64_t", "uint64_t":
				i += 2
			case "unique_ptr":
				i += 3
				if i >= len(tokens) || tokens[i].s != "<" {
					return false
				}
				end := min(i+9, len(tokens))
				for i < end && tokens[i].s != ">" {
					i++
				}
				if i == end {
					return false
				}
			default:
				return false
			}
			continue
		}
		return i > 0 && t.tag == scanner.Ident && i+1 < len(tokens) && tokens[i+1].s == "("
	}
	return false
}

// Group adjacent top-level statements into one REPL unit. The synthetic
// EOF must never split a function, a loop header or a compound statement.
func (c *compiler) blockEnd() int {
	depth := 0
	for i, t := range c.tokens {
		switch t.s {
		case "{", "(":
			depth++
		case ")", "}":
			depth--
		}
		if depth == 0 && (t.s == ";" || t.s == "}") && (c.tokens[i+1].s == "#" || startsJITFunction(c.tokens[i+1:])) {
			return i + 1
		}
	}
	return len(c.tokens) - 1
}

func noPriorFunction(string) (jitir.Type, bool) { return 0, false }

func (c *compiler) checkedBody(p *selection, block bool, end int) (*jitir.Body, bool, error) {
	src := jitir.Source{
		Block:   block,
		Regions: p.regions,
		Tokens:  int32(end),
		Token: func(i int) (string, int, int) {
			t := c.tokens[min(i, end)]
			if i >= end {
				return "", int(t.line), int(t.column)
			}
			return t.s, int(t.line), int(t.column)
		},
		Lookup: noPriorFunction,
	}
	if block {
		src.BaseSlots = c.slots
		src.Global = func(name string) (jitir.Local, bool) {
			b, found := c.scopes[0][name]
			k, ok := checkedType(b.kind)
			return jitir.Local{
				Name: name, Slot: b.slot, Type: k, Constant: b.constant,
				NativeLong: b.kind == nativeLong || b.kind == nativeUnsignedLong,
			}, found && ok
		}
	}
	// A standalone definition cannot capture a prior routine. Keep the
	// mutable transitive proof flag and lookup closures off this path.
	if c.functions.count() == 0 && c.pending == nil {
		body, err := p.frontend(src)
		return body, true, err
	}
	return c.checkedWithFunctions(p, src)
}

func (c *compiler) checkedWithFunctions(p *selection, src jitir.Source) (*jitir.Body, bool, error) {
	strict := p.mode == KCC
	checked := true
	src.Lookup = func(name string) (jitir.Type, bool) {
		f := c.functions.get(name)
		if f == nil || f.template != nil || strict && !f.checked {
			return 0, false
		}
		checked = checked && f.checked
		for _, param := range f.params {
			if param.kind != integer && param.kind != wide {
				return 0, false
			}
		}
		return checkedType(f.result.kind)
	}
	if c.pending != nil || c.interactive {
		src.Borrow = func(name string) jitir.Template {
			f := c.functions.get(name)
			if f == nil || f.template == nil || strict && !f.checked {
				return nil
			}
			checked = checked && f.checked
			return f.template
		}
	}
	body, err := p.frontend(src)
	return body, checked, err
}

func checkedType(k kind) (jitir.Type, bool) {
	switch k {
	case integer:
		return jitir.I32, true
	case wide, nativeLong:
		return jitir.I64, true
	case unsignedInt:
		return jitir.U32, true
	case unsignedWide, nativeUnsignedLong:
		return jitir.U64, true
	}
	return 0, false
}

func (c *compiler) addChecked(b *jitir.Body, block, checked bool) {
	at := c.here().position
	c.unchecked = c.unchecked || !checked
	for _, f := range b.Proven {
		delete(c.pending, f)
	}
	if b.Name == "main" {
		if c.interactive {
			at.fail("interactive sessions do not accept main")
		}
		if t := c.tokens[b.Consumed]; t.tag != scanner.EOF {
			t.fail("put main at the end of the file")
		}
		c.checked = checked
	}
	if block || b.Name == "main" {
		c.lowerChecked(b, block)
		for _, g := range b.Globals {
			k := declaredKind(g.Type)
			if g.NativeLong {
				k = nativeLong
				if g.Type == jitir.U64 {
					k = nativeUnsignedLong
				}
			}
			c.declare(token{s: g.Name, position: at}, binding{value{g.Slot, k}, g.Constant})
		}
	} else {
		c.retainChecked(at, b, checked)
	}
	c.tokens = c.tokens[b.Consumed:]
}

func (c *compiler) retainChecked(at position, b *jitir.Body, checked bool) {
	if _, used := c.scopes[0][b.Name]; used || c.functions.get(b.Name) != nil {
		at.fail("name %s is already in use", b.Name)
	}
	name := token{s: b.Name, position: at}
	fn := compiler{functions: c.functions, tokens: c.tokens}
	fn.routine = c.helper(b.Template == nil && c.functions.count() == 0 && b.Len() <= shortHelper)
	fn.checked, fn.template = checked, b.Template
	if b.Template == nil {
		fn.lowerChecked(b, false)
		fn.result.kind = declaredKind(b.Result)
	} else if !c.interactive {
		if c.pending == nil {
			c.pending = make(map[jitir.Template]token)
		}
		c.pending[b.Template] = name
	}
	c.retain(name, fn.routine)
}
