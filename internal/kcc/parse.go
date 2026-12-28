package kcc

const maxFunctions = 256

type binding struct {
	slot       int
	constant   bool
	nativeLong bool // REPL globals can have a fixed-width LP64 alias.
	life       *lifetime
	array      *localArray
	indexed    *indexedElement
}

// Small lexical scopes share a stack. Index larger scopes to avoid
// quadratic lookup on generated sources with thousands of locals.
type local struct {
	name string
	binding
}

type scope struct {
	first int
	index map[string]int
}

func (s scope) find(locals []local, name string) int {
	if s.index != nil {
		if i, ok := s.index[name]; ok {
			return i
		}
		return -1
	}
	for j := len(locals) - 1; j >= s.first; j-- {
		if locals[j].name == name {
			return j
		}
	}
	return -1
}

type loop struct {
	next, guard int
	exits       []int
}

type parser struct {
	function
	cpp, msvcC     bool
	proved         bool
	current        token
	indirectResult token
	lexer          lexer
	scopes         []scope
	locals         []local
	loops          []loop
	depth, emitted int
	names          map[string]bool
	constants      map[int]constantValue // Immutable integer locals in this function only.
	memory         []access
	jit            *jitInput // Script tokens, by-value calls and output. Nil for object files.
}

func parse(source []byte, cpp, msvcC bool) (out []function, err error) {
	return parseUnit(source, cpp, msvcC, false)
}

func parseUnit(source []byte, cpp, msvcC, proved bool) (out []function, err error) {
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
	p := parser{cpp: cpp, msvcC: msvcC, proved: proved, names: make(map[string]bool)}
	p.lexer.start(source)
	p.current = p.lexer.next()
	// Lexical diagnostics have precedence over parser diagnostics, even
	// when the offending token is later in the file.
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(parseError); ok {
				for p.lexer.offset < len(p.lexer.src) {
					p.lexer.next()
				}
			}
			panic(v)
		}
	}()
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
		p.here().fail("missing function definition")
	}
	return out, nil
}

func (p *parser) here() token { return p.current }
func (p *parser) pop() token {
	t := p.current
	if t.s == "" {
		t.fail("unexpected end of source")
	}
	if p.jit != nil {
		p.current = p.jit.advance()
	} else {
		p.current = p.lexer.next()
	}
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
		p.here().fail("expected %q, got %q", s, p.here().s)
	}
}

func (p *parser) enter() {
	p.depth++
	if p.depth > 128 {
		p.here().fail("syntax nesting exceeds 128 levels")
	}
}

func (p *parser) allocate(k kind) int {
	p.slots = append(p.slots, k)
	return len(p.slots) - 1
}

func (p *parser) chargeInstruction() {
	p.emitted++
	if p.emitted > 32768 || len(p.code) >= 32768 {
		p.here().fail("intermediate instruction count exceeds 32768")
	}
}

// Share the instruction budget and slice growth path across parser actions.
//
//go:noinline
func (p *parser) emit(ins inst) int {
	p.chargeInstruction()
	p.code = append(p.code, ins)
	return len(p.code) - 1
}

func (p *parser) patch(pc int) { p.code[pc].to = len(p.code) }

