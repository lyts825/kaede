package kcc

import "fmt"

// Constant subscripts let each element use the same initialization,
// alias and storage rules as a distinct local integer.
type localArray []binding

func (p *parser) array(name token, k kind, constant bool) binding {
	n := p.subscript(true)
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
	i := p.subscript(false)
	if i < 0 || i >= int64(len(*elements)) {
		at.unsafe("数组 %s 的下标 %d 越界，有效范围为 0 至 %d", name.s, i, len(*elements)-1)
	}
	return (*elements)[i]
}

// Keep access markers for named constants. Only discard a fresh, fully
// folded literal, retaining its instruction charge. A const local used as
// an array bound in C would introduce a variable-length array.
func (p *parser) subscript(bound bool) int64 {
	at := p.here()
	pc, slot := len(p.code), len(p.slots)
	x := p.expression(1)
	p.expect("]")
	if c, ok := p.constants[x]; ok && (!bound || p.cpp) {
		return c.value
	}
	if len(p.code) != pc+1 || p.code[pc].op != opConst || x != slot || p.code[pc].dst != x {
		at.fail("无法在编译期确定数组长度或下标，请使用整数常量表达式")
	}
	n := p.code[pc].value
	p.code, p.slots = p.code[:pc], p.slots[:slot]
	return n
}
