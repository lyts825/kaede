package kcc

// Moving an owner alongside other arguments is independent of evaluation
// order only when none of them refers to the source binding. Ordinary loan
// checks still apply if a different binding aliases the same allocation.
func independentMove(args []*expression, pos int) bool {
	if args[pos].op != "move" {
		return false
	}
	var uses liveEdit
	for i, e := range args {
		if i != pos {
			uses.uses(e)
		}
	}
	return !uses.set.has(args[pos].args[0].v)
}

// Binding copies the arguments into the proof state. Keep only the
// caller's context while checking the body, not the argument scratch
// space of every earlier call in the chain.
type proofCall struct {
	state *proofState
	fn    *procedure
	site  *expression
	file  string
	outer *jitBounds
}

func (s *proofState) runCall(e *expression) []outcome {
	call, paths := s.prepareCall(e)
	if call.state == nil {
		return paths // Each alternative already ran with its own bindings.
	}
	return call.run()
}

// Check actual arguments before entering the callee. Scalar arguments get
// independent stack cells. References and pointer parameters retain the
// caller's region, extent and loan chain. No pointer effect is guessed from
// the name of a function or from the const qualifier of its result.
func (s *proofState) prepareCall(e *expression) (proofCall, []outcome) {
	f := e.callee
	decl := s.c.stack[len(s.c.stack)-1].unit.funcs[e.at.s]
	var local [3]value
	args := local[:]
	if len(e.args) > len(local) {
		args = make([]value, len(e.args))
	}
	args = args[:len(e.args)]
	for i, arg := range e.args {
		want := f.params[i].typ
		if arg.effects && len(e.args) > 1 && !independentMove(e.args, i) {
			arg.at.fail("split nested calls so argument evaluation order cannot affect borrowing")
		}
		if want.output != noOutput {
			args[i] = s.outputArgument(f.params[i], e.args, i)
			continue
		}
		bound := f.params[i].bound
		if bound == (arrayBound{}) && decl != nil {
			bound = decl.params[i].bound
		}
		var vals []outcome
		if bound != (arrayBound{}) {
			vals = s.arrayArgument(arg, want, bound, f, args)
		} else {
			var direct outcome
			direct, vals = s.evaluate(arg, want)
			if direct.s != nil {
				args[i] = direct.v
				continue
			}
		}
		if len(e.args) == 1 && (len(vals) != 1 || vals[0].s != s) {
			var out []outcome
			for j := range vals {
				o := &vals[j]
				out = append(out, s.c.invoke(o.s, f, e, []value{o.v})...)
			}
			return proofCall{}, out
		}
		if len(vals) != 1 || vals[0].s != s {
			arg.at.fail("save arguments with multiple possible paths to local variables first")
		}
		args[i] = vals[0].v
	}
	return s.c.bindCall(s, f, e, args), nil
}

func (c *checker) invoke(s *proofState, f *procedure, call *expression, args []value) []outcome {
	return c.bindCall(s, f, call, args).run()
}

func (c *checker) bindCall(s *proofState, f *procedure, call *expression, args []value) proofCall {
	if len(c.stack) >= 64 {
		call.at.fail("call depth exceeds 64 levels")
	}
	c.charge(f.at, 1+len(s.vars.items))
	if c.jitUses != nil {
		// Definitions can be shared by subsequent REPL inputs. Lifetime
		// evidence belongs to this invocation, never to the template.
		if len(c.stack) != 0 {
			c.jitUses[f] = true
		}
	} else {
		f.checked = true
	}
	bound := proofCall{s, f, call, c.file, c.jitHere}
	if call != nil {
		c.trace = append(c.trace, call)
		c.jitHere = nil
	}
	c.file = f.unit.name
	c.stack = append(c.stack, f)
	if len(f.params) != 0 {
		c.bindParameters(s, f, args)
	}
	return bound
}

func (b proofCall) run() []outcome {
	c := b.state.c
	states := b.state.execute(b.fn.body)
	out := callResults(b.fn, states, b.site)
	c.stack = c.stack[:len(c.stack)-1]
	if b.site != nil {
		c.trace = c.trace[:len(c.trace)-1]
		c.jitHere = b.outer
	}
	c.file = b.file
	return out
}

