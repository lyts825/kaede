package kcc

import (
	"strings"

	"kaede/internal/kcc/jitir"
)

// A checked address is either a fixed range of value slots or an opaque
// allocation descriptor. It never denotes a host pointer. Index is zero
// at the beginning of the range, otherwise the saved index slot plus one.
type jitPlace struct {
	base, size, index int
	k                 kind
	ptr, logical      bool
}

const jitHeap = -1

type regionCompiler struct {
	parser
	vars        map[*variable]jitPlace
	writes      map[*variable]bool
	owners      []*variable
	level       map[*variable]int
	depth, work int
	callDepth   int
	frame       *jitFrame
	loop        *jitLoop
}

type jitFrame struct {
	f        *procedure
	root     bool
	cleanup  int
	result   jitPlace
	returned bool
	exits    []int
}

type jitLoop struct {
	cleanup           int
	breaks, continues []int
}

func (l *regionCompiler) scalarSlot(slot int) jitPlace {
	return jitPlace{base: slot, size: 1, k: l.slots[slot]}
}

func (l *regionCompiler) root(f *procedure, b *jitir.Body) {
	j := l.jit
	l.slots = make([]kind, j.BaseSlots, j.BaseSlots+min(128, f.unit.tokens))
	l.code = make([]inst, 0, min(128, f.unit.tokens/2+1))
	l.frame = &jitFrame{f: f, root: true}
	for _, v := range f.params {
		if j.Block {
			g, ok := j.Global(v.at.s)
			if !ok || g.Slot < 0 || g.Slot >= j.BaseSlots {
				v.at.fail("会话变量无效")
			}
			l.slots[g.Slot] = v.typ.k
			l.vars[v] = l.scalarSlot(g.Slot)
		} else {
			l.vars[v] = l.scalarSlot(l.allocate(v.typ.k))
		}
	}
	l.statement(f.body)
	if j.Block {
		for _, v := range f.body.vars {
			if v.typ.mode != numberForm || v.typ.logical {
				v.at.fail("会话不能保留地址或数组，请将 %s 放入函数或代码块", v.at.s)
			}
			b.Globals = append(b.Globals, jitir.Local{
				Name: v.at.s, Slot: l.vars[v].base, Type: jitir.Type(v.typ.k),
				Constant: v.typ.readonly, NativeLong: v.typ.nativeLong,
			})
		}
	}
}

func (l *regionCompiler) bind(v *variable, p jitPlace) {
	l.vars[v] = p
	if v.typ.mode == pointerForm || v.typ.mode == uniqueForm {
		if l.level == nil {
			l.level = make(map[*variable]int)
		}
		l.level[v] = l.depth
		if v.typ.mode == uniqueForm && !v.typ.ownerRef {
			l.owners = append(l.owners, v)
		}
	}
}

func (l *regionCompiler) rebind(v *variable, at token, p jitPlace) {
	if l.level[v] != l.depth {
		at.fail("请在同一控制流作用域内完成 %s 的所有权移交或重新绑定", v.at.s)
	}
	l.vars[v] = p
}

func (l *regionCompiler) dispose(first int, except jitPlace, at token) {
	for i := len(l.owners) - 1; i >= first; i-- {
		p := l.vars[l.owners[i]]
		if p != except {
			l.free(at, p)
		}
	}
}

