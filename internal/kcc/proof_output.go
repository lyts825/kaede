package kcc

// A checked output is an exclusive borrow of a named pointer binding. It is
// not a general pointer-to-pointer: no indexing, arithmetic or storage of the
// binding's address is permitted. Only the pointee can escape the call.
type outputMode uint8

const (
	noOutput        outputMode = iota
	outputAddress              // T **out, written through *out
	outputReference            // T *&out, written through out
)

func (p *proofParser) pointerOutput(t proofType) outputMode {
	if t.mode != pointerForm || t.fixed {
		return noOutput
	}
	if p.accept("*") {
		p.accept("const")
		return outputAddress
	}
	if p.cpp && p.accept("&") {
		return outputReference
	}
	return noOutput
}

func (s *proofState) outputArgument(param *variable, args []*expression, i int) value {
	arg := args[i]
	var actual *variable
	switch {
	case param.output == outputReference && arg.op == "name":
		actual = arg.v
	case param.output == outputAddress && arg.op == "unary&" && arg.x.op == "name":
		actual = arg.x.v
	case param.output == outputAddress && arg.op == "slot":
		actual = arg.v
	}
	if actual == nil || actual.typ.mode != pointerForm || actual.typ.fixed {
		arg.at.fail("输出参数 %s 必须独占一个可写的具名指针变量", param.at.s)
	}
	a, b := actual.typ, param.typ
	if a.k != b.k || a.nativeLong != b.nativeLong || a.readonly != b.readonly {
		arg.at.fail("输出参数 %s 与指针 %s 的元素类型或只读约束不一致", param.at.s, actual.at.s)
	}
	if _, ok := s.vars[actual]; !ok {
		arg.at.unsafe("不能在指针 %s 自身的初始化表达式中改写它", actual.at.s)
	}
	// Evaluate ordinary arguments in their usual order, but never rely on
	// their using an earlier or later version of this same binding.
	others := make(liveSet)
	for pos, e := range args {
		if pos != i {
			addUses(others, e)
		}
	}
	if others[actual] {
		arg.at.unsafe("输出参数 %s 与另一实参对 %s 的访问冲突", param.at.s, actual.at.s)
	}
	return value{typ: a, from: actual}
}

// Temporarily rename the caller's cell. All path forks keep their own copy
// of its readiness, allocation identity, ownership, active loan and extent.
// The allocation itself stays shared with existing aliases.
func (s *proofState) moveOutput(dst, src *variable) {
	b := s.vars[src]
	delete(s.vars, src)
	s.vars[dst] = b
}

func (s *proofState) returnOutput(param, caller *variable) {
	b := s.vars[param]
	if b.ready && !b.moved && b.ref.obj != nil {
		at := s.exitAt
		if at.s == "" {
			at = param.at
		}
		// Local storage has ended. An output must not retain a dead stack
		// address, a borrowed unique_ptr after destruction, or a freed buffer.
		s.object(at, b.ref)
	}
	s.moveOutput(caller, param)
}

// Passing a binding address is mandatory. Its *contents* can still be null
// or uninitialized, and must be checked separately on every path.
func outputCondition(e *expression) (known, truth bool) {
	if e.op == "slot" {
		return true, true
	}
	if e.op != "==" && e.op != "!=" {
		return false, false
	}
	x, y := e.x, e.y
	if y.op == "slot" {
		x, y = y, x
	}
	if x.op == "slot" && (y.op == "null" || y.op == "literal" && y.literal == 0) {
		return true, e.op == "!="
	}
	return false, false
}
