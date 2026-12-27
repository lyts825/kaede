package kcc

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"kaede/internal/kcc/jitir"
)

type jitInput struct {
	*jitir.Source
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
	return fmt.Sprintf("%d:%d: KCC 脚本不支持类型 %s: %v", e.line, e.column, e.s, ErrUnsupported)
}

func (e jitTypeError) Unwrap() error { return ErrUnsupported }

// ParseJIT consumes one definition or a sequence of top-level statements.
// Only unsupported grammar can be retried by the other in-process frontend.
func ParseJIT(src jitir.Source) (body *jitir.Body, err error) {
	if (src.Regions || src.Borrow != nil) && needsRegions(src, nil) {
		return parseRegions(src)
	}
	body, err = parseJIT(src, false)
	if err != nil && needsRegions(src, err) {
		return parseRegions(src)
	}
	if errors.Is(err, errDynamicIndex) {
		if src.Block {
			return nil, fmt.Errorf("%v: %w，请把动态下标访问放在完整函数中", err, ErrJITProof)
		}
		body, err = parseJIT(src, true)
		if err != nil && !errors.Is(err, ErrMemorySafety) {
			return nil, fmt.Errorf("%v: %w", err, ErrJITProof)
		}
	}
	if err != nil && !errors.Is(err, ErrMemorySafety) && !errors.Is(err, ErrUnsupported) {
		err = fmt.Errorf("%v: %w", err, ErrUnsupported)
	}
	return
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
	j := &jitInput{Source: &src}
	first := j.peek(0)
	if first.legacyJITType() {
		return nil, jitTypeError(first)
	}
	end := 0
	if dynamic {
		end = j.proveIndices()
		j.index = 0
	}
	p := parser{cpp: true, jit: j, current: first, locals: make([]local, 0, 4)}
	p.proved = dynamic
	body = &jitir.Body{}
	if src.Block {
		p.jitBlock(body)
	} else {
		external := p.accept("extern")
		if external {
			p.expect("\"C\"")
		}
		f := p.definition(external)
		if dynamic && end != j.index {
			return nil, errors.New("KCC 动态下标分析与即时编译的函数边界不一致")
		}
		body.Name, body.Result, body.Params = f.name, jitir.Type(f.result), f.params
	}
	j.slots, j.code = p.slots, p.code
	j.Source = nil
	body.Consumed, body.Slots, body.Code = j.index, len(p.slots), j
	return body, nil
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
		p.here().fail("动态下标检查需要完整的函数定义")
	}
	f := unit.definitions[0]
	if len(f.calls) != 0 {
		f.at.fail("动态下标检查只允许按值传递整数的脚本调用")
	}
	c := checker{size: u64, budget: proofBudget}
	c.charge(f.at, j.index*4)
	c.liveness(f.body, nil, nil, nil)
	c.checkRoot(f)
	return j.index
}

// Script helpers receive only integer values. They cannot mutate any slot
// in the caller. The proof reads every argument and assumes no result range.
func (p *proofParser) jitCallValue(e *expression, qualified bool) {
	t := e.at
	if qualified {
		if t.s != "abs" {
			t.fail("动态下标检查不支持 std::%s", t.s)
		}
		p.expect("(")
		e.op, e.x = "jitAbs", p.readExpr(1)
		p.expect(")")
		return
	}
	k, ok := p.jit.Lookup(identifier(t))
	if !ok {
		t.fail("动态下标检查只接受已定义的按值整数函数 %s", t.s)
	}
	e.op, e.typ.k, e.args = "jitCall", kind(k), p.arguments()
}

const opJITEvent = opAccess + 1

// Keep script-only operands out of the object compiler's instruction
// layout. Access-marker erasure preserves event indices and branch labels.
func (p *parser) jitEvent(at token, i jitir.Instruction) {
	i.Line, i.Column = int(at.line), int(at.column)
	p.emit(inst{op: opJITEvent, x: len(p.jit.events)})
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
		t.fail("需要先定义返回整数的函数 %s，不支持递归", name)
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
		case strings.HasPrefix(t.s, "\""), strings.HasPrefix(t.s, "'"):
			p.pop()
			s, err := strconv.Unquote(t.s)
			if err != nil || strings.ContainsRune(s, 0) || t.s[0] == '\'' && len(s) != 1 {
				t.fail("不支持的输出字面量")
			}
			i.Text = s
		case t.s == "std" && p.jit.peek(2).s == "endl":
			p.expect("std")
			p.expect("::")
			p.expect("endl")
			i.Op, i.Text = "endl", "\n"
		default:
			if read == nil {
				i.X = p.expression(9) // Stop before the next <<.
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
			p.here().fail("会话只保留已初始化的整数，请把 %s 放在函数或 { } 代码块中", v.name)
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
		fn.fail("std::abs 需要有符号整数")
	}
	dst := p.allocate(p.slots[x])
	p.jitEvent(fn, jitir.Instruction{Op: "abs", Dst: dst, X: x})
	return dst
}
