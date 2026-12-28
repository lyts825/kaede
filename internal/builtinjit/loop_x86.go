package builtinjit

// regOp 编码带 ModR/M 的指令。rm 只可能是寄存器或 DI 加编译期固定偏移。
// regOp encodes a ModR/M instruction. The only memory form is DI plus a compiler-owned offset.
func (a *image) regOp(k kind, r, rm location, ops ...byte) {
	if k == real {
		a.emit(0xf2)
	}
	rex := byte(0x40)
	if k == wide {
		rex |= 8
	}
	if r >= 8 {
		rex |= 4
	}
	if rm >= 8 {
		rex |= 1
	}
	if rex != 0x40 {
		a.emit(rex)
	}
	a.emit(ops...)
	field := byte(r&7) << 3
	if rm >= 0 {
		a.emit(0xc0 | field | byte(rm&7))
		return
	}
	disp := int(^rm) * 8
	if disp <= 127 {
		a.emit(0x47|field, byte(disp))
	} else {
		a.emit(0x87 | field)
		a.imm(disp)
	}
}

func (a *image) regMove(k kind, d, x location) {
	if d == x {
		return
	}
	if k == real && x >= 0 {
		// 寄存器间复制全部 128 位，消除 MOVSD 对目标高位的伪依赖。
		// A full register copy avoids MOVSD's dependency on the old upper lane.
		a.regOp(integer, d, x, 0x0f, 0x28) // movaps xmm,xmm
	} else if k == real {
		a.regOp(k, d, x, 0x0f, 0x10)
	} else {
		a.regOp(k, d, x, 0x8b)
	}
}

func (a *image) regStore(k kind, src, dst location) {
	if k == real {
		a.regOp(k, src, dst, 0x0f, 0x11)
	} else {
		a.regOp(wide, src, dst, 0x89)
	}
}

// Use LEA when the sum needs a separate destination. Only the loop
// allocator's registers are allowed here, excluding SP and BP encodings.
func (a *image) regAdd(k kind, d, x, y location, frame []uint64) {
	rex := byte(0x40 | (d&8)>>1 | (x&8)>>3)
	if y >= 8 {
		rex |= 2
	}
	if k == wide {
		rex |= 8
	}
	if rex != 0x40 {
		a.emit(rex)
	}
	if y < 0 {
		a.emit(0x8d, 0x80|byte(d&7)<<3|byte(x&7))
		a.imm(int(frame[^y]))
	} else {
		a.emit(0x8d, 0x04|byte(d&7)<<3, byte(y&7)<<3|byte(x&7))
	}
}

func (a *image) regTest(k kind, x location) {
	if x < 0 {
		a.regOp(k, 7, x, 0x83)
		a.emit(0)
		return
	}
	a.regOp(k, x, x, 0x85)
}

func (a *image) regCompare(i instruction, x, y location) byte {
	k := i.x.kind
	if k == real {
		// UCOMISD 遇到 NaN 时同时置 CF 和 ZF，JA、JAE 均不成立。
		// With unordered operands UCOMISD sets both CF and ZF, so JA and JAE both fail.
		var cc byte
		switch i.op {
		case "<", ">":
			cc = 0x97
		case "<=", ">=":
			cc = 0x93
		default:
			return 0
		}
		if i.op == "<" || i.op == "<=" {
			x, y = y, x
		}
		if x < 0 {
			a.regMove(real, 5, x)
			x = 5
		}
		a.emit(0x66)
		a.regOp(integer, x, y, 0x0f, 0x2e) // ucomisd
		return cc
	}
	if i.op == "eqz" {
		a.regTest(k, x)
		return 0x94
	}
	cc := integerCC[i.op]
	if cc != 0 {
		if x < 0 {
			// A fused heap loop also uses this left operand in RCX on
			// the fall-through edge of its entry test.
			a.regMove(k, 1, x)
			x = 1
		}
		a.regOp(k, x, y, 0x3b)
	}
	return cc
}

