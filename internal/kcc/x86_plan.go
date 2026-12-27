package kcc

// Both ABIs leave R8-R11 free across a leaf function. AX is scratch;
// CX and DX are also available when no instruction needs them as scratch.
// Higher numbers denote spills.
type location uint16

const (
	ax    location = 0
	cx    location = 1
	dx    location = 2
	stack location = 16
)

type x86Step struct {
	dst, x, y, pred location
	skip            bool
	flags           bool // a following select consumes this operation's flags
	pair            bool
	second          location // destination of the paired quotient or remainder
	condition       byte     // shared by a comparison and a branch or select
	hasLiteral      bool
	literal         int64 // immediate right operand
}

type x86Slot struct {
	def, weight int
	liveIn      bool
}

// Reuse can give the same slot to many temporaries. Track single consumers
// per definition, not per slot. A read with no definition in the same block
// disqualifies that slot from forwarding across any of its writes.
func x86Plan(f function) ([]location, []x86Step) {
	return planSteps(f, make([]x86Step, 64), make([]location, 32))
}

func planSteps(f function, steps []x86Step, homes []location) ([]location, []x86Step) {
	steps = localSlice(len(f.code), steps)
	homes = localSlice(len(f.slots), homes)
	slots := localSlice(len(f.slots), make([]x86Slot, 32))
	leaders := blockStarts(f.code, make([]bool, 65))
	once := localSlice(len(f.code), make([]int, 64))
	start := 0
	for pc := range f.code {
		i := &f.code[pc]
		if leaders[pc] {
			start = pc
		}
		p := &steps[pc]
		read := func(s int) location {
			v := &slots[s]
			if v.def <= start {
				v.liveIn = true
			} else if once[v.def-1] == 0 {
				once[v.def-1] = pc
			} else {
				once[v.def-1] = -1
			}
			return stack + location(s)
		}
		if i.op.hasX() {
			p.x = read(i.x)
		}
		if i.op.hasY() {
			p.y = read(i.y)
		}
		if i.op == opSelect {
			p.pred = read(i.to)
		}
		if i.op.hasDst() {
			p.dst = stack + location(i.dst)
			slots[i.dst].def = pc + 1
		}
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
				q.literal, q.hasLiteral = i.value, true
				q.y = 0
				p.skip = true
			case u == next+1 && use.op == opSelect && steps[next].condition != 0 &&
				steps[next].hasLiteral && f.code[next].op >= opEQ && f.code[next].op <= opGE &&
				(!f.slots[f.code[next].x].wide() || steps[next].literal == int64(int32(steps[next].literal))):
				// CMP with an immediate needs no scratch register even for a
				// stack operand. Keep one select arm in AX across the compare.
				p.dst = ax
				if use.x == i.dst {
					q.x = ax
				} else {
					q.y = ax
				}
			case u != next:
				// Other instructions may overwrite AX.
			case use.op == opSelect && use.to == i.dst:
				p.dst, q.pred = ax, ax
				switch i.op {
				case opEQ, opNE, opLT, opLE, opGT, opGE:
					p.condition = conditionCode(i.op, f.slots[i.x])
					q.condition = p.condition
				case opAnd, opOr, opXor, opAdd, opSub:
					p.flags = true
					q.condition = 0x85 // the ALU already set ZF
				}
			case i.op >= opEQ && i.op <= opGE && (use.op == opJz || use.op == opJnz):
				p.condition = conditionCode(i.op, f.slots[i.x])
				q.condition = p.condition
				p.dst, q.x = 0, 0
			case use.op == opMov && f.slots[i.dst].wide() == f.slots[use.dst].wide():
				p.dst = q.dst
				q.skip = true
			case use.x == i.dst:
				p.dst, q.x = ax, ax
			case commutative(use.op):
				// The emitter can swap commutative inputs if AX is also the result.
				p.dst, q.y = ax, ax
			default:
				p.dst, q.y = cx, cx
			}
		}
		if !p.skip {
			next = pc
		}
	}
	divides := x86Allocate(f, slots, steps, homes)
	foldRegisters(f, steps, leaders)
	if divides >= 2 {
		pairDivisions(f, leaders, steps, slots, once)
	}
	return homes, steps
}

func commutative(op opcode) bool {
	return op == opAdd || op == opMul || op == opAnd || op == opOr || op == opXor
}

