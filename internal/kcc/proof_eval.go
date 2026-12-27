package kcc

type outcome struct {
	s *proofState
	v value
}
type paths []*proofState

func (s *proofState) single(v value) []outcome { return []outcome{{s, v}} }

func pointee(t proofType) proofType {
	return proofType{k: t.k, nativeLong: t.nativeLong, readonly: t.readonly}
}

// Infer the type of an unevaluated operand. sizeof never dereferences a
// possibly null or as-yet uninitialized pointer.
func (s *proofState) typeOf(e *expression) proofType {
	switch e.op {
	case "name":
		return e.v.typ
	case "literal", "cast", "new", "make_unique", "make_unique_for_overwrite", "move", "first", "last", "subspan":
		return e.typ
	case "null":
		return proofType{mode: pointerForm}
	case "call":
		return e.callee.result
	case "get", "release", "unary&", "data":
		t := pointee(s.typeOf(e.x))
		t.mode = pointerForm
		return t
	case "index", "unary*", "front", "back", "at":
		t := s.typeOf(e.x)
		if t.mode != pointerForm && t.mode != arrayForm && t.mode != uniqueForm && !containerType(t.mode) {
			e.at.fail("需要指针或数组")
		}
		return pointee(t)
	case "sizeof", "size":
		return proofType{k: s.c.size}
	case "unary+", "unary-", "unary~":
		return proofType{k: promoted(s.typeOf(e.x).k)}
	case "unary!", "==", "!=", "<", ">", "<=", ">=", "&&", "||", "empty":
		return proofType{k: i32}
	case "?:":
		a, b := s.typeOf(e.y), s.typeOf(e.z)
		if (a.mode == numberForm || a.mode == referenceForm) && (b.mode == numberForm || b.mode == referenceForm) {
			return proofType{k: max(promoted(a.k), promoted(b.k))}
		}
		if a == b {
			return a
		}
	default:
		if binaryOperator(e.op).prec > 0 {
			t := s.typeOf(e.x)
			t.k = promoted(t.k)
			if e.op != "<<" && e.op != ">>" {
				t.k = max(t.k, promoted(s.typeOf(e.y).k))
			}
			return pointee(t)
		}
	}
	e.at.fail("无法确定表达式的类型")
	return proofType{}
}

func (s *proofState) sizeof(e *expression) number {
	t := e.typ
	if e.x != nil {
		switch e.x.op {
		case "name", "unary*", "index", "literal", "cast":
		default:
			e.at.fail("sizeof 仅支持明确的整数类型、变量、指针目标或数组元素")
		}
		t = s.typeOf(e.x)
	}
	if t.logical {
		e.at.fail("不支持依赖 bool 大小的运算")
	}
	k := s.c.size
	switch t.mode {
	case numberForm, referenceForm:
		return constantNumber(k, byteWidth(t.k))
	case pointerForm:
		return constantNumber(k, byteWidth(k))
	case arrayForm:
		if e.x != nil && e.x.op == "name" {
			m := s.object(e.at, s.named(e.at, e.x.v).ref)
			return s.arithmetic(e.at, "*", s.convertNumber(m.length, k), constantNumber(k, byteWidth(t.k)))
		}
	}
	e.at.fail("无法确定 sizeof 的大小")
	return number{}
}

func (s *proofState) plain(e *expression) value {
	if e.effects {
		e.at.fail("请将有副作用的表达式拆为单独的语句，确保求值顺序明确")
	}
	vals := s.eval(e, proofType{})
	if len(vals) != 1 || vals[0].s != s {
		e.at.fail("请先将多路径表达式绑定到局部变量")
	}
	return vals[0].v
}
func (s *proofState) integer(e *expression) number { return s.plain(e).integer(e.at) }

