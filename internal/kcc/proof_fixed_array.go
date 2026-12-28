package kcc

// A std::array value carries its extent and owns a copy of the elements.
// A reference retains the original storage and loan chain.
func isFixedArray(m form) bool { return m == fixedArrayForm || m == fixedArrayRefForm }

func (p *proofParser) fixedArrayType(ro bool) proofType {
	at := p.pop()
	if !p.unit.headers["array"] {
		at.fail("std::array requires <array>")
	}
	p.expect("<")
	t := p.elemType()
	t.mode, t.staticExtent = fixedArrayForm, true
	p.expect(",")
	length := p.pop()
	if !digit(length.s[0]) {
		length.fail("std::array length must be a non-negative integer constant")
	}
	_, t.extent = integerLiteral(length, p.msvcC)
	if t.extent < 0 || t.extent > 4096 {
		length.fail("std::array length must be from 0 to 4096")
	}
	p.expect(">")
	t.readonly = p.accept("const") || ro
	if p.accept("&") {
		t.mode = fixedArrayRefForm
	}
	return t
}

func matchFixedArray(at token, t proofType, v value) {
	if !isFixedArray(v.typ.mode) || t.extent != v.typ.extent || !v.ref.obj.matches(t) {
		at.fail("std::array element types and lengths must match")
	}
}

// Check every element before a by-value transfer, including a return. Memory
// snapshots are immutable until a store clones their entry list.
func (s *proofState) copyFixedArray(at token, t proofType, v value) contents {
	matchFixedArray(at, t, v)
	m := s.access(at, v.ref, false)
	if !s.rangeInitialized(at, m, num(0), m.length) {
		at.unsafe("the copied std::array contains uninitialized elements")
	}
	m.all = true
	return m
}

func (s *proofState) declareFixedArray(v *variable, e *expression) paths {
	t := v.typ
	if e != nil && len(e.args) == 1 && e.args[0].op == "name" && isFixedArray(e.args[0].v.typ.mode) {
		s.bindContainer(v.at, v, s.plain(e.args[0]))
		return s.path()
	}
	p := s.stackCell(v, num(t.extent), t.extent == 0)
	if e == nil {
		if t.readonly && t.extent != 0 {
			v.at.fail("read-only std::array requires an initializer")
		}
		return s.path()
	}
	if int64(len(e.args)) > t.extent {
		e.at.unsafe("std::array has only %d elements and too many initializers", t.extent)
	}
	// An omitted initializer leaves integer elements indeterminate. With
	// braces, all omitted elements are value-initialized to zero.
	s.mem.set(p.obj, s.initialElements(e.at, num(t.extent), constantNumber(t.k, 0), e.args))
	return s.path()
}

func (s *proofState) fillFixedArray(e *expression, p view) []outcome {
	if e.x.v == nil || !isFixedArray(e.x.v.typ.mode) {
		e.at.fail("fill applies only to std::array")
	}
	argCount(e, 1)
	n := s.convertNumber(s.integer(e.args[0]), p.obj.k)
	s.access(e.at, p, true)
	s.mem.set(p.obj, s.initialElements(e.at, num(e.x.v.typ.extent), n, nil))
	return s.single(value{typ: proofType{mode: voidForm}})
}

func (s *proofState) assignFixedArray(stmt *statement, dst *variable) paths {
	if stmt.op != "=" {
		stmt.at.fail("std::array supports assignment only from arrays of the same type")
	}
	var out paths
	for _, o := range s.eval(stmt.y, dst.typ) {
		q := o.s
		m := q.copyFixedArray(stmt.at, dst.typ, o.v)
		p := q.named(stmt.at, dst).ref
		q.access(stmt.at, p, true)
		q.mem.set(p.obj, m)
		out = out.add(q)
	}
	return out
}