func (l *regionCompiler) statement(s *statement) {
	if s == nil {
		return
	}
	l.work++
	if l.work > 32768 || len(l.slots) > 32768 {
		s.at.fail("展开借用函数后超出 JIT 编译上限")
	}
	l.current = s.at
	switch s.op {
	case ";":
	case "block":
		n := len(l.owners)
		for _, x := range s.list {
			l.statement(x)
		}
		l.dispose(n, jitPlace{}, s.end)
		l.owners = l.owners[:n]
	case "decl":
		l.local(s)
	case "if":
		pc := l.emit(inst{op: opJz, x: l.truth(s.x)})
		l.depth++
		l.statement(s.body)
		if s.other != nil {
			end := l.emit(inst{op: opJmp})
			l.patch(pc)
			l.statement(s.other)
			pc = end
		}
		l.patch(pc)
		l.depth--
	case "for", "while":
		loop, outer := &jitLoop{cleanup: len(l.owners)}, l.loop
		l.loop = loop
		l.depth++
		start, guard := len(l.code), -1
		if s.x != nil {
			guard = l.emit(inst{op: opJz, x: l.truth(s.x), value: 1})
		}
		l.statement(s.body)
		for _, pc := range loop.continues {
			l.patch(pc)
		}
		l.statement(s.step)
		l.emit(inst{op: opJmp, to: start})
		if guard >= 0 {
			l.patch(guard)
		}
		for _, pc := range loop.breaks {
			l.patch(pc)
		}
		l.depth--
		l.loop = outer
	case "break", "continue":
		l.dispose(l.loop.cleanup, jitPlace{}, s.at)
		pc := l.emit(inst{op: opJmp})
		if s.op == "break" {
			l.loop.breaks = append(l.loop.breaks, pc)
		} else {
			l.loop.continues = append(l.loop.continues, pc)
		}
	case "return":
		l.returnValue(s)
	case "delete", "delete[]":
		l.free(s.at, l.expr(s.x, proofType{}))
	case "eval":
		l.expr(s.x, proofType{})
	case "print", "endl", "echo":
		i := jitir.Instruction{Op: s.op, X: -1}
		if s.x == nil {
			i.Text = s.at.s
		} else {
			v := l.expr(s.x, proofType{})
			if v.size == 0 && !v.ptr && s.op == "echo" {
				return
			}
			i.X = l.read(s.x.at, v)
			if s.op == "echo" && v.logical {
				i.Op = "echoBool"
			}
		}
		l.jitEvent(s.at, i)
	default:
		l.assign(s)
	}
}

func (l *regionCompiler) local(s *statement) {
	v, e := s.v, s.x
	t := v.typ
	jitSignature(t, v.at)
	if t.mode == arrayForm {
		n := 0
		if s.y != nil {
			n = l.fixedSize(s.y)
		} else if e != nil {
			n = len(e.args)
		}
		if n < 1 || n > 4096 {
			v.at.fail("栈数组需要长度为 1 到 4096 的常量")
		}
		p := l.reserve(v.at, t.k, n)
		l.vars[v] = p
		if e != nil {
			l.initialize(v.at, p, e.args)
		}
		return
	}
	if e != nil && e.op == "list" {
		if len(e.args) > 1 {
			e.at.fail("标量只能有一个初始值")
		}
		if len(e.args) == 0 {
			e = &expression{at: e.at, op: "literal", typ: proofType{k: i32}}
		} else {
			e = e.args[0]
		}
	}
	if t.mode == numberForm {
		var x int
		if e != nil {
			x = l.number(e)
		} else if l.jit.Block && l.frame.root {
			for _, g := range l.frame.f.body.vars {
				if g == v {
					v.at.fail("会话整数 %s 需要初始值", v.at.s)
				}
			}
		}
		dst := l.allocate(t.k)
		l.vars[v] = l.scalarSlot(dst)
		if e != nil {
			l.constant(v, dst, x)
			l.emit(inst{op: opMov, dst: dst, x: x})
		}
		return
	}
	p := jitPlace{ptr: true, k: t.k}
	if e != nil {
		p = l.argument(e, t)
	}
	l.bind(v, p)
}

func (l *regionCompiler) constant(v *variable, dst, x int) {
	if !v.typ.readonly || len(l.code) == 0 {
		return
	}
	i := l.code[len(l.code)-1]
	if i.op == opConst && i.dst == x {
		if l.constants == nil {
			l.constants = make(map[int]constantValue)
		}
		l.constants[dst] = constantValue{literalValue(v.typ.k, i.value), i.x == foldedExpression}
	}
}