// 寄存器耗尽时，Wasm 临时结果可以写进自己的帧槽。动态移位要留出 CL。
// When registers run out, spill into the temporary's own slot. Variable shifts need CL.
func (a *image) loopCompute(i instruction, d, x, y location, literalY bool, frame []uint64) bool {
	if d >= 0 {
		return a.regCompute(i, d, x, y, literalY, frame)
	}
	k := i.dst.kind
	r := scratchReg(k)
	if i.dividesConstant() {
		if i.divisionPlan().WideMultiply() {
			// The allocator already reserved AX for this product.
			a.divideConstant(i, 0, x)
			a.regStore(k, 0, d)
			return true
		}
		// CX 参与除法。借用 AX 时先保存现场，再从 CX 写回结果。
		// CX is the division scratch. Borrow AX and restore it before spilling the result.
		a.regStore(wide, 0, d)
		a.divideConstant(i, 0, x)
		a.regMove(k, 1, 0)
		a.regMove(wide, 0, d)
		a.regStore(k, 1, d)
		return true
	}
	if shift, ok := shiftCode[i.op]; ok && !literalY {
		a.regMove(k, r, x)
		a.regStore(k, r, d)
		a.regMove(integer, 1, y)
		a.regOp(k, location(shift>>3&7), d, 0xd3)
		return true
	}
	if !a.regCompute(i, r, x, y, literalY, frame) {
		return false
	}
	a.regStore(k, r, d)
	return true
}

// 移位量只保留低 5 或 6 位。整型立即数须能由 x86 的符号扩展完整恢复。
// Mask shift counts to 5 or 6 bits. Only use immediates that x86 can sign-extend exactly.
func (a *image) regCompute(i instruction, d, x, y location, literalY bool, frame []uint64) bool {
	k := i.x.kind
	switch i.op {
	case "truncSatU64":
		a.truncSatU64(d, x)
		return true
	case "divConst", "remConst", "udivConst", "uremConst":
		a.divideConstant(i, d, x)
		return true
	case "move":
		switch {
		case k == i.dst.kind:
			a.regMove(k, d, x)
		case i.dst.kind == real:
			a.emit(0xf2)
			a.regOp(k, d, x, 0x0f, 0x2a) // cvtsi2sd
		case i.dst.kind == wide:
			a.regOp(wide, d, x, 0x63) // movsxd
		default:
			a.regOp(integer, d, x, 0x8b)
		}
		return true
	case "clz", "ctz", "popcnt", "extend8_s", "extend16_s", "extend32_s":
		a.bitOp(i, d, x)
		return true
	case "extend_u":
		a.regOp(integer, d, x, 0x8b) // 32 位写操作清空高位。A 32-bit write clears the upper half.
		return true
	}
	if k == real {
		if i.op == "abs" || i.op == "neg" {
			// 只改动符号位，保留 NaN 载荷和负零。Change only the sign bit, preserving payloads.
			if x < 0 {
				a.regMove(wide, 1, x)
			} else {
				a.emit(0x66)
				a.regOp(wide, x, 1, 0x0f, 0x7e) // movq rcx,xmm
			}
			if i.op == "abs" {
				a.emit(0x48, 0x0f, 0xba, 0xf1, 63)
			} else {
				a.emit(0x48, 0x0f, 0xba, 0xf9, 63)
			}
			a.emit(0x66)
			a.regOp(wide, d, 1, 0x0f, 0x6e) // movq xmm,rcx
			return true
		}
		if pred, ok := floatCC[i.op]; ok {
			if i.op == ">" || i.op == ">=" {
				x, y = y, x
			}
			a.regMove(real, 5, x)
			a.regOp(real, 5, y, 0x0f, 0xc2)
			a.emit(pred)
			a.emit(0x66)
			a.regOp(integer, 5, d, 0x0f, 0x7e) // movd dst,xmm5
			a.regOp(integer, 4, d, 0x83)
			a.emit(1)
			return true
		}
		if i.op == "sqrt" {
			a.regOp(real, d, x, 0x0f, 0x51)
			return true
		}
		var op byte
		switch i.op {
		case "+":
			op = 0x58
		case "-":
			op = 0x5c
		case "*":
			op = 0x59
		case "/":
			op = 0x5e
		default:
			return false
		}
		a.regMove(real, d, x)
		a.regOp(real, d, y, 0x0f, op)
		return true
	}
	if i.op == "neg" || i.op == "abs" {
		a.regMove(k, d, x)
		if i.op == "abs" {
			// TEST 清除 OF，非负分支也能共用后面的溢出检查。
			// TEST clears OF. The nonnegative case can share the overflow guard.
			a.regTest(k, d)
			nonnegative := a.skip(0x79) // jns
			a.regOp(k, 3, d, 0xf7)      // neg
			a.bind(nonnegative)
		} else {
			a.regOp(k, 3, d, 0xf7)
		}
		return true
	}
	if cc := a.regCompare(i, x, y); cc != 0 {
		a.regOp(integer, 0, d, 0x0f, cc)
		a.regOp(integer, d, d, 0x0f, 0xb6)
		return true
	}
	if shift, ok := shiftCode[i.op]; ok {
		a.regMove(k, d, x)
		group := location(shift >> 3 & 7)
		if literalY {
			mask := byte(31)
			if k == wide {
				mask = 63
			}
			a.regOp(k, group, d, 0xc1)
			a.emit(byte(frame[^y]) & mask)
		} else {
			a.regMove(integer, 1, y)
			a.regOp(k, group, d, 0xd3)
		}
		return true
	}
	return a.regBinary(i.op, k, d, x, y, literalY, frame)
}

