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

func (a *x86) width(k kind) {
	if k.wide() {
		a.put(0x48) // REX.W
	}
}

// The only memory operand is [rsp + slot*8]. Access just the declared width,
// since neither ABI guarantees the upper bits of a 32-bit argument.
func (a *x86) mem(k kind, reg byte, slot int, op ...byte) {
	rex := byte(0x40)
	if k.wide() {
		rex |= 8
	}
	if reg >= 8 {
		rex |= 4 // REX.R for the third and fourth Windows arguments
	}
	if rex != 0x40 {
		a.put(rex)
	}
	a.put(op...)
	rm := (reg&7)<<3 | 4
	disp := slot * 8
	switch {
	case disp == 0:
		a.put(rm, 0x24)
	case disp <= 127:
		a.put(0x40|rm, 0x24, byte(disp))
	default:
		a.put(0x80|rm, 0x24)
		a.imm(disp)
	}
}

func validX86Inst(f function, i inst) bool {
	valid := func(s int) bool { return s >= 0 && s < len(f.slots) }
	if i.op <= opGE && !valid(i.dst) {
		return false
	}
	if i.op != opConst && i.op != opJmp && !valid(i.x) {
		return false
	}
	if i.op >= opAdd && i.op <= opGE {
		if !valid(i.y) || (i.op != opShl && i.op != opShr && f.slots[i.x] != f.slots[i.y]) {
			return false
		}
	}
	switch {
	case i.op <= opMov:
		return true
	case i.op <= opShr:
		return f.slots[i.dst] == f.slots[i.x]
	case i.op <= opGE:
		return f.slots[i.dst] == i32
	case i.op <= opJnz:
		return i.to >= 0 && i.to <= len(f.code)
	case i.op == opRet:
		return f.slots[i.x] == f.result
	}
	return false
}

// Jump indices have already been checked. The one-past-end label is legal
// only on dead edges. A reachable edge there would return an undefined AX.
func x86FallsThrough(code []inst) bool {
	seen := make([]bool, len(code))
	pending := []int{0}
	for len(pending) != 0 {
		pc := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if pc == len(code) {
			return true
		}
		if seen[pc] {
			continue
		}
		seen[pc] = true
		i := code[pc]
		if i.op >= opJmp && i.op <= opJnz {
			pending = append(pending, i.to)
		}
		if i.op != opRet && i.op != opJmp {
			pending = append(pending, pc+1)
		}
	}
	return false
}

func emit(f function, windows bool) (symbol, error) {
	if f.params < 0 || f.params > 4 || f.params > len(f.slots) || f.result > u64 || len(f.code) == 0 {
		return symbol{}, fmt.Errorf("函数 %q 的中间表示无效", f.name)
	}
	if len(f.slots) > maxFrameSlots {
		return symbol{}, fmt.Errorf("函数 %q 需要超过 %d 个栈槽", f.name, maxFrameSlots)
	}
	for _, k := range f.slots {
		if k > u64 {
			return symbol{}, fmt.Errorf("函数 %q 的栈槽类型 %d 无效", f.name, k)
		}
	}

	var a x86
	frame := 0
	if len(f.slots) != 0 {
		frame = len(f.slots)*8 | 8 // RSP is 8 mod 16 at entry.
		a.put(0x48, 0x81, 0xec)
		a.imm(frame)
	}
	args := [4]byte{7, 6, 2, 1} // SysV: RDI, RSI, RDX, RCX
	if windows {
		args = [4]byte{1, 2, 8, 9} // RCX, RDX, R8, R9
	}
	for s := 0; s < f.params; s++ {
		a.mem(f.slots[s], args[s], s, 0x89)
	}

	type fixup struct{ disp, to int }
	var jumps []fixup
	offsets := make([]int, len(f.code)+1)
	checkEnd := f.code[len(f.code)-1].op != opRet
	for pc, i := range f.code {
		if !validX86Inst(f, i) {
			return symbol{}, fmt.Errorf("函数 %q 的中间指令 %d 无效（操作码 %d）", f.name, pc, i.op)
		}
		if i.op >= opJmp && i.op <= opJnz && i.to == len(f.code) {
			checkEnd = true
		}
		offsets[pc] = len(a.code)
		switch i.op {
		case opRet:
			a.mem(f.result, 0, i.x, 0x8b) // mov eax/rax,[slot]
			if pc == len(f.code)-1 {
				continue
			}
			i.to = len(f.code)
			a.put(0xe9)
		case opJmp:
			a.put(0xe9)
		case opJz, opJnz:
			a.mem(f.slots[i.x], 7, i.x, 0x83)
			a.put(0) // cmp [slot],0
			if i.op == opJz {
				a.put(0x0f, 0x84)
			} else {
				a.put(0x0f, 0x85)
			}
		default:
			a.compute(i, f.slots)
			continue
		}
		jumps = append(jumps, fixup{len(a.code), i.to})
		a.imm(0)
	}
	if checkEnd && x86FallsThrough(f.code) {
		return symbol{}, fmt.Errorf("函数 %q 的中间指令存在缺少返回值的路径", f.name)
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
		return symbol{}, fmt.Errorf("函数 %q 超过 x86-64 相对跳转范围", f.name)
	}
	for _, j := range jumps {
		rel := offsets[j.to] - (j.disp + 4)
		binary.LittleEndian.PutUint32(a.code[j.disp:], uint32(rel))
	}
	return symbol{name: f.name, code: a.code, frame: frame}, nil
}

