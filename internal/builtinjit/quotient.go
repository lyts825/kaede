package builtinjit

import "math/bits"

// 仅处理可证明不会触发除零或有符号溢出的常量。其他情况保留原有异常路径。
// Specialize only nontrivial literal divisors that cannot trap. Preserve all other fault paths.
func constantDivision(k kind, divisor uint64, unsigned, remainder bool) string {
	if k == integer {
		divisor = uint64(uint32(divisor))
	}
	if divisor < 2 || k != integer && k != wide {
		return ""
	}
	power := divisor&(divisor-1) == 0
	if unsigned {
		if !power {
			return ""
		}
		if remainder {
			return "uremConst"
		}
		return "udivConst"
	}
	if k == integer && int32(divisor) < 0 || k == wide && (int64(divisor) < 0 || !power) {
		return ""
	}
	if remainder {
		return "remConst"
	}
	return "divConst"
}

func (i instruction) dividesConstant() bool {
	switch i.op {
	case "divConst", "remConst", "udivConst", "uremConst":
		return true
	}
	return false
}

// CX 保留输入或负数偏差。寄存器分配器不会把 CX 分配给持久值。
// CX holds the original dividend or the negative-value bias and is never a live register.
func (a *image) divideConstant(i instruction, d, x location) {
	k, n := i.x.kind, i.bits
	width := 64
	if k == integer {
		width = 32
		n = uint64(uint32(n))
	}
	shift := bits.Len64(n) - 1
	if n&(n-1) != 0 {
		// 对非二次幂的正 i32 除数，取 m=ceil(2^(32+s)/n)，s=floor(log2(n))。
		// IMUL 的立即数为 m-2^32，加回被除数后得到有符号乘积的高半部。
		// For positive non-powers of two, the rounded-up reciprocal fits 32 bits.
		// IMUL sign-extends m-2^32. Add the dividend back before shifting.
		m := (uint64(1)<<(32+shift))/n + 1
		a.regOp(wide, 1, x, 0x63) // movsxd rcx,x
		a.regOp(wide, d, 1, 0x69)
		a.imm(int(int32(m)))
		a.regOp(wide, 7, d, 0xc1)
		a.emit(32)
		a.regOp(integer, d, 1, 0x03)
		a.regOp(integer, 7, d, 0xc1)
		a.emit(byte(shift))
		// 负数的商加一，向零截断。Correct negative quotients toward zero.
		a.emit(0x81, 0xf9, 0, 0, 0, 0x80) // cmp ecx,0x80000000
		a.regOp(integer, 3, d, 0x83)      // sbb d,-1
		a.emit(0xff)
		if i.op == "remConst" {
			a.regOp(integer, d, d, 0x69)
			a.imm(-int(n))
			a.regOp(integer, d, 1, 0x03)
		}
		return
	}
	a.regMove(k, d, x)
	signed := i.op == "divConst" || i.op == "remConst"
	if signed {
		// 负数先加 n-1，算术右移即可向零截断。
		// Bias negative dividends by n-1 before the arithmetic shift.
		a.regMove(k, 1, d)
		a.regOp(k, 7, 1, 0xc1)
		a.emit(byte(width - 1))
		a.regOp(k, 5, 1, 0xc1)
		a.emit(byte(width - shift))
		a.regOp(k, d, 1, 0x03)
	}
	switch i.op {
	case "divConst":
		a.regOp(k, 7, d, 0xc1)
		a.emit(byte(shift))
	case "udivConst":
		a.regOp(k, 5, d, 0xc1)
		a.emit(byte(shift))
	default:
		if shift <= 31 {
			a.regOp(k, 4, d, 0x81)
			a.imm(int(n - 1))
		} else {
			a.regOp(k, 4, d, 0xc1)
			a.emit(byte(width - shift))
			a.regOp(k, 5, d, 0xc1)
			a.emit(byte(width - shift))
		}
		if signed {
			a.regOp(k, d, 1, 0x2b)
		}
	}
}
