package kcc

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"kaede/internal/kcc/jitir"
)

type jitInput struct {
	jitir.Source
	body    jitir.Body
	index   int
	slots   []kind
	code    []inst
	events  []jitir.Instruction
	logical bool // Only needed for the display type of a bare REPL expression.
	regions bool // Parse memory operations and calls against the region checker.
}

func (j *jitInput) peek(n int) token {
	s, line, column := j.Token(j.index + n)
	return token{s, int32(line), int32(column)}
}

func (j *jitInput) advance() token {
	j.index++
	return j.peek(0)
}

// Recognize only a complete, unqualified entry signature at the start
// of a definition. Leave the opening brace for the normal block parser.
// Both frontends still validate the entire body and all its accesses.
func (p *parser) jitMain() (token, bool) {
	j := p.jit
	if p.current.s == "int" {
		name := j.peek(1)
		if name.s == "main" && j.peek(2).s == "(" && j.peek(3).s == ")" {
			if brace := j.peek(4); brace.s == "{" {
				j.index += 4
				p.current = brace
				return name, true
			}
		}
	}
	return token{}, false
}

// ErrJITProof distinguishes unavailable evidence from both an established
// memory violation and ordinary grammar that the legacy frontend can parse.
var ErrJITProof = jitir.ErrUnproven

// Report unsupported declarations lazily. A successful legacy fallback
// never needs to format the diagnostic or allocate an error string.
type jitTypeError token

func (t token) legacyJITType() bool {
	return t.s == "double" || t.s == "bool" || t.s == "auto"
}

func (e jitTypeError) Error() string {
	return fmt.Sprintf("%d:%d: KCC scripts do not support type %s: %v", e.line, e.column, e.s, ErrUnsupported)
}

func (e jitTypeError) Unwrap() error { return ErrUnsupported }

// A call into a floating-point helper is a common reason to try the
// builtin frontend. Keep the source position, but format the diagnostic
// only if neither frontend accepts the definition.
type jitCallError token

func (e jitCallError) Error() string {
	return fmt.Sprintf("%d:%d: define integer-returning function %s before calling it, recursion is unsupported: %v", e.line, e.column, e.s, ErrUnsupported)
}

func (e jitCallError) Unwrap() error { return ErrUnsupported }

// ParseJIT consumes one definition or a sequence of top-level statements.
// Only unsupported grammar can be retried by the other in-process frontend.
func ParseJIT(src jitir.Source) (body *jitir.Body, err error) {
	if (src.Regions || src.Borrow != nil) && needsRegions(src, nil) {
		return parseRegions(src)
	}
	body, err = parseJIT(src, false)
	if err == nil {
		return body, nil
	}
	return retryJIT(src, err)
}

// Keep unsupported grammar and the dynamic-index retry off the successful
// parse path. A failed proof remains a final diagnostic.
func retryJIT(src jitir.Source, err error) (*jitir.Body, error) {
	if needsRegions(src, err) {
		return parseRegions(src)
	}
	if errors.Is(err, errDynamicIndex) {
		if src.Block {
			return nil, fmt.Errorf("%v: %w. Put the dynamic index access in a complete function", err, ErrJITProof)
		}
		body, err := parseJIT(src, true)
		if err != nil && !errors.Is(err, ErrMemorySafety) {
			return nil, fmt.Errorf("%v: %w", err, ErrJITProof)
		}
		return body, err
	}
	if !errors.Is(err, ErrMemorySafety) && !errors.Is(err, ErrUnsupported) {
		err = fmt.Errorf("%v: %w", err, ErrUnsupported)
	}
	return nil, err
}

