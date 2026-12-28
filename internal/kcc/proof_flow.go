package kcc

import "strings"

func (s *proofState) execute(stmt *statement) paths {
	if stmt == nil || s.flow != "" {
		return s.path()
	}
	s.c.charge(stmt.at, 1+len(s.vars.items))
	s.retire(stmt.live)
	switch stmt.op {
	case ";":
		return s.path()
	case "block":
		states := s.path()
		for _, child := range stmt.list {
			if len(states) == 1 {
				states = states[0].execute(child)
				if len(states) > 1024 {
					child.at.fail("more than 1024 branch paths. Split the function")
				}
				continue
			}
			if len(states) == 0 {
				return nil
			}
			states = states.advance(child)
		}
		for _, q := range states {
			if q.flow == "" {
				q.retire(stmt.exit)
			} else if q.flow == "return" {
				q.retire(liveSet{})
			}
			q.leave(stmt)
		}
		return states
	case "if":
		return s.branch(stmt)
	case "for", "while":
		return s.loopProof(stmt)
	case "break", "continue":
		s.flow = stmt.op
		s.exitAt = stmt.at
		return s.path()
	case "return":
		return s.returned(stmt)
	case "decl":
		return s.declareLocal(stmt)
	case "delete", "delete[]":
		s.deleteObject(stmt)
		return s.path()
	case "eval", "print", "endl", "echo":
		if e := stmt.x; e != nil && e.op == "call" {
			// A standalone call has no requested reference type. Leave
			// both expression workspaces off the recursive call stack.
			s.c.charge(e.at, 1)
			return discardResults(stmt, s.callValue(e))
		}
		return s.discardValue(stmt)
	default:
		return s.assign(stmt)
	}
}

func (states paths) advance(child *statement) paths {
	next := make(paths, 0, len(states))
	for _, q := range states {
		next = append(next, q.execute(child)...)
		if len(next) > 1024 {
			child.at.fail("more than 1024 branch paths. Split the function")
		}
	}
	return next
}

func (s *proofState) branch(stmt *statement) paths {
	yes, no := s.condition(stmt.x)
	var out paths
	for _, q := range yes {
		out = out.join(q.execute(stmt.body))
	}
	for _, q := range no {
		out = out.join(q.execute(stmt.other))
	}
	return out
}

// Keep full expression values off the recursive block and loop stack.
func (s *proofState) deleteObject(stmt *statement) {
	family := "new"
	if stmt.op == "delete[]" {
		family = "new[]"
	}
	s.release(stmt.at, s.plain(stmt.x), family)
}

func (s *proofState) discardValue(stmt *statement) paths {
	if stmt.x == nil {
		return s.path()
	}
	if stmt.x.directNumber() {
		s.readNumber(stmt.x)
		return s.path()
	}
	return discardResults(stmt, s.eval(stmt.x, proofType{}))
}

func discardResults(stmt *statement, vals []outcome) paths {
	var out paths
	for i := range vals {
		o := &vals[i]
		if o.v.owns && o.v.from == nil {
			stmt.at.unsafe("discarding the return value leaves a heap object with no owner to free it")
		}
		if o.v.ref.obj != nil {
			o.s.object(stmt.at, o.v.ref)
		}
		out = out.add(o.s)
	}
	return out
}

func (s *proofState) declareLocal(stmt *statement) paths {
	v, e := stmt.v, stmt.x
	t := v.typ
	if containerType(t.mode) {
		return s.declareContainer(stmt)
	}
	if t.mode == arrayForm {
		return s.declareArray(stmt)
	}
	if e != nil && e.op == "list" {
		if len(e.args) > 1 {
			e.at.fail("too many initializers for a single object")
		}
		if len(e.args) == 0 {
			e = &expression{at: e.at, op: "literal", typ: proofType{k: i32}}
		} else {
			e = e.args[0]
		}
	}
	if t.mode == numberForm {
		p := s.stackCell(v, num(1), false)
		if e == nil {
			if t.readonly {
				v.at.fail("read-only integers must be initialized")
			}
			return s.path()
		}
		p.ro = false
		if e.directNumber() {
			s.store(v.at, p, s.readNumber(e))
			return s.path()
		}
		var out paths
		for _, o := range s.eval(e, t) {
			o.s.store(v.at, p, o.v.integer(e.at))
			out = out.add(o.s)
		}
		return out
	}
	if e == nil {
		if t.mode == referenceForm || t.mode == pointerForm && t.fixed {
			v.at.fail("references and const pointers must be initialized")
		}
		s.vars.set(v, cell{ready: t.mode == uniqueForm})
		return s.path()
	}
	var out paths
	for _, o := range s.eval(e, t) {
		o.s.bind(v.at, v, o.v, false)
		out = out.add(o.s)
	}
	return out
}

