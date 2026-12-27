package kcc

import "kaede/internal/kcc/jitir"

func temporaryOwner(e *expression) bool {
	return e.op == "make_unique" || e.op == "make_unique_for_overwrite" ||
		e.op == "call" && e.callee.result.mode == uniqueForm
}

func (l *regionCompiler) number(e *expression) int {
	return l.read(e.at, l.expr(e, proofType{}))
}

func (l *regionCompiler) truth(e *expression) int {
	v := l.expr(e, proofType{})
	if v.ptr {
		return l.present(v)
	}
	return l.read(e.at, v)
}

func (l *regionCompiler) present(v jitPlace) int {
	if v.size == jitHeap {
		return l.binary(opNE, v.base, l.literal(u64, 0))
	}
	if v.size == 0 {
		return l.literal(i32, 0)
	}
	return l.literal(i32, 1)
}

func (l *regionCompiler) argument(e *expression, t proofType) jitPlace {
	p := l.expr(e, t)
	switch t.mode {
	case pointerForm, uniqueForm:
		if !p.ptr {
			if e.op != "literal" || e.literal != 0 {
				e.at.fail("不能把整数转换为脚本地址")
			}
			return jitPlace{k: t.k, ptr: true}
		}
		// std::move itself is a cast. Only a consuming initialization,
		// assignment, argument or return transfers the source descriptor.
		if t.mode == uniqueForm && !t.ownerRef && e.op == "move" {
			l.rebind(e.args[0].v, e.at, jitPlace{ptr: true, k: t.k})
		}
	case referenceForm:
		if p.ptr || p.size == 0 {
			e.at.fail("引用需要整数左值")
		}
	}
	// A borrow can outlive the expression that selected its element.
	// Freeze the index here, not on every immediate load or store.
	if t.mode != numberForm && p.index != 0 {
		x := p.index - 1
		// Even a fresh literal can be consumed by a later constant fold.
		tmp := l.allocate(u64)
		l.emit(inst{op: opMov, dst: tmp, x: x})
		p.index = tmp + 1
	}
	return p
}

func (l *regionCompiler) expr(e *expression, want proofType) jitPlace {
	at := e.at
	l.current = at
	switch e.op {
	case "name":
		v, ok := l.vars[e.v]
		if !ok {
			at.fail("变量 %s 不在当前调用范围内", at.s)
		}
		return v
	case "literal":
		v := l.scalarSlot(l.literal(e.typ.k, e.literal))
		v.logical = e.typ.logical
		return v
	case "null":
		return jitPlace{ptr: true}
	case "cast":
		if e.typ.mode == pointerForm {
			return l.argument(e.x, e.typ)
		}
		if e.typ.mode != numberForm || e.typ.k > u64 {
			at.fail("脚本不支持这种转换")
		}
		n := l.number(e.x)
		if e.typ.logical {
			v := l.scalarSlot(l.binary(opNE, n, l.literal(l.slots[n], 0)))
			v.logical = true
			return v
		}
		return l.scalarSlot(l.convert(n, e.typ.k))
	case "sizeof":
		return l.scalarSlot(l.literal(u64, l.sizeof(e)))
	case "call":
		return l.call(e)
	case "jitCall":
		args := make([]int, len(e.args))
		for i, a := range e.args {
			args[i] = l.number(a)
		}
		dst := l.allocate(e.typ.k)
		l.jitEvent(at, jitir.Instruction{Op: "call", Text: at.s, Args: args, Dst: dst})
		return l.scalarSlot(dst)
	case "jitAbs":
		x := l.number(e.x)
		if l.slots[x].unsigned() {
			at.fail("std::abs 需要有符号整数")
		}
		dst := l.allocate(l.slots[x])
		l.jitEvent(at, jitir.Instruction{Op: "abs", X: x, Dst: dst})
		return l.scalarSlot(dst)
	case "new", "malloc", "realloc", "calloc", "make_unique", "make_unique_for_overwrite":
		return l.alloc(e, want)
	case "move":
		return l.expr(e.args[0], want)
	case "get", "free", "release", "reset":
		return l.method(e)
	case "unary&":
		v := l.expr(e.x, proofType{})
		if v.ptr || v.size == 0 {
			at.fail("不能获取指针变量的地址")
		}
		v.ptr = true
		return v
	case "unary*", "index":
		v := l.expr(e.x, proofType{})
		if !v.ptr {
			at.fail("下标或解引用需要已验证的地址")
		}
		owner := v
		if e.op == "index" {
			v = l.indexAt(at, v, l.number(e.y))
		}
		v.ptr = false
		// Only an immediate value read can use an unnamed owner. Capture
		// the element before destroying the temporary, even inside a loop.
		if owner.size == jitHeap && temporaryOwner(e.x) {
			value := l.scalarSlot(l.read(at, v))
			l.free(at, owner)
			return value
		}
		return v
	case "unary!":
		x := l.truth(e.x)
		v := l.scalarSlot(l.binary(opEQ, x, l.literal(l.slots[x], 0)))
		v.logical = true
		return v
	case "unary+", "unary-", "unary~":
		x := l.number(e.x)
		if e.op == "unary+" {
			return l.scalarSlot(x)
		}
		op := opNeg
		if e.op == "unary~" {
			op = opNot
		}
		k := l.slots[x]
		if l.foldLiteral(x, k, op) {
			return l.scalarSlot(x)
		}
		dst := l.allocate(k)
		l.emit(inst{op: op, dst: dst, x: x})
		l.jitSite(at)
		return l.scalarSlot(dst)
	case "&&", "||":
		op, n := opJz, int64(0)
		if e.op == "||" {
			op, n = opJnz, 1
		}
		x := l.truth(e.x)
		dst := l.allocate(i32)
		l.emit(inst{op: opMov, dst: dst, x: l.literal(i32, n)})
		skip := l.emit(inst{op: op, x: x})
		l.depth++
		y := l.truth(e.y)
		l.depth--
		l.emit(inst{op: opNE, dst: dst, x: y, y: l.literal(l.slots[y], 0)})
		l.patch(skip)
		v := l.scalarSlot(dst)
		v.logical = true
		return v
	case "?:":
		if want.mode != numberForm {
			at.fail("请将条件借用拆成独立分支")
		}
		other := l.emit(inst{op: opJz, x: l.truth(e.x)})
		l.depth++
		a := l.expr(e.y, want)
		x := l.read(e.y.at, a)
		first := l.emit(inst{op: opMov, x: x})
		end := l.emit(inst{op: opJmp})
		l.patch(other)
		b := l.expr(e.z, want)
		y := l.read(e.z.at, b)
		dst := l.allocate(max(l.slots[x], l.slots[y]))
		l.code[first].dst = dst
		l.emit(inst{op: opMov, dst: dst, x: y})
		l.patch(end)
		l.depth--
		v := l.scalarSlot(dst)
		v.logical = a.logical && b.logical
		return v
	}
	op := binaryOperator(e.op)
	if op.prec == 0 {
		at.fail("脚本内存检查不支持操作 %s", e.op)
	}
	a := l.expr(e.x, proofType{})
	b := l.expr(e.y, proofType{})
	if a.ptr || b.ptr {
		switch e.op {
		case "==", "!=":
			test := func(p jitPlace) int {
				if !p.ptr {
					return l.literal(i32, 0)
				}
				return l.present(p)
			}
			v := l.scalarSlot(l.binary(op.op, test(a), test(b)))
			v.logical = true
			return v
		case "+":
			if b.ptr {
				a, b = b, a
			}
			return l.indexAt(at, a, l.read(at, b))
		default:
			at.fail("禁止脚本地址参与整数运算")
		}
	}
	v := l.scalarSlot(l.binaryAt(at, op.op, l.read(at, a), l.read(at, b)))
	v.logical = op.op >= opEQ && op.op <= opGE
	return v
}