func parseJIT(src jitir.Source, dynamic bool) (body *jitir.Body, err error) {
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(parseError)
			if !ok {
				panic(v)
			}
			body, err = nil, e.error
		}
	}()
	s, line, column := src.Token(0)
	first := token{s, int32(line), int32(column)}
	if first.legacyJITType() {
		return nil, jitTypeError(first)
	}
	p := parser{cpp: true, current: first, proved: dynamic}
	p.jitWorkspace(src)
	j := p.jit
	end := 0
	if dynamic {
		end = j.proveIndices()
		j.index = 0
	}
	body = &j.body
	if src.Block {
		p.jitBlock(body)
	} else {
		if err := p.jitDefinition(); err != nil {
			return nil, err
		}
		if dynamic && end != j.index {
			return nil, errors.New("KCC dynamic index analysis and JIT compilation disagree on function boundaries")
		}
		body.Name, body.Result, body.Params = p.name, jitir.Type(p.result), p.params
	}
	j.slots, j.code = p.slots, p.code
	j.Source = jitir.Source{} // Release scanner and lookup closures before exposing Code.
	body.Consumed, body.Slots, body.Code = j.index, len(p.slots), j
	return body, nil
}

func (p *parser) jitWorkspace(src jitir.Source) {
	// A typical script prints one value and a newline. Keep its output
	// events with Code. All short slices can grow independently.
	type numericInput struct {
		jitInput
		prints [2]jitir.Instruction
	}
	var input *numericInput
	n := int(src.Tokens)
	if !src.Block && n > 0 && n <= 24 {
		// An expression, its output and the implicit return usually fit
		// in one allocation without any local or loop stacks.
		small := new(struct {
			numericInput
			scope [1]scope
			types [8]kind
			code  [7]inst
		})
		input = &small.numericInput
		p.code, p.slots, p.scopes = small.code[:0], small.types[:0], small.scope[:0]
	} else {
		type localInput struct {
			numericInput
			locals [4]local
			scopes [3]scope
			loops  [1]loop
			types  [32]kind
		}
		var work *localInput
		switch {
		case !src.Block && n > 0 && n <= 30:
			// A few local declarations and updates usually fit here.
			small := new(struct {
				localInput
				code [14]inst
			})
			work, p.code = &small.localInput, small.code[:0]
		case !src.Block && n > 0 && n <= 50:
			// A short counted loop needs a guard, step and back edge.
			loopBody := new(struct {
				localInput
				code [24]inst
			})
			work, p.code = &loopBody.localInput, loopBody.code[:0]
		default:
			work = new(localInput)
			if !src.Block {
				hint := len(work.types)
				if n > 0 {
					hint = min(hint, n/2+3)
				}
				p.code = make([]inst, 0, hint)
			}
		}
		input = &work.numericInput
		p.locals, p.scopes, p.loops = work.locals[:0], work.scopes[:0], work.loops[:0]
		if !src.Block {
			p.slots = work.types[:0]
		}
	}
	p.jit = &input.jitInput
	p.jit.Source, p.jit.events = src, input.prints[:0]
}

func (p *parser) jitDefinition() error {
	if name, ok := p.jitMain(); ok {
		// As in block, a legacy type at the start of the body cannot
		// be a numeric statement. Report it without unwinding the parser.
		if first := p.jit.peek(1); first.legacyJITType() {
			return jitTypeError(first)
		}
		p.name, p.result = name.s, i32
		p.openScope()
		p.definitionBody(name, true)
		return nil
	}
	external := p.accept("extern")
	if external {
		p.expect("\"C\"")
	}
	p.definition(external)
	return nil
}

// Analyze the exact same immutable token stream as the lowering pass.
// No caller assumptions can leak into another REPL input or call site.
func (j *jitInput) proveIndices() int {
	unit := &proofUnit{cpp: true, funcs: make(map[string]*procedure)}
	p := proofParser{parser: parser{cpp: true, jit: j, current: j.peek(0)}, unit: unit, size: u64}
	external := p.accept("extern")
	if external {
		p.expect("\"C\"")
	}
	p.functionDecl(external, false)
	if len(unit.definitions) != 1 {
		p.here().fail("dynamic index checking requires a complete function definition")
	}
	f := unit.definitions[0]
	if len(f.calls) != 0 {
		f.at.fail("dynamic index checking allows only script calls that pass integers by value")
	}
	c := checker{size: u64, budget: proofBudget}
	c.charge(f.at, j.index*4)
	c.liveness(f.body, liveSet{}, liveSet{}, liveSet{})
	c.checkRoot(f)
	return j.index
}

