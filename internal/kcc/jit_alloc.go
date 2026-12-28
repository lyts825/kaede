package kcc

import "kaede/internal/kcc/jitir"

// Fixed, non-escaping allocations can disappear altogether. Larger or
// variable extents get two private slots (arena offset and element count).
// Neither kind of address can be converted to a script integer.
const promotedElements = 64

func (l *regionCompiler) reserve(at token, k kind, n int) jitPlace {
	if n < 1 || n > 32768-len(l.slots) {
		at.fail("array exceeds the JIT frame limit")
	}
	p := jitPlace{base: len(l.slots), size: n, ptr: true, k: k}
	for range n {
		l.allocate(k)
	}
	return p
}

func (l *regionCompiler) fixedSize(e *expression) int {
	if e.op == "literal" {
		return int(e.literal)
	}
	if e.op == "name" {
		if v, ok := l.constants[l.vars.get(e.v).base]; ok {
			return int(v.value)
		}
	}
	return -1
}

func (l *regionCompiler) initialize(at token, p jitPlace, args []*expression) {
	p.ptr = false
	if p.size > 0 && len(args) > p.size {
		at.unsafe("initializer list exceeds the array length")
	}
	for i, a := range args {
		x := l.number(a)
		q := p
		if q.size == jitHeap {
			q.index = l.literal(u64, int64(i)) + 1
			q.fixedIndex = int32(i) + 1
			if q.object != nil {
				q.proof = q.object.epoch // allocateHeap proved len(args) <= count.
			}
		} else {
			q.base += i
		}
		l.write(a.at, q, x)
	}
	// Arena allocations are already cleared by the runtime. Frame slots
	// must be initialized anew each time the allocation site executes.
	if p.size > len(args) {
		zero := l.literal(p.k, 0)
		for i := len(args); i < p.size; i++ {
			l.emit(inst{op: opMov, dst: p.base + i, x: zero})
		}
	}
}

func (l *regionCompiler) alloc(e *expression, t proofType) jitPlace {
	at := e.at
	var count int
	var init *expression
	op, previous := "alloc", 0
	switch e.op {
	case "new", "make_unique", "make_unique_for_overwrite":
		t = e.typ
		jitSignature(t, at)
		length, n := e.x, 1
		init = e.y
		if e.op != "new" {
			if e.op == "make_unique" {
				init = &expression{at: at, op: "list"}
			}
			if t.slice {
				argCount(e, 1)
				length = e.args[0]
			} else if init != nil {
				init.args = e.args
			} else {
				argCount(e, 0)
			}
		}
		if t.slice {
			n = l.fixedSize(length)
		}
		if n > 0 && n <= promotedElements && len(l.slots)+n < 32768 {
			if n == 1 && init != nil && len(init.args) == 1 {
				x := l.number(init.args[0])
				p := l.reserve(at, t.k, 1)
				l.emit(inst{op: opMov, dst: p.base, x: x})
				return p
			}
			p := l.heapPlace(e, l.reserve(at, t.k, n))
			if init != nil {
				l.initialize(at, p, init.args)
			}
			return p
		}
		if !t.slice {
			at.fail("object exceeds the JIT frame limit")
		}
		count = l.number(length)
	default:
		if t.mode != pointerForm || t.k > u64 {
			at.fail("the allocation result must be bound to an integer pointer")
		}
		op = "tryAlloc"
		if e.op == "realloc" {
			argCount(e, 2)
			old := l.argument(e.args[0], t)
			if old.size == jitHeap && old.index == 0 {
				op, previous = "resize", old.base
				// Old borrows cannot inherit proofs across a resize.
				// A failed resize leaves the original allocation live.
				old.retire()
			} else if old.size != 0 {
				at.fail("realloc requires a whole heap object")
			}
		}
		count = l.allocationLength(e, t.k)
	}
	dst := l.allocate(u64)
	l.allocate(u64)
	l.jitEvent(at, jitir.Instruction{Op: op, Dst: dst, X: count, Y: previous})
	p := l.heapPlace(e, jitPlace{base: dst, size: jitHeap, ptr: true, k: t.k})
	if init != nil {
		l.initialize(at, p, init.args)
	}
	return p
}

// Recover the count directly from n * sizeof(T). For previously saved
// byte counts the proof has established exact divisibility and ruled out
// overflow. Use the saved value, even if n has changed since the store.
func (l *regionCompiler) allocationLength(e *expression, k kind) int {
	var count, bytes *expression
	switch e.op {
	case "malloc":
		argCount(e, 1)
		bytes = e.args[0]
	case "calloc":
		argCount(e, 2)
		count, bytes = e.args[0], e.args[1]
	case "realloc":
		argCount(e, 2)
		bytes = e.args[1]
	}
	if count == nil && bytes.op == "*" {
		count, bytes = bytes.x, bytes.y
	}
	if count != nil && count.op == "sizeof" && bytes.op != "sizeof" {
		count, bytes = bytes, count
	}
	if count != nil {
		if bytes.op == "sizeof" && l.sizeof(bytes) == byteWidth(k) {
			return l.number(count)
		}
		if e.op == "calloc" {
			n := l.number(count)
			if bytes.op != "literal" {
				// Its value is known but evaluation can still trap.
				l.number(bytes)
			}
			return n
		}
	} else {
		if bytes.op == "sizeof" {
			return l.literal(u64, l.sizeof(bytes)/byteWidth(k))
		}
		if bytes.op == "literal" && bytes.literal >= 0 && bytes.literal%byteWidth(k) == 0 {
			return l.literal(u64, bytes.literal/byteWidth(k))
		}
	}
	size := l.convert(l.number(e.args[len(e.args)-1]), u64)
	return l.binaryAt(e.at, opDiv, size, l.literal(u64, byteWidth(k)))
}

func (l *regionCompiler) free(at token, p jitPlace) {
	p.retire()
	if p.size == jitHeap {
		if p.index != 0 {
			at.unsafe("cannot free an interior address")
		}
		l.jitEvent(at, jitir.Instruction{Op: "dispose", X: p.base})
	}
}

func (l *regionCompiler) method(e *expression) jitPlace {
	if e.op == "free" {
		argCount(e, 1)
		l.free(e.at, l.expr(e.args[0], proofType{}))
		return jitPlace{}
	}
	v := e.x.v
	if v == nil || v.typ.mode != uniqueForm {
		e.at.fail("expected a named owning pointer")
	}
	old := l.vars.get(v).jitPlace
	empty := jitPlace{ptr: true, k: v.typ.k}
	switch e.op {
	case "release":
		l.rebind(v, e.at, empty)
	case "reset":
		next := empty
		if len(e.args) > 0 {
			next = l.argument(e.args[0], proofType{mode: pointerForm, k: v.typ.k})
		}
		l.free(e.at, old)
		l.rebind(v, e.at, next)
		return jitPlace{}
	}
	return old
}
