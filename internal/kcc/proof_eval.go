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
	case "literal", "cast", "new", "make_unique", "make_unique_for_overwrite", "move", "jitCall", "first", "last", "subspan":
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
			e.at.fail("expected a pointer or array")
		}
		return pointee(t)
	case "sizeof", "size":
		return proofType{k: s.c.size}
	case "unary+", "unary-", "unary~", "jitAbs":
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
	e.at.fail("cannot determine the expression type")
	return proofType{}
}

func (s *proofState) sizeof(e *expression) number {
	t := e.typ
	if e.x != nil {
		switch e.x.op {
		case "name", "unary*", "index", "literal", "cast":
		default:
			e.at.fail("sizeof requires a known integer type, variable, pointee, or array element")
		}
		t = s.typeOf(e.x)
	}
	if t.logical {
		e.at.fail("operations that depend on the size of bool are unsupported")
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
	e.at.fail("cannot determine the result of sizeof")
	return number{}
}

func (s *proofState) plain(e *expression) value {
	if e.effects {
		e.at.fail("split expressions with side effects into separate statements to make evaluation order explicit")
	}
	v, vals := s.evaluate(e, proofType{})
	if v.s != nil {
		return v.v
	}
	if len(vals) != 1 || vals[0].s != s {
		e.at.fail("bind the expression from multiple paths to a local variable first")
	}
	return vals[0].v
}

// A direct expression has one outcome in the incoming state. No value
// or bounds evidence is cached: every readNumber traversal charges each
// node and checks its current names, loans, initialization and arithmetic.
func (e *expression) directNumber() bool {
	switch e.op {
	case "literal":
		return true
	case "name":
		return e.v.typ.mode == numberForm || e.v.typ.mode == referenceForm
	case "index", "unary*":
		return !e.x.effects && e.x.op != "?:"
	}
	return e.arithmetic
}

func (s *proofState) readNumber(e *expression) number {
	s.c.charge(e.at, 1)
	switch e.op {
	case "literal":
		return constantNumber(e.typ.k, e.literal)
	case "name":
		return s.load(e.at, s.named(e.at, e.v).ref)
	case "index", "unary*":
		return s.load(e.at, s.place(e))
	default:
		return s.arithmetic(e.at, e.op, s.readNumber(e.x), s.readNumber(e.y))
	}
}

func (s *proofState) integer(e *expression) number {
	if !e.effects && e.directNumber() {
		return s.readNumber(e)
	}
	return s.plain(e).integer(e.at)
}

// Dereferencing a named pointer needs its current type and loan. As in
// evaluate, charge the expression and check the live binding on every
// visit. Keep scalar loads, effects and multi-path results on plain.
func (s *proofState) indirectBase(e *expression) (proofType, view) {
	if e.op == "name" && !e.effects && !e.directNumber() {
		s.c.charge(e.at, 1)
		return e.v.typ, s.named(e.at, e.v).ref
	}
	base := s.plain(e)
	return base.typ, base.ref
}

func (s *proofState) place(e *expression) view {
	switch e.op {
	case "front", "back", "at":
		return s.containerPlace(e)
	case "name":
		if e.v.typ.mode == numberForm || e.v.typ.mode == referenceForm {
			return s.named(e.at, e.v).ref
		}
	case "index", "unary*":
		typ, base := s.indirectBase(e.x)
		if typ.mode == uniqueForm && typ.slice != (e.op == "index") {
			e.at.fail("the array type of the owning pointer does not match the access")
		}
		if typ.mode != arrayForm && typ.mode != pointerForm && typ.mode != uniqueForm && !(e.op == "index" && containerType(typ.mode)) {
			e.at.fail("indexing or dereferencing requires a pointer or array")
		}
		i := num(0)
		if e.op == "index" {
			i = s.integer(e.y)
		}
		return s.indexedPlace(e, base, i)
	case "call":
		if e.callee.result.mode == referenceForm {
			out := s.runCall(e)
			if len(out) != 1 || out[0].s != s {
				e.at.fail("bind the reference from multiple paths to a local variable first")
			}
			return out[0].v.ref
		}
	}
	e.at.fail("expected an addressable local integer or array element. Multiple levels of pointer indirection are unsupported")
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
			e.at.unsafe("the conditional expression may copy a container into a temporary. A span cannot borrow it")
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
		e.at.unsafe("the conditional expression may create a temporary object. Both reference branches must be lvalues of the same type")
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
	return s.single(s.directRef(e))
}

func (s *proofState) directRef(e *expression) value {
	p := s.place(e)
	if p.obj.logical {
		e.at.fail("bool can be passed only by value")
	}
	t := p.pointerType()
	t.mode = referenceForm
	return value{typ: t, ref: p}
}

// A returned pointer can itself be the operand of a dereference or subscript.
// Carry each return path forward separately, including a possible null result.
func (s *proofState) indirectRead(e *expression) []outcome {
	if e.op == "index" && (e.y.effects || e.x.effects && e.y.op != "literal") {
		e.at.fail("save the call result to a local variable before reading at a dynamic index")
	}
	var out []outcome
	for _, o := range s.eval(e.x, proofType{}) {
		q, v := o.s, o.v
		if v.owns && v.from == nil && v.typ.mode != uniqueForm {
			e.at.unsafe("reading a temporary heap object directly loses ownership. Save the returned pointer first")
		}
		if v.typ.mode == uniqueForm && v.typ.slice != (e.op == "index") {
			e.at.fail("the array type of the owning pointer does not match the access")
		}
		if v.typ.mode != pointerForm && v.typ.mode != uniqueForm && v.typ.mode != arrayForm && !(e.op == "index" && containerType(v.typ.mode)) {
			e.at.fail("dereferencing requires a pointer or array")
		}
		i := num(0)
		if e.op == "index" {
			i = q.integer(e.y)
		}
		p := q.indexedPlace(e, v.ref, i)
		out = append(out, outcome{q, numeric(q.load(e.at, p))})
		if v.owns && v.from == nil && v.typ.mode == uniqueForm {
			q.access(e.at, v.ref, true)
			q.mem.remove(v.ref.obj)
		}
	}
	return out
}

func (s *proofState) eval(e *expression, want proofType) []outcome {
	v, paths := s.evaluate(e, want)
	if v.s != nil {
		return []outcome{v}
	}
	return paths
}

// A direct operand yields one value in the current state. Calls and
// branches instead yield the complete set of possible outcomes.
func (s *proofState) evaluate(e *expression, want proofType) (outcome, []outcome) {
	if want.mode != referenceForm && e.directNumber() {
		return outcome{s, numeric(s.readNumber(e))}, nil
	}
	s.c.charge(e.at, 1)
	if e.op == "?:" && (want.mode == referenceForm || want.mode == vectorRefForm || want.mode == fixedArrayRefForm || want.mode == spanForm) {
		s.checkLoanArms(e, want)
	}
	if want.mode == referenceForm {
		if e.op != "?:" && e.op != "call" {
			return outcome{s, s.directRef(e)}, nil
		}
		return outcome{}, s.reference(e)
	}
	one := func(v value) (outcome, []outcome) { return outcome{s, v}, nil }
	switch e.op {
	case "new", "malloc", "calloc", "realloc", "make_unique", "make_unique_for_overwrite":
		return outcome{}, s.allocateHeap(e, want)
	case "get", "move", "release", "reset", "free":
		// A unique pointer often supplies an argument to another call.
		// Keep the conditional-expression workspace off its stack.
		return outcome{}, s.heapMethod(e)
	case "call":
		return outcome{}, s.callValue(e)
	case "jitCall":
		for _, arg := range e.args {
			s.integer(arg)
		}
		return one(numeric(unknownNumber(e.typ.k)))
	case "jitAbs":
		return one(numeric(unknownNumber(s.integer(e.x).k)))
	case "sizeof":
		return one(numeric(s.sizeof(e)))
	case "null":
		return one(value{typ: proofType{mode: pointerForm}})
	case "name":
		b := s.named(e.at, e.v)
		return one(value{typ: e.v.typ, ref: b.ref, from: e.v, owns: b.owns, canFree: b.canFree})
	case "unary&":
		p := s.place(e.x)
		if p.obj.logical {
			e.at.fail("bool can be passed only by value")
		}
		return one(value{typ: p.pointerType(), ref: p})
	case "index", "unary*":
		return outcome{}, s.indirectRead(e)
	case "front", "back", "at":
		return one(numeric(s.load(e.at, s.place(e))))
	case "+", "-", "*", "/", "%", "<<", ">>", "&", "|", "^":
		return s.binaryValue(e)
	}
	return outcome{}, s.evalPaths(e, want)
}

// Arithmetic normally yields a single value in the incoming state. Keep
// it local unless a conditional operand or a call produces other paths.
func (s *proofState) binaryValue(e *expression) (first outcome, others []outcome) {
	s.operands(e, func(p operands) {
		var v value
		if e.op == "+" && (p.x.typ.mode != numberForm || p.y.typ.mode != numberForm) {
			v = p.s.pointerOffset(e.at, p.x, p.y)
		} else {
			v = numeric(p.s.arithmetic(e.at, e.op, p.x.integer(e.at), p.y.integer(e.at)))
		}
		if p.s == s && first.s == nil && others == nil {
			first = outcome{s, v}
			return
		}
		if first.s != nil {
			others = append(others, first)
			first = outcome{}
		}
		others = append(others, outcome{p.s, v})
	})
	return
}

func (s *proofState) callValue(e *expression) []outcome {
	out := s.runCall(e)
	if e.callee.result.mode == referenceForm {
		for i := range out {
			o := &out[i]
			o.v = numeric(o.s.load(e.at, o.v.ref))
		}
	}
	return out
}

func (s *proofState) evalPaths(e *expression, want proofType) []outcome {
	switch e.op {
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
					e.at.fail("cannot change a pointer's element type, ownership, or read-only qualifier")
				}
				vals[i].v.typ = e.typ
				vals[i].v.ref.ro = p.ro || e.typ.readonly
			default:
				e.at.fail("unsupported type conversion")
			}
		}
		return vals
	case "memcpy", "memmove", "memset":
		return s.bulkMemory(e)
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
	}
	e.at.fail("cannot verify this expression")
	return nil
}