// Script helpers receive only integer values. They cannot mutate any slot
// in the caller. The proof reads every argument and assumes no result range.
func (p *proofParser) jitCallValue(e *expression, qualified bool) {
	t := e.at
	if qualified {
		if t.s != "abs" {
			t.fail("dynamic index checking does not support std::%s", t.s)
		}
		p.expect("(")
		e.op, e.x = "jitAbs", p.readExpr(1)
		p.expect(")")
		return
	}
	k, ok := p.jit.Lookup(identifier(t))
	if !ok {
		t.fail("dynamic index checking requires a defined function %s that takes integers by value", t.s)
	}
	e.op, e.typ.k, e.args = "jitCall", kind(k), p.arguments()
}

const opJITEvent = opAccess + 1

// Keep script-only operands out of the object compiler's instruction
// layout. Access-marker erasure preserves event indices and branch labels.
func (p *parser) jitEvent(at token, i jitir.Instruction) {
	i.Line, i.Column = int(at.line), int(at.column)
	p.emit(inst{op: opJITEvent, x: len(p.jit.events)})
	if p.jit.events == nil {
		switch i.Op {
		case "alloc", "tryAlloc", "resize":
			// Most allocations have several reads, writes and a release.
			p.jit.events = make([]jitir.Instruction, 0, 8)
		}
	}
	p.jit.events = append(p.jit.events, i)
}

// Use the otherwise unused immediate of arithmetic operations for trap
// locations. Folded literals retain their bits, including negative values.
func (p *parser) jitSite(at token) {
	i := &p.code[len(p.code)-1]
	if i.op != opConst {
		i.value = int64(at.line)<<32 | int64(at.column)
	}
}

func (p *parser) binaryAt(t token, op opcode, x, y int) int {
	dst := p.binary(op, x, y)
	if p.jit != nil {
		p.jitSite(t)
	}
	return dst
}

var jitOps = [...]string{
	opConst: "literal", opMov: "move", opNeg: "neg", opNot: "~",
	opAdd: "+", opSub: "-", opMul: "*", opDiv: "/", opRem: "%",
	opAnd: "&", opOr: "|", opXor: "^", opShl: "shl", opShr: "shr_s",
	opEQ: "==", opNE: "!=", opLT: "<", opLE: "<=", opGT: ">", opGE: ">=",
	opJmp: "jump", opJz: "zero", opJnz: "nonzero", opRet: "return",
}

func (b *jitInput) Type(slot int) jitir.Type { return jitir.Type(b.slots[slot]) }

func (b *jitInput) Len() int { return len(b.code) }

func (b *jitInput) Events() []jitir.Instruction { return b.events[:len(b.events):len(b.events)] }

func (b *jitInput) Instruction(pc int) jitir.Instruction {
	i := b.code[pc]
	if i.op == opJITEvent {
		return b.events[i.x]
	}
	op := jitOps[i.op]
	if op == "" {
		panic("kcc: unexpected JIT instruction")
	}
	v := jitir.Instruction{Op: op, Dst: i.dst, X: i.x, Y: i.y, To: i.to}
	if i.op == opConst || i.op == opJz {
		v.Bits = uint64(i.value)
	} else {
		v.Line, v.Column = int(i.value>>32), int(uint32(i.value))
	}
	return v
}

func (p *parser) jitCall(t token) int {
	name := identifier(t)
	result, ok := p.jit.Lookup(name)
	if !ok {
		if !p.proved {
			panic(parseError{jitCallError(t)})
		}
		t.fail("define integer-returning function %s before calling it. Recursion is unsupported", name)
	}
	p.expect("(")
	var args []int
	if !p.accept(")") {
		for {
			args = append(args, p.expression(1))
			if p.accept(")") {
				break
			}
			p.expect(",")
		}
	}
	dst := p.allocate(kind(result))
	p.jitEvent(t, jitir.Instruction{Op: "call", Text: name, Args: args, Dst: dst})
	return dst
}

