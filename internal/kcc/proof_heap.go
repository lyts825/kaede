package kcc

func argCount(e *expression, n int) {
	if len(e.args) != n {
		e.at.fail("%s requires %d arguments", e.at.s, n)
	}
}

func (s *proofState) checkCount(at token, n number, k kind, positive bool) {
	// SIZE_MAX fits uint64 on every target. Divide before comparing so
	// the product is never formed, even for a full-width unsigned count.
	limit := fullRange[s.c.size].hi.Uint64() / uint64(byteWidth(k))
	if n.id == nil && n.off >= 0 && uint64(n.off) <= limit && (!positive || n.off != 0) {
		return
	}
	b := s.span(n)
	if b.hi.Sign() < 0 || b.lo.Sign() > 0 && (!b.lo.IsUint64() || b.lo.Uint64() > limit) {
		at.unsafe("allocation length is out of range for the target. The element count must be from 0 to %d", limit)
	}
	if b.lo.Sign() < 0 || !b.hi.IsUint64() || b.hi.Uint64() > limit {
		at.fail("cannot rule out allocation size overflow. Check that the length is non-negative and does not exceed SIZE_MAX / %d", byteWidth(k))
	}
	if positive && b.lo.Sign() == 0 {
		at.fail("realloc requires a new length greater than 0. Use free to deallocate the object")
	}
}

// Follow the value saved in a byte-count variable, never the current value
// of the variable that originally supplied the length. Only products whose
// range fitted the result type were entered in computed. A narrowing or a
// possibly wrapping multiplication therefore cannot recover an old bound.
func (s *proofState) savedCount(at token, bytes number, k kind) (number, bool) {
	width := byteWidth(k)
	if n, ok := s.exact(bytes); ok && n >= 0 && n%width == 0 {
		return constantNumber(bytes.k, n/width), true
	}
	if bytes.id == nil || bytes.off != 0 {
		return number{}, false
	}
	s.c.charge(at, len(s.computed))
	for calc, result := range s.computed {
		if calc.op != "*" || result.id != bytes.id || result.off != bytes.off {
			continue
		}
		if n, ok := s.exact(calc.y); ok && n == width {
			return calc.x, true
		}
		if n, ok := s.exact(calc.x); ok && n == width {
			return calc.y, true
		}
	}
	return number{}, false
}

// Recover the element count before multiplying by sizeof. Even if the native
// size_t product would wrap to a small positive value, the bound is checked
// against the original count and the destination element width.
func (s *proofState) allocationCount(e *expression, k kind) number {
	var bytes, count *expression
	switch e.op {
	case "malloc":
		argCount(e, 1)
		bytes = e.args[0]
	case "realloc":
		argCount(e, 2)
		bytes = e.args[1]
	case "calloc":
		argCount(e, 2)
		count, bytes = e.args[0], e.args[1]
	case "memcpy", "memmove", "memset":
		bytes = e.args[2]
	}
	if byteWidth(k) == 1 {
		if count == nil {
			return s.integer(bytes)
		}
		if count.op == "literal" && s.equal(s.integer(count), num(1)) {
			return s.integer(bytes)
		}
		if bytes.op == "literal" && s.equal(s.integer(bytes), num(1)) {
			return s.integer(count)
		}
	}
	if count == nil && bytes.op == "*" {
		count, bytes = bytes.x, bytes.y
	}
	if count != nil && count.op == "sizeof" && bytes.op != "sizeof" {
		count, bytes = bytes, count
	}
	if bytes.op == "sizeof" {
		s.sizeof(bytes)
		t := bytes.typ
		if bytes.x != nil {
			t = s.typeOf(bytes.x)
		}
		if t.mode == arrayForm && t.k == k && count == nil && bytes.x != nil && bytes.x.op == "name" {
			return s.object(bytes.at, s.named(bytes.at, bytes.x.v).ref).length
		}
		if t.mode != numberForm && t.mode != referenceForm || t.k != k {
			bytes.at.fail("sizeof must match the integer element type being allocated")
		}
		if count == nil {
			return num(1)
		}
		return s.integer(count)
	}
	if count == nil {
		if n, ok := s.savedCount(bytes.at, s.integer(bytes), k); ok {
			return n
		}
	} else if e.op == "calloc" {
		if width, ok := s.exact(s.integer(bytes)); ok && width == byteWidth(k) {
			return s.integer(count)
		}
	} else {
		// A numeric scale instead of sizeof may be multiplied in a
		// narrower type than size_t. Analyze the actual expression.
		product := e.args[len(e.args)-1]
		if n, ok := s.savedCount(product.at, s.integer(product), k); ok {
			return n
		}
	}
	bytes.at.fail("cannot prove the allocation size in bytes. Use COUNT * sizeof(TYPE) or calloc(COUNT, sizeof(TYPE))")
	return number{}
}

