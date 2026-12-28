package kcc

// An unsigned expression a*x + b*i + c in the accumulator's ring.
type affineForm struct{ a, b, c uint64 }

// Only combine arithmetic at the accumulator width. In particular, widening
// a wrapped u32 expression of i would change a u64 recurrence. Check even
// unused definitions so that an unsupported operation is never discarded.
func (r reduction) affine(f *function, result int) (affineForm, bool) {
	var values [12]affineForm
	if len(r.body) > len(values) {
		return affineForm{}, false
	}
	lookup := func(slot, limit int) (affineForm, bool) {
		switch slot {
		case r.acc:
			return affineForm{a: 1}, true
		case r.index:
			return affineForm{b: 1}, true
		}
		for j, i := range r.body[:limit] {
			if i.dst == slot {
				return values[j], true
			}
		}
		return affineForm{}, false
	}
	k := f.slots[r.acc]
	for j, i := range r.body {
		if i.op == opConst {
			values[j].c = uint64(literalValue(f.slots[i.dst], i.value))
			continue
		}
		x, ok := lookup(i.x, j)
		if !ok || f.slots[i.dst] != k {
			return affineForm{}, false
		}
		if i.op == opMov {
			values[j] = x
			continue
		}
		y, ok := lookup(i.y, j)
		if !ok {
			return affineForm{}, false
		}
		switch i.op {
		case opAdd:
			values[j] = affineForm{x.a + y.a, x.b + y.b, x.c + y.c}
		case opSub:
			values[j] = affineForm{x.a - y.a, x.b - y.b, x.c - y.c}
		case opMul:
			if x.a == 0 && x.b == 0 {
				x, y = y, x
			}
			if y.a != 0 || y.b != 0 {
				return affineForm{}, false
			}
			values[j] = affineForm{x.a * y.c, x.b * y.c, x.c * y.c}
		default:
			return affineForm{}, false
		}
	}
	return lookup(result, len(r.body))
}

// reduceSeries has verified an exclusive u32 trip count, zero-based index,
// unique temporary definitions, and that only the accumulator escapes.
func reduceAffine(f *function, r reduction, last inst, bound, start int) bool {
	v, ok := r.affine(f, last.x)
	k := f.slots[r.acc]
	if k == u32 {
		v.a, v.b, v.c = uint64(uint32(v.a)), uint64(uint32(v.b)), uint64(uint32(v.c))
	}
	if !ok || v.a <= 1 {
		return false // leave simple sums to the closed forms in reduceSeries
	}

	p := parser{function: *f}
	p.code, p.slots = f.code[:start-2], f.slots[:f.code[start-2].dst]
	// At a given block size the next block maps x to A*x+C. Each block
	// advances C by D. Initially one step has A=a, C=c, D=b.
	a := p.literal(k, int64(v.a))
	c, d := -1, -1
	if v.b != 0 || v.c != 0 {
		c = p.literal(k, int64(v.c))
	}
	if v.b != 0 {
		d = p.literal(k, int64(v.b))
	}
	exit := p.emit(inst{op: opJz, x: bound})
	head := len(p.code)
	bit := p.binary(opAnd, bound, p.literal(u32, 1))
	take := func(dst, next int) {
		p.emit(inst{op: opSelect, dst: dst, to: bit, x: next, y: dst})
	}
	set := func(dst, next int) {
		p.emit(inst{op: opMov, dst: dst, x: next})
	}
	next := p.binary(opMul, a, r.acc)
	if c >= 0 {
		next = p.binary(opAdd, next, c)
	}
	take(r.acc, next)
	if d >= 0 {
		take(c, p.binary(opAdd, c, d))
	}

	// Compose two consecutive blocks: A'=A², C'=(A+1)*C+D.
	// Moving two blocks ahead changes C' by 2*(A+1)*D.
	if c >= 0 {
		factor := p.binary(opAdd, a, p.literal(k, 1))
		term := p.binary(opMul, c, factor)
		if d >= 0 {
			term = p.binary(opAdd, term, d)
		}
		set(c, term)
		if d >= 0 {
			set(d, p.binary(opMul, p.binary(opAdd, d, d), factor))
		}
	}
	set(a, p.binary(opMul, a, a))
	set(bound, p.binary(opShr, bound, p.literal(u32, 1)))
	p.emit(inst{op: opJnz, x: bound, to: head})
	p.patch(exit)
	p.emit(inst{op: opRet, x: r.acc})
	*f = p.function
	return true
}
