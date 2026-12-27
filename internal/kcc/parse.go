package kcc

type binding struct {
	slot     int
	constant bool
}

type scope map[string]binding

type loop struct {
	next  int
	exits []int
}

type parser struct {
	function
	cpp, msvcC     bool
	tokens         []token
	scopes         []scope
	loop           *loop
	depth, emitted int
	names          map[string]bool
	constants      map[int]constantValue // Immutable integer locals in this function only.
}

func parse(source []byte, cpp, msvcC bool) (out []function, err error) {
	// Only catch source diagnostics, never mask an internal compiler failure.
	defer func() {
		if v := recover(); v != nil {
			if e, ok := v.(parseError); ok {
				out, err = nil, e.error
				return
			}
			panic(v)
		}
	}()
	p := parser{cpp: cpp, msvcC: msvcC, tokens: lex(source), names: make(map[string]bool)}
	for p.here().s != "" {
		external := p.accept("extern")
		if cpp && external {
			p.expect("\"C\"")
			if p.accept("{") {
				for !p.accept("}") {
					out = append(out, p.definition(true))
				}
				continue
			}
		}
		out = append(out, p.definition(external))
	}
	if len(out) == 0 {
		p.here().fail("缺少函数定义")
	}
	return out, nil
}

func (p *parser) here() token { return p.tokens[0] }
func (p *parser) pop() token {
	t := p.here()
	if t.s == "" {
		t.fail("源码意外结束")
	}
	p.tokens = p.tokens[1:]
	return t
}

func (p *parser) accept(s string) bool {
	if p.here().s != s {
		return false
	}
	p.pop()
	return true
}

func (p *parser) expect(s string) {
	if !p.accept(s) {
		p.here().fail("需要 %q，读到 %q", s, p.here().s)
	}
}

func (p *parser) enter() {
	p.depth++
	if p.depth > 128 {
		p.here().fail("语法嵌套超过 128 层")
	}
}

func (p *parser) allocate(k kind) int {
	p.slots = append(p.slots, k)
	return len(p.slots) - 1
}

func (p *parser) chargeInstruction() {
	p.emitted++
	if p.emitted > 32768 || len(p.code) >= 32768 {
		p.here().fail("中间指令超过 32768 条")
	}
}

func (p *parser) emit(ins inst) int {
	p.chargeInstruction()
	p.code = append(p.code, ins)
	return len(p.code) - 1
}

func (p *parser) patch(pc int) { p.code[pc].to = len(p.code) }

func (p *parser) definition(external bool) function {
	if len(p.names) >= 256 {
		p.here().fail("函数超过 256 个")
	}
	// Reuse the unused tails of the previous function's storage. Cap each
	// returned slice at its own length so later appends cannot cross functions.
	code, slots := p.code[len(p.code):], p.slots[len(p.slots):]
	if cap(code) < 16 {
		code = make([]inst, 0, min(1024, len(p.tokens)/2))
	}
	if cap(slots) < 16 {
		slots = make([]kind, 0, min(1024, len(p.tokens)/2))
	}
	p.function = function{result: p.scalar(), code: code, slots: slots}
	p.constants = nil
	name := p.pop()
	p.name = identifier(name)
	if p.names[p.name] {
		name.fail("函数 %s 重复定义", p.name)
	}
	p.names[p.name] = true
	main := p.name == "main"
	if p.cpp && !main && !external {
		name.fail("C++ 辅助函数需要 extern \"C\" 链接")
	}
	if main && (p.result != i32 || p.cpp && external) {
		name.fail("入口必须是 int main()")
	}

	p.scopes = []scope{{}}
	p.expect("(")
	if p.accept("void") {
		p.expect(")")
	} else if !p.accept(")") {
		if main {
			p.here().fail("只支持无参数的 main")
		}
		for {
			if p.params >= 4 {
				p.here().fail("函数最多支持 4 个参数")
			}
			constant := p.accept("const")
			k := p.scalar()
			p.declare(p.pop(), binding{p.allocate(k), constant})
			p.params++
			if p.accept(")") {
				break
			}
			p.expect(",")
		}
	}
	if !p.block() {
		if !main {
			name.fail("函数 %s 存在缺少返回值的路径", p.name)
		}
		p.emit(inst{op: opRet, x: p.literal(i32, 0)})
	}
	f := p.function
	f.code = f.code[:len(f.code):len(f.code)]
	f.slots = f.slots[:len(f.slots):len(f.slots)]
	return f
}

func scalarStart(s string) bool {
	return s == "int" || s == "signed" || s == "unsigned" || s == "long"
}

func (p *parser) scalar() kind {
	unsigned := p.accept("unsigned")
	signed := !unsigned && p.accept("signed")
	if p.accept("long") {
		p.expect("long")
		p.accept("int")
		if unsigned {
			return u64
		}
		return i64
	}
	if !p.accept("int") && !unsigned && !signed {
		p.here().fail("需要 int、unsigned、long long 或 unsigned long long")
	}
	if unsigned {
		return u32
	}
	return i32
}

