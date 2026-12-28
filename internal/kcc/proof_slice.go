package kcc

func (p *proofParser) extentLiteral() *expression {
	at := p.pop()
	if !digit(at.s[0]) {
		at.fail("span static extent and offset must be non-negative integer constants")
	}
	_, n := integerLiteral(at, p.msvcC)
	if n < 0 || p.size == u32 && n >= 1<<32-1 {
		at.fail("span static extent or offset is out of range for the target")
	}
	return &expression{at: at, op: "literal", literal: n, typ: proofType{k: p.size}}
}

// The runtime overloads return a dynamic span even when the input span
// has a fixed extent. Template arguments instead determine the result type.
func (p *proofParser) sliceArguments(base *expression, op token) (proofType, []*expression) {
	t := base.typ
	if base.v != nil {
		t = base.v.typ
	}
	if t.mode != spanForm {
		op.fail("slicing requires std::span")
	}
	result := proofType{mode: spanForm, k: t.k, nativeLong: t.nativeLong, readonly: t.readonly}
	if !p.accept("<") {
		return result, p.arguments()
	}
	first := p.extentLiteral()
	args := []*expression{first}
	if op.s != "subspan" {
		result.extent, result.staticExtent = first.literal, true
	} else if p.accept(",") {
		count := p.extentLiteral()
		args = append(args, count)
		result.extent, result.staticExtent = count.literal, true
	} else if t.staticExtent {
		if first.literal > t.extent {
			first.at.unsafe("subspan offset is out of bounds")
		}
		result.extent, result.staticExtent = t.extent-first.literal, true
	}
	p.expect(">")
	p.expect("(")
	p.expect(")")
	return result, args
}

// Index and limit are in elements, never bytes. Offsets are absolute in the
// source region. Form an interior pointer only after checking the offset
// against the current view (which may be shorter than the source region).
func (s *proofState) offset(at token, a, b number) number {
	if s.equal(a, num(0)) {
		return b
	}
	if s.equal(b, num(0)) {
		return a
	}
	k := s.c.size
	return s.arithmetic(at, "+", s.convertNumber(a, k), s.convertNumber(b, k))
}

func (s *proofState) suffix(at token, p view, start number) view {
	m := s.object(at, p)
	n := p.extent(m)
	if !s.less(num(0), start, false) || !s.less(start, n, false) {
		at.unsafe("pointer or slice offset may be out of bounds. Ensure 0 <= offset <= view length")
	}
	p.index = s.offset(at, p.index, start)
	k := s.c.size
	p.limit = s.arithmetic(at, "-", s.convertNumber(n, k), s.convertNumber(start, k))
	p.one, p.limited = false, true
	return p
}
func (s *proofState) prefix(at token, p view, n number) view {
	m := s.object(at, p)
	if !s.less(num(0), n, false) || !s.less(n, p.extent(m), false) {
		at.unsafe("slice may be out of bounds. Ensure the length is non-negative and no greater than the remaining element count")
	}
	p.limit, p.limited = n, true
	return p
}
func (s *proofState) pointerOffset(at token, x, y value) value {
	if x.typ.mode == numberForm {
		x, y = y, x
	}
	if x.typ.mode != pointerForm && x.typ.mode != arrayForm {
		at.fail("offsets apply only to arrays or raw pointers")
	}
	if x.owns && x.from == nil {
		at.unsafe("offsetting a temporary pointer loses ownership of the heap object")
	}
	p := s.suffix(at, x.ref, y.integer(at))
	return value{typ: p.pointerType(), ref: p}
}

func (s *proofState) sliceMethod(e *expression) []outcome {
	p, m := s.container(e)
	n := p.extent(m)
	switch e.op {
	case "first":
		argCount(e, 1)
		p = s.prefix(e.at, p, s.integer(e.args[0]))
	case "last":
		argCount(e, 1)
		count := s.integer(e.args[0])
		s.prefix(e.at, p, count)
		k := s.c.size
		start := s.arithmetic(e.at, "-", s.convertNumber(n, k), s.convertNumber(count, k))
		p.index = s.offset(e.at, p.index, start)
		p.limit, p.limited, p.one = count, true, false
	case "subspan":
		if len(e.args) < 1 || len(e.args) > 2 {
			e.at.fail("subspan requires an offset and an optional length")
		}
		p = s.suffix(e.at, p, s.integer(e.args[0]))
		if len(e.args) == 2 {
			p = s.prefix(e.at, p, s.integer(e.args[1]))
		}
	}
	return s.single(value{typ: e.typ, ref: p})
}
