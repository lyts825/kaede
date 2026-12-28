package kcc

import (
	"errors"
	"fmt"
	"runtime"

	"kaede/internal/kcc/jitir"
)

// The small integer parser remains the common path. Only inspect a hinted
// or rejected definition, stopping at its closing brace. Never look into a later
// function and let its memory operations change the current selection.
func needsRegions(src jitir.Source, err error) bool {
	if errors.Is(err, ErrMemorySafety) {
		return false
	}
	if t, ok := err.(jitTypeError); ok && t.s != "auto" {
		return false
	}
	depth := 0
	params := false
	for i := 0; ; i++ {
		s, _, _ := src.Token(i)
		switch s {
		case "":
			return false
		case "double", "bool":
			if i == 0 {
				return false
			}
		case "(":
			params = depth == 0
		case "{":
			depth++
		case "}":
			depth--
			if depth <= 0 && !src.Block {
				return false
			}
		case "new", "delete":
			return true
		case "size_t", "int32_t", "uint32_t", "int64_t", "uint64_t":
			// A fixed-width declaration needs the host's C++ type identity
			// for references, even for a persistent REPL integer.
			if next, _, _ := src.Token(i + 1); err != nil && (next == "&" || next == "*" || len(next) != 0 && letter(next[0])) {
				return true
			}
		case "make_unique", "make_unique_for_overwrite", "unique_ptr":
			if next, _, _ := src.Token(i + 1); next == "<" && i > 0 {
				if prev, _, _ := src.Token(i - 1); prev == "::" {
					return true
				}
			}
		case "malloc", "calloc", "realloc", "free":
			if next, _, _ := src.Token(i + 1); next == "(" && (src.Block || depth > 0) {
				// A numeric helper or variable with this spelling was valid
				// before heap support. Only treat actual intrinsics as such.
				if i > 0 {
					if prev, _, _ := src.Token(i - 1); prev == "::" {
						return true
					}
				}
				if src.Lookup != nil {
					if _, found := src.Lookup(s); found {
						continue
					}
				}
				return true
			}
		case "*", "&", "[", "void":
			if depth == 0 && !src.Block && (s == "void" && i == 0 || s != "void" && (err != nil || params)) {
				return true
			}
		default:
			if src.Borrow != nil && len(s) != 0 && letter(s[0]) {
				if next, _, _ := src.Token(i + 1); next == "(" && src.Borrow(s) != nil {
					return true
				}
			}
		}
	}
}

func (f *procedure) RetainedTokens() int { return f.unit.tokens }

// Numeric routines are already closed over their own frames. Only a KCC
// template may retain aliases, and only while checking this particular call.
func (p *proofParser) jitNumericCall(e *expression, qualified bool) bool {
	t := e.at
	if qualified {
		return t.s == "abs"
	}
	switch t.s {
	case "malloc", "calloc", "realloc", "free":
		if p.jit.Lookup == nil {
			return false
		}
		_, numeric := p.jit.Lookup(t.s)
		return numeric
	}
	if p.jit.Borrow != nil {
		if callee, ok := p.jit.Borrow(t.s).(*procedure); ok {
			if p.unit.funcs == nil {
				p.unit.funcs = make(map[string]*procedure)
			}
			p.unit.funcs[t.s] = callee
			return false
		}
	}
	return true
}

func jitSignature(t proofType, at token) {
	if t.k > u64 || t.logical || containerType(t.mode) {
		at.fail("script borrows support only 32-bit or 64-bit integers and pointers or references to them")
	}
}

func (p *proofParser) jitGroup() *procedure {
	f := &procedure{at: p.here(), unit: p.unit, result: proofType{mode: voidForm}}
	p.fn = f
	b := p.beginBlock()
	f.body = b
	for p.here().s != "" {
		b.list = append(b.list, p.readStatement(true))
	}
	b.end = p.here()
	p.endBlock()
	return f
}

// Keep the first insertion and the usual value/newline list with the
// block. Each expression is still a separate read in source order.
func (p *proofParser) readOutput(at token) *statement {
	out := new(struct {
		block, first statement
		list         [2]*statement
	})
	s := &out.block
	s.at, s.op, s.list = at, "block", out.list[:0]
	p.jitInsertions(func(t token, op, text string) {
		if op != "" && !p.jit.regions {
			return
		}
		node := &out.first
		if len(s.list) != 0 {
			node = new(statement)
		}
		node.at, node.op = t, op
		if op == "" {
			node.op, node.x = "print", p.readExpr(9)
		} else {
			node.at.s = text
		}
		s.list = append(s.list, node)
	})
	if !p.jit.Block || p.here().s != "" || len(p.blocks) != 1 {
		p.expect(";")
	}
	return s
}