func (s *proofState) allocateHeap(e *expression, want proofType) []outcome {
	at := e.at
	t := want
	family := "malloc"
	count := num(1)
	array := true
	var init *expression
	var previous value
	switch e.op {
	case "malloc", "calloc", "realloc":
		if t.mode != pointerForm {
			at.fail("bind the allocation directly to a named integer pointer or return it as a pointer")
		}
		count = s.allocationCount(e, t.k)
		if e.op == "realloc" {
			previous = s.plain(e.args[0])
			if p := previous.address(at); p.obj != nil {
				if !p.obj.matches(t) {
					at.fail("realloc cannot change the element type")
				}
				s.releasable(at, previous, "malloc")
			}
		}
	case "new", "make_unique", "make_unique_for_overwrite":
		t = e.typ
		family = "new"
		array = t.slice
		if array {
			family = "new[]"
		}
		if e.op == "new" {
			if array {
				count = s.integer(e.x)
			}
			init = e.y
		} else if e.op == "make_unique_for_overwrite" {
			if array {
				argCount(e, 1)
				count = s.integer(e.args[0])
			} else {
				argCount(e, 0)
			}
		} else {
			init = &expression{at: at, op: "list"}
			if array {
				argCount(e, 1)
				count = s.integer(e.args[0])
			} else {
				init.args = e.args
			}
		}
		s.throwing(at)
	}
	s.checkCount(at, count, t.k, e.op == "realloc")
	var fail *proofState
	m := contents{length: count, all: e.op == "calloc"}
	if family == "malloc" {
		// On failure realloc leaves the old allocation and all its data intact.
		fail = s.fork(at)
		if previous.ref.obj != nil {
			old := s.mem.get(previous.ref.obj)
			s.release(at, previous, "malloc")
			retained := old.prefix
			if old.all {
				retained = old.length
			}
			if s.less(count, retained, false) {
				m.all = true
			} else if s.less(retained, count, false) {
				m.prefix = retained
			} else {
				// A later growth must not resurrect bytes discarded by a
				// possibly shrinking realloc.
				lo := lowerInt(s.span(count).lo, s.span(retained).lo)
				m.prefix = bounded(s.c.size, lo, lo)
			}
			for _, el := range old.entries {
				if s.less(el.index, count, true) {
					m.entries = append(m.entries, el)
				}
			}
			// Keep only the intersection with the surviving storage. Bytes
			// lost when shrinking cannot reappear on a subsequent growth.
			for _, part := range old.written {
				if s.less(part.end, count, false) {
					s.recordInitialized(at, &m, part.begin, part.end)
				} else if s.less(part.begin, count, true) && s.less(count, part.end, true) {
					s.recordInitialized(at, &m, part.begin, count)
				}
			}
		}
	}
	if init != nil {
		if !s.less(num(int64(len(init.args))), count, false) {
			init.at.unsafe("too many heap array initializers. Cannot prove that the allocation length is sufficient")
		}
		zero := constantNumber(t.k, 0)
		if !array && len(init.args) == 0 {
			m.all = true
			m.entries = []element{{num(0), zero}}
		} else {
			m = s.initialElements(init.at, count, zero, init.args)
		}
	} else if s.c.sourceProof && e.op == "calloc" {
		m = s.initialElements(at, count, constantNumber(t.k, 0), nil)
	}
	obj := &region{at: s.site(at), label: e.op, family: family, k: t.k, nativeLong: t.nativeLong, array: array}
	if array && s.c.jitUses != nil {
		obj.jit = s.c.heapAllocation(e)
	}
	s.mem.set(obj, m)
	p := view{obj: obj, one: !array}
	v := value{typ: t, ref: p, owns: true, canFree: true}
	if fail == nil {
		return s.single(v)
	}
	return []outcome{{s, v}, {fail, value{typ: t}}}
}