func (s *proofState) place(e *expression) view {
	switch e.op {
	case "front", "back", "at":
		return s.containerPlace(e)
	case "name":
		if e.v.typ.mode == numberForm || e.v.typ.mode == referenceForm {
			return s.named(e.at, e.v).ref
		}
	case "index", "unary*":
		base := s.plain(e.x)
		if base.typ.mode == uniqueForm && base.typ.slice != (e.op == "index") {
			e.at.fail("独占指针的数组类型与访问方式不符")
		}
		if base.typ.mode != arrayForm && base.typ.mode != pointerForm && base.typ.mode != uniqueForm && !(e.op == "index" && containerType(base.typ.mode)) {
			e.at.fail("下标或解引用需要指针或数组")
		}
		i := num(0)
		if e.op == "index" {
			i = s.integer(e.y)
		}
		return s.elementAt(e.at, base.ref, i)
	case "call":
		if e.callee.result.mode == referenceForm {
			out := s.runCall(e)
			if len(out) != 1 || out[0].s != s {
				e.at.fail("请先将多路径引用绑定到局部变量")
			}
			return out[0].v.ref
		}
	}
	e.at.fail("需要可寻址的局部整数或数组元素，禁止指针的多级间接访问")
	return view{}
}

// Both operands determine the value category of a C++ conditional, even
// with a constant condition. Mixing an lvalue with a value or a different
// integer type can materialize a temporary on the selected path.
func (s *proofState) checkLoanArms(e *expression, want proofType) {
	s.c.charge(e.at, 1)
	if e.op == "?:" {
		s.checkLoanArms(e.y, want)
		s.checkLoanArms(e.z, want)
		return
	}
	t := s.typeOf(e)
	if want.mode == spanForm {
		// Converting a container conditional to span happens *after*
		// determining the conditional's value category. Even the selected
		// lvalue may be copied into a temporary destroyed at the semicolon.
		if e.op != "name" && (t.mode == vectorForm || t.mode == fixedArrayForm) {
			e.at.unsafe("条件表达式可能复制出临时容器，不能让 span 借用它")
		}
		return
	}
	lvalue := false
	switch e.op {
	case "name":
		lvalue = want.mode == referenceForm && (t.mode == numberForm || t.mode == referenceForm) ||
			want.mode == vectorRefForm && (t.mode == vectorForm || t.mode == vectorRefForm) ||
			want.mode == fixedArrayRefForm && isFixedArray(t.mode)
	case "call":
		lvalue = t.mode == want.mode
	case "index", "unary*", "front", "back", "at":
		lvalue = want.mode == referenceForm
	}
	if !lvalue || t.logical || t.k != want.k || t.nativeLong != want.nativeLong || want.mode == fixedArrayRefForm && t.extent != want.extent {
		e.at.unsafe("条件表达式可能产生临时对象，引用的两个分支必须是同类型的左值")
	}
}

func (s *proofState) reference(e *expression) []outcome {
	if e.op == "call" && e.callee.result.mode == referenceForm {
		return s.runCall(e)
	}
	if e.op == "?:" {
		yes, no := s.condition(e.x)
		var out []outcome
		for _, q := range yes {
			out = append(out, q.reference(e.y)...)
		}
		for _, q := range no {
			out = append(out, q.reference(e.z)...)
		}
		return out
	}
	p := s.place(e)
	if p.obj.logical {
		e.at.fail("bool 只能按值传递")
	}
	t := p.pointerType()
	t.mode = referenceForm
	return s.single(value{typ: t, ref: p})
}

// A returned pointer can itself be the operand of a dereference or subscript.
// Carry each return path forward separately, including a possible null result.
func (s *proofState) indirectRead(e *expression) []outcome {
	if e.op == "index" && (e.y.effects || e.x.effects && e.y.op != "literal") {
		e.at.fail("请先将调用结果保存到局部变量，再读取动态下标")
	}
	var out []outcome
	for _, o := range s.eval(e.x, proofType{}) {
		q, v := o.s, o.v
		if v.owns && v.from == nil && v.typ.mode != uniqueForm {
			e.at.unsafe("直接读取临时堆对象会丢失所有权，请先保存返回的指针")
		}
		if v.typ.mode == uniqueForm && v.typ.slice != (e.op == "index") {
			e.at.fail("独占指针的数组类型与访问方式不符")
		}
		if v.typ.mode != pointerForm && v.typ.mode != uniqueForm && v.typ.mode != arrayForm && !(e.op == "index" && containerType(v.typ.mode)) {
			e.at.fail("解引用需要指针或数组")
		}
		i := num(0)
		if e.op == "index" {
			i = q.integer(e.y)
		}
		p := q.elementAt(e.at, v.ref, i)
		out = append(out, outcome{q, numeric(q.load(e.at, p))})
		if v.owns && v.from == nil && v.typ.mode == uniqueForm {
			q.access(e.at, v.ref, true)
			delete(q.mem, v.ref.obj)
		}
	}
	return out
}

