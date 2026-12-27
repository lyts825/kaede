package kcc

import "kaede/internal/x86div"

// Allocation and emission must agree on which fixed divisors need RDX:RAX.
func (p x86Step) division(k kind) (x86div.Plan, bool) {
	if !p.hasLiteral {
		return x86div.Plan{}, false
	}
	return x86div.New(uint64(p.literal), k.wide(), k.unsigned())
}

func (p x86Step) registerDividend(plan x86div.Plan) bool {
	return p.x >= 8 && p.x < stack && plan.WideMultiply()
}

// Fuse adjacent quotient and remainder operations in the same block. A
// second materialization of the same literal may have been folded away.
// Compare the final locations as well as the slots: the first destination
// must not overwrite an input or either implicit result register.
func pairDivisions(f function, leaders []bool, steps []x86Step, slots []x86Slot, once []int) {
	for pc, i := range f.code {
		if i.op != opDiv && i.op != opRem || steps[pc].skip {
			continue
		}
		p := &steps[pc]
		j := pc + 1
		if j < len(steps) && !leaders[j] && steps[j].skip && f.code[j].op == opConst {
			j++
		}
		if j >= len(steps) || leaders[j] || steps[j].skip {
			continue
		}
		u, q := f.code[j], &steps[j]
		if !(i.op == opDiv && u.op == opRem || i.op == opRem && u.op == opDiv) ||
			i.x != u.x || p.x != q.x || p.x < 8 || p.dst < 8 || p.dst == p.x || p.hasLiteral != q.hasLiteral {
			continue
		}
		// A single immediate ALU consumer can use both registers directly.
		// Check the consumer after allocation, including any forwarded moves.
		direct := q.dst == ax && once[pc] == j+1 && !slots[i.dst].liveIn
		if direct {
			use, dst := f.code[j+1], steps[j+1]
			direct = commutative(use.op) && use.x == i.dst && dst.x == p.dst && dst.y == ax
		}
		quot, rem := ax, dx
		if p.hasLiteral {
			plan, ok := p.division(f.slots[i.x])
			if !ok || !plan.WideMultiply() {
				continue
			}
			if p.literal != q.literal {
				// x/a + x%b still needs two multiplies. With a preserved
				// dividend, the remainder leaves the quotient in RCX intact.
				if direct && u.op == opRem {
					if right, ok := q.division(f.slots[u.x]); ok && q.registerDividend(right) {
						p.dst, steps[j+1].x = cx, cx
					}
				}
				continue
			}
			rem = cx
		} else if i.y != u.y || p.y != q.y || p.dst == p.y || p.y < 8 {
			continue
		}
		if direct {
			if i.op == opRem {
				quot, rem = rem, quot
			}
			p.dst, q.dst = quot, rem
			steps[j+1].x, steps[j+1].y = quot, rem
		}
		p.pair, p.second = true, q.dst
		q.skip = true
	}
}

func (a *x86) divRem(k kind, i inst, p x86Step) {
	quotientFirst := i.op == opDiv
	i.op = opDiv
	a.divide(k, i, p)
	quot, rem := ax, dx // DIV and IDIV already computed both.
	if p.hasLiteral {
		// The reciprocal path leaves the quotient in AX. Reconstruct
		// the remainder from the original dividend in a scratch register.
		rem = cx
		a.binary(k, opMul, rem, x86Step{x: ax, hasLiteral: true, literal: -p.literal})
		a.rm(k, rem, p.x, 0x03)
	}
	if !quotientFirst {
		quot, rem = rem, quot
	}
	a.move(k, p.dst, quot)
	a.move(k, p.second, rem)
}