func (c *checker) bindParameters(s *proofState, f *procedure, args []value) {
	for i, v := range f.params {
		arg := args[i]
		if v.typ.output != noOutput {
			s.moveOutput(v, arg.from)
		} else if v.typ.mode == numberForm {
			p := s.stackCell(v, num(1), false)
			p.ro = false
			s.store(v.at, p, arg.integer(v.at))
			if c.jitUses != nil && len(c.stack) > 1 {
				p.obj.parameter = v
			}
		} else {
			s.bind(v.at, v, arg, true)
		}
	}
}

func callResults(f *procedure, states paths, call *expression) []outcome {
	// A root must check every return path, but has no caller to receive
	// the values. Keep the results only for actual inlined calls.
	var out []outcome
	if call != nil {
		out = make([]outcome, len(states))
	}
	for i, q := range states {
		if q.flow != "return" {
			if f.at.s == "main" {
				q.result = numeric(num(0))
			} else if f.result.mode == voidForm {
				q.result = value{typ: f.result}
			} else {
				f.at.fail("function %s does not return a value on every path", f.at.s)
			}
		}
		r := q.result
		if r.ref.obj != nil {
			q.object(f.at, r.ref)
		}
		if f.hasOutputs {
			q.returnOutputs(f, call)
		}
		q.flow, q.result = "", value{}
		q.exitAt = token{}
		if call != nil {
			out[i] = outcome{q, r}
		}
	}
	return out
}

func (s *proofState) returned(stmt *statement) paths {
	t := s.c.stack[len(s.c.stack)-1].result
	if stmt.x == nil {
		if t.mode != voidForm {
			stmt.at.fail("missing return value")
		}
		s.result = value{typ: t}
		s.flow = "return"
		s.exitAt = stmt.at
		return s.path()
	}
	var out paths
	for _, o := range s.eval(stmt.x, t) {
		q, v := o.s, o.v
		switch t.mode {
		case vectorForm, vectorRefForm, fixedArrayForm, fixedArrayRefForm, spanForm:
			v = q.returnContainer(stmt.at, t, v)
		case numberForm:
			v = numeric(q.typedNumber(v.integer(stmt.at), t))
		case pointerForm, referenceForm, uniqueForm:
			p := v.address(stmt.at)
			if t.mode == uniqueForm && v.typ.ownerRef {
				stmt.at.unsafe("cannot transfer a borrowed owning pointer through a return value")
			}
			if t.mode == referenceForm && p.obj == nil {
				stmt.at.unsafe("cannot return a null reference")
			}
			if v.typ.mode == uniqueForm && t.mode != uniqueForm || v.typ.mode != uniqueForm && t.mode == uniqueForm {
				stmt.at.fail("inconsistent owning pointer types in return values")
			}
			if t.mode == uniqueForm && t.slice != v.typ.slice {
				stmt.at.fail("inconsistent array types in return values")
			}
			if p.obj != nil {
				if t.mode == referenceForm && !p.obj.matches(t) {
					stmt.at.unsafe("converting the returned reference would create a temporary object")
				}
				if !p.obj.matches(t) || p.ro && !t.readonly {
					stmt.at.unsafe("inconsistent pointer types or read-only qualifiers in return values")
				}
				q.access(stmt.at, p, !t.readonly)
				if v.owns {
					// Returning a named local unique_ptr is an implicit move.
					if t.mode == uniqueForm {
						v.transfer = true
					}
					q.take(stmt.at, v)
				}
				p.ro = t.readonly
			}
			// A returned borrow conveys no right to deallocate the argument.
			v = value{typ: t, ref: p, owns: v.owns, canFree: v.owns}
		case voidForm:
			if v.typ.mode != voidForm {
				stmt.at.fail("a void function cannot return a value")
			}
		}
		q.result = v
		q.flow = "return"
		q.exitAt = stmt.at
		out = out.add(q)
	}
	return out
}
