package kcc

// A bound refers to a parameter position, never its spelling. Prototypes and
// definitions in different files are allowed to choose different names.
type arrayBound struct {
	fixed int64
	param int // one based, zero denotes a constant or missing bound
}

func (p *proofParser) parameterBound(f *procedure) arrayBound {
	if p.here().s == "]" {
		return arrayBound{}
	}
	static := !p.cpp && p.accept("static")
	at := p.pop()
	if digit(at.s[0]) {
		_, n := integerLiteral(at, p.msvcC)
		if n <= 0 {
			at.fail("an array parameter's length must be a positive integer")
		}
		if static {
			return arrayBound{fixed: n}
		}
		// An ordinary T a[4] parameter adjusts to T * in both C and C++.
		return arrayBound{}
	}
	if !p.cpp {
		for i, v := range f.params {
			if v.at.s == at.s && v.typ.mode == numberForm && !v.typ.logical {
				return arrayBound{param: i + 1}
			}
		}
	}
	at.fail("an array parameter's length must be a positive integer constant or a preceding C integer parameter")
	return arrayBound{}
}

// An address used to construct an explicitly sized slice can denote a suffix.
// Ordinary &a[i] borrows still cover one element, so neighbouring element
// loans remain independent. Never widen a pointer past its existing view.
func (s *proofState) sliceSource(arg *expression, want proofType) []outcome {
	if arg.op != "unary&" || arg.x.op != "index" {
		return s.eval(arg, want)
	}
	return s.single(s.elementSuffix(arg.x))
}

func (s *proofState) elementSuffix(idx *expression) value {
	base := s.plain(idx.x)
	switch base.typ.mode {
	case arrayForm, pointerForm, vectorForm, vectorRefForm, fixedArrayForm, fixedArrayRefForm, spanForm:
	case uniqueForm:
		if !base.typ.slice {
			idx.at.fail("indexing an owning pointer requires an array")
		}
	default:
		idx.at.fail("slicing requires an array or pointer")
	}
	i := s.integer(idx.y)
	// &v[v.size()] has already evaluated operator[] before the span
	// constructor runs. Even an empty destination cannot make that valid.
	s.elementAt(idx.at, base.ref, i)
	p := s.suffix(idx.at, base.ref, i)
	return value{typ: p.pointerType(), ref: p}
}

// C's [static n] requires a non-null argument with capacity for at least n
// elements even if the function only reads the first one. Within the checked
// subset, a named VLA bound also limits the callee's loan to that many cells.
// A pointer passed this way never transfers the right to deallocate the array.
func (s *proofState) arrayArgument(arg *expression, want proofType, bound arrayBound, f *procedure, args []value) []outcome {
	n := number{k: s.c.size, off: bound.fixed}
	if bound.param != 0 {
		i := bound.param - 1
		n = s.typedNumber(args[i].integer(arg.at), f.params[i].typ)
		// Reuse the converted value, including any narrowing at the ABI.
		args[i] = numeric(n)
	}
	vals := s.sliceSource(arg, want)
	for i, o := range vals {
		q, v := o.s, o.v
		p := v.address(arg.at)
		if v.owns && v.from == nil {
			arg.at.unsafe("passing a temporary array loses ownership of the heap object. Save the allocation result first")
		}
		if p.obj == nil {
			arg.at.unsafe("the array parameter of %s cannot accept a null pointer", f.at.s)
		}
		if !q.less(num(0), n, true) {
			arg.at.unsafe("the array parameter of %s must have a positive length", f.at.s)
		}
		if !q.less(n, p.extent(q.object(arg.at, p)), false) {
			arg.at.unsafe("the array passed to %s has insufficient capacity or cannot be proven large enough. Check the length first", f.at.s)
		}
		p.limit, p.limited = n, true
		v.ref, v.owns, v.canFree = p, false, false
		vals[i].v = v
	}
	return vals
}