func (a *x86) compute(i inst, slots []kind) {
	dst := slots[i.dst]
	if i.op == opConst {
		if dst.wide() {
			a.put(0x48, 0xb8)
			a.code = binary.LittleEndian.AppendUint64(a.code, uint64(i.value))
		} else {
			a.put(0xb8)
			a.imm(int(i.value))
		}
		a.mem(dst, 0, i.dst, 0x89)
		return
	}

	k := slots[i.x]
	// Loading EAX zero-extends u32. Only i32 needs an explicit widening
	// instruction. Storing EAX implements both narrowing conversions.
	if i.op == opMov && k == i32 && dst.wide() {
		a.mem(i64, 0, i.x, 0x63) // movsxd rax,dword [slot]
	} else {
		a.mem(k, 0, i.x, 0x8b)
	}
	reg := byte(0) // EAX/RAX
	switch i.op {
	case opMov:
	case opNeg:
		a.width(k)
		a.put(0xf7, 0xd8)
	case opNot:
		a.width(k)
		a.put(0xf7, 0xd0)
	case opAdd:
		a.mem(k, 0, i.y, 0x03)
	case opSub:
		a.mem(k, 0, i.y, 0x2b)
	case opMul:
		a.mem(k, 0, i.y, 0x0f, 0xaf)
	case opDiv, opRem:
		if k.unsigned() {
			a.put(0x31, 0xd2)      // xor edx,edx
			a.mem(k, 6, i.y, 0xf7) // div
		} else {
			a.width(k)
			a.put(0x99)            // cdq or cqo
			a.mem(k, 7, i.y, 0xf7) // idiv
		}
		if i.op == opRem {
			reg = 2 // EDX/RDX
		}
	case opAnd:
		a.mem(k, 0, i.y, 0x23)
	case opOr:
		a.mem(k, 0, i.y, 0x0b)
	case opXor:
		a.mem(k, 0, i.y, 0x33)
	case opShl, opShr:
		a.mem(u32, 1, i.y, 0x8b) // only CL is consumed
		a.width(k)
		if i.op == opShl {
			a.put(0xd3, 0xe0)
		} else if k.unsigned() {
			a.put(0xd3, 0xe8) // shr
		} else {
			a.put(0xd3, 0xf8) // sar
		}
	case opEQ, opNE, opLT, opLE, opGT, opGE:
		a.mem(k, 0, i.y, 0x3b) // cmp eax/rax,[slot]
		cc := [...]byte{0x94, 0x95, 0x9c, 0x9e, 0x9f, 0x9d}
		if k.unsigned() {
			cc = [...]byte{0x94, 0x95, 0x92, 0x96, 0x97, 0x93}
		}
		a.put(0x0f, cc[i.op-opEQ], 0xc0, 0x0f, 0xb6, 0xc0) // setcc al; movzx eax,al
	}
	a.mem(dst, reg, i.dst, 0x89)
}