// Keep output in the same control-flow graph as integer reads. In particular
// a borrow read by cout must stay live until that insertion.
func (p *parser) jitOutput() {
	p.jitInsertions(nil)
}

func (p *parser) jitInsertions(read func(token, string, string)) {
	p.expect("std")
	p.expect("::")
	p.expect("cout")
	for {
		p.expect("<<")
		t := p.here()
		i := jitir.Instruction{Op: "print", X: -1}
		switch {
		case t.s == "'\\n'" || t.s == "\"\\n\"":
			p.pop()
			i.Text = "\n"
		case strings.HasPrefix(t.s, "\""), strings.HasPrefix(t.s, "'"):
			p.pop()
			s, err := strconv.Unquote(t.s)
			if err != nil || strings.ContainsRune(s, 0) || t.s[0] == '\'' && len(s) != 1 {
				t.fail("unsupported output literal")
			}
			i.Text = s
		case t.s == "std" && p.jit.peek(2).s == "endl":
			p.expect("std")
			p.expect("::")
			p.expect("endl")
			i.Op, i.Text = "endl", "\n"
		default:
			if read == nil {
				i.X = p.jitInsertionValue(t)
			} else {
				i.Op = ""
			}
		}
		if read == nil {
			p.jitEvent(t, i)
		} else {
			read(t, i.Op, i.Text)
		}
		if p.here().s != "<<" {
			return
		}
	}
}

func (p *parser) jitInsertionValue(t token) int {
	// A single integer token cannot read a variable. Use the same literal
	// conversion, syntax-depth check and instruction budget as primary.
	if len(t.s) != 0 && digit(t.s[0]) {
		if next := p.jit.peek(1).s; next == "<<" || next == ";" {
			p.enter()
			x := p.integer(p.pop())
			p.depth--
			return x
		}
	}
	return p.expression(9) // Stop before the next <<.
}

// The REPL commits scalar values only. A borrow or array must end inside
// its block, so no later transaction can retain a view of a previous frame.
func (p *parser) jitBlock(body *jitir.Body) {
	p.openScope()
	// Leave room for a short expression without reallocating the entire
	// type table when the first temporary is added to a large session.
	p.slots = make([]kind, p.jit.BaseSlots, p.jit.BaseSlots+4)
	for p.here().s != "" {
		t := p.here()
		switch {
		case t.s == "const" || scalarStart(t.s):
			p.declaration()
		case t.s == "{" || t.s == "for" || t.s == "while" || t.s == "if" || t.s == "return" || t.s == ";":
			p.statement()
			continue
		case t.s == "std" && p.jit.peek(2).s == "cout":
			p.jitOutput()
		case p.jitAction():
			p.action()
		default:
			x := p.expression(1)
			if p.here().s == "" {
				echo := jitir.Instruction{Op: "echo", X: x}
				if p.jit.logical {
					echo.Op = "echoBool"
				}
				p.jitEvent(t, echo)
			}
		}
		if p.here().s != "" {
			p.expect(";")
		}
	}
	if len(p.memory) > 0 {
		p.checkMemory()
	}
	for _, v := range p.locals {
		if v.life != nil || v.array != nil {
			p.here().fail("sessions retain only initialized integers. Put %s in a function or { } block", v.name)
		}
		body.Globals = append(body.Globals, jitir.Local{
			Name: v.name, Slot: v.slot, Type: jitir.Type(p.slots[v.slot]), Constant: v.constant,
		})
	}
}

func (p *parser) jitAction() bool {
	for i := 0; ; i++ {
		switch p.jit.peek(i).s {
		case "", ";", "{", "}":
			return false
		case "++", "--", "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
			return true
		}
	}
}

func (p *parser) jitAbs() int {
	p.expect("::")
	fn := p.here()
	p.expect("abs")
	p.expect("(")
	x := p.expression(1)
	p.expect(")")
	if p.slots[x].unsigned() {
		fn.fail("std::abs requires a signed integer")
	}
	dst := p.allocate(p.slots[x])
	p.jitEvent(fn, jitir.Instruction{Op: "abs", Dst: dst, X: x})
	return dst
}