// False leaves the image untouched. The caller handles checked overflow
// and the representation of narrow results at script frame boundaries.
func (a *image) regBinary(op string, k kind, d, x, y location, literalY bool, frame []uint64) bool {
	var group location
	switch op {
	case "+":
		group = 0
	case "|":
		group = 1
	case "&":
		group = 4
	case "-":
		group = 5
	case "^":
		group = 6
	case "*": // IMUL 使用单独的操作码。IMUL has its own encodings.
	default:
		return false
	}
	if literalY && int64(int32(frame[^y])) == int64(frame[^y]) {
		n := int32(frame[^y])
		small := int32(int8(n)) == n
		opcode := byte(0x81)
		reg, rm := group, d
		if op == "*" {
			opcode, reg, rm = 0x69, d, x
		} else {
			a.regMove(k, d, x)
		}
		if small {
			a.regOp(k, reg, rm, opcode+2)
			a.emit(byte(n))
		} else {
			a.regOp(k, reg, rm, opcode)
			a.imm(int(n))
		}
		return true
	}
	a.regMove(k, d, x)
	if op == "*" {
		a.regOp(k, d, y, 0x0f, 0xaf)
	} else {
		a.regOp(k, d, y, 0x03+byte(group)*8)
	}
	return true
}

func (a *image) backEdge(jcc byte, start int) {
	if rel := start - len(a.code) - 2; rel >= -128 {
		a.emit(jcc, byte(rel))
	} else {
		a.emit(0x0f, jcc+0x10)
		a.imm(start - len(a.code) - 4)
	}
}

// 固定 SIB 寻址 [DI+R8+disp32]。R8 只由分块循环的入口和回边更新，
// disp32 只指向私有副本中的已验证字段，不编码客体指针。
// Use [DI+R8+disp32] inside the copy. Only the block entry and latch write R8.
// No guest address or index is ever used as a native address.
func (a *image) arrayLoad(i instruction, d location, start int) bool {
	reg := d
	if reg < 0 {
		reg = scratchReg(i.dst.kind)
	}
	rex := byte(0x42) // REX.X for R8
	if reg >= 8 {
		rex |= 4
	}
	op := byte(0x8b)
	switch i.op {
	case "load32":
	case "load32s":
		rex |= 8
		op = 0x63
	case "load64":
		rex |= 8
	case "loadF64":
		a.emit(0xf2)
		op = 0x10
	case "load8s", "load8u", "load16s", "load16u":
		op = 0xb6
		if i.op == "load16s" || i.op == "load16u" {
			op++
		}
		if i.op == "load8s" || i.op == "load16s" {
			op += 8
			if i.dst.kind == wide {
				rex |= 8
			}
		}
	default:
		return false
	}
	a.emit(rex)
	if op != 0x8b && op != 0x63 {
		a.emit(0x0f)
	}
	a.emit(op, 0x84|byte(reg&7)<<3, 0x07)
	a.imm(start + int(i.bits))
	if d < 0 {
		a.regStore(i.dst.kind, reg, d)
	}
	return true
}

// 写入与读取使用相同的受限地址形式。窄存储只覆盖指定的低位。
// Stores use the same bounded address form as loads. Narrow writes use only the requested low bits.
func (a *image) arrayStore(i instruction, src location, start int) bool {
	if src < 0 {
		r := scratchReg(i.y.kind)
		a.regMove(i.y.kind, r, src)
		src = r
	}
	rex, op := byte(0x42), byte(0x89)
	if src >= 8 {
		rex |= 4
	}
	switch i.op {
	case "store8":
		op = 0x88
	case "store16":
		a.emit(0x66)
	case "store32":
	case "store64":
		rex |= 8
	case "storeF64":
		a.emit(0xf2)
		op = 0x11
	default:
		return false
	}
	a.emit(rex)
	if op == 0x11 {
		a.emit(0x0f)
	}
	a.emit(op, 0x84|byte(src&7)<<3, 0x07)
	a.imm(start + int(i.bits))
	return true
}