// Score only the remaining accesses, preferring values that survive branches.
// Assign winners in slot order so the first two arguments cannot overwrite
// Win64 R8/R9 and the third cannot overwrite R9 before the fourth is saved.
func x86Allocate(f function, slots []x86Slot, steps []x86Step, homes []location) int {
	divides := 0
	freeCX, freeDX := true, true
	// A parameter read once before a loop should not evict a value
	// needed on every iteration. Count accesses inside back edges first.
	loopStart := len(steps)
	for pc := len(steps) - 1; pc >= 0; pc-- {
		p := steps[pc]
		if p.skip {
			continue
		}
		i := f.code[pc]
		switch i.op {
		case opDiv, opRem:
			freeCX = false
			if plan, ok := p.division(f.slots[i.x]); !ok || plan.WideMultiply() {
				freeDX = false
				divides++
			}
		case opShl, opShr:
			if !p.hasLiteral {
				freeCX = false // variable shifts use CL
			}
		default:
			if p.hasLiteral && f.slots[i.x].wide() && int64(int32(p.literal)) != p.literal {
				freeDX = false // a wide immediate needs a register
			}
		}
		if p.dst == cx {
			freeCX = false
		}
		if i.op >= opJmp && i.op <= opJnz && i.to <= pc {
			loopStart = min(loopStart, i.to)
		}
		weight := 1
		if pc >= loopStart {
			weight = 4
		}
		for _, operand := range [...]location{p.x, p.y, p.pred, p.dst} {
			if operand >= stack {
				slots[operand-stack].weight += weight
			}
		}
	}
	for s, v := range slots {
		homes[s] = stack + location(s)
		if v.liveIn {
			slots[s].weight *= 8
		}
	}
	// Extra homes follow all four incoming parameters, so saving arguments
	// cannot destroy a later argument that still lives in CX or DX.
	regs := []location{10, 11, 8, 9, 0, 0}[:4]
	if freeDX {
		regs = append(regs, dx)
	}
	if freeCX {
		regs = append(regs, cx)
	}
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
		for _, operand := range [...]*location{&p.x, &p.y, &p.pred, &p.dst} {
			if *operand >= stack {
				*operand = homes[*operand-stack]
			}
		}
	}
	return divides
}

// Work on assigned registers. Only forward through a scratch register
// whose producer is already known to have a single consumer.
func foldRegisters(f function, steps []x86Step, leaders []bool) {
	for pc := 0; pc+1 < len(steps); pc++ {
		i, p := f.code[pc], &steps[pc]
		if p.skip {
			continue
		}
		q, use := &steps[pc+1], f.code[pc+1]
		if i.op == opMov && f.slots[i.x].wide() && !f.slots[i.dst].wide() && p.dst == ax {
			// IMUL r32, r/m32, imm reads only the low half of a wide value.
			next := pc + 1
			if q.skip && use.op == opConst {
				next++
			}
			if next < len(steps) && f.code[next].op == opMul && !steps[next].skip && steps[next].hasLiteral && steps[next].x == ax {
				steps[next].x, p.skip = p.x, true
				continue
			}
		}
		if i.op == opMov && f.slots[i.x] == u32 && f.slots[i.dst].wide() && p.x == ax && p.dst < stack && pc > 0 {
			// An arithmetic write to a 32-bit register already clears its
			// upper half. A stack destination still needs the full store.
			prev, op := &steps[pc-1], f.code[pc-1].op
			if !prev.skip && prev.dst == ax && (op >= opAdd && op <= opMul || op >= opAnd && op <= opXor) {
				prev.dst, p.skip = p.dst, true
				continue
			}
		}
		if q.skip {
			continue
		}
		if (i.op == opShr || i.op == opShl) && p.hasLiteral && p.dst == ax && p.x != ax && p.x < stack &&
			commutative(use.op) && !q.hasLiteral && q.y == ax && q.dst == p.x && q.x != p.x {
			// The next operation overwrites the shifted input. Shift it
			// in place and commute the final operation in the emitter.
			p.dst, q.y = p.x, p.x
			continue
		}
		if i.op == opAnd && p.hasLiteral && p.literal == 1<<31 && f.slots[i.x] == u32 &&
			p.dst == ax && use.op == opSelect && q.condition == 0x85 && pc >= 2 && steps[pc-1].skip && f.code[pc-1].op == opConst {
			prev, src := &steps[pc-2], f.code[pc-2]
			// ADD/SUB define SF for the full 32-bit result. MOVs to its home
			// do not change the flags. No other entry may bypass the producer.
			if (src.op == opAdd || src.op == opSub) && !prev.skip && prev.dst == p.x && src.dst == i.x &&
				!leaders[pc-1] && !leaders[pc] && !leaders[pc+1] {
				prev.flags, p.skip, q.condition = true, true, 0x88 // JS
				continue
			}
		}
		// A widened unsigned local can feed the ALU directly. Exclude
		// incoming arguments whose upper halves may be unspecified.
		if i.op != opMov || p.dst != ax || p.x >= stack || i.x < f.params || f.slots[i.x] != u32 || !f.slots[i.dst].wide() {
			continue
		}
		if !q.hasLiteral && q.y == ax && commutative(use.op) {
			q.y = p.x
			p.skip = true
		}
	}
}

// parseLoop lays a counted loop out as test, update, body. Put the test at
// the bottom and jump to it once on entry. This preserves zero trips and
// evaluation order. Restrict rotation to three straight-line blocks with
// no other entry points. In particular, break and continue stay untouched.
func x86LoopLayout(code, scratch []inst) []inst {
	var refs []int
	var counts [65]int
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
			refs = localSlice(len(code)+1, counts[:])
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
			out = append(scratch[:0], code...)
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
