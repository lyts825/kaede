package kcc

// Both ABIs leave R8-R11 free across a leaf function. AX, CX and DX are
// scratch for arithmetic, shifts and division. Higher numbers denote spills.
type location uint16

const (
	ax    location = 0
	cx    location = 1
	dx    location = 2
	stack location = 16
)

type x86Step struct {
	dst, x, y location
	skip      bool
	condition byte   // nonzero on a comparison and its fused branch
	literal   *int64 // immediate right operand
}

type x86Slot struct {
	def, weight int
	liveIn      bool
}

// Reuse can give the same slot to many temporaries. Track single consumers
// per definition, not per slot. A read with no definition in the same block
// disqualifies that slot from forwarding across any of its writes.
func x86Plan(f function) ([]location, []x86Step) {
	slots := make([]x86Slot, len(f.slots))
	steps := make([]x86Step, len(f.code))
	leaders := blockStarts(f.code)
	once := make([]int, len(f.code))
	start := 0
	for pc, i := range f.code {
		if leaders[pc] {
			start = pc
		}
		p := &steps[pc]
		i.visitSlots(func(s *int) {
			v := &slots[*s]
			place := stack + location(*s)
			switch s {
			case &i.dst:
				p.dst = place
				v.def = pc + 1
				return
			case &i.x:
				p.x = place
			case &i.y:
				p.y = place
			}
			if v.def <= start {
				v.liveIn = true
			} else if once[v.def-1] == 0 {
				once[v.def-1] = pc
			} else {
				once[v.def-1] = -1
			}
		})
	}

	// Walk backwards to forward a producer through a chain of moves.
	// AX or CX can carry one operand up to the next emitted instruction.
	next := len(f.code)
	for pc := len(f.code) - 1; pc >= 0; pc-- {
		i, p := f.code[pc], &steps[pc]
		u := once[pc]
		if u > 0 && !slots[i.dst].liveIn {
			use, q := f.code[u], &steps[u]
			switch {
			case i.op == opConst && use.op >= opAdd && use.op <= opGE && use.y == i.dst:
				q.literal = &f.code[pc].value
				q.y = 0
				p.skip = true
			case u != next:
				// Only constants can span other instructions.
			case i.op >= opEQ && (use.op == opJz || use.op == opJnz):
				p.condition = conditionCode(i.op, f.slots[i.x])
				q.condition = p.condition
				p.dst, q.x = 0, 0
			case use.op == opMov && f.slots[i.dst].wide() == f.slots[use.dst].wide():
				p.dst = q.dst
				q.skip = true
			case use.x == i.dst:
				p.dst, q.x = ax, ax
			default:
				p.dst, q.y = cx, cx
			}
		}
		if !p.skip {
			next = pc
		}
	}
	return x86Allocate(slots, steps), steps
}

// Score only the remaining accesses, preferring values that survive branches.
// Assign winners in slot order so the first two arguments cannot overwrite
// Win64 R8/R9 and the third cannot overwrite R9 before the fourth is saved.
func x86Allocate(slots []x86Slot, steps []x86Step) []location {
	for _, p := range steps {
		if p.skip {
			continue
		}
		for _, operand := range [...]location{p.x, p.y, p.dst} {
			if operand >= stack {
				slots[operand-stack].weight++
			}
		}
	}
	homes := make([]location, len(slots))
	for s, v := range slots {
		homes[s] = stack + location(s)
		if v.liveIn {
			slots[s].weight *= 8
		}
	}
	regs := [...]location{10, 11, 8, 9}
	for range regs {
		best := -1
		for s, v := range slots {
			if v.weight > 0 && (best < 0 || v.weight > slots[best].weight) {
				best = s
			}
		}
		if best < 0 {
			break
		}
		slots[best].weight = -1
	}
	r := 0
	for s, v := range slots {
		if v.weight < 0 {
			homes[s] = regs[r]
			r++
		}
	}
	for pc := range steps {
		p := &steps[pc]
		for _, operand := range [...]*location{&p.x, &p.y, &p.dst} {
			if *operand >= stack {
				*operand = homes[*operand-stack]
			}
		}
	}
	return homes
}

// parseLoop lays a counted loop out as test, update, body. Put the test at
// the bottom and jump to it once on entry. This preserves zero trips and
// evaluation order. Restrict rotation to three straight-line blocks with
// no other entry points. In particular, break and continue stay untouched.
func x86LoopLayout(code []inst) []inst {
	var refs []int
	var out []inst
	prev := [4]int{-1, -1, -1, -1}
loops:
	for tail, last := range code {
		if last.op < opJmp {
			continue
		}
		before, test, skip, back := prev[0], prev[1], prev[2], prev[3]
		prev = [4]int{test, skip, back, tail}
		if test < 0 || last.op != opJmp || code[test].op != opJz || code[test].to != tail+1 ||
			skip != test+1 || code[skip].op != opJmp || code[back].op != opJmp {
			continue
		}
		start, update, body := code[back].to, skip+1, back+1
		if start <= before || start > test || code[skip].to != body || last.to != update {
			continue
		}
		if refs == nil {
			refs = make([]int, len(code)+1)
			for _, i := range code {
				if i.op >= opJmp && i.op <= opJnz {
					refs[i.to]++
				}
			}
		}
		for pc := start + 1; pc <= tail; pc++ {
			want := 0
			if pc == update || pc == body {
				want = 1
			}
			if refs[pc] != want {
				continue loops
			}
		}
		if out == nil {
			out = append([]inst(nil), code...)
		}
		// Keep PC numbering outside the loop. Both jumps to the next
		// instruction are fallthroughs and cost no machine instructions.
		cond := tail - (test - start)
		out[start] = inst{op: opJmp, to: cond}
		at := start + 1
		at += copy(out[at:], code[body:tail])
		out[at] = inst{op: opJmp, to: at + 1}
		at++
		at += copy(out[at:], code[update:back])
		out[at] = inst{op: opJmp, to: cond}
		copy(out[cond:], code[start:test])
		out[tail] = inst{op: opJnz, x: code[test].x, to: start + 1}
	}
	if out != nil {
		return out
	}
	return code
}
