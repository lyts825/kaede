package builtinjit

import "golang.org/x/sys/cpu"

// 先读取源操作数再写回，允许源与目标共用寄存器，溢出的结果也可直接用 CX。
// Read before writing so the destination may alias the source or use CX for a spill.
func (a *image) bitOp(i instruction, d, x location) {
	k := i.x.kind
	switch i.op {
	case "extend8_s":
		a.regOp(k, d, x, 0x0f, 0xbe) // movsx
	case "extend16_s":
		a.regOp(k, d, x, 0x0f, 0xbf)
	case "extend32_s":
		a.regOp(wide, d, x, 0x63) // movsxd
	case "popcnt":
		a.emit(0xf3) // 已在规划时检查 CPU。Checked at planning time.
		a.regOp(k, d, x, 0x0f, 0xb8)
	case "clz", "ctz":
		if i.op == "ctz" && cpu.X86.HasBMI1 {
			a.emit(0xf3)
			a.regOp(k, d, x, 0x0f, 0xbc) // tzcnt
			return
		}
		// BSF/BSR 遇零时只保证 ZF 置位。CLZ 最后要翻转低 5 或 6 位，
		// 所以零值预置为 width | (width-1)，翻转后恰为 width。
		// BSF/BSR set ZF on zero and leave the result undefined. Pre-bias
		// zero for CLZ so the final index reversal also yields the width.
		width := 32
		if k == wide {
			width = 64
		}
		op, zero := byte(0xbc), width // bsf
		if i.op == "clz" {
			op, zero = 0xbd, width|(width-1) // bsr
		}
		a.regOp(k, d, x, 0x0f, op)
		nonzero := a.skip(0x75)
		a.regOp(integer, 0, d, 0xc7) // mov d32,zero
		a.imm(zero)
		a.bind(nonzero)
		if i.op == "clz" {
			a.regOp(integer, 6, d, 0x83) // xor d32,width-1
			a.emit(byte(width - 1))
		}
	}
}
