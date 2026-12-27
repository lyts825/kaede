package kcc

// The parser just finished an if or a conditional expression. Only its
// own edges can enter the arms. Replace two short assignments to one slot
// with a select, keeping any other writes and trapping divides conditional.
func (p *parser) selectValue(start, branch, fresh int, hasElse bool) {
	// Even a signed addition in an untaken arm can trap in a script.
	// Keep both arms lazy and let the checked JIT optimize guarded updates.
	if p.jit != nil {
		return
	}
	cond := p.code[start:branch]
	test := p.code[branch]
	yes, no := p.code[branch+1:test.to], p.code[test.to:]
	if hasElse {
		yes = yes[:len(yes)-1] // skip the jump past the else arm
	}
	if len(yes) == 0 || len(yes) > 3 || len(no) > 3 || hasElse && len(no) == 0 {
		return
	}
	dst := yes[len(yes)-1].dst
	if !hasElse && dst >= fresh {
		return // a declaration local to the arm has no previous value
	}
	for _, arm := range [2][]inst{yes, no} {
		if len(arm) == 0 {
			continue
		}
		last := arm[len(arm)-1]
		if last.op != opMov || last.dst != dst {
			return
		}
		for _, i := range arm[:len(arm)-1] {
			if i.dst < fresh || i.op >= opSelect || i.op == opDiv || i.op == opRem {
				return
			}
		}
	}
	for _, i := range cond {
		if i.op >= opJmp {
			return // a short-circuit path could jump into the replacement
		}
	}

	// Put both pure values before the condition. This is Wasm's stack
	// order and lets x86 consume comparison flags directly with CMOVcc.
	var buf [6]inst
	values := buf[:0]
	operand := func(arm []inst) int {
		if len(arm) == 0 {
			return dst
		}
		values = append(values, arm[:len(arm)-1]...)
		s := arm[len(arm)-1].x
		if p.slots[s] != p.slots[dst] {
			t := p.allocate(p.slots[dst])
			values = append(values, inst{op: opMov, x: s, dst: t})
			return t
		}
		return s
	}
	x, y := operand(yes), operand(no)
	copy(p.code[start+len(values):], cond)
	copy(p.code[start:], values)
	p.code = append(p.code[:start+len(values)+len(cond)], inst{op: opSelect, x: x, y: y, to: test.x, dst: dst})
}
