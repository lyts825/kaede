package kcc

import (
	"math/bits"
	"slices"
)

// Match a single counted reduction ending in return acc. Working on typed
// slots before reuse lets us distinguish a widened product from a product
// that wraps at 32 bits before being added to a 64-bit accumulator.
type reduction struct {
	index, acc int
	body       []inst
}

func (r reduction) def(s int) inst {
	for _, i := range r.body {
		if i.dst == s {
			return i
		}
	}
	return inst{op: opRet} // live input
}

func (r reduction) reads(s, input int) bool {
	if s == input {
		return true
	}
	i := r.def(s)
	return i.op == opMov && i.x == input
}

// The parser emits init, test, update, body. Verify all edges and writes
// before replacing the loop. The exclusive bound is at most 2^32. In
// particular, unsigned i <= UINT_MAX may not terminate with a 32-bit i.
func reduceSeries(f *function, wasm bool) {
	c := f.code
	end := len(c) - 2
	if end < 11 || len(c) > 32768-48 || c[end+1].op != opRet || c[end].op != opJmp {
		return
	}
	step := c[end].to
	if step < 5 || step+4 >= end {
		return
	}
	guard, enter, back := c[step-2], c[step-1], c[step+3]
	start, body := back.to, step+4
	if guard.op != opJz || guard.to != end+1 || enter.op != opJmp || enter.to != body ||
		back.op != opJmp || start < 2 || start > step-3 {
		return
	}
	init, set, cmp := c[start-2], c[start-1], c[step-3]
	index, acc := set.dst, c[end+1].x
	if init.op != opConst || init.value < 0 || init.value > 1 || set.op != opMov || set.x != init.dst ||
		index != init.dst+1 || acc >= init.dst || !f.slots[acc].unsigned() || !f.slots[index].unsigned() {
		return
	}
	one, add, store := c[step], c[step+1], c[step+2]
	if one.op != opConst || one.value != 1 || add.op != opAdd || add.x != index || add.y != one.dst ||
		store.op != opMov || store.dst != index || store.x != add.dst {
		return
	}
	if cmp.op == opGT || cmp.op == opGE {
		cmp.x, cmp.y = cmp.y, cmp.x
		cmp.op -= opGT - opLT
	}
	if cmp.x != index || cmp.dst != guard.x || cmp.op != opLT && cmp.op != opLE {
		return
	}
	bound := cmp.y
	if f.slots[index] == u64 {
		if start != step-4 || c[start].op != opMov || c[start].dst != bound {
			return
		}
		bound = c[start].x
	} else if start != step-3 || cmp.op == opLE {
		return
	}
	if bound >= init.dst || bound == acc || f.slots[bound] != u32 {
		return
	}
	for _, i := range c[:start-2] {
		if i.op >= opJmp {
			return // no side entrances
		}
	}

	if end-body > 5 && c[body].op == opConst && c[body+1].op == opMul &&
		advanceState(f, start, step, end, init.dst, wasm) {
		return
	}
	if init.value == 0 && f.slots[index] == u32 && end-body >= 4 && c[body].op == opConst &&
		c[body+1].op == opMov && c[body+2].op == opMul {
		scaleInduction(f, index, bound, start, step, body, end)
		return
	}
	if !wasm && end-body >= 5 && c[end-2].op == opXor && c[end-1].op == opMov &&
		c[end-1].dst == acc && c[end-1].x == c[end-2].dst {
		scheduleMix(f, body, end, index, acc, step-2)
		return
	}
	if end-body > 12 {
		return
	}
	last := c[end-1]
	if last.dst != acc || last.op != opMov && last.op != opSelect {
		return
	}
	r := reduction{index, acc, c[body : end-1]}
	for j, i := range r.body {
		if i.dst <= index || i.op >= opSelect || i.op == opDiv || i.op == opRem {
			return
		}
		for _, prev := range r.body[:j] {
			if prev.dst == i.dst {
				return
			}
		}
	}

	if init.value == 0 && f.slots[index] == u32 {
		if last.op == opMov && reduceAffine(f, r, last, bound, start) {
			return
		}
		if last.op == opSelect && r.advancePredicate(f, last, start, step, wasm) {
			return
		}
	}

	// Rebuild just this suffix. Its only live-out is the return value.
	// Preserve the original parsing budget and both targets' unsigned wrap.
	p := parser{function: *f}
	p.code, p.slots = c[:start-2], f.slots[:init.dst]
	var squares bool
	var mask, phase int64
	var hit, miss opcode
	if last.op == opMov {
		sum := r.def(last.x)
		if sum.op != opAdd && sum.op != opSub {
			return
		}
		if sum.op == opAdd && r.reads(sum.y, acc) {
			sum.x, sum.y = sum.y, sum.x
		}
		// A narrow unsigned accumulator can be widened for the addition:
		// truncating after every iteration or only at return is equivalent.
		if sum.x != acc && !(f.slots[acc] == u32 && f.slots[sum.x] == u64 && r.reads(sum.x, acc)) {
			return
		}
		power := r.def(sum.y)
		if power.op == opMul && r.reads(power.x, index) && r.reads(power.y, index) {
			squares = true
		} else if !r.reads(sum.y, index) {
			return
		}
		hit = sum.op
	} else {
		if init.value != 0 || f.slots[index] != u32 {
			return
		}
		var ok bool
		mask, phase, hit, miss, ok = r.periodic(last)
		if !ok {
			return
		}
	}

	n := p.convert(bound, u64)
	if cmp.op == opLE {
		n = p.binary(opAdd, n, p.literal(u64, 1))
	}
	x := p.convert(acc, u64)
	if last.op == opSelect {
		x = p.sparse(x, n, mask+1, phase, hit, miss, wasm)
	} else {
		// Starting at 0 or 1 is equivalent because the zero term vanishes.
		delta := p.triangle(n)
		if squares {
			// Sum of squares below n is T(n)*(2*n-1)/3. The product
			// may overflow, but it is exactly divisible by 3. Multiply
			// by the inverse of 3 modulo 2^64 to retain the low 64 bits.
			twice := p.binary(opAdd, n, n)
			odd := p.binary(opSub, twice, p.literal(u64, 1))
			product := p.binary(opMul, delta, odd)
			const inverseThree = -6148914691236517205 // 0xaaaaaaaaaaaaaaab
			delta = p.binary(opMul, product, p.literal(u64, inverseThree))
		}
		x = p.binary(hit, x, delta)
	}
	p.emit(inst{op: opRet, x: p.convert(x, f.result)})
	*f = p.function
}