func (l *regionCompiler) sizeof(e *expression) int64 {
	t := e.typ
	if e.x != nil {
		t = (&proofState{c: &checker{size: u64}}).typeOf(e.x)
		if t.mode == arrayForm && e.x.v != nil {
			return int64(l.vars[e.x.v].size) * byteWidth(t.k)
		}
	}
	if t.mode == pointerForm {
		return 8
	}
	return byteWidth(t.k)
}

func (l *regionCompiler) indexAt(at token, p jitPlace, x int) jitPlace {
	if i, ok := l.literalAt(x); ok && i == 0 {
		return p
	}
	if i, ok := l.literalAt(x); ok && p.size > 0 && p.index == 0 && i >= 0 && i < int64(p.size) {
		p.base += int(i)
		p.size -= int(i)
		return p
	}
	if p.index != 0 {
		// The proof checked both offsets against the remaining extent.
		// Their sum is measured from the descriptor's original base and
		// still passes the native unsigned bounds guard before use.
		x = l.binaryAt(at, opAdd, l.convert(p.index-1, u64), l.convert(x, u64))
	}
	p.index = x + 1
	return p
}

func (l *regionCompiler) literalAt(x int) (int64, bool) {
	if n := len(l.code); n > 0 {
		i := l.code[n-1]
		if i.op == opConst && i.dst == x {
			return i.value, true
		}
	}
	if v, ok := l.constants[x]; ok {
		return v.value, true
	}
	return 0, false
}

func (l *regionCompiler) indexSlot(p jitPlace) int {
	if p.index == 0 {
		return l.literal(u64, 0)
	}
	return p.index - 1
}

func (l *regionCompiler) read(at token, p jitPlace) int {
	if p.ptr || p.size == 0 {
		at.fail("不能将地址或空值作为整数读取")
	}
	if p.size > 0 && p.index == 0 {
		return p.base
	}
	dst := l.allocate(p.k)
	l.jitEvent(at, jitir.Instruction{Op: "readIndex", Dst: dst, X: l.indexSlot(p), Y: p.base, Bits: uint64(max(p.size, 0))})
	return dst
}

func (l *regionCompiler) write(at token, p jitPlace, x int) {
	if p.ptr || p.size == 0 {
		at.fail("需要可写整数地址")
	}
	if p.size > 0 && p.index == 0 {
		l.emit(inst{op: opMov, dst: p.base, x: x})
		return
	}
	x = l.convert(x, p.k)
	l.jitEvent(at, jitir.Instruction{Op: "writeIndex", Dst: p.base, X: l.indexSlot(p), Y: x, Bits: uint64(max(p.size, 0))})
}
