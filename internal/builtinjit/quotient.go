package builtinjit

import "kaede/internal/x86div"

// 只处理不会引发除法异常的常量，其他情况保留原有检查或回退到 VM。
// Never replace a possible division fault with an unchecked multiply.
func constantDivision(k kind, divisor uint64, unsigned, remainder bool) string {
	// Preserve the existing VM eligibility boundary for the identity divisor.
	if k != integer && k != wide || divisor == 1 {
		return ""
	}
	if _, ok := x86div.New(divisor, k == wide, unsigned); !ok {
		return ""
	}
	if unsigned {
		if remainder {
			return "uremConst"
		}
		return "udivConst"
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

func (i instruction) divisionPlan() x86div.Plan {
	p, ok := x86div.New(i.bits, i.x.kind == wide, i.op == "udivConst" || i.op == "uremConst")
	if !ok {
		panic("builtinjit: invalid constant division")
	}
	return p
}

// CX 始终留作暂存。64 位乘法的隐含操作数由循环寄存器分配器保留。
// CX is scratch. The loop allocator reserves AX and DX for a full-width product.
func (a *image) divideConstant(i instruction, d, x location) {
	plan := i.divisionPlan()
	rem := i.op == "remConst" || i.op == "uremConst"
	if d == 0 && x >= 8 && x <= 11 && plan.WideMultiply() {
		a.code = plan.AppendFrom(a.code, byte(x), rem)
		return
	}
	a.regMove(i.x.kind, d, x)
	a.code = plan.Append(a.code, byte(d), rem)
}