func (p *parser) declare(t token, b binding) {
	name := identifier(t)
	s := p.scopes[len(p.scopes)-1]
	if _, exists := s[name]; exists {
		t.fail("变量 %s 重复声明", name)
	}
	s[name] = b
}

func (p *parser) lookup(t token) binding {
	name := identifier(t)
	for i := len(p.scopes) - 1; i >= 0; i-- {
		if b, ok := p.scopes[i][name]; ok {
			if b.slot < 0 {
				t.fail("变量 %s 尚未初始化", name)
			}
			return b
		}
	}
	t.fail("变量 %s 未声明", name)
	return binding{}
}

func (p *parser) declaration() {
	constant := p.accept("const")
	k := p.scalar()
	for {
		name := p.pop()
		// The new name hides any outer binding even in its initializer.
		p.declare(name, binding{slot: -1})
		p.expect("=")
		x := p.expression(1)
		dst := p.allocate(k)
		if constant && p.foldLiteral(x, k, opMov) {
			if p.constants == nil {
				p.constants = make(map[int]constantValue)
			}
			last := p.code[len(p.code)-1]
			p.constants[dst] = constantValue{last.value, last.x == foldedExpression}
		}
		p.emit(inst{op: opMov, dst: dst, x: x})
		p.scopes[len(p.scopes)-1][name.s] = binding{dst, constant}
		if !p.accept(",") {
			return
		}
	}
}

// A true result means control cannot reach the following statement.
// Declarations are only allowed in a compound statement or a for initializer.
func (p *parser) block() bool {
	p.expect("{")
	stops := false
	for !p.accept("}") {
		if p.accept(";") {
			continue
		}
		if stops {
			p.here().fail("不支持跳转或返回后不可达的语句")
		}
		if s := p.here().s; s == "const" || scalarStart(s) {
			p.declaration()
			p.expect(";")
		} else {
			stops = p.statement()
		}
	}
	return stops
}

func (p *parser) statement() bool {
	p.enter()
	defer func() { p.depth-- }()
	t := p.here()
	switch t.s {
	case ";":
		p.pop()
		return false
	case "{":
		p.scopes = append(p.scopes, scope{})
		stops := p.block()
		p.scopes = p.scopes[:len(p.scopes)-1]
		return stops
	case "if":
		p.pop()
		p.expect("(")
		start := len(p.code)
		other := p.emit(inst{op: opJz, x: p.expression(1)})
		fresh := len(p.slots)
		p.expect(")")
		yes := p.statement()
		if !p.accept("else") {
			p.patch(other)
			p.selectValue(start, other, fresh, false)
			return false
		}
		var end int
		if !yes {
			end = p.emit(inst{op: opJmp})
		}
		p.patch(other)
		no := p.statement()
		if !yes {
			p.patch(end)
			p.selectValue(start, other, fresh, true)
		}
		return yes && no
	case "while", "for":
		p.pop()
		p.parseLoop(t.s == "for")
		return false
	case "return":
		p.pop()
		x := p.convert(p.expression(1), p.result)
		p.expect(";")
		p.emit(inst{op: opRet, x: x})
		return true
	case "break", "continue":
		if p.loop == nil {
			t.fail("%s 只能用于循环内", t.s)
		}
		p.pop()
		p.expect(";")
		if t.s == "continue" {
			p.emit(inst{op: opJmp, to: p.loop.next})
		} else {
			p.loop.exits = append(p.loop.exits, p.emit(inst{op: opJmp}))
		}
		return true
	default:
		p.action()
		p.expect(";")
		return false
	}
}

func (p *parser) parseLoop(counted bool) {
	p.expect("(")
	p.scopes = append(p.scopes, scope{})
	if counted && !p.accept(";") {
		if s := p.here().s; s == "const" || scalarStart(s) {
			p.declaration()
		} else {
			p.action()
		}
		p.expect(";")
	}
	outer := p.loop
	start := len(p.code)
	p.loop = &loop{next: start}
	if !counted || p.here().s != ";" {
		p.loop.exits = append(p.loop.exits, p.emit(inst{op: opJz, x: p.expression(1)}))
	}
	if counted {
		p.expect(";")
		// The first iteration skips the update. A continue goes straight to it.
		if p.here().s != ")" {
			first := p.emit(inst{op: opJmp})
			p.loop.next = len(p.code)
			p.action()
			p.emit(inst{op: opJmp, to: start})
			p.patch(first)
		}
	}
	p.expect(")")
	var stops bool
	if p.cpp && counted && p.here().s == "{" {
		// C++ forbids redeclaring the loop variable in the outermost body.
		stops = p.block()
	} else {
		stops = p.statement()
	}
	if !stops {
		p.emit(inst{op: opJmp, to: p.loop.next})
	}
	for _, pc := range p.loop.exits {
		p.patch(pc)
	}
	p.loop = outer
	p.scopes = p.scopes[:len(p.scopes)-1]
}
