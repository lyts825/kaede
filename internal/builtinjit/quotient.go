package builtinjit

import "kaede/internal/x86div"

// AppendFrom preserves CX for a remainder. The dividend must stay live
// in R9-R11 so the last wide divide puts its result in newly freed AX.
// Only a literal may intervene, and the next operation must consume both
// results without needing scratch. The two divisors need not match.
func (t *numericLoop) keepQuotient(i, last int, live []liveValue) bool {
	if t.checked || t.stream != nil || last <= i || last > i+2 || last+1 >= len(t.body) {
		return false
	}
	if last == i+2 && t.body[i+1].op != "literal" {
		return false
	}
	q, r, combine := t.body[i], t.body[last], t.body[last+1]
	if q.op != "divConst" && q.op != "udivConst" || r.op != "remConst" && r.op != "uremConst" ||
		q.x != r.x || q.x.kind != wide || q.when != 0 || r.when != 0 || combine.when != 0 {
		return false
	}
	if live[q.dst.slot].last != last+2 || live[r.dst.slot].last != last+2 || live[q.x.slot].last <= last+1 {
		return false
	}
	if combine.x != q.dst || combine.y != r.dst {
		return false
	}
	switch combine.op {
	case "+", "-", "*", "&", "|", "^":
		return true
	}
	return false
}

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
