package kcc

import (
	"errors"
	"fmt"
)

var errDynamicIndex = errors.New("动态下标需要范围证明")

type indexedElement struct {
	index    int
	elements localArray
}

// Constant subscripts let each element use the same initialization,
// alias and storage rules as a distinct local integer.
type localArray []binding

func (p *parser) array(name token, k kind, constant bool) binding {
	n, _ := p.subscript(true)
	if n <= 0 || n > 4096 {
		name.fail("局部数组 %s 的长度必须在 1 至 4096 之间", name.s)
	}
	elements := make(localArray, n)
	if p.accept("=") {
		p.expect("{")
		used := 0
		for p.here().s != "}" {
			if used == len(elements) {
				p.here().unsafe("数组 %s 只有 %d 个元素，初始值过多", name.s, n)
			}
			elements[used] = p.initialized(k, constant)
			used++
			if !p.accept(",") {
				break
			}
		}
		if used == 0 && !p.cpp {
			name.fail("请用 {0} 初始化 C 数组 %s", name.s)
		}
		p.expect("}")
		if used < len(elements) {
			zero := p.literal(k, 0)
			for i := used; i < len(elements); i++ {
				dst := p.allocate(k)
				p.emit(inst{op: opMov, dst: dst, x: zero})
				elements[i] = binding{slot: dst, constant: constant}
			}
		}
	} else {
		if constant {
			name.fail("只读数组 %s 必须初始化", name.s)
		}
		for i := range elements {
			element := name
			element.s = fmt.Sprintf("%s[%d]", name.s, i)
			elements[i] = p.uninitialized(element, k)
			elements[i].life.element = true
		}
	}
	return binding{array: &elements}
}

func (p *parser) element(name token, elements *localArray) binding {
	if !p.accept("[") {
		name.fail("必须用常量下标访问数组 %s，不能传出数组地址", name.s)
	}
	at := p.here()
	i, x := p.subscript(false)
	if x >= 0 {
		if !p.proved {
			panic(parseError{fmt.Errorf("%d:%d: %w", at.line, at.column, errDynamicIndex)})
		}
		if len(*elements) > 128 {
			at.fail("超过 128 个元素的动态访问需要原生后端")
		}
		b := (*elements)[0]
		b.indexed = &indexedElement{p.convert(x, i32), *elements}
		return b
	}
	if i < 0 || i >= int64(len(*elements)) {
		at.unsafe("数组 %s 的下标 %d 越界，有效范围为 0 至 %d", name.s, i, len(*elements)-1)
	}
	return (*elements)[i]
}

// Keep access markers for named constants. Only discard a fresh, fully
// folded literal, retaining its instruction charge. A const local used as
// an array bound in C would introduce a variable-length array.
func (p *parser) subscript(bound bool) (int64, int) {
	at := p.here()
	pc, slot := len(p.code), len(p.slots)
	x := p.expression(1)
	p.expect("]")
	if c, ok := p.constants[x]; ok && (!bound || p.cpp) {
		return c.value, -1
	}
	if len(p.code) != pc+1 || p.code[pc].op != opConst || x != slot || p.code[pc].dst != x {
		if !bound {
			return 0, x
		}
		at.fail("无法在编译期确定数组长度或下标，请使用整数常量表达式")
	}
	n := p.code[pc].value
	p.code, p.slots = p.code[:pc], p.slots[:slot]
	return n, -1
}

// Lower a proved index to a balanced tree over the existing scalar slots.
// Each path touches exactly one slot, including partially initialized arrays.
// No native pointer, speculative read, or runtime failure handler is needed.
func (p *parser) indexAccess(el *indexedElement, slot int, write bool) {
	var emitRange func(int, int)
	emitRange = func(lo, hi int) {
		if hi-lo == 1 {
			dst, src := slot, el.elements[lo].slot
			if write {
				dst, src = src, dst
			}
			p.emit(inst{op: opMov, dst: dst, x: src})
			return
		}
		mid := (lo + hi) / 2
		left := p.binary(opLT, el.index, p.literal(i32, int64(mid)))
		right := p.emit(inst{op: opJz, x: left})
		emitRange(lo, mid)
		exit := p.emit(inst{op: opJmp})
		p.patch(right)
		emitRange(mid, hi)
		p.patch(exit)
	}
	emitRange(0, len(el.elements))
}
