package kcc

import (
	"fmt"
	"math/big"
)

func argCount(e *expression, n int) {
	if len(e.args) != n {
		e.at.fail("%s 需要 %d 个参数", e.at.s, n)
	}
}

func (s *proofState) checkCount(at token, n number, k kind, positive bool) {
	b := s.span(n)
	limit := new(big.Int).Quo(fullRange[s.c.size].hi, big.NewInt(byteWidth(k)))
	if b.hi.Sign() < 0 || b.lo.Cmp(limit) > 0 {
		at.unsafe("分配长度超出目标平台范围，元素数必须在 0 到 %s 之间", limit)
	}
	if b.lo.Sign() < 0 || b.hi.Cmp(limit) > 0 {
		at.fail("无法排除分配大小溢出，请先检查长度非负且不超过 SIZE_MAX / %d", byteWidth(k))
	}
	if positive && b.lo.Sign() == 0 {
		at.fail("realloc 的新长度必须大于 0，释放请直接使用 free")
	}
}

// Follow the value saved in a byte-count variable, never the current value
// of the variable that originally supplied the length. Only products whose
// range fitted the result type were entered in computed. A narrowing or a
// possibly wrapping multiplication therefore cannot recover an old bound.
func (s *proofState) savedCount(at token, bytes number, k kind) (number, bool) {
	width := byteWidth(k)
	if n, ok := s.exact(bytes); ok && n >= 0 && n%width == 0 {
		return constantNumber(bytes.k, n/width), true
	}
	if bytes.id == nil || bytes.off != 0 {
		return number{}, false
	}
	s.c.charge(at, len(s.computed))
	for calc, result := range s.computed {
		if calc.op != "*" || result.id != bytes.id || result.off != bytes.off {
			continue
		}
		if n, ok := s.exact(calc.y); ok && n == width {
			return calc.x, true
		}
		if n, ok := s.exact(calc.x); ok && n == width {
			return calc.y, true
		}
	}
	return number{}, false
}

// Recover the element count before multiplying by sizeof. Even if the native
// size_t product would wrap to a small positive value, the bound is checked
// against the original count and the destination element width.
func (s *proofState) allocationCount(e *expression, k kind) number {
	var bytes, count *expression
	switch e.op {
	case "malloc":
		argCount(e, 1)
		bytes = e.args[0]
	case "realloc":
		argCount(e, 2)
		bytes = e.args[1]
	case "calloc":
		argCount(e, 2)
		count, bytes = e.args[0], e.args[1]
	case "memcpy", "memmove", "memset":
		bytes = e.args[2]
	}
	if byteWidth(k) == 1 {
		if count == nil {
			return s.integer(bytes)
		}
		if count.op == "literal" && s.equal(s.integer(count), num(1)) {
			return s.integer(bytes)
		}
		if bytes.op == "literal" && s.equal(s.integer(bytes), num(1)) {
			return s.integer(count)
		}
	}
	if count == nil && bytes.op == "*" {
		count, bytes = bytes.x, bytes.y
	}
	if count != nil && count.op == "sizeof" && bytes.op != "sizeof" {
		count, bytes = bytes, count
	}
	if bytes.op == "sizeof" {
		s.sizeof(bytes)
		t := bytes.typ
		if bytes.x != nil {
			t = s.typeOf(bytes.x)
		}
		if t.mode == arrayForm && t.k == k && count == nil && bytes.x != nil && bytes.x.op == "name" {
			return s.object(bytes.at, s.named(bytes.at, bytes.x.v).ref).length
		}
		if t.mode != numberForm && t.mode != referenceForm || t.k != k {
			bytes.at.fail("sizeof 必须与分配的整数元素类型相符")
		}
		if count == nil {
			return num(1)
		}
		return s.integer(count)
	}
	if count == nil {
		if n, ok := s.savedCount(bytes.at, s.integer(bytes), k); ok {
			return n
		}
	} else if e.op == "calloc" {
		if width, ok := s.exact(s.integer(bytes)); ok && width == byteWidth(k) {
			return s.integer(count)
		}
	} else {
		// A numeric scale instead of sizeof may be multiplied in a
		// narrower type than size_t. Analyze the actual expression.
		product := e.args[len(e.args)-1]
		if n, ok := s.savedCount(product.at, s.integer(product), k); ok {
			return n
		}
	}
	bytes.at.fail("无法证明分配的字节数，请使用 元素数 * sizeof(元素类型) 或 calloc(元素数, sizeof(元素类型))")
	return number{}
}

