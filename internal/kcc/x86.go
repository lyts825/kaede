package kcc

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Reserve less than one page, including alignment, so no stack probe is needed.
const maxFrameSlots = 480

type x86 struct {
	code []byte
}

func (a *x86) put(b ...byte) { a.code = append(a.code, b...) }
func (a *x86) imm(n int)     { a.code = binary.LittleEndian.AppendUint32(a.code, uint32(n)) }

// The only memory operand is [rsp + slot*8]. Access just the declared width,
// since neither ABI guarantees the upper bits of a 32-bit argument.
func (a *x86) rm(k kind, reg, operand location, op ...byte) {
	rex := byte(0x40)
	if k.wide() {
		rex |= 8
	}
	if reg >= 8 {
		rex |= 4
	}
	if operand >= 8 && operand < stack {
		rex |= 1
	}
	if rex != 0x40 {
		a.put(rex)
	}
	a.put(op...)
	field := byte(reg&7) << 3
	if operand < stack {
		a.put(0xc0 | field | byte(operand&7))
		return
	}
	disp := int(operand-stack) * 8
	switch {
	case disp == 0:
		a.put(field|4, 0x24)
	case disp <= 127:
		a.put(0x44|field, 0x24, byte(disp))
	default:
		a.put(0x84|field, 0x24)
		a.imm(disp)
	}
}

func (a *x86) move(k kind, dst, src location) {
	if dst == src {
		return
	}
	if dst < stack {
		a.rm(k, dst, src, 0x8b)
		return
	}
	if src >= stack {
		a.rm(k, ax, src, 0x8b)
		src = ax
	}
	a.rm(k, src, dst, 0x89)
}

func (a *x86) constant(k kind, r location, value int64) {
	if value == 0 {
		a.rm(i32, r, r, 0x31)
	} else if !k.wide() || uint64(value) <= math.MaxUint32 {
		if r >= 8 {
			a.put(0x41)
		}
		a.put(0xb8 | byte(r&7))
		a.imm(int(value))
	} else {
		a.put(0x48|byte(r>>3), 0xb8|byte(r&7))
		a.code = binary.LittleEndian.AppendUint64(a.code, uint64(value))
	}
}

func emit(src function, windows bool) (symbol, error) {
	if err := src.validate(); err != nil {
		return symbol{}, err
	}
	if len(src.slots) > maxFrameSlots {
		return symbol{}, fmt.Errorf("function %q requires more than %d stack slots", src.name, maxFrameSlots)
	}

	f := src
	var layout [64]inst // short loops can be rotated without heap storage
	f.code = x86LoopLayout(f.code, layout[:])
	homes, steps := x86Plan(f)
	a := x86{code: make([]byte, 0, 24+5*len(f.code))}
	frame := 0
	if len(f.slots) != 0 {
		frame = len(f.slots)*8 | 8 // RSP is 8 mod 16 at entry.
		a.put(0x48, 0x81, 0xec)
		a.imm(frame)
	}
	args := [4]location{7, 6, 2, 1} // SysV: RDI, RSI, RDX, RCX
	if windows {
		args = [4]location{1, 2, 8, 9} // RCX, RDX, R8, R9
	}
	for s := 0; s < f.params; s++ {
		a.move(f.slots[s], homes[s], args[s])
	}

	type fixup struct{ disp, to int }
	var local [8]fixup
	jumps := local[:0]
	offsets := localSlice(len(f.code)+1, make([]int, 65))
	for pc, i := range f.code {
		offsets[pc] = len(a.code)
		p := steps[pc]
		if p.skip {
			continue
		}
		switch i.op {
		case opRet:
			a.move(f.result, ax, p.x)
			if pc == len(f.code)-1 {
				continue
			}
			i.to = len(f.code)
			a.put(0xe9)
		case opJmp:
			if i.to == pc+1 {
				continue
			}
			a.put(0xe9)
		case opJz, opJnz:
			cc := p.condition
			if cc == 0 {
				a.test(f.slots[i.x], p.x)
				cc = 0x85
			}
			if i.op == opJz {
				cc ^= 1
			}
			a.put(0x0f, cc)
		default:
			a.compute(i, f.slots, p)
			continue
		}
		jumps = append(jumps, fixup{len(a.code), i.to})
		a.imm(0)
	}
	// All returns share an unwindable epilogue. A dead end label can also
	// target this boundary when both arms of a conditional return.
	offsets[len(f.code)] = len(a.code)
	if frame != 0 {
		a.put(0x48, 0x81, 0xc4)
		a.imm(frame)
	}
	a.put(0xc3)
	if len(a.code) > math.MaxInt32 {
		return symbol{}, fmt.Errorf("function %q exceeds the x86-64 relative branch range", src.name)
	}
	for _, j := range jumps {
		rel := offsets[j.to] - (j.disp + 4)
		binary.LittleEndian.PutUint32(a.code[j.disp:], uint32(rel))
	}
	return symbol{name: src.name, code: a.code, frame: frame}, nil
}

func (a *x86) test(k kind, x location) {
	if x < stack {
		a.rm(k, x, x, 0x85)
	} else {
		a.rm(k, 7, x, 0x83)
		a.put(0)
	}
}

func conditionCode(op opcode, k kind) byte {
	cc := [...]byte{0x84, 0x85, 0x8c, 0x8e, 0x8f, 0x8d}
	if k.unsigned() {
		cc = [...]byte{0x84, 0x85, 0x82, 0x86, 0x87, 0x83}
	}
	return cc[op-opEQ]
}