// In x = (x >> k) ^ expr, computing the shift first keeps both x
// and the shifted copy live through expr. Put the shift next to the XOR
// so the register allocator can overwrite x after its last other use.
func scheduleMix(f *function, start, end, index, acc, guard int) {
	body, k := f.code[start:end], f.slots[acc]
	n := len(body)
	if n > 48 {
		return
	}
	xor := body[n-2]
	// Restrict reordering to straight-line, single-assignment temporaries.
	for j, i := range body[:n-1] {
		if i.op >= opSelect || i.dst <= index {
			return
		}
		for _, prev := range body[:j] {
			if prev.dst == i.dst {
				return
			}
		}
	}
	for j := 1; j < n-3; j++ {
		c, shift := body[j-1], body[j]
		if shift.dst != xor.x || shift.x != acc || shift.op != opShr && shift.op != opShl ||
			c.op != opConst || c.dst != shift.y || c.value < 0 || c.value >= 64 || !k.wide() && c.value >= 32 {
			continue
		}
		// Reject aliases of either definition and use only a freshly
		// produced right operand. Slots are still distinct here.
		if body[n-3].dst != xor.y {
			return
		}
		for _, i := range body[j+1 : n-2] {
			if i.x == shift.dst || i.y == shift.dst || i.x == c.dst || i.y == c.dst {
				return
			}
		}
		copy(body[j-1:n-4], body[j+1:n-2])
		body[n-4], body[n-3] = c, shift
		body[n-2].x, body[n-2].y = xor.y, xor.x
		break
	}
	count, shift := body[n-4], body[n-3]
	if n >= 9 && count.op == opConst && count.dst == shift.y && shift.dst == body[n-2].y &&
		shift.x == acc && (shift.op == opShr || shift.op == opShl) {
		splitProduct(f, start, end-5, acc, guard)
	}
}