func (l *regionCompiler) assign(s *statement) {
	at := s.at
	if v := s.x.v; v != nil && (v.typ.mode == pointerForm || v.typ.mode == uniqueForm) {
		p := l.argument(s.y, v.typ)
		if v.typ.mode == uniqueForm {
			l.free(at, l.vars[v])
		}
		l.rebind(v, at, p)
		return
	}
	p := l.expr(s.x, proofType{})
	if p.ptr || p.size == 0 {
		at.fail("需要可写整数")
	}
	x := 0
	if s.op != "=" {
		x = l.read(at, p)
	}
	var y int
	op := strings.TrimSuffix(s.op, "=")
	if s.y == nil {
		op = op[:1]
		y = l.literal(i32, 1)
	} else {
		y = l.number(s.y)
	}
	if s.op != "=" {
		y = l.binaryAt(at, binaryOperator(op).op, x, y)
	}
	l.write(at, p, y)
}

func (l *regionCompiler) returnValue(s *statement) {
	a := l.frame
	t := a.f.result
	if l.jit.Block && a.root {
		s.at.fail("return 只能用于函数内")
	}
	var out jitPlace
	if s.x != nil {
		out = l.argument(s.x, t)
	}
	if t.mode == numberForm {
		x := l.read(s.at, out)
		if a.root {
			l.dispose(0, jitPlace{}, s.at)
			l.emit(inst{op: opRet, x: l.convert(x, t.k)})
			return
		}
		l.write(s.at, a.result, x)
	} else if t.mode != voidForm {
		if a.returned && a.result != out {
			s.at.fail("返回借用必须指向同一个对象和下标")
		}
		a.result = out
	}
	a.returned = true
	l.dispose(a.cleanup, out, s.at)
	a.exits = append(a.exits, l.emit(inst{op: opJmp}))
}

// A read-only scalar argument can share an existing local only when no
// address passed to the callee can modify that local. A literal temporary
// is never shared: the folder may consume it at its first use.
func (l *regionCompiler) shareInput(e *expression, args []jitPlace, i int) bool {
	v, arg := e.callee.params[i], e.args[i]
	if l.writes[v] || arg.op != "name" || arg.v.typ.mode != numberForm || args[i].k != v.typ.k {
		return false
	}
	slot := args[i].base
	for j, a := range args {
		if e.callee.params[j].typ.mode != numberForm && a.size > 0 && a.base <= slot && slot < a.base+a.size {
			return false
		}
	}
	return true
}

func (l *regionCompiler) call(e *expression) jitPlace {
	if l.callDepth >= 63 {
		e.at.fail("调用深度超过 64 层")
	}
	l.callDepth++
	f := e.callee
	frame := &jitFrame{f: f, cleanup: len(l.owners)}
	args := make([]jitPlace, len(f.params))
	for i, v := range f.params {
		args[i] = l.argument(e.args[i], v.typ)
	}
	for i, v := range f.params {
		arg := args[i]
		if v.typ.mode == numberForm && !l.shareInput(e, args, i) {
			x := l.read(e.at, arg)
			arg = l.scalarSlot(l.allocate(v.typ.k))
			l.write(e.at, arg, x)
		}
		l.bind(v, arg)
	}
	if f.result.mode == numberForm {
		frame.result = l.scalarSlot(l.allocate(f.result.k))
	}
	parent, loop := l.frame, l.loop
	l.frame, l.loop = frame, nil
	l.statement(f.body)
	l.dispose(frame.cleanup, frame.result, e.at)
	l.owners = l.owners[:frame.cleanup]
	for _, pc := range frame.exits {
		l.patch(pc)
	}
	l.frame, l.loop = parent, loop
	l.callDepth--
	if f.result.mode != voidForm && !frame.returned {
		e.at.fail("缺少可验证的返回值")
	}
	return frame.result
}