func (s *proofState) releasable(at token, v value, family string) {
	p := v.address(at)
	if p.obj == nil {
		return
	}
	m, ok := s.mem.lookup(p.obj)
	if ok && m.freed.s != "" {
		at.unsafe("double free of %s, previously freed at %s", p.obj, m.freed)
	}
	if p.obj.family == "" {
		at.unsafe("cannot free stack object %s", p.obj)
	}
	if p.obj.family != family {
		at.unsafe("mismatched deallocation: %s was allocated by %s", p.obj, p.obj.family)
	}
	if !v.canFree || v.typ.mode == uniqueForm {
		at.unsafe("cannot free borrow or interior address %s. Only the owner can free it", p.obj)
	}
	s.access(at, p, true)
}

func (s *proofState) release(at token, v value, family string) {
	s.releasable(at, v, family)
	if obj := v.ref.obj; obj != nil {
		m := s.mem.get(obj)
		m.freed = s.site(at)
		s.mem.set(obj, m)
	}
}

func (s *proofState) heapMethod(e *expression) []outcome {
	nothing := value{typ: proofType{mode: voidForm}}
	if e.op == "free" {
		argCount(e, 1)
		s.release(e.at, s.plain(e.args[0]), "malloc")
		return s.single(nothing)
	}
	if e.op == "move" {
		x := s.plain(e.args[0])
		x.transfer = true
		return s.single(x)
	}
	if e.x.op != "name" || e.x.v.typ.mode != uniqueForm {
		e.at.fail("method %s requires a named std::unique_ptr", e.op)
	}
	v := e.x.v
	if e.op != "get" && v.typ.ownerRef {
		e.at.unsafe("cannot call a method on borrowed owning pointer %s: %s", v.at.s, e.op)
	}
	if e.op != "get" && v.typ.fixed {
		e.at.unsafe("cannot modify read-only owning pointer %s", v.at.s)
	}
	if e.op == "reset" {
		if len(e.args) > 1 {
			e.at.fail("reset accepts at most one new pointer")
		}
		vals := s.single(value{typ: proofType{mode: pointerForm}})
		if len(e.args) == 1 {
			vals = s.eval(e.args[0], proofType{mode: pointerForm, k: v.typ.k, nativeLong: v.typ.nativeLong})
		}
		for i, o := range vals {
			old := o.s.vars.get(v)
			if o.v.ref.obj != nil && o.v.ref.obj == old.ref.obj {
				e.at.unsafe("reset would free the same object while it is still in use")
			}
			if o.v.typ.mode == uniqueForm {
				e.at.fail("reset requires a raw pointer")
			}
			o.s.dropOwner(e.at, v, old)
			o.s.bind(e.at, v, o.v, false)
			vals[i].v = nothing
		}
		return vals
	}
	argCount(e, 0)
	b := s.named(e.at, v)
	out := value{typ: proofType{mode: pointerForm, k: v.typ.k, nativeLong: v.typ.nativeLong}, ref: b.ref}
	if b.ref.obj != nil {
		s.object(e.at, b.ref)
	}
	if e.op == "release" {
		if b.ref.obj != nil {
			s.access(e.at, b.ref, true)
		}
		out.owns, out.canFree = b.owns, b.canFree
		s.vars.set(v, cell{ready: true})
	}
	return s.single(out)
}