// Shorten the loop-carried chain from ADD/MUL/ADD/XOR to MUL/ADD/XOR.
// (x+y)*m+z = x*m + (y*m+z) in unsigned arithmetic. The second product
// and the computation of z can overlap with the previous iteration.
func splitProduct(f *function, start, last, acc, guard int) {
	c, k := f.code, f.slots[acc]
	sum := c[last]
	if sum.op != opAdd || sum.dst != c[last+3].x || f.slots[sum.dst] != k {
		return
	}
	for j := last - 4; j >= start; j-- {
		add, literal, mul := c[j], c[j+1], c[j+2]
		if add.op != opAdd || add.x != acc || add.y == acc || literal.op != opConst ||
			mul.op != opMul || mul.x != add.dst || mul.y != literal.dst || sum.x != mul.dst ||
			f.slots[add.dst] != k || f.slots[mul.dst] != k || int64(int32(literal.value)) != literal.value {
			continue
		}
		for _, i := range c[j+3 : last] {
			for _, s := range i.operands() {
				if s != nil && (*s == acc || *s == add.dst || *s == literal.dst || *s == mul.dst) {
					return
				}
			}
		}
		if sum.y == mul.dst || sum.y == add.dst || sum.y == literal.dst || sum.y == acc {
			return
		}
		next := len(f.slots)
		f.slots = append(f.slots, k, k)
		mul.x = add.y
		lit2 := literal
		lit2.dst = next
		c[j], c[j+1] = literal, mul
		copy(c[j+2:last], c[j+3:last+1])
		c[last] = lit2
		c[last+3].x = next + 1 // XOR reads the reassociated sum.
		c[guard].to += 2       // Only the exit edge crosses the inserted instructions.
		f.code = slices.Insert(c, last+1,
			inst{op: opMul, dst: add.dst, x: acc, y: next},
			inst{op: opAdd, dst: next + 1, x: sum.dst, y: add.dst})
		return
	}
}

// Replace the sole use (uint64)i * C by an induction variable advancing
// by C. Stop at n*C. This is injective over the entire u32 range if the
// period 2^(64-ctz(C)) is at least 2^32, even when the product wraps.
func scaleInduction(f *function, index, bound, start, step, body, end int) {
	c := f.code
	scale, widen, mul := c[body], c[body+1], c[body+2]
	if widen.x != index || mul.x != widen.dst || mul.y != scale.dst ||
		f.slots[mul.dst] != u64 || bits.TrailingZeros64(uint64(scale.value)) > 32 {
		return
	}
	// A fresh local initialized from the product can carry the recurrence
	// itself. This also keeps the Wasm latch free of an unnecessary copy.
	n, scaled := 3, mul.dst
	local := c[body+3]
	if local.op == opMov && local.x == mul.dst && local.dst > mul.dst && f.slots[local.dst] == u64 {
		n, scaled = 4, local.dst
	}
	for _, i := range c[body+n : end] {
		if i.op >= opSelect || i.dst == bound || i.dst == index || i.dst == scaled ||
			i.x == index || i.y == index || i.x == widen.dst || i.y == widen.dst ||
			scaled != mul.dst && (i.x == mul.dst || i.y == mul.dst) {
			return
		}
	}

	// Compute the limit in the old index slot before the first test.
	// The rotated range has no incoming edges other than those fixed here.
	copy(c[start+n:body+n], c[start:body])
	c[start-1].dst = mul.dst
	widen.x, mul.dst = bound, index
	c[start], c[start+1], c[start+2] = scale, widen, mul
	if n == 4 {
		c[start+3] = local
	}
	start, step, body = start+n, step+n, body+n
	c[start].op, c[start].x, c[start].y = opNE, scaled, index
	c[step-1].to = body
	c[step].value = scale.value
	c[step+1].x, c[step+2].dst = scaled, scaled
	f.slots[index], f.slots[c[step].dst], f.slots[c[step+1].dst] = u64, u64, u64
	c[step+3].to, c[end].to = start, step
}

// Sum of the integers in [0,n). For n <= 2^32 the product fits in u64,
// including the zero-trip case where n-1 wraps but the product is zero.
func (p *parser) triangle(n int) int {
	prev := p.binary(opSub, n, p.literal(u64, 1))
	product := p.binary(opMul, n, prev)
	return p.binary(opShr, product, p.literal(u32, 1))
}

