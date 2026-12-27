package kcc

import "slices"

func containerType(m form) bool {
	return m == vectorForm || m == vectorRefForm || m == spanForm || isFixedArray(m)
}

func (p view) extent(m contents) number {
	if p.limited {
		return p.limit
	}
	if p.one {
		return num(1)
	}
	return m.length
}

// Container construction or growth can throw. An automatic owner releases
// its allocation during unwinding. A raw owner has no such destructor.
func (s *proofState) throwing(at token) {
	for v, b := range s.vars {
		if b.owns && v.typ.mode != uniqueForm && s.mem[b.ref.obj].freed.s == "" {
			at.unsafe("%s 失败时 %s 可能未释放，请先用 std::unique_ptr 管理它", at.s, v.at.s)
		}
	}
}

func (s *proofState) newVector(v *variable, m contents) {
	s.throwing(v.at)
	p := s.stackCell(v, m.length, true)
	p.one = false
	p.obj.array = true
	p.obj.vector = true
	b := s.vars[v]
	b.ref = p
	s.mutableVars()[v] = b
	s.mem[p.obj] = m
}

func (s *proofState) containerView(at token, t proofType, v value) view {
	if t.mode == fixedArrayRefForm {
		matchFixedArray(at, t, v)
	}
	if t.mode == vectorRefForm && v.typ.mode != vectorForm && v.typ.mode != vectorRefForm {
		at.fail("vector 引用必须绑定到具名 vector")
	}
	if !containerType(v.typ.mode) && v.typ.mode != arrayForm {
		at.fail("span 需要数组、容器或明确长度的指针")
	}
	p := v.ref
	if !p.obj.matches(t) {
		at.fail("容器元素类型不一致")
	}
	if p.ro && !t.readonly {
		at.unsafe("不能从只读容器创建可写借用")
	}
	if v.typ.mode == vectorForm && v.from == nil {
		at.unsafe("不能借用临时 vector，完整表达式结束后它将析构")
	}
	if v.typ.mode == fixedArrayForm && v.from == nil {
		at.unsafe("不能借用临时 array，完整表达式结束后它将析构")
	}
	m := s.access(at, p, !t.readonly)
	if t.mode == spanForm {
		p.limit, p.limited = p.extent(m), true
		if t.staticExtent && !s.equal(p.limit, num(t.extent)) {
			at.unsafe("无法证明视图长度与 span 的静态长度 %d 一致", t.extent)
		}
	}
	p.ro = t.readonly
	return p
}

func (s *proofState) bindContainer(at token, dst *variable, v value) {
	t := dst.typ
	if t.mode == fixedArrayForm {
		m := s.copyFixedArray(at, t, v)
		p := s.stackCell(dst, m.length, true)
		s.mem[p.obj] = m
		return
	}
	if t.mode == vectorForm {
		if v.typ.mode != vectorForm && v.typ.mode != vectorRefForm || !v.ref.obj.matches(t) {
			at.fail("vector 需要同类型的初始值")
		}
		m := s.access(at, v.ref, false)
		s.newVector(dst, m)
		return
	}
	p := s.containerView(at, t, v)
	p.via = &loan{parent: p.via, at: s.site(at)}
	s.bindCell(dst, cell{ref: p, ready: true, active: true})
}

func (s *proofState) declareContainer(stmt *statement) paths {
	v, e := stmt.v, stmt.x
	t := v.typ
	if t.mode == fixedArrayForm && (e == nil || e.op == "list") {
		return s.declareFixedArray(v, e)
	}
	if t.mode == spanForm && (e == nil || e.op == "list" && len(e.args) == 0) {
		if t.staticExtent && t.extent != 0 {
			v.at.unsafe("非空的定长 span 需要绑定到有效的存储区域")
		}
		// A default-constructed span has no dependency on a local owner.
		obj := &region{at: s.site(v.at), label: v.at.s, k: t.k, nativeLong: t.nativeLong, array: true}
		s.mem[obj] = contents{all: true}
		s.mutableVars()[v] = cell{ready: true, ref: view{obj: obj, ro: t.readonly, limited: true}}
		return paths{s}
	}
	if t.mode == vectorForm && (e == nil || e.op == "list" || e.op == "construct" && (len(e.args) != 1 || e.args[0].v == nil || !containerType(e.args[0].v.typ.mode))) {
		m := contents{all: true, length: num(0)}
		if e != nil && e.op == "list" {
			m.length = num(int64(len(e.args)))
			for i, a := range e.args {
				m.entries = append(m.entries, element{num(int64(i)), s.convertNumber(s.integer(a), t.k)})
			}
		} else if e != nil {
			if len(e.args) < 1 || len(e.args) > 2 {
				e.at.fail("vector 构造需要长度和可选初始值")
			}
			n := s.integer(e.args[0])
			initial := constantNumber(t.k, 0)
			if len(e.args) == 2 {
				initial = s.convertNumber(s.integer(e.args[1]), t.k)
			}
			m = s.initialElements(e.at, n, initial, nil)
		}
		s.checkCount(v.at, m.length, t.k, false)
		s.newVector(v, m)
		return paths{s}
	}
	if e == nil {
		v.at.fail("请明确绑定视图或引用的初始值")
	}
	if e.op == "construct" || e.op == "list" {
		if t.mode == spanForm && len(e.args) == 2 {
			if e.args[0].effects {
				e.at.fail("请先保存指针，再构造 span")
			}
			sources := s.sliceSource(e.args[0], proofType{})
			if len(sources) != 1 || sources[0].s != s {
				e.at.fail("请先保存多路径指针，再构造 span")
			}
			source := sources[0].v
			if source.typ.mode != arrayForm && source.typ.mode != pointerForm {
				e.at.fail("span 的初始值需要指针或数组和元素数")
			}
			p := source.ref
			n := s.integer(e.args[1])
			m := s.object(e.at, p)
			if !s.less(num(0), n, false) || !s.less(n, p.extent(m), false) {
				e.at.unsafe("span 的长度可能超出底层对象 %s 的可用范围", p.obj.label)
			}
			p.limit, p.limited = n, true
			s.bindContainer(v.at, v, value{typ: t, ref: p})
			return paths{s}
		}
		argCount(e, 1)
		e = e.args[0]
	}
	var out paths
	for _, o := range s.eval(e, t) {
		o.s.bindContainer(v.at, v, o.v)
		out = append(out, o.s)
	}
	return out
}