func (s *proofState) eval(e *expression, want proofType) []outcome {
	s.c.charge(e.at, 1)
	if e.op == "?:" && (want.mode == referenceForm || want.mode == vectorRefForm || want.mode == fixedArrayRefForm || want.mode == spanForm) {
		s.checkLoanArms(e, want)
	}
	if want.mode == referenceForm {
		return s.reference(e)
	}
	switch e.op {
	case "literal":
		return s.single(numeric(constantNumber(e.typ.k, e.literal)))
	case "sizeof":
		return s.single(numeric(s.sizeof(e)))
	case "null":
		return s.single(value{typ: proofType{mode: pointerForm}})
	case "name":
		b := s.named(e.at, e.v)
		t := e.v.typ
		if t.mode == numberForm || t.mode == referenceForm {
			return s.single(numeric(s.load(e.at, b.ref)))
		}
		return s.single(value{typ: t, ref: b.ref, from: e.v, owns: b.owns, canFree: b.canFree})
	case "unary&":
		p := s.place(e.x)
		if p.obj.logical {
			e.at.fail("bool 只能按值传递")
		}
		return s.single(value{typ: p.pointerType(), ref: p})
	case "index", "unary*", "front", "back", "at":
		if (e.op == "index" || e.op == "unary*") && (e.x.effects || e.x.op == "?:") {
			return s.indirectRead(e)
		}
		return s.single(numeric(s.load(e.at, s.place(e))))
	case "data", "size", "empty", "push_back", "pop_back", "resize", "reserve", "clear", "fill":
		return s.containerMethod(e)
	case "first", "last", "subspan":
		return s.sliceMethod(e)
	case "cast":
		vals := s.eval(e.x, e.typ)
		for i, o := range vals {
			switch e.typ.mode {
			case numberForm:
				vals[i].v = numeric(o.s.typedNumber(o.v.integer(e.at), e.typ))
			case pointerForm:
				p := o.v.address(e.at)
				if p.obj != nil && (!p.obj.matches(e.typ) || p.ro && !e.typ.readonly || o.v.typ.mode == uniqueForm) {
					e.at.fail("禁止改变指针的元素类型、独占性或只读约束")
				}
				vals[i].v.typ = e.typ
				vals[i].v.ref.ro = p.ro || e.typ.readonly
			default:
				e.at.fail("不支持该类型转换")
			}
		}
		return vals
	case "new", "malloc", "calloc", "realloc", "make_unique", "make_unique_for_overwrite":
		return s.allocateHeap(e, want)
	case "get", "move", "release", "reset", "free":
		return s.heapMethod(e)
	case "memcpy", "memmove", "memset":
		return s.bulkMemory(e)
	case "call":
		out := s.runCall(e)
		if e.callee.result.mode == referenceForm {
			for i, o := range out {
				out[i].v = numeric(o.s.load(e.at, o.v.ref))
			}
		}
		return out
	case "?:":
		yes, no := s.condition(e.x)
		var out []outcome
		for _, arm := range []struct {
			states paths
			e      *expression
		}{{yes, e.y}, {no, e.z}} {
			for _, q := range arm.states {
				out = append(out, q.eval(arm.e, want)...)
			}
		}
		if want.mode == numberForm {
			k := s.typeOf(e).k
			for i, o := range out {
				out[i].v = numeric(o.s.convertNumber(o.v.integer(e.at), k))
			}
		}
		return out
	case "unary!", "==", "!=", "<", ">", "<=", ">=", "&&", "||":
		yes, no := s.condition(e)
		var out []outcome
		for _, q := range yes {
			out = append(out, outcome{q, numeric(num(1))})
		}
		for _, q := range no {
			out = append(out, outcome{q, numeric(num(0))})
		}
		return out
	case "unary+", "unary-", "unary~":
		out := s.eval(e.x, proofType{})
		for i, o := range out {
			n := o.v.integer(e.at)
			n = o.s.convertNumber(n, promoted(n.k))
			switch e.op {
			case "unary-":
				n = o.s.arithmetic(e.at, "-", constantNumber(n.k, 0), n)
			case "unary~":
				n = o.s.arithmetic(e.at, "^", constantNumber(n.k, -1), n)
			}
			out[i].v = numeric(n)
		}
		return out
	default:
		if binaryOperator(e.op).prec != 0 {
			var out []outcome
			for _, pair := range s.operands(e) {
				if e.op == "+" && (pair.x.typ.mode != numberForm || pair.y.typ.mode != numberForm) {
					out = append(out, outcome{pair.s, pair.s.pointerOffset(e.at, pair.x, pair.y)})
					continue
				}
				n := pair.s.arithmetic(e.at, e.op, pair.x.integer(e.at), pair.y.integer(e.at))
				out = append(out, outcome{pair.s, numeric(n)})
			}
			return out
		}
	}
	e.at.fail("无法验证该表达式")
	return nil
}