func (s *proofState) declareArray(stmt *statement) paths {
	v, e := stmt.v, stmt.x
	if e != nil && e.op != "list" {
		e.at.fail("arrays require brace initialization")
	}
	var n number
	if stmt.y != nil {
		n = s.integer(stmt.y)
	} else if e != nil {
		n = num(int64(len(e.args)))
	} else {
		v.at.fail("array length is missing")
	}
	if !s.less(num(0), n, true) || !s.less(n, num(4096), false) {
		v.at.fail("stack array length must be provably between 1 and 4096")
	}
	if _, ok := s.exact(n); !ok && (v.fn.unit.cpp || e != nil) {
		v.at.fail("dynamically sized stack arrays are supported only for C arrays without an initializer")
	}
	p := s.stackCell(v, n, false)
	if e != nil {
		if !s.less(num(int64(len(e.args))), n, false) {
			e.at.unsafe("array %s has too many initializers", v.at.s)
		}
		// No partially initialized array is visible while the expressions
		// are evaluated. Build a fresh table without duplicating snapshots.
		s.mem.set(p.obj, s.initialElements(e.at, n, constantNumber(v.typ.k, 0), e.args))
	}
	return s.path()
}

// Retain small buffers' implicit initial values in source proofs. A dynamic
// allocation never creates a proof table proportional to its run-time size.
// Script proofs retain their explicit entries and their existing budget.
func (s *proofState) initialElements(at token, length, fill number, args []*expression) contents {
	count := len(args)
	if s.c.sourceProof {
		if n, ok := s.exact(length); ok && n >= int64(count) && n <= 128 {
			count = int(n)
		}
		s.c.charge(at, count)
	}
	m := contents{length: length, all: true, entries: make([]element, count)}
	for i, e := range args {
		m.entries[i] = element{num(int64(i)), s.convertNumber(s.integer(e), fill.k)}
	}
	for i := len(args); i < count; i++ {
		m.entries[i] = element{num(int64(i)), fill}
	}
	return m
}

func (s *proofState) assign(stmt *statement) paths {
	lhs, rhs := stmt.x, stmt.y
	at := stmt.at
	if lhs.op == "slot" {
		at.fail("modify the caller's pointer through *%s. The output parameter itself cannot be redirected", lhs.v.at.s)
	}
	if v := lhs.v; v != nil && isFixedArray(v.typ.mode) {
		return s.assignFixedArray(stmt, v)
	}
	if v := lhs.v; v != nil && (v.typ.mode == pointerForm || v.typ.mode == uniqueForm || v.typ.mode == spanForm) {
		return s.assignOwner(stmt, v)
	}
	if rhs != nil && rhs.effects && (lhs.op != "name" || stmt.op != "=") {
		at.fail("save the call result to a local variable before writing it to memory")
	}
	p := s.place(lhs)
	if rhs == nil || rhs.directNumber() {
		n := num(1)
		if rhs != nil {
			n = s.readNumber(rhs)
		}
		s.updateNumber(stmt, p, n)
		return s.path()
	}
	return s.assignResults(stmt, p)
}

// Keep pointer transfers and multi-path expression values out of the
// stack frame used for the common integer and array updates in a loop.
func (s *proofState) assignOwner(stmt *statement, v *variable) paths {
	at, rhs := stmt.at, stmt.y
	if stmt.op != "=" {
		at.fail("pointer arithmetic is unsupported")
	}
	if v.typ.ownerRef {
		at.unsafe("cannot reassign borrowed owning pointer %s", v.at.s)
	}
	if v.typ.fixed {
		at.unsafe("cannot reassign const pointer or view %s", v.at.s)
	}
	var out paths
	for _, o := range s.eval(rhs, v.typ) {
		q := o.s
		old := q.vars.get(v)
		if o.v.from == v {
			at.fail("pointer self-assignment is unsupported")
		}
		q.dropOwner(at, v, old)
		q.bind(at, v, o.v, false)
		out = out.add(q)
	}
	return out
}

func (s *proofState) assignResults(stmt *statement, p view) paths {
	var out paths
	for _, o := range s.eval(stmt.y, proofType{}) {
		o.s.updateNumber(stmt, p, o.v.integer(stmt.at))
		out = out.add(o.s)
	}
	return out
}

func (s *proofState) updateNumber(stmt *statement, p view, n number) {
	if stmt.op != "=" {
		op := strings.TrimSuffix(stmt.op, "=")
		if op == "++" {
			op = "+"
		} else if op == "--" {
			op = "-"
		}
		n = s.arithmetic(stmt.at, op, s.load(stmt.at, p), n)
	}
	s.store(stmt.at, p, n)
}
