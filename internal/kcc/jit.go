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
	index  int
	slots  []kind
	code   []inst
	events []jitir.Instruction
}

func (j *jitInput) peek(n int) token {
	s, line, column := j.Token(j.index + n)
	return token{s, int32(line), int32(column)}
}

func (j *jitInput) advance() token {
	j.index++
	return j.peek(0)
}

// ParseJIT consumes one definition or a sequence of top-level statements.
// Only unsupported grammar can be retried by the other in-process frontend.
func ParseJIT(src jitir.Source) (body *jitir.Body, err error) {
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(parseError)
			if !ok {
				panic(v)
			}
			body, err = nil, e.error
			if !errors.Is(err, ErrMemorySafety) {
				err = fmt.Errorf("%v: %w", err, ErrUnsupported)
			}
		}
	}()
	j := &jitInput{Source: &src}
	p := parser{cpp: true, jit: j, current: j.peek(0), locals: make([]local, 0, 4)}
	body = &jitir.Body{}
	if src.Block {
		p.jitBlock(body)
	} else {
		external := p.accept("extern")
		if external {
			p.expect("\"C\"")
		}
		f := p.definition(external)
		body.Name, body.Result, body.Params = f.name, jitir.Type(f.result), f.params
	}
	j.slots, j.code = p.slots, p.code
	j.Source = nil
	body.Consumed, body.Slots, body.Code = j.index, len(p.slots), j
	return body, nil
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
			i.X = p.expression(9) // Stop before the next <<.
		}
		p.jitEvent(t, i)
		if p.here().s != "<<" {
			return
		}
	}
}

// The REPL commits scalar values only. A borrow or array must end inside
// its block, so no later transaction can retain a view of a previous frame.
func (p *parser) jitBlock(body *jitir.Body) {
	p.openScope()
	p.slots = make([]kind, p.jit.BaseSlots)
	for _, v := range p.jit.Globals {
		if v.Slot < 0 || v.Slot >= len(p.slots) {
			p.here().fail("会话变量 %s 的槽号无效", v.Name)
		}
		p.slots[v.Slot] = kind(v.Type)
		p.declare(token{s: v.Name, line: 1, column: 1}, binding{slot: v.Slot, constant: v.Constant})
	}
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
			start := p.jit.index
			x := p.expression(1)
			if p.here().s == "" {
				echo := jitir.Instruction{Op: "echo", X: x}
				if len(p.code) > 0 {
					last := p.code[len(p.code)-1]
					if last.dst == x && (last.op >= opEQ && last.op <= opGE ||
						last.op == opConst && p.jit.index == start+1 && (t.s == "true" || t.s == "false")) {
						echo.Op = "echoBool"
					}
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
	for _, v := range p.locals[len(p.jit.Globals):] {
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
