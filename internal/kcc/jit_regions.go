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
			p.unit.funcs[t.s] = callee
			return false
		}
	}
	return true
}

func jitSignature(t proofType, at token) {
	if t.k > u64 || t.logical || containerType(t.mode) {
		at.fail("脚本借用只支持 32 或 64 位整数及其指针或引用")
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

func parseRegions(src jitir.Source) (body *jitir.Body, err error) {
	c := checker{size: u64, budget: proofBudget}
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(parseError)
			if !ok {
				panic(v)
			}
			body, err = nil, e.error
			for i := len(c.trace) - 1; i >= 0; i-- {
				at := c.trace[i]
				err = fmt.Errorf("%w\n  调用位置 %d:%d (%s)", err, at.line, at.column, c.stack[i].at.s)
			}
			if !errors.Is(err, ErrMemorySafety) {
				err = fmt.Errorf("%v: %w", err, ErrJITProof)
			}
		}
	}()
	j := &jitInput{Source: &src, regions: true}
	unit := &proofUnit{cpp: true, funcs: make(map[string]*procedure), headers: jitHeaders}
	p := proofParser{parser: parser{cpp: true, jit: j, current: j.peek(0)}, unit: unit, size: u64, lp64: runtime.GOOS == "linux"}
	var f *procedure
	body = &jitir.Body{}
	if src.Block {
		f = p.jitGroup()
	} else {
		external := p.accept("extern")
		if external {
			p.expect("\"C\"")
		}
		p.functionDecl(external, !external && p.accept("static"))
		if len(unit.definitions) != 1 {
			p.here().fail("脚本需要完整的函数定义")
		}
		f = unit.definitions[0]
		body.Name, body.Result, body.Params = f.at.s, jitir.Type(f.result.k), len(f.params)
		if f.at.s == "main" && external {
			f.at.fail("入口必须是 int main()")
		}
	}
	unit.tokens, body.Consumed = j.index, j.index
	c.charge(f.at, unit.tokens*4)
	jitSignature(f.result, f.at)
	template := !src.Block && f.result.mode != numberForm
	for _, arg := range f.params {
		jitSignature(arg.typ, arg.at)
		template = template || arg.typ.mode != numberForm
	}
	c.liveness(f.body, nil, nil, nil)
	if template {
		// No address is ever exposed to the legacy frontend. The caller
		// will check the complete chain, including all parameter aliases.
		body.Template = f
		return body, nil
	}
	c.jitUses = make(map[*procedure]bool)
	c.checkRoot(f)
	if len(c.jitUses) != 0 {
		body.Proven = make([]jitir.Template, 0, len(c.jitUses))
		for g := range c.jitUses {
			body.Proven = append(body.Proven, g)
		}
	}
	l := regionCompiler{parser: parser{cpp: true, jit: j, current: f.at, proved: true}, vars: make(map[*variable]jitPlace), writes: c.jitWrites}
	l.root(f, body)
	j.slots, j.code, j.Source = l.slots, l.code, nil
	body.Slots, body.Code = len(l.slots), j
	return body, nil
}

// Recognize only intrinsic names. The JIT never reads host headers.
var jitHeaders = map[string]bool{"memory": true, "utility": true, "cstdlib": true, "cstdint": true}
