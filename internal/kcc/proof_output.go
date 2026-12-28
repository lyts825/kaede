package kcc

// A checked output is an exclusive borrow of a named pointer binding.
// Its address cannot be indexed, offset or stored. Only the pointee can
// escape the call.
type outputMode uint8

const (
	noOutput        outputMode = iota
	outputAddress              // T **out, written through *out
	outputReference            // T *&out, written through out
)

func (p *proofParser) pointerOutput() outputMode {
	if p.accept("*") {
		p.accept("const")
		return outputAddress
	}
	if p.cpp && p.accept("&") {
		return outputReference
	}
	return noOutput
}

// The argument's identity is fixed by its syntax, including when an
// output parameter forwards another output. No argument scratch slice
// needs to stay live while analyzing the callee.
func (mode outputMode) binding(arg *expression) *variable {
	switch {
	case mode == outputReference && arg.op == "name":
		return arg.v
	case mode == outputAddress && arg.op == "unary&" && arg.x.op == "name":
		return arg.x.v
	case mode == outputAddress && arg.op == "slot":
		return arg.v
	}
	return nil
}

func (s *proofState) outputArgument(param *variable, args []*expression, i int) value {
	arg := args[i]
	actual := param.typ.output.binding(arg)
	if actual == nil || actual.typ.mode != pointerForm || actual.typ.fixed {
		arg.at.fail("output parameter %s must have exclusive access to a writable named pointer variable", param.at.s)
	}
	a, b := actual.typ, param.typ
	if a.k != b.k || a.nativeLong != b.nativeLong || a.readonly != b.readonly {
		arg.at.fail("output parameter %s does not match the element type or read-only qualifier of pointer %s", param.at.s, actual.at.s)
	}
	if _, ok := s.vars.lookup(actual); !ok {
		arg.at.unsafe("cannot overwrite pointer %s in its own initializer", actual.at.s)
	}
	// Evaluate ordinary arguments in their usual order, but never rely on
	// their using an earlier or later version of this same binding.
	var others liveEdit
	for pos, e := range args {
		if pos != i {
			others.uses(e)
		}
	}
	if others.set.has(actual) {
		arg.at.unsafe("output parameter %s conflicts with another argument's access to %s", param.at.s, actual.at.s)
	}
	return value{typ: a, from: actual}
}

// Temporarily rename the caller's cell. All path forks keep their own copy
// of its readiness, allocation identity, ownership, active loan and extent.
// The allocation itself stays shared with existing aliases.
func (s *proofState) moveOutput(dst, src *variable) {
	b := s.vars.get(src)
	s.vars.remove(src)
	s.bindCell(dst, b)
}

// Only calls with a visible, checked caller can bind output parameters.
// All automatic objects have left scope by this point. A surviving output
// must not refer to a dead stack cell or a released allocation.
func (s *proofState) returnOutputs(f *procedure, call *expression) {
	for i, param := range f.params {
		if param.typ.output == noOutput {
			continue
		}
		b := s.vars.get(param)
		if b.ready && !b.moved && b.ref.obj != nil {
			at := s.exitAt
			if at.s == "" {
				at = param.at
			}
			s.object(at, b.ref)
		}
		s.moveOutput(param.typ.output.binding(call.args[i]), param)
	}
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