func parseRegions(src jitir.Source) (body *jitir.Body, err error) {
	// Keep the usual two levels of calls with the checker. A retained
	// body must not keep this invocation's proof state alive.
	work := new(struct {
		checker
		stack [3]*procedure
		trace [2]*expression
	})
	c := &work.checker
	c.size, c.budget = u64, proofBudget
	c.stack, c.trace = work.stack[:0], work.trace[:0]
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(parseError)
			if !ok {
				panic(v)
			}
			body, err = nil, e.error
			for i := len(c.trace) - 1; i >= 0; i-- {
				at := c.trace[i].at
				err = fmt.Errorf("%w\n  call site %d:%d (%s)", err, at.line, at.column, c.stack[i].at.s)
			}
			if !errors.Is(err, ErrMemorySafety) {
				err = fmt.Errorf("%v: %w", err, ErrJITProof)
			}
		}
	}()
	j := &jitInput{Source: src, regions: true}
	body = &j.body
	f := j.readRegion(body)
	c.charge(f.at, f.unit.tokens*4)
	jitSignature(f.result, f.at)
	template := !src.Block && f.result.mode != numberForm
	for _, arg := range f.params {
		jitSignature(arg.typ, arg.at)
		template = template || arg.typ.mode != numberForm
	}
	c.liveness(f.body, liveSet{}, liveSet{}, liveSet{})
	if template {
		// No address is ever exposed to the legacy frontend. The caller
		// will check the complete chain, including all parameter aliases.
		j.Source = jitir.Source{}
		body.Template = f
		return body, nil
	}
	c.jitUses = make(map[*procedure]bool)
	c.checkRoot(f)
	inlineTokens := 0
	if len(c.jitUses) != 0 {
		body.Proven = make([]jitir.Template, 0, len(c.jitUses))
		for g := range c.jitUses {
			body.Proven = append(body.Proven, g)
			inlineTokens += g.unit.tokens
		}
	}
	j.lowerRegion(f, body, c, inlineTokens)
	return body, nil
}

// Keep parsing and lowering workspaces out of the recursive proof stack.
func (j *jitInput) readRegion(body *jitir.Body) *procedure {
	// A JIT unit holds one definition. Keep the first few nodes with
	// the unit, independent of how many tokens follow this definition.
	tree := new(struct {
		proofUnit
		def    [1]*procedure
		exprs  [3]expression
		blocks [3]proofBlock
	})
	unit := &tree.proofUnit
	unit.cpp, unit.headers = true, jitHeaders
	unit.definitions = tree.def[:0]
	p := proofParser{parser: parser{cpp: true, jit: j, current: j.peek(0)}, unit: unit, size: u64, lp64: runtime.GOOS == "linux", exprs: tree.exprs[:]}
	p.blocks = tree.blocks[:0]
	var f *procedure
	if j.Block {
		f = p.jitGroup()
	} else if name, ok := p.jitMain(); ok {
		f = &procedure{at: name, unit: unit, result: proofType{k: i32}}
		p.fn = f
		f.body = p.readBlock(true)
		body.Name, body.Result = name.s, jitir.I32
	} else {
		unit.funcs = make(map[string]*procedure)
		external := p.accept("extern")
		if external {
			p.expect("\"C\"")
		}
		p.functionDecl(external, !external && p.accept("static"))
		if len(unit.definitions) != 1 {
			p.here().fail("scripts require complete function definitions")
		}
		f = unit.definitions[0]
		body.Name, body.Result, body.Params = f.at.s, jitir.Type(f.result.k), len(f.params)
		if f.at.s == "main" && external {
			f.at.fail("the entry point must be int main()")
		}
	}
	unit.tokens, body.Consumed = j.index, j.index
	return f
}

func (j *jitInput) lowerRegion(f *procedure, body *jitir.Body, c *checker, inlineTokens int) {
	l := regionCompiler{parser: parser{cpp: true, jit: j, current: f.at, proved: true}, writes: c.jitWrites, bounds: &c.jitRoot}
	l.root(f, body, inlineTokens)
	j.slots, j.code, j.Source = l.slots, l.code, jitir.Source{}
	body.Slots, body.Code = len(l.slots), j
}

// Recognize only intrinsic names. The JIT never reads host headers.
var jitHeaders = map[string]bool{"memory": true, "utility": true, "cstdlib": true, "cstdint": true}