func (s *proofState) allocateHeap(e *expression, want proofType) []outcome {
	at := e.at
	t := want
	family := "malloc"
	count := num(1)
	array := true
	var init *expression
	var previous value
	switch e.op {
	case "malloc", "calloc", "realloc":
		if t.mode != pointerForm {
			at.fail("分配结果需要直接绑定到具名整数指针或作为指针返回")
		}
		count = s.allocationCount(e, t.k)
		if e.op == "realloc" {
			previous = s.plain(e.args[0])
			if p := previous.address(at); p.obj != nil {
				if !p.obj.matches(t) {
					at.fail("realloc 不允许改变元素类型")
				}
				s.releasable(at, previous, "malloc")
			}
		}
	case "new", "make_unique", "make_unique_for_overwrite":
		t = e.typ
		family = "new"
		array = t.slice
		if array {
			family = "new[]"
		}
		if e.op == "new" {
			if array {
				count = s.integer(e.x)
			}
			init = e.y
		} else if e.op == "make_unique_for_overwrite" {
			if array {
				argCount(e, 1)
				count = s.integer(e.args[0])
			} else {
				argCount(e, 0)
			}
		} else {
			init = &expression{at: at, op: "list"}
			if array {
				argCount(e, 1)
				count = s.integer(e.args[0])
			} else {
				init.args = e.args
			}
		}
		s.throwing(at)
	}
	s.checkCount(at, count, t.k, e.op == "realloc")
	var fail *proofState
	m := contents{length: count, all: e.op == "calloc"}
	if family == "malloc" {
		// On failure realloc leaves the old allocation and all its data intact.
		fail = s.fork(at)
		if previous.ref.obj != nil {
			old := s.mem[previous.ref.obj]
			s.release(at, previous, "malloc")
			retained := old.prefix
			if old.all {
				retained = old.length
			}
			if s.less(count, retained, false) {
				m.all = true
			} else if s.less(retained, count, false) {
				m.prefix = retained
			} else {
				// A later growth must not resurrect bytes discarded by a
				// possibly shrinking realloc.
				lo := lowerInt(s.span(count).lo, s.span(retained).lo)
				m.prefix = bounded(s.c.size, lo, lo)
			}
			for _, el := range old.entries {
				if s.less(el.index, count, true) {
					m.entries = append(m.entries, el)
				}
			}
			// Keep only the intersection with the surviving storage. Bytes
			// lost when shrinking cannot reappear on a subsequent growth.
			for _, part := range old.written {
				if s.less(part.end, count, false) {
					s.recordInitialized(at, &m, part.begin, part.end)
				} else if s.less(part.begin, count, true) && s.less(count, part.end, true) {
					s.recordInitialized(at, &m, part.begin, count)
				}
			}
		}
	}
	if init != nil {
		if !s.less(num(int64(len(init.args))), count, false) {
			init.at.unsafe("堆数组初始值过多，无法证明分配长度足够")
		}
		m.all = true
		for i, a := range init.args {
			m.entries = append(m.entries, element{num(int64(i)), s.convertNumber(s.integer(a), t.k)})
		}
		if !array && len(init.args) == 0 {
			m.entries = []element{{num(0), constantNumber(t.k, 0)}}
		}
	}
	obj := &region{at: s.site(at), label: fmt.Sprintf("%s(%s)", e.op, s.site(at)), family: family, k: t.k, nativeLong: t.nativeLong, array: array}
	s.mem[obj] = m
	p := view{obj: obj, one: !array}
	out := s.single(value{typ: t, ref: p, owns: true, canFree: true})
	if fail != nil {
		out = append(out, outcome{fail, value{typ: t}})
	}
	return out
}

func (s *proofState) releasable(at token, v value, family string) {
	p := v.address(at)
	if p.obj == nil {
		return
	}
	m, ok := s.mem[p.obj]
	if ok && m.freed.s != "" {
		at.unsafe("重复释放 %s，上次释放于 %s", p.obj.label, m.freed)
	}
	if p.obj.family == "" {
		at.unsafe("不能释放栈对象 %s", p.obj.label)
	}
	if p.obj.family != family {
		at.unsafe("释放方式不匹配，%s 来自 %s", p.obj.label, p.obj.family)
	}
	if !v.canFree || v.typ.mode == uniqueForm {
		at.unsafe("不能释放借用或内部地址 %s，只有所有者可以释放", p.obj.label)
	}
	s.access(at, p, true)
}

func (s *proofState) release(at token, v value, family string) {
	s.releasable(at, v, family)
	if obj := v.ref.obj; obj != nil {
		m := s.mem[obj]
		m.freed = s.site(at)
		s.mem[obj] = m
	}
}

func (s *proofState) heapMethod(e *expression) []outcome {
	nothing := value{typ: proofType{mode: voidForm}}
	if e.op == "free" {
		argCount(e, 1)
		s.release(e.at, s.plain(e.args[0]), "malloc")
		return s.single(nothing)
	}
	if e.op == "move" {
		x := s.plain(e.args[0])
		x.transfer = true
		return s.single(x)
	}
	if e.x.op != "name" || e.x.v.typ.mode != uniqueForm {
		e.at.fail("方法 %s 需要具名 std::unique_ptr", e.op)
	}
	v := e.x.v
	if e.op != "get" && v.typ.ownerRef {
		e.at.unsafe("不能对借用的独占指针 %s 调用 %s", v.at.s, e.op)
	}
	if e.op != "get" && v.typ.fixed {
		e.at.unsafe("不能修改只读独占指针 %s", v.at.s)
	}
	if e.op == "reset" {
		if len(e.args) > 1 {
			e.at.fail("reset 最多接受一个新指针")
		}
		vals := s.single(value{typ: proofType{mode: pointerForm}})
		if len(e.args) == 1 {
			vals = s.eval(e.args[0], proofType{mode: pointerForm, k: v.typ.k, nativeLong: v.typ.nativeLong})
		}
		for i, o := range vals {
			old := o.s.vars[v]
			if o.v.ref.obj != nil && o.v.ref.obj == old.ref.obj {
				e.at.unsafe("reset 会释放仍要使用的同一对象")
			}
			if o.v.typ.mode == uniqueForm {
				e.at.fail("reset 需要原始指针")
			}
			o.s.dropOwner(e.at, v, old)
			o.s.bind(e.at, v, o.v, false)
			vals[i].v = nothing
		}
		return vals
	}
	argCount(e, 0)
	b := s.named(e.at, v)
	out := value{typ: proofType{mode: pointerForm, k: v.typ.k, nativeLong: v.typ.nativeLong}, ref: b.ref}
	if b.ref.obj != nil {
		s.object(e.at, b.ref)
	}
	if e.op == "release" {
		if b.ref.obj != nil {
			s.access(e.at, b.ref, true)
		}
		out.owns, out.canFree = b.owns, b.canFree
		s.mutableVars()[v] = cell{ready: true}
	}
	return s.single(out)
}
