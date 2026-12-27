package kcc

import "strings"

func (s *proofState) execute(stmt *statement) paths {
	if stmt == nil || s.flow != "" {
		return paths{s}
	}
	s.c.charge(stmt.at, 1+len(s.vars))
	s.retire(stmt.live)
	switch stmt.op {
	case ";":
		return paths{s}
	case "block":
		states := paths{s}
		for _, child := range stmt.list {
			if len(states) == 1 {
				states = states[0].execute(child)
				if len(states) > 1024 {
					child.at.fail("分支路径超过 1024 条，请拆分函数")
				}
				continue
			}
			var next paths
			for _, q := range states {
				next = append(next, q.execute(child)...)
				if len(next) > 1024 {
					child.at.fail("分支路径超过 1024 条，请拆分函数")
				}
			}
			states = next
		}
		for _, q := range states {
			if q.flow == "" {
				q.retire(stmt.exit)
			} else if q.flow == "return" {
				q.retire(nil)
			}
			q.leave(stmt)
		}
		return states
	case "if":
		yes, no := s.condition(stmt.x)
		var out paths
		for _, q := range yes {
			out = append(out, q.execute(stmt.body)...)
		}
		for _, q := range no {
			out = append(out, q.execute(stmt.other)...)
		}
		return out
	case "for", "while":
		return s.loopProof(stmt)
	case "break", "continue":
		s.flow = stmt.op
		s.exitAt = stmt.at
		return paths{s}
	case "return":
		return s.returned(stmt)
	case "decl":
		return s.declareLocal(stmt)
	case "delete", "delete[]":
		family := "new"
		if stmt.op == "delete[]" {
			family = "new[]"
		}
		s.release(stmt.at, s.plain(stmt.x), family)
		return paths{s}
	case "eval", "print", "endl", "echo":
		if stmt.x == nil {
			return paths{s}
		}
		var out paths
		for _, o := range s.eval(stmt.x, proofType{}) {
			if o.v.owns && o.v.from == nil {
				stmt.at.unsafe("忽略了需要释放的堆对象，返回值没有所有者")
			}
			if o.v.ref.obj != nil {
				o.s.object(stmt.at, o.v.ref)
			}
			out = append(out, o.s)
		}
		return out
	default:
		return s.assign(stmt)
	}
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
			e.at.fail("单个对象的初始值过多")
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
				v.at.fail("只读整数必须初始化")
			}
			return paths{s}
		}
		p.ro = false
		var out paths
		for _, o := range s.eval(e, t) {
			o.s.store(v.at, p, o.v.integer(e.at))
			out = append(out, o.s)
		}
		return out
	}
	if e == nil {
		if t.mode == referenceForm || t.mode == pointerForm && t.fixed {
			v.at.fail("引用或常量指针必须初始化")
		}
		s.mutableVars()[v] = cell{ready: t.mode == uniqueForm}
		return paths{s}
	}
	var out paths
	for _, o := range s.eval(e, t) {
		o.s.bind(v.at, v, o.v, false)
		out = append(out, o.s)
	}
	return out
}

func (s *proofState) declareArray(stmt *statement) paths {
	v, e := stmt.v, stmt.x
	if e != nil && e.op != "list" {
		e.at.fail("数组需要花括号初始化")
	}
	var n number
	if stmt.y != nil {
		n = s.integer(stmt.y)
	} else if e != nil {
		n = num(int64(len(e.args)))
	} else {
		v.at.fail("数组缺少长度")
	}
	if !s.less(num(0), n, true) || !s.less(n, num(4096), false) {
		v.at.fail("栈数组长度必须可证明在 1 到 4096 之间")
	}
	if _, ok := s.exact(n); !ok && (v.fn.unit.cpp || e != nil) {
		v.at.fail("动态栈数组仅支持未指定初始值的 C 数组")
	}
	p := s.stackCell(v, n, false)
	if e != nil {
		if !s.less(num(int64(len(e.args))), n, false) {
			e.at.unsafe("数组 %s 初始值过多", v.at.s)
		}
		// No partially initialized array is visible while the expressions
		// are evaluated. Build a fresh table without duplicating snapshots.
		s.mem[p.obj] = s.initialElements(e.at, n, constantNumber(v.typ.k, 0), e.args)
	}
	return paths{s}
}

// Track omitted values as well as explicit initializers for small buffers.
// Never allocate a table proportional to a user-controlled heap size.
func (s *proofState) initialElements(at token, length, fill number, args []*expression) contents {
	count := len(args)
	if n, ok := s.exact(length); ok && n >= int64(count) && n <= 128 {
		count = int(n)
	}
	s.c.charge(at, count)
	m := contents{length: length, all: true, entries: make([]element, count)}
	for i := range m.entries {
		n := fill
		if i < len(args) {
			n = s.convertNumber(s.integer(args[i]), fill.k)
		}
		m.entries[i] = element{num(int64(i)), n}
	}
	return m
}

func (s *proofState) assign(stmt *statement) paths {
	lhs, rhs := stmt.x, stmt.y
	at := stmt.at
	if v := lhs.v; v != nil && isFixedArray(v.typ.mode) {
		return s.assignFixedArray(stmt, v)
	}
	if v := lhs.v; v != nil && (v.typ.mode == pointerForm || v.typ.mode == uniqueForm || v.typ.mode == spanForm) {
		if stmt.op != "=" {
			at.fail("不支持指针算术")
		}
		if v.typ.ownerRef {
			at.unsafe("不能给借用的独占指针 %s 重新赋值", v.at.s)
		}
		if v.typ.fixed {
			at.unsafe("不能给常量指针或视图 %s 重新赋值", v.at.s)
		}
		var out paths
		for _, o := range s.eval(rhs, v.typ) {
			q := o.s
			old := q.vars[v]
			if o.v.from == v {
				at.fail("不支持指针自赋值")
			}
			q.dropOwner(at, v, old)
			q.bind(at, v, o.v, false)
			out = append(out, q)
		}
		return out
	}
	if rhs != nil && rhs.effects && (lhs.op != "name" || stmt.op != "=") {
		at.fail("请将调用结果先保存为局部变量，再写入内存")
	}
	p := s.place(lhs)
	vals := s.single(numeric(num(1)))
	if rhs != nil {
		vals = s.eval(rhs, proofType{})
	}
	var out paths
	for _, o := range vals {
		q := o.s
		n := o.v.integer(at)
		if stmt.op != "=" {
			op := strings.TrimSuffix(stmt.op, "=")
			if op == "++" {
				op = "+"
			} else if op == "--" {
				op = "-"
			}
			n = q.arithmetic(at, op, q.load(at, p), n)
		}
		q.store(at, p, n)
		out = append(out, q)
	}
	return out
}