// Return the SETcc equivalent of a single-use integer predicate. An i32
// mask can feed TEST directly. The high bit is the sign flag in either width.
func (a *image) selectCompare(i instruction, x, y liveValue, frame []uint64) byte {
	k := i.x.kind
	if k != integer && k != wide {
		return 0
	}
	if i.op == "&" && k == integer {
		if x.literal {
			x, y = y, x
		}
		if y.literal {
			mask := uint32(frame[^y.loc])
			if mask == 1<<31 {
				a.regTest(integer, x.loc)
				return 0x98 // sets
			}
			a.regOp(integer, 0, x.loc, 0xf7)
			a.imm(int(mask))
		} else {
			if x.loc < 0 {
				a.regMove(integer, 1, x.loc)
				x.loc = 1
			}
			a.regOp(integer, x.loc, y.loc, 0x85)
		}
		return 0x95 // setne
	}
	if cc := integerCC[i.op]; cc != 0 && y.literal {
		n := frame[^y.loc]
		if n == 0 {
			a.regTest(k, x.loc)
			return cc
		}
		if k == integer && uint32(n) == 1<<31 || k == wide && n == 1<<63 {
			switch i.op {
			case "<u":
				a.regTest(k, x.loc)
				return 0x99 // setns
			case ">=u":
				a.regTest(k, x.loc)
				return 0x98 // sets
			}
		}
	}
	return a.regCompare(i, x.loc, y.loc)
}

// select 的条件总是 i32。MOV 保留 TEST 的标志，包括结果和条件共用寄存器的情况。
// The i32 predicate is tested before moving either operand, including when it aliases the result.
func (a *image) regSelect(k kind, d, x, y, cond location) {
	a.regTest(integer, cond)
	a.regSelectCC(k, d, x, y, 0x95)
}

func (a *image) regSelectCC(k kind, d, x, y location, cc byte) {
	reg := d
	if reg < 0 {
		reg = scratchReg(k)
	}
	a.regMove(k, reg, x)
	a.regOp(k, reg, y, 0x0f, (cc-0x50)^1) // cmov on the inverse condition
	if d < 0 {
		a.regStore(k, reg, d)
	}
}

// i64.trunc_sat_f64_u。先排除非正数与 NaN，再从输入减去 2^63。
// 对于上半区，差值可精确表示。超出范围时 CVTTSD2SI 返回符号位为 1
// 的不定值。两次转换都为负时，结果应饱和到最大无符号值。
// Drop NaNs and nonpositive values. Subtraction of 2^63 is exact in the upper
// half of the range. CVTTSD2SI sets the sign bit on invalid conversion, so
// two negative conversions identify a value at or above 2^64.
func (a *image) truncSatU64(d, x location) {
	a.regOp(integer, d, d, 0x31)
	a.emit(0x66, 0x0f, 0xef, 0xed) // pxor xmm5,xmm5
	a.emit(0x66)
	a.regOp(integer, 5, x, 0x0f, 0x2e) // ucomisd xmm5,x
	nan := a.skip(0x7a)
	nonpositive := a.skip(0x73)
	a.regOp(integer, 0, d, 0xc7)
	a.imm(-0x3c200000) // high dword of -2^63 (binary64)
	a.regOp(wide, 4, d, 0xc1)
	a.emit(32, 0x66)
	a.regOp(wide, 5, d, 0x0f, 0x6e)
	a.regOp(real, 5, x, 0x0f, 0x58)
	a.emit(0xf2)
	a.regOp(wide, d, 5, 0x0f, 0x2c)
	a.regTest(wide, d)
	low := a.skip(0x78)
	a.regOp(wide, 5, d, 0x0f, 0xba) // bts d,63
	a.emit(63)
	high := a.skip(0xeb)
	a.bind(low)
	a.emit(0xf2)
	a.regOp(wide, d, x, 0x0f, 0x2c)
	a.regTest(wide, d)
	ok := a.skip(0x79)
	a.regOp(wide, 0, d, 0xc7)
	a.imm(-1)
	a.bind(ok)
	a.bind(high)
	a.bind(nonpositive)
	a.bind(nan)
}