func (a *x86) divide(k kind, i inst, p x86Step) location {
	if plan, ok := p.division(k); ok {
		if p.registerDividend(plan) {
			a.code = plan.AppendFrom(a.code, byte(p.x), i.op == opRem)
		} else {
			a.move(k, ax, p.x)
			a.code = plan.Append(a.code, byte(ax), i.op == opRem)
		}
		return ax
	}
	a.move(k, ax, p.x)
	if p.hasLiteral {
		a.constant(k, cx, p.literal)
		p.y = cx
	}
	if k.unsigned() {
		a.put(0x31, 0xd2)
		a.rm(k, 6, p.y, 0xf7)
	} else {
		if k.wide() {
			a.put(0x48)
		}
		a.put(0x99)
		a.rm(k, 7, p.y, 0xf7)
	}
	if i.op == opRem {
		return dx
	}
	return ax
}

// The group-1 ALU opcodes encode the operation in the reg field for
// immediates or in bits 3..5 of the opcode for a register/memory source.
func (a *x86) binary(k kind, op opcode, r location, p x86Step) {
	if op == opAdd && !p.hasLiteral && !p.flags && r != p.x && p.x < stack && p.y < stack {
		// LEA adds two registers without destroying either input. The
		// allocator never uses SP or BP, so no displacement is needed.
		rex := byte(0x40 | (r>>3)<<2 | (p.y>>3)<<1 | (p.x >> 3))
		if k.wide() {
			rex |= 8
		}
		if rex != 0x40 {
			a.put(rex)
		}
		a.put(0x8d, byte((r&7)<<3|4), byte((p.y&7)<<3|p.x&7))
		return
	}
	group := [...]location{opAdd: 0, opOr: 1, opAnd: 4, opSub: 5, opXor: 6, opEQ: 7}
	var n int64
	if p.hasLiteral {
		n = p.literal
		if !k.wide() {
			n = int64(int32(n))
		}
		if n != int64(int32(n)) {
			// 64-bit ALU instructions sign-extend their imm32 operand.
			a.constant(k, dx, n)
			p.y, p.hasLiteral = dx, false
		}
	}
	if op >= opEQ {
		op = opEQ // cmp
		r = p.x
		if r >= stack && !p.hasLiteral {
			r = ax
			a.move(k, r, p.x)
		}
	} else if op != opMul || !p.hasLiteral {
		a.move(k, r, p.x)
	}
	if p.hasLiteral {
		code, field, src := byte(0x81), group[op], r
		if op == opMul {
			// imul dst, src, imm has a separate destination.
			code, field, src = 0x69, r, p.x
		}
		if n == int64(int8(n)) {
			a.rm(k, field, src, code+2)
			a.put(byte(n))
		} else {
			a.rm(k, field, src, code)
			a.imm(int(n))
		}
	} else if op == opMul {
		a.rm(k, r, p.y, 0x0f, 0xaf)
	} else {
		a.rm(k, r, p.y, 0x03|byte(group[op]<<3))
	}
}

func (a *x86) compute(i inst, slots []kind, p x86Step) {
	dst := slots[i.dst]
	r := p.dst
	if r >= stack {
		r = ax
	}
	if i.op == opConst {
		a.constant(dst, r, i.value)
		a.move(dst, p.dst, r)
		return
	}
	k := slots[i.x]
	switch i.op {
	case opSelect:
		cc := p.condition
		if cc == 0 {
			a.test(slots[i.to], p.pred)
			cc = 0x85
		}
		// Read both inputs before overwriting a shared destination.
		// MOV preserves the comparison flags, including on stack spills.
		if r == p.x {
			cc ^= 1
			p.x, p.y = p.y, p.x
		}
		a.move(k, r, p.y)
		a.rm(k, r, p.x, 0x0f, cc-0x40) // Jcc -> CMOVcc
	case opMov:
		if k == i32 && dst.wide() {
			a.rm(i64, r, p.x, 0x63) // movsxd
		} else if k.wide() != dst.wide() {
			a.rm(i32, r, p.x, 0x8b) // zero-extend or narrow even when r == x
		} else {
			a.move(k, p.dst, p.x)
			return
		}
	case opDiv, opRem:
		if p.pair {
			a.divRem(k, i, p)
			return
		}
		r = a.divide(k, i, p)
	case opEQ, opNE, opLT, opLE, opGT, opGE:
		a.binary(k, i.op, r, p)
		if p.condition != 0 {
			return
		}
		a.put(0x0f, conditionCode(i.op, k)|0x10, 0xc0) // setcc al
		a.rm(i32, r, ax, 0x0f, 0xb6)                   // movzx r32,al
	case opNeg, opNot:
		a.move(k, r, p.x)
		if i.op == opNeg {
			a.rm(k, 3, r, 0xf7)
		} else {
			a.rm(k, 2, r, 0xf7)
		}
	case opShl, opShr:
		ext := location(4)
		if i.op == opShr {
			ext = 7
			if k.unsigned() {
				ext = 5
			}
		}
		if p.hasLiteral {
			a.move(k, r, p.x)
			a.rm(k, ext, r, 0xc1)
			a.put(byte(p.literal))
		} else {
			if r == cx {
				r = ax
			}
			a.move(i32, cx, p.y) // save the count before overwriting r
			a.move(k, r, p.x)
			a.rm(k, ext, r, 0xd3)
		}
	default:
		// An assignment can overwrite the right operand. Commute when
		// possible, otherwise keep the difference in AX until both reads.
		if !p.hasLiteral && r == p.y && p.x != p.y {
			if i.op == opSub {
				r = ax
			} else {
				p.x, p.y = p.y, p.x
			}
		}
		a.binary(k, i.op, r, p)
	}
	a.move(dst, p.dst, r)
}
