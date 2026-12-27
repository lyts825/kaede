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
	return !uses.set[args[pos].args[0].v]
}

// Check actual arguments before entering the callee. Scalar arguments get
// independent stack cells. References and pointer parameters retain the
// caller's region, extent and loan chain. No pointer effect is guessed from
// the name of a function or from the const qualifier of its result.
func (s *proofState) runCall(e *expression) []outcome {
	f := e.callee
	decl := s.c.stack[len(s.c.stack)-1].unit.funcs[e.at.s]
	args := make([]value, len(e.args))
	for i, arg := range e.args {
		want := f.params[i].typ
		if arg.effects && len(e.args) > 1 && !independentMove(e.args, i) {
			arg.at.fail("请将嵌套调用拆开，避免实参求值顺序影响借用")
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
			for _, o := range vals {
				out = append(out, s.c.invoke(o.s, f, e.at, []value{o.v})...)
			}
			return out
		}
		if len(vals) != 1 || vals[0].s != s {
			arg.at.fail("请先将多路径实参保存到局部变量")
		}
		args[i] = vals[0].v
	}
	return s.c.invoke(s, f, e.at, args)
}

func (c *checker) invoke(s *proofState, f *procedure, at token, args []value) []outcome {
	if len(c.stack) >= 64 {
		at.fail("调用深度超过 64 层")
	}
	c.charge(f.at, 1+len(s.vars))
	if c.jitUses != nil {
		// Definitions can be shared by subsequent REPL inputs. Lifetime
		// evidence belongs to this invocation, never to the template.
		if len(c.stack) != 0 {
			c.jitUses[f] = true
		}
	} else {
		f.checked = true
	}
	caller := c.file
	if len(c.stack) > 0 {
		c.trace = append(c.trace, at)
	}
	c.file = f.unit.name
	c.stack = append(c.stack, f)
	for i, v := range f.params {
		arg := args[i]
		if v.typ.mode == numberForm {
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
	var out []outcome
	for _, q := range s.execute(f.body) {
		if q.flow != "return" {
			if f.at.s == "main" {
				q.result = numeric(num(0))
			} else if f.result.mode == voidForm {
				q.result = value{typ: f.result}
			} else {
				f.at.fail("函数 %s 并非所有路径都返回值", f.at.s)
			}
		}
		r := q.result
		if r.ref.obj != nil {
			q.object(f.at, r.ref)
		}
		q.flow, q.result = "", value{}
		q.exitAt = token{}
		out = append(out, outcome{q, r})
	}
	c.stack = c.stack[:len(c.stack)-1]
	if len(c.stack) > 0 {
		c.trace = c.trace[:len(c.trace)-1]
	}
	c.file = caller
	return out
}

func (s *proofState) returned(stmt *statement) paths {
	t := s.c.stack[len(s.c.stack)-1].result
	if stmt.x == nil {
		if t.mode != voidForm {
			stmt.at.fail("缺少返回值")
		}
		s.result = value{typ: t}
		s.flow = "return"
		s.exitAt = stmt.at
		return paths{s}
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
				stmt.at.unsafe("不能通过返回值移交借用的独占指针")
			}
			if t.mode == referenceForm && p.obj == nil {
				stmt.at.unsafe("不能返回空引用")
			}
			if v.typ.mode == uniqueForm && t.mode != uniqueForm || v.typ.mode != uniqueForm && t.mode == uniqueForm {
				stmt.at.fail("返回值的独占指针类型不一致")
			}
			if t.mode == uniqueForm && t.slice != v.typ.slice {
				stmt.at.fail("返回值的数组类型不一致")
			}
			if p.obj != nil {
				if t.mode == referenceForm && !p.obj.matches(t) {
					stmt.at.unsafe("返回引用的类型转换会产生临时对象")
				}
				if !p.obj.matches(t) || p.ro && !t.readonly {
					stmt.at.unsafe("返回指针的类型或只读约束不一致")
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
				stmt.at.fail("void 函数不能返回值")
			}
		}
		q.result = v
		q.flow = "return"
		q.exitAt = stmt.at
		out = append(out, q)
	}
	return out
}