func (s *proofState) returnContainer(at token, t proofType, v value) value {
	if t.mode == fixedArrayForm {
		m := s.copyFixedArray(at, t, v)
		obj := &region{at: s.site(at), label: "array", k: t.k, nativeLong: t.nativeLong, array: true}
		s.mem[obj] = m
		return value{typ: t, ref: view{obj: obj, ro: t.readonly}}
	}
	if t.mode != vectorForm {
		return value{typ: t, ref: s.containerView(at, t, v)}
	}
	if v.typ.mode != vectorForm && v.typ.mode != vectorRefForm || !v.ref.obj.matches(t) {
		at.fail("vector 返回值类型不一致")
	}
	m := s.access(at, v.ref, false)
	obj := &region{at: s.site(at), label: "vector", k: t.k, nativeLong: t.nativeLong, array: true}
	s.mem[obj] = m
	return value{typ: t, ref: view{obj: obj, ro: t.readonly}}
}

func (s *proofState) container(e *expression) (view, contents) {
	if e.x.op == "first" || e.x.op == "last" || e.x.op == "subspan" {
		p := s.plain(e.x).ref
		return p, s.object(e.at, p)
	}
	if e.x.op != "name" || !containerType(e.x.v.typ.mode) {
		e.at.fail("%s 需要具名 array、vector 或 span", e.op)
	}
	p := s.named(e.at, e.x.v).ref
	return p, s.object(e.at, p)
}

func (s *proofState) containerPlace(e *expression) view {
	p, m := s.container(e)
	n := p.extent(m)
	var i number
	switch e.op {
	case "front":
		argCount(e, 0)
	case "back":
		argCount(e, 0)
		if !s.less(num(0), n, true) {
			e.at.unsafe("不能证明容器非空，请在 back() 前先检查 empty()")
		}
		i = s.arithmetic(e.at, "-", n, num(1))
	case "at":
		argCount(e, 1)
		i = s.integer(e.args[0])
	}
	return s.elementAt(e.at, p, i)
}

func (s *proofState) containerMethod(e *expression) []outcome {
	p, m := s.container(e)
	at := e.at
	n := p.extent(m)
	switch e.op {
	case "size":
		argCount(e, 0)
		return s.single(numeric(s.convertNumber(n, s.c.size)))
	case "empty":
		argCount(e, 0)
		other := s.fork(at)
		var out []outcome
		if s.assume(n, num(0), "==") {
			out = append(out, outcome{s, numeric(num(1))})
		}
		if other.assume(n, num(0), "!=") {
			out = append(out, outcome{other, numeric(num(0))})
		}
		return out
	case "data":
		argCount(e, 0)
		if !s.less(num(0), n, true) {
			at.fail("空容器的 data() 可能为空指针，请先检查 empty()")
		}
		return s.single(value{typ: p.pointerType(), ref: p})
	}
	if e.op == "fill" {
		return s.fillFixedArray(e, p)
	}
	if e.x.v != nil && isFixedArray(e.x.v.typ.mode) {
		at.fail("std::array 长度固定，不能使用 %s", e.op)
	}
	if e.x.v == nil || e.x.v.typ.mode == spanForm {
		at.fail("span 不拥有底层元素，不能改变长度")
	}
	// Structural changes require exclusive access to the complete allocation,
	// even if a specific implementation would have enough spare capacity.
	s.access(at, p, true)
	switch e.op {
	case "push_back":
		argCount(e, 1)
		s.throwing(at)
		x := s.convertNumber(s.integer(e.args[0]), p.obj.k)
		m.length = s.arithmetic(at, "+", s.convertNumber(n, s.c.size), constantNumber(s.c.size, 1))
		s.checkCount(at, m.length, p.obj.k, false)
		if len(m.entries) < 4096 {
			m.entries = append(slices.Clone(m.entries), element{n, x})
		}
	case "pop_back":
		argCount(e, 0)
		if !s.less(num(0), n, true) {
			at.unsafe("不能证明容器非空，请在 pop_back() 前先检查 empty()")
		}
		m.length = s.arithmetic(at, "-", n, num(1))
	case "resize", "reserve":
		if len(e.args) != 1 && !(e.op == "resize" && len(e.args) == 2) {
			at.fail("%s 需要有效长度", e.op)
		}
		s.throwing(at)
		count := s.integer(e.args[0])
		if len(e.args) == 2 {
			s.integer(e.args[1])
		}
		s.checkCount(at, count, p.obj.k, false)
		if e.op == "resize" {
			m.length = count
		}
	case "clear":
		argCount(e, 0)
		m.length = num(0)
	}
	if e.op != "push_back" && e.op != "reserve" {
		m.entries = slices.DeleteFunc(slices.Clone(m.entries), func(el element) bool { return !s.less(el.index, m.length, true) })
	}
	s.mem[p.obj] = m
	return s.single(value{typ: proofType{mode: voidForm}})
}
