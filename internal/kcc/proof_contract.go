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
			at.fail("数组形参的长度必须是正整数")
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
	at.fail("数组形参的长度需要正整数常量或前面声明的 C 整数形参")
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
			idx.at.fail("独占指针的下标访问需要数组")
		}
	default:
		idx.at.fail("切片需要数组或指针")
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
			arg.at.unsafe("传入临时数组会丢失堆对象的所有权，请先保存分配结果")
		}
		if p.obj == nil {
			arg.at.unsafe("%s 的数组形参不能接收空指针", f.at.s)
		}
		if !q.less(num(0), n, true) {
			arg.at.unsafe("%s 的数组形参长度必须为正数", f.at.s)
		}
		if !q.less(n, p.extent(q.object(arg.at, p)), false) {
			arg.at.unsafe("传给 %s 的数组容量不足或无法证明足够，请先检查长度", f.at.s)
		}
		p.limit, p.limited = n, true
		v.ref, v.owns, v.canFree = p, false, false
		vals[i].v = v
	}
	return vals
}
