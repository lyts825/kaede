package kcc

import "slices"

// Only whole integer elements are modeled. A partial-byte write cannot
// establish initialization of an integer. An unproved byte count stops the
// check, including a possibly wrapped multiplication on a 32-bit target.
func (s *proofState) bulkOperand(e *expression) view {
	var v value
	if e.op == "unary&" && e.x.op == "index" {
		// An explicit byte count describes a slice, just like [static n].
		v = s.elementSuffix(e.x)
	} else {
		v = s.plain(e)
	}
	if v.typ.mode != pointerForm && v.typ.mode != arrayForm {
		e.at.fail("memory operations require a pointer or array with known capacity")
	}
	s.object(e.at, v.ref)
	return v.ref
}
func (s *proofState) bulkRange(at token, p view, n number, write bool) contents {
	m := s.object(at, p)
	if !s.less(n, p.extent(m), false) {
		at.unsafe("memory operation may go out of bounds. Length exceeds the available capacity of %s", p.obj)
	}
	// A disjoint loan beyond the copied range need not block this access.
	p.limit, p.limited = n, true
	return s.access(at, p, write)
}

// Record a proven half-open interval. Only join intervals whose overlap or
// adjacency is itself proven. A gap must never become initialized by a join.
func (s *proofState) recordInitialized(at token, m *contents, begin, end number) {
	if m.all || s.less(end, m.prefix, false) {
		return
	}
	if s.less(begin, m.prefix, false) && s.less(m.prefix, end, false) {
		m.prefix = end
		for range len(m.written) {
			s.c.charge(at, len(m.written))
			advanced := false
			for _, part := range m.written {
				if s.less(part.begin, m.prefix, false) && s.less(m.prefix, part.end, true) {
					m.prefix, advanced = part.end, true
				}
			}
			if !advanced {
				break
			}
		}
		m.all = s.less(m.length, m.prefix, false)
	} else if len(m.written) < 256 {
		m.written = append(slices.Clone(m.written), segment{begin, end})
	}
}

func (s *proofState) rangeInitialized(at token, m contents, start, n number) bool {
	end := s.offset(at, start, n)
	if m.all || s.less(end, m.prefix, false) {
		return true
	}
	for _, part := range m.written {
		if s.less(part.begin, start, false) && s.less(end, part.end, false) {
			return true
		}
	}
	low, top := s.span(start).lo, s.span(end).hi
	if !low.IsInt64() || !top.IsInt64() || low.Sign() < 0 || top.Int64()-low.Int64() > int64(len(m.entries)) {
		return false
	}
	s.c.charge(at, len(m.entries))
	indices := make(map[int64]bool)
	for _, el := range m.entries {
		i, ok := s.exact(el.index)
		if ok && i >= low.Int64() && i < top.Int64() {
			indices[i] = true
		}
	}
	return int64(len(indices)) == top.Int64()-low.Int64()
}

func (s *proofState) bulkMemory(e *expression) []outcome {
	argCount(e, 3)
	at := e.at
	dst := s.bulkOperand(e.args[0])
	n := s.allocationCount(e, dst.obj.k)
	s.checkCount(at, n, dst.obj.k, false)
	d := s.bulkRange(at, dst, n, true)
	dst.limit, dst.limited = n, true
	end := s.offset(at, dst.index, n)
	nothing := s.single(value{typ: proofType{mode: voidForm}})
	empty := s.equal(n, num(0))
	fill := unknownNumber(dst.obj.k)
	if e.op == "memset" {
		if s.equal(s.integer(e.args[1]), num(0)) {
			fill = constantNumber(dst.obj.k, 0)
		}
	} else {
		src := s.bulkOperand(e.args[1])
		if src.obj.k != dst.obj.k || src.obj.nativeLong != dst.obj.nativeLong {
			at.fail("source and destination must have the same integer element type")
		}
		m := s.bulkRange(at, src, n, false)
		src.limit, src.limited = n, true
		if empty {
			return nothing
		}
		if e.op == "memcpy" && s.overlap(dst, src) {
			at.unsafe("memcpy source and destination may overlap. Use memmove")
		}
		if src.one {
			fill = s.load(at, src)
		} else if !s.rangeInitialized(at, m, src.index, n) {
			at.unsafe("not all of %s in the copied range has been initialized", src.obj)
		}
	}
	if empty {
		return nothing
	}
	if dst.one && s.equal(n, num(1)) {
		s.store(at, dst, fill)
		return nothing
	}
	// A bulk write also invalidates saved index/length values, including
	// conditional zero-byte writes that may or may not have happened.
	d.entries = slices.Clone(d.entries)
	for i, entry := range d.entries {
		if s.less(entry.index, dst.index, true) || s.less(end, entry.index, false) {
			continue
		}
		if s.less(dst.index, entry.index, false) && s.less(entry.index, end, true) && e.op == "memset" {
			d.entries[i].n = fill
		} else {
			d.entries[i].n = unknownNumber(dst.obj.k)
		}
	}
	s.recordInitialized(at, &d, dst.index, end)
	s.mem.set(dst.obj, d)
	return nothing
}
