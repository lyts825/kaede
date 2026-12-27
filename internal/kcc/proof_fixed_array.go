package kcc

// Unlike a built-in array parameter, std::array retains its extent and is
// copied by value. A reference retains the original storage and loan chain.
func isFixedArray(m form) bool { return m == fixedArrayForm || m == fixedArrayRefForm }

func (p *proofParser) fixedArrayType(ro bool) proofType {
	at := p.pop()
	if !p.unit.headers["array"] {
		at.fail("std::array 需要 <array>")
	}
	p.expect("<")
	t := proofType{mode: fixedArrayForm, k: p.elemKind(), staticExtent: true}
	p.expect(",")
	t.extent = p.extentLiteral().literal
	if t.extent > 4096 {
		at.fail("std::array 的长度不能超过 4096")
	}
	p.expect(">")
	t.readonly = p.accept("const") || ro
	if p.accept("&") {
		t.mode = fixedArrayRefForm
	}
	return t
}

func matchFixedArray(at token, t proofType, v value) {
	if !isFixedArray(v.typ.mode) || t.k != v.typ.k || t.extent != v.typ.extent || v.ref.obj == nil {
		at.fail("std::array 的元素类型和长度必须一致")
	}
}

// Check every element before a by-value transfer, including a return. Memory
// snapshots are immutable until a store clones their entry list.
func (s *proofState) copyFixedArray(at token, t proofType, v value) contents {
	matchFixedArray(at, t, v)
	m := s.access(at, v.ref, false)
	if !s.rangeInitialized(at, m, num(0), m.length) {
		at.unsafe("复制的 std::array 含有尚未初始化的元素")
	}
	m.all = true
	return m
}

func (s *proofState) fixedElements(at token, size int64, initial number) contents {
	s.c.charge(at, int(size))
	m := contents{length: num(size), all: true, entries: make([]element, size)}
	for i := range m.entries {
		m.entries[i] = element{num(int64(i)), initial}
	}
	return m
}

func (s *proofState) declareFixedArray(v *variable, e *expression) paths {
	t := v.typ
	if e != nil && len(e.args) == 1 && e.args[0].op == "name" && isFixedArray(e.args[0].v.typ.mode) {
		s.bindContainer(v.at, v, s.plain(e.args[0]))
		return paths{s}
	}
	p := s.stackCell(v, num(t.extent), t.extent == 0)
	if e == nil {
		if t.readonly && t.extent != 0 {
			v.at.fail("只读 std::array 需要初始值")
		}
		return paths{s}
	}
	if int64(len(e.args)) > t.extent {
		e.at.unsafe("std::array 只有 %d 个元素，初始值过多", t.extent)
	}
	// An omitted initializer leaves integer elements indeterminate. With
	// braces, all omitted elements are value-initialized to zero.
	m := s.fixedElements(e.at, t.extent, constantNumber(t.k, 0))
	for i, a := range e.args {
		m.entries[i].n = s.convertNumber(s.integer(a), t.k)
	}
	s.mem[p.obj] = m
	return paths{s}
}

func (s *proofState) fillFixedArray(e *expression, p view) []outcome {
	if e.x.v == nil || !isFixedArray(e.x.v.typ.mode) {
		e.at.fail("fill 仅适用于 std::array")
	}
	argCount(e, 1)
	n := s.convertNumber(s.integer(e.args[0]), p.obj.k)
	s.access(e.at, p, true)
	s.mem[p.obj] = s.fixedElements(e.at, e.x.v.typ.extent, n)
	return s.single(value{typ: proofType{mode: voidForm}})
}

func (s *proofState) assignFixedArray(stmt *statement, dst *variable) paths {
	if stmt.op != "=" {
		stmt.at.fail("std::array 仅支持同类型数组赋值")
	}
	var out paths
	for _, o := range s.eval(stmt.y, dst.typ) {
		q := o.s
		m := q.copyFixedArray(stmt.at, dst.typ, o.v)
		p := q.named(stmt.at, dst).ref
		q.access(stmt.at, p, true)
		q.mem[p.obj] = m
		out = append(out, q)
	}
	return out
}