func (p *parser) definition(external bool) function {
	if len(p.names) >= maxFunctions {
		p.here().fail("function count exceeds 256")
	}
	// Reuse the unused tails of the previous function's storage. Cap each
	// returned slice at its own length so later appends cannot cross functions.
	code, slots := p.code[len(p.code):], p.slots[len(p.slots):]
	if p.jit == nil {
		hint := min(1024, (len(p.lexer.src)-p.lexer.offset)/7+4)
		if cap(code) < 16 {
			code = make([]inst, 0, hint)
		}
		if cap(slots) < 16 {
			slots = make([]kind, 0, hint)
		}
	}
	qualified := p.accept("const")
	p.function = function{result: p.scalar(), code: code, slots: slots}
	p.constants = nil
	p.memory = p.memory[:0]
	p.indirectResult = token{}
	if p.here().s == "*" || p.cpp && p.here().s == "&" {
		// Parse the body to distinguish a dangling return from an
		// unsupported interface. Never lower a pointer return as an int.
		p.indirectResult = p.pop()
	} else if qualified {
		p.here().fail("const integer return types are unsupported")
	}
	name := p.pop()
	p.name = identifier(name)
	// A JIT transaction checks names against the merged function table.
	if p.jit == nil {
		if p.names[p.name] {
			name.fail("duplicate definition of function %s", p.name)
		}
		p.names[p.name] = true
	}
	main := p.name == "main"
	if p.cpp && !main && !external && p.jit == nil {
		name.fail("C++ helper functions require extern \"C\" linkage")
	}
	if main && (p.result != i32 || p.cpp && external) {
		name.fail("the entry point must be int main()")
	}

	p.scopes = append(p.scopes[:0], scope{})
	p.locals = p.locals[:0]
	p.expect("(")
	if p.accept("void") {
		p.expect(")")
	} else if !p.accept(")") {
		if main {
			p.here().fail("only main without parameters is supported")
		}
		for {
			if p.params >= 4 {
				p.here().fail("functions support up to 4 parameters")
			}
			constant := p.accept("const")
			k := p.scalar()
			if t := p.here(); t.s == "*" || t.s == "&" {
				t.fail("cannot prove the lifetime of an external pointer or reference. Pass an integer by value")
			}
			p.declare(p.pop(), binding{slot: p.allocate(k), constant: constant})
			p.params++
			if p.accept(")") {
				break
			}
			p.expect(",")
		}
	}
	p.definitionBody(name, main)
	f := p.function
	f.code = f.code[:len(f.code):len(f.code)]
	f.slots = f.slots[:len(f.slots):len(f.slots)]
	return f
}

func (p *parser) definitionBody(name token, main bool) {
	if !p.block() {
		if !main {
			name.fail("function %s has a path with no return value", p.name)
		}
		p.emit(inst{op: opRet, x: p.literal(i32, 0)})
	}
	if len(p.memory) != 0 {
		p.checkMemory()
	}
	if t := p.indirectResult; t.s != "" {
		t.fail("KCC does not support returning pointers or references")
	}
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
		p.here().fail("expected int, unsigned, long long, or unsigned long long")
	}
	if unsigned {
		return u32
	}
	return i32
}

func (p *parser) openScope() {
	p.scopes = append(p.scopes, scope{first: len(p.locals)})
}

func (p *parser) closeScope() {
	last := len(p.scopes) - 1
	p.locals = p.locals[:p.scopes[last].first]
	p.scopes = p.scopes[:last]
}

func (p *parser) declare(t token, b binding) {
	name := identifier(t)
	if p.jit != nil {
		if _, defined := p.jit.Lookup(name); defined || name == "std" || name == "main" || name == p.name {
			t.fail("name %s is already in use", name)
		}
	}
	s := &p.scopes[len(p.scopes)-1]
	if s.find(p.locals, name) >= 0 {
		t.fail("duplicate declaration of variable %s", name)
	}
	pos := len(p.locals)
	if pos-s.first == 8 {
		s.index = make(map[string]int, 16)
		for j := s.first; j < pos; j++ {
			s.index[p.locals[j].name] = j
		}
	}
	if s.index != nil {
		s.index[name] = pos
	}
	p.locals = append(p.locals, local{name, b})
}

func (p *parser) lookup(t token) binding {
	locals := p.locals
	for i := len(p.scopes) - 1; i >= 0; i-- {
		s := p.scopes[i]
		if j := s.find(locals, t.s); j >= 0 {
			b := locals[j].binding
			if b.slot < 0 {
				t.unsafe("variable %s has not been initialized", t.s)
			}
			if b.array != nil {
				return p.element(t, b.array)
			}
			return b
		}
		locals = locals[:s.first]
	}
	// Every name in the stack passed identifier at declaration.
	name := identifier(t)
	if p.jit != nil && p.jit.Global != nil {
		if v, ok := p.jit.Global(name); ok {
			if v.Slot < 0 || v.Slot >= p.jit.BaseSlots {
				t.fail("session variable %s has an invalid slot index", name)
			}
			p.slots[v.Slot] = kind(v.Type)
			return binding{slot: v.Slot, constant: v.Constant, nativeLong: v.NativeLong}
		}
	}
	t.fail("undeclared variable %s", name)
	return binding{}
}