type operands struct {
	s    *proofState
	x, y value
}

func (s *proofState) operands(e *expression, visit func(operands)) {
	// Native C and C++ do not promise left-to-right evaluation here. A call
	// beside a memory read must not silently assume that ordering.
	if e.x.effects && e.y.op != "literal" && e.y.op != "null" || e.y.effects && e.x.op != "literal" && e.x.op != "null" {
		e.at.fail("separate the function call and other memory reads into independent statements")
	}
	a, left := s.evaluate(e.x, proofType{})
	if a.s != nil {
		left = []outcome{a}
	}
	for _, x := range left {
		b, right := x.s.evaluate(e.y, proofType{})
		if b.s != nil {
			right = []outcome{b}
		}
		for _, y := range right {
			visit(operands{y.s, x.v, y.v})
		}
	}
}

var opposite = map[string]string{"<": ">=", "<=": ">", ">": "<=", ">=": "<", "==": "!=", "!=": "=="}

func (s *proofState) condition(e *expression) (yes, no paths) {
	if e == nil {
		return s.path(), nil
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
	if opposite[e.op] != "" && !e.effects && e.x.directNumber() && e.y.directNumber() {
		return s.compareNumbers(e.at, e.op, s.readNumber(e.x), s.readNumber(e.y), nil, nil)
	}
	return s.comparePaths(e)
}

func (s *proofState) comparePaths(e *expression) (yes, no paths) {
	if known, truth := outputCondition(e); known {
		if truth {
			return s.path(), nil
		}
		return nil, s.path()
	}
	op := e.op
	check := func(pair operands) {
		q, x, y := pair.s, pair.x, pair.y
		if x.typ.mode != numberForm || y.typ.mode != numberForm {
			if op != "==" && op != "!=" {
				e.at.fail("only pointer comparisons with a null pointer are supported")
			}
			a, b := x.address(e.at), y.address(e.at)
			if a.obj != nil && b.obj != nil {
				e.at.fail("only pointer comparisons with a null pointer are supported")
			}
			for _, p := range []value{x, y} {
				if p.owns && p.from == nil {
					e.at.unsafe("the conditional expression loses ownership of the heap object")
				}
				if p.ref.obj != nil {
					q.object(e.at, p.ref)
				}
			}
			if (a.obj == b.obj) == (op == "==") {
				yes = yes.add(q)
			} else {
				no = no.add(q)
			}
			return
		}
		yes, no = q.compareNumbers(e.at, op, x.n, y.n, yes, no)
	}
	if opposite[op] != "" {
		s.operands(e, check)
	} else {
		op = "!="
		for _, a := range s.eval(e, proofType{}) {
			check(operands{a.s, a.v, numeric(num(0))})
		}
	}
	return
}

func (q *proofState) compareNumbers(at token, op string, x, y number, yes, no paths) (paths, paths) {
	a, b := q.common(x, y)
	q.chargeFork(at)
	// Exact integer comparisons cannot split a path. In particular
	// this avoids cloning the entire state on each unrolled iteration.
	if a.id == nil && b.id == nil {
		if q.assume(a, b, op) {
			yes = yes.add(q)
		} else {
			no = no.add(q)
		}
		return yes, no
	}
	// Assumptions affect only numeric facts. Clone the memory state
	// only when both outcomes are actually possible.
	other := q.rangeProof.copy()
	taken := q.assume(a, b, op)
	if taken {
		yes = yes.add(q)
	}
	if other.assume(a, b, opposite[op]) {
		if taken {
			q = q.forkRanges(other)
		} else {
			q.rangeProof = other
		}
		no = no.add(q)
	}
	return yes, no
}