// For a predicate on i*C, maintain the unsigned product with one add.
// Starting at -C makes the first value zero and handles wrap modulo 2^32.
// Both arms still use the original index and execute in source order.
func (r reduction) advancePredicate(f *function, sel inst, start, step int, wasm bool) bool {
	if len(r.body) < 4 {
		return false
	}
	tail := r.body[len(r.body)-4:]
	c, mul, limit, test := tail[0], tail[1], tail[2], tail[3]
	if c.op != opConst || mul.op != opMul || mul.x != r.index || mul.y != c.dst || f.slots[mul.dst] != u32 ||
		limit.op != opConst || test.x != mul.dst || test.y != limit.dst || test.dst != sel.to ||
		test.op != opAnd && (test.op < opEQ || test.op > opGE) {
		return false
	}
	// The product has a fresh slot, and the only back edges were verified
	// by reduceSeries. The new initialization is outside both edges.
	tail[1].op, tail[1].x = opAdd, mul.dst
	if wasm {
		// Place the product before the arms so the select operands
		// form contiguous single-use trees on the Wasm stack.
		update := tail[1]
		copy(r.body[2:len(r.body)-2], r.body[:len(r.body)-4])
		r.body[0], r.body[1] = c, update
	}
	setup := []inst{{op: opConst, dst: mul.dst, value: int64(-uint32(c.value))}}
	replaceLoopHead(f, start, step, setup, nil, 0)
	return true
}

// The first update s = a*s + b feeds a conditional expression in the
// same iteration. Hold s(i) and s(i+1) and compute s(i+2) from s(i).
// Successive multiplications can overlap; the body sees s(i+1) as before.
// No iteration is dropped or duplicated, including an odd final iteration.
func advanceState(f *function, start, step, end, first int, wasm bool) bool {
	body := step + 4
	head := f.code[body : body+5]
	scale, mul, bias, add, set := head[0], head[1], head[2], head[3], head[4]
	state := mul.x
	if mul.y != scale.dst || bias.op != opConst || add.op != opAdd || add.x != mul.dst || add.y != bias.dst ||
		set.op != opMov || set.dst != state || set.x != add.dst || state >= first ||
		f.slots[state] != u32 || f.slots[mul.dst] != u32 || f.slots[add.dst] != u32 {
		return false
	}
	// Skip control flow and any further modification of the state. No other
	// instruction may depend on the original intermediates.
	conditional := false
	for j := body + 5; j < end; j++ {
		i := &f.code[j]
		if i.op >= opJmp || i.dst == state {
			return false
		}
		if i.op == opSelect {
			// Keep larger expression trees on the Wasm operand stack.
			// An extra carried local costs more than it saves there.
			if wasm && i.dst != f.code[end+1].x {
				return false
			}
			conditional = true
		}
		for _, s := range i.operands() {
			if s != nil && (*s == mul.dst || *s == add.dst || *s == scale.dst || *s == bias.dst) {
				return false
			}
		}
	}
	if !conditional {
		return false
	}
	// Fresh local slots keep the one-time calculation off the back edge.
	base := len(f.slots)
	f.slots = append(f.slots, u32, u32, u32, u32)
	lead := base + 3
	setup := []inst{
		{op: opConst, dst: base, value: scale.value},
		{op: opMul, dst: base + 1, x: state, y: base},
		{op: opConst, dst: base + 2, value: bias.value},
		{op: opAdd, dst: lead, x: base + 1, y: base + 2},
	}
	a, b := uint32(scale.value), uint32(bias.value)
	scale.value, bias.value = int64(a*a), int64((a+1)*b)
	replacement := []inst{scale, mul, bias, add,
		{op: opMov, dst: state, x: lead},
		{op: opMov, dst: lead, x: add.dst},
	}
	replaceLoopHead(f, start, step, setup, replacement, len(head))
	return true
}

// Only valid on the single-entry counted loop checked by reduceSeries.
// Both rewrites preserve the loop test and its original zero-trip edge.
func replaceLoopHead(f *function, start, step int, setup, head []inst, remove int) {
	body := step + 4
	old := f.code
	code := make([]inst, 0, len(old)+len(setup)+len(head)-remove)
	code = append(code, old[:start]...)
	code = append(code, setup...)
	code = append(code, old[start:body]...)
	code = append(code, head...)
	code = append(code, old[body+remove:]...)
	step += len(setup)
	code[step-2].to = len(code) - 1
	code[step-1].to = step + 4
	code[step+3].to = start + len(setup)
	code[len(code)-2].to = step
	f.code = code
}