func (p *parser) declaration() {
	constant := p.accept("const")
	k := p.scalar()
	if !constant {
		constant = p.accept("const")
	}
	for {
		ptr := p.accept("*")
		ref := !ptr && p.cpp && p.accept("&")
		if ptr {
			p.accept("const") // All pointer bindings are fixed in this subset.
		}
		name := p.pop()
		// The new name hides any outer binding even in its initializer.
		p.declare(name, binding{slot: -1})
		var b binding
		switch {
		case ptr || ref:
			b = p.borrow(name, k, constant, ptr)
		case p.accept("["):
			b = p.array(name, k, constant)
		case !constant && (p.here().s == ";" || p.here().s == ","):
			b = p.uninitialized(name, k)
		default:
			p.expect("=")
			b = p.initialized(k, constant)
		}
		p.locals[len(p.locals)-1].binding = b
		if !p.accept(",") {
			return
		}
	}
}

func (p *parser) initialized(k kind, constant bool) binding {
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
	return binding{slot: dst, constant: constant}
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
			p.here().fail("unreachable statements after a jump or return are unsupported")
		}
		if s := p.here().s; s == "const" || scalarStart(s) {
			p.declaration()
			p.expect(";")
		} else if p.jit != nil && p.here().legacyJITType() {
			panic(parseError{jitTypeError(p.here())})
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
		p.openScope()
		stops := p.block()
		p.closeScope()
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
		if p.jit != nil && p.jit.Block {
			t.fail("return is allowed only inside a function")
		}
		p.pop()
		if p.indirectResult.s != "" {
			p.rejectIndirectReturn()
		}
		x := p.convert(p.expression(1), p.result)
		p.expect(";")
		p.emit(inst{op: opRet, x: x})
		return true
	case "break", "continue":
		if len(p.loops) == 0 {
			t.fail("%s is allowed only inside a loop", t.s)
		}
		p.pop()
		p.expect(";")
		current := &p.loops[len(p.loops)-1]
		if t.s == "continue" {
			p.emit(inst{op: opJmp, to: current.next})
		} else {
			current.exits = append(current.exits, p.emit(inst{op: opJmp}))
		}
		return true
	default:
		if p.jit != nil && t.s == "std" {
			p.jitOutput()
		} else {
			p.action()
		}
		p.expect(";")
		return false
	}
}

func (p *parser) parseLoop(counted bool) {
	p.expect("(")
	p.openScope()
	if counted && !p.accept(";") {
		if s := p.here().s; s == "const" || scalarStart(s) {
			p.declaration()
		} else {
			p.action()
		}
		p.expect(";")
	}
	depth := len(p.loops)
	start := len(p.code)
	p.loops = append(p.loops, loop{next: start, guard: -1})
	if !counted || p.here().s != ";" {
		p.loops[depth].guard = p.emit(inst{op: opJz, x: p.expression(1)})
		if p.jit != nil {
			p.code[p.loops[depth].guard].value = 1 // Only source loop tests may start a fused loop.
		}
	}
	if counted {
		p.expect(";")
		// The first iteration skips the update. A continue goes straight to it.
		if p.here().s != ")" {
			first := p.emit(inst{op: opJmp})
			p.loops[depth].next = len(p.code)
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
	current := p.loops[depth]
	if !stops {
		p.emit(inst{op: opJmp, to: current.next})
	}
	if current.guard >= 0 {
		p.patch(current.guard)
	}
	for _, pc := range current.exits {
		p.patch(pc)
	}
	p.loops = p.loops[:depth]
	p.closeScope()
}
