package kcc

// Distinguish a range declaration from a classic for initializer without
// consuming tokens or introducing the loop variable into the range's scope.
func (p *proofParser) rangeForAhead() bool {
	look := p.lexer
	for range 12 {
		switch look.next().s {
		case ":":
			return true
		case "", ";", "=", "(", ")", "[", "?", "{", ",":
			return false
		}
	}
	return false
}

// Translate range-for into a single borrow of the range and a counted loop.
// The iterator holds the loan across continue and every loop back edge. Each
// iteration either reads an element or reborrows it for the body's lifetime.
func (p *proofParser) rangeFor(block, loop *statement) {
	t := p.readType()
	deduced := t.mode == autoForm
	if deduced {
		t.mode = numberForm
		if p.accept("&") || p.accept("&&") {
			t.mode = referenceForm
		}
	}
	if t.mode != numberForm && t.mode != referenceForm {
		loop.at.fail("范围循环只支持整数元素或其引用")
	}
	item := &variable{at: p.pop()}
	proofName(item.at)
	p.expect(":")
	source := p.readExpr(1)
	p.expect(")")
	var origin proofType
	switch source.op {
	case "name":
		origin = source.v.typ
	case "first", "last", "subspan":
		origin = source.typ
	case "call":
		origin = source.callee.result
		if origin.mode == vectorForm || origin.mode == fixedArrayForm {
			source.at.fail("请先保存按值返回的容器，再遍历它")
		}
	default:
		source.at.fail("范围循环需要具名数组、容器或有明确来源的视图")
	}
	if origin.mode != arrayForm && !containerType(origin.mode) {
		source.at.fail("范围循环无法从裸指针推断长度，请提供数组或 span")
	}
	if deduced {
		t.k, t.nativeLong = origin.k, origin.nativeLong
		if t.mode == referenceForm {
			t.readonly = t.readonly || origin.readonly
		}
	}
	item.typ = t
	borrow := proofType{mode: spanForm, k: origin.k, nativeLong: origin.nativeLong, readonly: t.mode == numberForm || t.readonly}
	name := func(label string, typ proofType) *expression {
		at := loop.at
		at.s = label
		v := &variable{at: at, typ: typ}
		p.addVar(v)
		return &expression{at: at, op: "name", v: v}
	}
	view := name("<遍历范围>", borrow)
	index := name("<遍历下标>", p.sizeType())
	zero := &expression{at: loop.at, op: "literal", typ: index.v.typ}
	block.list = append(block.list,
		&statement{at: source.at, op: "decl", v: view.v, x: source},
		&statement{at: loop.at, op: "decl", v: index.v, x: zero},
		loop)
	size := &expression{at: source.at, op: "size", x: view}
	loop.x = &expression{at: loop.at, op: "<", x: index, y: size}
	loop.step = &statement{at: loop.at, op: "++", x: index}
	element := &expression{at: item.at, op: "index", x: view, y: index}

	body := p.beginBlock()
	p.addVar(item)
	p.loopDepth++
	body.list = []*statement{{at: item.at, op: "decl", v: item, x: element}, p.readStatement(false)}
	p.loopDepth--
	p.endBlock()
	loop.body = body
}
