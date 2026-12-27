package builtinjit

import "encoding/binary"

type squareLoop struct {
	counter, acc, bound value
	down, inclusive     bool
	signed, signedBound bool
	signedTerm, useNext bool
	subtract            bool
}

// 只接受两个局部值变化的纯 Wasm 循环。按重命名后的槽识别，
// 独立循环、完整函数和内联调用使用同一套检查。
// Match two changing locals after slot relocation, including inlined callers.
func (t *numericLoop) planSquare() *squareLoop {
	if t.checked || t.stream != nil || t.repeat != nil {
		return nil
	}
	base := t.slots - len(t.body)
	def := func(v value) instruction {
		if v.slot < base {
			return instruction{}
		}
		return t.body[v.slot-base]
	}
	var p squareLoop
	var product instruction
	for j, in := range t.inputs {
		out := t.outputs[j]
		if in == out {
			continue
		}
		update := def(out)
		if in.kind != integer && in.kind != wide || update.op != "+" && update.op != "-" {
			return nil
		}
		if update.op == "+" && update.y == in {
			update.x, update.y = update.y, update.x
		}
		if update.x != in {
			return nil
		}
		term := def(update.y)
		switch term.op {
		case "literal":
			step := int64(term.bits)
			if p.counter.kind != invalid || step != 1 && step != -1 {
				return nil
			}
			p.counter, p.down = in, (step == -1) != (update.op == "-")
		case "*":
			if p.acc.kind != invalid {
				return nil
			}
			p.acc, p.subtract, product = in, update.op == "-", term
		default:
			return nil
		}
	}
	if p.acc.kind == invalid || p.counter.kind == invalid {
		return nil
	}

	next := t.outputs[p.counter.slot]
	if t.cond != next {
		test := def(t.cond)
		forward := test.x == next
		if !forward {
			if test.y != next {
				return nil
			}
			test.y = test.x
		}
		switch test.op {
		case "<", "<u", "<=", "<=u":
			if forward == p.down {
				return nil
			}
		case ">", ">u", ">=", ">=u":
			if forward != p.down {
				return nil
			}
		case "!=":
		default:
			return nil
		}
		p.signed = test.op == "<" || test.op == ">" || test.op == "<=" || test.op == ">="
		p.inclusive = test.op == "<=" || test.op == ">=" || test.op == "<=u" || test.op == ">=u"
		b := test.y
		if ext := def(b); b.kind == wide && ext.x.kind == integer && (ext.op == "extend_u" || ext.op == "move") {
			b, p.signedBound = ext.x, ext.op == "move"
		}
		if def(b).op != "literal" && (b.slot >= len(t.inputs) || t.outputs[b.slot] != b) {
			return nil
		}
		p.bound = b
	}

	// 允许先扩展两个乘数，不能将 i32 乘积溢出后的扩展提前。
	// Both operands may widen identically. Never widen a wrapped i32 product.
	x, y := product.x, product.y
	p.signedTerm = p.signed
	if p.counter.kind != p.acc.kind {
		a, b := def(x), def(y)
		if a.op != b.op || a.op != "move" && a.op != "extend_u" {
			return nil
		}
		if p.counter.kind == integer {
			p.signedTerm = a.op == "move"
		}
		x, y = a.x, b.x
	}
	if x != y || x != p.counter && x != next {
		return nil
	}
	p.useNext = x == next
	for _, i := range t.body {
		switch i.op {
		case "literal", "move", "extend_u", "+", "-", "*", "!=", "<", "<u", ">", ">u", "<=", "<=u", ">=", ">=u":
		default:
			return nil
		}
	}
	return &p
}

// 计算三倍的平方和前缀。半开区间 [0,n) 用 floor(n/2) * ((n-1)|1) * (2n-1)，
// 闭区间用 ceil(n/2) * (n|1) * (2n+1)。先移位再进位，n 为最大值时仍精确。
// Compute three times the prefix. Shift before rounding up so even MaxUint64
// works. Arithmetic shift gives the same polynomial on negative signed inputs.
func (p *squareLoop) prefix(a *image, n, dst location) {
	inclusive := p.down != p.useNext
	if p.signedTerm && p.counter.kind == integer {
		a.regOp(wide, n, n, 0x63) // movsxd
	}
	a.regMove(wide, dst, n)
	if p.signedTerm {
		a.regOp(wide, 7, dst, 0xd1) // sar dst,1
	} else {
		a.regOp(wide, 5, dst, 0xd1) // shr dst,1
	}
	if inclusive {
		a.regOp(wide, 2, dst, 0x83) // adc dst,0
		a.emit(0)
	}
	a.regMove(wide, 1, n)
	if !inclusive {
		a.emit(0x48, 0xff, 0xc9) // dec rcx
	}
	a.emit(0x48, 0x83, 0xc9, 1) // or rcx,1
	a.regOp(wide, dst, 1, 0x0f, 0xaf)
	a.regOp(wide, n, n, 0x03)
	if inclusive {
		a.regOp(wide, 0, n, 0xff) // inc
	} else {
		a.regOp(wide, 1, n, 0xff) // dec
	}
	a.regOp(wide, dst, n, 0x0f, 0xaf)
}

// 入口已由原函数控制。只在终值严格位于前进方向时合并；含端点的
// 比较若在调整时回绕也不能通过。失败保留全部原值和原回边轮询。
// Keep the original entry guard. Require strict progress to the final value,
// which also rejects inclusive-bound overflow. Fall back before any frame write.
func (p *squareLoop) emit(a *image) int {
	k := p.counter.kind
	a.regMove(k, 0, slotAt(p.counter.slot))
	if p.bound.kind == invalid {
		a.emit(0x31, 0xd2) // xor edx,edx
	} else if p.signedBound {
		a.regOp(wide, 2, slotAt(p.bound.slot), 0x63)
	} else {
		a.regMove(p.bound.kind, 2, slotAt(p.bound.slot))
	}
	if p.inclusive {
		if p.down {
			a.regOp(k, 1, 2, 0xff)
		} else {
			a.regOp(k, 0, 2, 0xff)
		}
	}
	lo, hi := location(0), location(2)
	if p.down {
		lo, hi = hi, lo
	}
	a.regOp(k, lo, hi, 0x3b) // cmp lo,hi
	var unsigned, signed int
	if !p.signed || !p.signedTerm {
		unsigned = a.skipNear(0x0f, 0x83) // jae
	}
	if p.signed || p.signedTerm {
		signed = a.skipNear(0x0f, 0x8d) // jge
	}
	a.regStore(k, 2, slotAt(p.counter.slot))
	p.prefix(a, lo, 9)
	p.prefix(a, hi, 10)
	a.regOp(wide, 10, 9, 0x2b)
	// 3 在模 2^64 下可逆，低 32 位也可直接用于 i32。
	// Divide by three in the wrapping ring. The low half is exact for i32 too.
	a.emit(0x48, 0xb9)
	a.code = binary.LittleEndian.AppendUint64(a.code, 0xaaaaaaaaaaaaaaab)
	a.regOp(wide, 10, 1, 0x0f, 0xaf)
	a.regMove(p.acc.kind, 0, slotAt(p.acc.slot))
	if p.subtract {
		a.regOp(p.acc.kind, 0, 10, 0x2b)
	} else {
		a.regOp(p.acc.kind, 0, 10, 0x03)
	}
	a.regStore(p.acc.kind, 0, slotAt(p.acc.slot))
	done := a.skipNear(0xe9)
	if unsigned != 0 {
		a.bindNear(unsigned)
	}
	if signed != 0 {
		a.bindNear(signed)
	}
	return done
}