// Match a low-bit equality (or its inverse) and two updates of the same
// accumulator. A missing else arm keeps the old value.
func (r reduction) periodic(sel inst) (mask, phase int64, hit, miss opcode, ok bool) {
	test := r.def(sel.to)
	switch test.op {
	case opEQ, opNE:
		if test.op == opNE {
			sel.x, sel.y = sel.y, sel.x
		}
		if r.def(test.x).op == opConst {
			test.x, test.y = test.y, test.x
		}
		v := r.def(test.y)
		if v.op != opConst {
			return
		}
		phase = v.value
		test = r.def(test.x)
	case opAnd:
		sel.x, sel.y = sel.y, sel.x // the exceptional residue is zero
	default:
		return
	}
	if test.op != opAnd {
		return
	}
	if test.y == r.index {
		test.x, test.y = test.y, test.x
	}
	m := r.def(test.y)
	if test.x != r.index || m.op != opConst {
		return
	}
	mask = m.value
	if mask < 15 || mask&(mask+1) != 0 || phase < 0 || phase > mask {
		return
	}
	update := func(s int) opcode {
		if s == r.acc {
			return opMov
		}
		i := r.def(s)
		if i.y == r.acc && (i.op == opAdd || i.op == opXor) {
			i.x, i.y = i.y, i.x
		}
		if i.x == r.acc && r.reads(i.y, r.index) {
			return i.op
		}
		return opRet
	}
	hit, miss = update(sel.x), update(sel.y)
	ok = (hit == opAdd || hit == opSub || hit == opMov || hit == opXor) && (miss == opAdd || miss == opSub || miss == opMov)
	return
}

func (p *parser) sparse(x, n int, period, phase int64, hit, miss opcode, wasm bool) int {
	apply := func(op opcode, x, delta int) int {
		if op == opMov {
			return x
		}
		return p.binary(op, x, delta)
	}
	if hit != opXor {
		// There are floor((n + period-1-phase)/period) matching indices.
		rounded := p.binary(opAdd, n, p.literal(u64, period-1-phase))
		count := p.binary(opShr, rounded, p.literal(u32, int64(bits.TrailingZeros64(uint64(period)))))
		sum := p.binary(opMul, p.triangle(count), p.literal(u64, period))
		if phase != 0 {
			sum = p.binary(opAdd, sum, p.binary(opMul, count, p.literal(u64, phase)))
		}
		if miss != opMov {
			x = apply(miss, x, p.binary(opSub, p.triangle(n), sum))
		}
		return apply(hit, x, sum)
	}

	// XOR is order-dependent. Visit only the matching indices. The running
	// value excludes the common prefix; restore it before XOR and remove
	// the updated prefix afterward. The final prefix includes any tail.
	bias := p.allocate(u64)
	p.emit(inst{op: opMov, dst: bias, x: x})
	i := p.allocate(u64)
	p.emit(inst{op: opMov, dst: i, x: p.literal(u64, phase)})
	test := len(p.code)
	exit := p.emit(inst{op: opJz, x: p.binary(opLT, i, n)})
	enter := p.emit(inst{op: opJmp})
	step := len(p.code)
	p.emit(inst{op: opMov, dst: i, x: p.binary(opAdd, i, p.literal(u64, period))})
	p.emit(inst{op: opJmp, to: test})
	p.patch(enter)
	v := bias
	if miss != opMov {
		prefix := p.triangle(i)
		v = p.binary(opXor, apply(miss, bias, prefix), i)
		if !wasm {
			// The old bias is dead. Keep the XOR in its register while
			// computing the next prefix. Wasm can keep it on the stack.
			p.emit(inst{op: opMov, dst: bias, x: v})
			v = bias
		}
		inverse := opSub
		if miss == opSub {
			inverse = opAdd
		}
		v = p.binary(inverse, v, p.binary(opAdd, prefix, i))
	} else {
		v = p.binary(opXor, bias, i)
	}
	p.emit(inst{op: opMov, dst: bias, x: v})
	p.emit(inst{op: opJmp, to: step})
	p.patch(exit)
	if miss == opMov {
		return bias
	}
	return apply(miss, bias, p.triangle(n))
}