type operands struct {
	s    *proofState
	x, y value
}

func (s *proofState) operands(e *expression) []operands {
	// Native C and C++ do not promise left-to-right evaluation here. A call
	// beside a memory read must not silently assume that ordering.
	if e.x.effects && e.y.op != "literal" && e.y.op != "null" || e.y.effects && e.x.op != "literal" && e.x.op != "null" {
		e.at.fail("请将函数调用与其他内存读取拆为独立语句")
	}
	var out []operands
	for _, a := range s.eval(e.x, proofType{}) {
		for _, b := range a.s.eval(e.y, proofType{}) {
			out = append(out, operands{b.s, a.v, b.v})
		}
	}
	return out
}

var opposite = map[string]string{"<": ">=", "<=": ">", ">": "<=", ">=": "<", "==": "!=", "!=": "=="}

func (s *proofState) condition(e *expression) (yes, no paths) {
	if e == nil {
		return paths{s}, nil
	}
	if known, truth := outputCondition(e); known {
		if truth {
			return paths{s}, nil
		}
		return nil, paths{s}
	}
	switch e.op {
	case "unary!":
		yes, no = s.condition(e.x)
		return no, yes
	case "&&":
		a, b := s.condition(e.x)
		no = b
		for _, q := range a {
			y, n := q.condition(e.y)
			yes, no = append(yes, y...), append(no, n...)
		}
		return
	case "||":
		a, b := s.condition(e.x)
		yes = a
		for _, q := range b {
			y, n := q.condition(e.y)
			yes, no = append(yes, y...), append(no, n...)
		}
		return
	}
	op := e.op
	var pairs []operands
	if opposite[op] != "" {
		pairs = s.operands(e)
	} else {
		op = "!="
		for _, a := range s.eval(e, proofType{}) {
			pairs = append(pairs, operands{a.s, a.v, numeric(num(0))})
		}
	}
	for _, pair := range pairs {
		q, x, y := pair.s, pair.x, pair.y
		if x.typ.mode != numberForm || y.typ.mode != numberForm {
			if op != "==" && op != "!=" {
				e.at.fail("只支持指针与空指针的比较")
			}
			a, b := x.address(e.at), y.address(e.at)
			if a.obj != nil && b.obj != nil {
				e.at.fail("只支持指针与空指针的比较")
			}
			for _, p := range []value{x, y} {
				if p.owns && p.from == nil {
					e.at.unsafe("条件表达式丢失堆对象所有权")
				}
				if p.ref.obj != nil {
					q.object(e.at, p.ref)
				}
			}
			if (a.obj == b.obj) == (op == "==") {
				yes = append(yes, q)
			} else {
				no = append(no, q)
			}
			continue
		}
		a, b := q.common(x.n, y.n)
		other := q.fork(e.at)
		if q.assume(a, b, op) {
			yes = append(yes, q)
		}
		if other.assume(a, b, opposite[op]) {
			no = append(no, other)
		}
	}
	return
}
