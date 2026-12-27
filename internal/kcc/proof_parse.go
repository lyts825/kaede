package kcc

import (
	"bytes"

	"kaede/internal/platform"
)

// The object emitter deliberately has no representation for native addresses.
// Keep the full typed syntax tree for the proof pass. A declaration's identity,
// never its spelling, survives shadowing and calls.
type form uint8

const (
	numberForm form = iota
	pointerForm
	referenceForm
	arrayForm
	uniqueForm
	vectorForm
	vectorRefForm
	fixedArrayForm
	fixedArrayRefForm
	spanForm
	voidForm
	autoForm
)

type proofType struct {
	mode                   form
	k                      kind
	readonly, fixed, slice bool
	logical                bool // bool is supported by value only.
	nativeLong             bool // long may have the same width as int or long long.
	extent                 int64
	staticExtent           bool // std::span<T, 0> differs from std::span<T>.
	ownerRef               bool // non-owning std::unique_ptr<T>& parameter
}

type variable struct {
	at    token
	typ   proofType
	fn    *procedure
	bound arrayBound // C parameter bound, evaluated at function entry
}

type expression struct {
	at               token
	op               string
	x, y, z          *expression
	args             []*expression
	v                *variable
	typ              proofType
	literal          int64
	callee           *procedure
	effects, grouped bool
}

type statement struct {
	at                token
	end               token
	op                string
	list              []*statement
	vars              []*variable
	v                 *variable
	x, y              *expression
	body, other, step *statement
	live              liveSet
	exit              liveSet
}

type procedure struct {
	at            token
	unit          *proofUnit
	result        proofType
	params        []*variable
	body          *statement
	static, cLink bool
	calls         []*expression
	checked       bool
	visit         uint8
}

type proofUnit struct {
	tokens      int
	name        string
	cpp         bool
	headers     map[string]bool
	funcs       map[string]*procedure
	definitions []*procedure
}

type proofParser struct {
	parser
	unit            *proofUnit
	fn              *procedure
	size            kind
	lp64            bool
	blocks          []proofBlock
	loopDepth, vars int
}

func parseProof(src Source, target string) *proofUnit {
	u := &proofUnit{name: src.Name, cpp: src.CPP, headers: make(map[string]bool), funcs: make(map[string]*procedure)}
	p := &proofParser{unit: u, size: u64, lp64: target == platform.LinuxTarget}
	if target == platform.WASITarget {
		p.size = u32
	}
	p.cpp, p.msvcC = src.CPP, !src.CPP && target == platform.MSVCTarget
	p.lexer.proof = true
	p.lexer.start(src.Data)
	p.current = p.lexer.next()
	for p.here().s == "#" {
		p.includeHeader()
	}
	for p.here().s != "" {
		external := p.accept("extern")
		linked := !p.cpp || external && p.accept("\"C\"")
		if p.cpp && linked && p.accept("{") {
			for !p.accept("}") {
				p.functionDecl(true, false)
			}
			continue
		}
		p.functionDecl(linked, !external && p.accept("static"))
	}
	if len(u.funcs) == 0 {
		p.here().fail("缺少函数声明或定义")
	}
	u.tokens = p.lexer.count
	return u
}

// Header names are read from physical lines, not reconstructed from tokens.
// Directives must precede declarations. There is no macro expansion here.
func (p *proofParser) includeHeader() {
	at := p.here()
	src := p.lexer.src
	start := p.lexer.offset - 1
	if len(bytes.TrimSpace(src[bytes.LastIndexByte(src[:start], '\n')+1:start])) != 0 {
		at.fail("头文件指令必须独占一行")
	}
	p.pop()
	p.expect("include")
	before := p.lexer.offset
	p.expect("<")
	for p.here().s != ">" {
		if p.here().line != at.line {
			at.fail("头文件指令必须独占一行")
		}
		p.pop()
	}
	if p.here().line != at.line {
		at.fail("头文件指令必须独占一行")
	}
	name := string(src[before : p.lexer.offset-1])
	switch name {
	case "stdlib.h", "stddef.h", "stdint.h", "limits.h", "stdbool.h", "string.h":
	case "cstdlib", "cstddef", "cstdint", "climits", "memory", "utility", "new", "vector", "array", "span", "cstring":
		if !p.cpp {
			at.fail("C 源码不支持 <%s>", name)
		}
	default:
		at.fail("无法验证头文件 <%s>，仅允许检查器支持的标准头文件", name)
	}
	p.unit.headers[name] = true
	p.pop()
	if p.here().s != "" && p.here().line == at.line {
		at.fail("头文件指令后不允许其他标记")
	}
}

func (p *proofParser) typeStart() bool {
	s := p.here().s
	if _, fixed := fixedKinds[s]; fixed || s == "char" || s == "short" {
		return true
	}
	if s == "bool" && (p.cpp || p.unit.headers["stdbool.h"]) {
		return true
	}
	return scalarStart(s) || s == "size_t" || s == "void" || s == "const" || p.cpp && (s == "constexpr" || s == "auto" || s == "std" && p.stdTypeAhead())
}

func (p *proofParser) stdTypeAhead() bool {
	if p.jit != nil {
		if p.jit.peek(1).s != "::" {
			return false
		}
		s := p.jit.peek(2).s
		_, fixed := fixedKinds[s]
		return fixed || s == "unique_ptr" || s == "size_t" || s == "vector" || s == "span"
	}
	l := p.lexer
	if l.next().s != "::" {
		return false
	}
	s := l.next().s
	if _, fixed := fixedKinds[s]; fixed {
		return true
	}
	return s == "unique_ptr" || s == "size_t" || s == "vector" || s == "array" || s == "span"
}

func (p *proofParser) uniqueType() proofType {
	p.expect("<")
	t := p.elemType()
	t.mode = uniqueForm
	if p.accept("[") {
		p.expect("]")
		t.slice = true
	}
	p.expect(">")
	return t
}

func (p *proofParser) readType() proofType {
	if p.accept("void") {
		return proofType{mode: voidForm}
	}
	ro := p.accept("const") || p.cpp && p.accept("constexpr")
	if p.cpp && p.accept("auto") {
		return proofType{mode: autoForm, readonly: ro}
	}
	if (p.cpp || p.unit.headers["stdbool.h"]) && p.accept("bool") {
		return proofType{mode: numberForm, k: i32, logical: true, readonly: p.accept("const") || ro}
	}
	var t proofType
	if p.cpp && p.accept("std") {
		p.expect("::")
		if p.here().s == "array" {
			return p.fixedArrayType(ro)
		}
		if p.here().s == "vector" || p.here().s == "span" {
			name := p.pop()
			if !p.unit.headers[name.s] {
				name.fail("std::%s 需要 <%s>", name.s, name.s)
			}
			p.expect("<")
			elemConst := name.s == "span" && p.accept("const")
			t := p.elemType()
			t.mode, t.readonly = vectorForm, ro
			if name.s == "span" {
				t.mode = spanForm
				t.readonly = p.accept("const") || elemConst
				t.fixed = ro
				if p.accept(",") {
					t.extent = p.extentLiteral().literal
					t.staticExtent = true
				}
			}
			p.expect(">")
			if t.mode == vectorForm {
				t.readonly = p.accept("const") || ro
				if p.accept("&") {
					t.mode = vectorRefForm
				}
			}
			return t
		}
		if p.accept("unique_ptr") {
			t := p.uniqueType()
			t.fixed = p.accept("const") || ro
			if p.accept("&") {
				t.ownerRef = true
				t.readonly = t.fixed
			}
			return t
		}
		t = p.fixedType()
	} else {
		t = p.elemType()
	}
	t.readonly = p.accept("const") || ro
	if p.accept("*") {
		t.mode = pointerForm
		t.fixed = p.accept("const")
	} else if p.cpp && p.accept("&") {
		t.mode = referenceForm
	}
	return t
}

func proofName(t token) string {
	if _, fixed := fixedKinds[t.s]; fixed {
		t.fail("不能重定义标准名称 %s", t.s)
	}
	switch t.s {
	case "malloc", "calloc", "realloc", "free", "memset", "memcpy", "memmove", "size_t", "std", "NULL", "SIZE_MAX", "INT_MAX", "UINT_MAX", "INT_MIN":
		t.fail("不能重定义标准名称 %s", t.s)
	}
	return identifier(t)
}

func (p *proofParser) functionDecl(linked, static bool) {
	f := &procedure{unit: p.unit, result: p.readType(), at: p.pop(), static: static, cLink: linked}
	name := proofName(f.at)
	if f.result.mode == autoForm {
		f.at.fail("请明确指定返回类型")
	}
	if f.result.ownerRef {
		f.at.fail("请按值移交独占指针，或返回指向元素的借用")
	}
	p.expect("(")
	if p.accept("void") {
		p.expect(")")
	} else if !p.accept(")") {
		for {
			t := p.readType()
			if t.mode == voidForm || t.mode == autoForm {
				p.here().fail("不支持该参数类型")
			}
			var id token
			if s := p.here().s; s != ")" && s != "," && s != "[" {
				id = p.pop()
				proofName(id)
			}
			v := &variable{at: id, typ: t}
			if t.mode == numberForm && p.accept("[") {
				if t.logical {
					p.here().fail("暂不支持 bool 数组")
				}
				v.bound = p.parameterBound(f)
				p.expect("]")
				v.typ.mode = pointerForm
			}
			f.params = append(f.params, v)
			if len(f.params) > 32 {
				f.at.fail("内存检查最多支持 32 个参数")
			}
			if p.accept(")") {
				break
			}
			p.expect(",")
		}
	}
	if name == "main" && (len(f.params) != 0 || f.result != (proofType{k: i32}) || static) {
		f.at.fail("入口必须是 int main()")
	}
	old := p.unit.funcs[name]
	if old != nil && (!sameSignature(old, f) || old.static != static) {
		f.at.fail("函数 %s 的声明与定义不一致，暂不支持重载", name)
	}
	if old != nil {
		// A later pointer spelling must not erase a previously declared bound.
		for i, v := range f.params {
			if v.bound == (arrayBound{}) {
				v.bound = old.params[i].bound
			} else {
				old.params[i].bound = v.bound
			}
		}
	}
	if old == nil {
		if len(p.unit.funcs) >= maxFunctions {
			f.at.fail("函数超过 %d 个", maxFunctions)
		}
		p.unit.funcs[name] = f
	}
	if p.accept(";") {
		return
	}
	if old != nil && old.body != nil {
		f.at.fail("函数 %s 重复定义", name)
	}
	p.unit.funcs[name] = f
	p.unit.definitions = append(p.unit.definitions, f)
	p.fn, p.vars = f, 0
	f.body = p.readBlock(true)
	p.fn = nil
}

func sameSignature(a, b *procedure) bool {
	if a.result != b.result || a.cLink != b.cLink || len(a.params) != len(b.params) {
		return false
	}
	for i, v := range a.params {
		w := b.params[i]
		if v.typ != w.typ || v.bound != (arrayBound{}) && w.bound != (arrayBound{}) && v.bound != w.bound {
			return false
		}
	}
	return true
}

// Most scopes contain only a few variables. The declaration list is
// already needed for destruction. Add an index only for larger scopes
// and the REPL's virtual globals, which have no local destructor.
type proofBlock struct {
	body  *statement
	names map[string]*variable
}

func (b *proofBlock) find(name string) *variable {
	if b.names != nil {
		return b.names[name]
	}
	for _, v := range b.body.vars {
		if v.at.s == name {
			return v
		}
	}
	return nil
}

func (b *proofBlock) index() map[string]*variable {
	if b.names == nil {
		b.names = make(map[string]*variable, len(b.body.vars)+1)
		for _, v := range b.body.vars {
			b.names[v.at.s] = v
		}
	}
	return b.names
}

func (p *proofParser) addVar(v *variable) {
	v.fn = p.fn
	if v.at.s == "" {
		p.fn.at.fail("函数定义需要参数名")
	}
	b := &p.blocks[len(p.blocks)-1]
	if b.find(v.at.s) != nil {
		v.at.fail("%s 重复声明", v.at.s)
	}
	p.vars++
	if p.vars > 1024 {
		v.at.fail("函数局部变量超过 1024 个")
	}
	if len(b.body.vars) >= 8 || b.names != nil {
		b.index()[v.at.s] = v
	}
	b.body.vars = append(b.body.vars, v)
}

func (p *proofParser) findVar(name string) *variable {
	for i := len(p.blocks) - 1; i >= 0; i-- {
		if v := p.blocks[i].find(name); v != nil {
			return v
		}
	}
	if p.jit != nil && p.jit.regions && p.jit.Block && p.jit.Global != nil {
		if g, ok := p.jit.Global(name); ok {
			v := &variable{at: token{s: name, line: 1, column: 1}, typ: proofType{k: kind(g.Type), nativeLong: g.NativeLong, readonly: g.Constant}, fn: p.fn}
			p.blocks[0].index()[name] = v
			p.fn.params = append(p.fn.params, v)
			return v
		}
	}
	return nil
}

func (p *proofParser) beginBlock() *statement {
	s := &statement{op: "block", at: p.here()}
	p.blocks = append(p.blocks, proofBlock{body: s})
	return s
}
func (p *proofParser) endBlock() {
	p.blocks = p.blocks[:len(p.blocks)-1]
}
func (p *proofParser) readBlock(fn bool) *statement {
	b := p.beginBlock()
	p.expect("{")
	if fn {
		for _, v := range p.fn.params {
			p.addVar(v)
		}
	}
	for p.here().s != "}" {
		b.list = append(b.list, p.readStatement(true))
	}
	b.end = p.pop()
	p.endBlock()
	return b
}

func (p *proofParser) keywordStatement() *statement {
	t := p.pop()
	return &statement{at: t, op: t.s}
}

func (p *proofParser) readStatement(decl bool) *statement {
	p.enter()
	defer func() { p.depth-- }()
	at := p.here()
	if p.jit != nil && at.s == "std" && p.jit.peek(2).s == "cout" {
		// Every insertion reads its expression in source order.
		s := &statement{at: at, op: "block"}
		p.jitInsertions(func(t token, op, text string) {
			if op == "" {
				s.list = append(s.list, &statement{op: "print", at: t, x: p.readExpr(9)})
			} else if p.jit.regions {
				t.s = text
				s.list = append(s.list, &statement{op: op, at: t})
			}
		})
		if !p.jit.Block || p.here().s != "" || len(p.blocks) != 1 {
			p.expect(";")
		}
		return s
	}
	var s *statement
	switch at.s {
	case "{":
		return p.readBlock(false)
	case ";":
		return p.keywordStatement()
	case "return":
		s = p.keywordStatement()
		if p.here().s != ";" {
			s.x = p.readExpr(1)
		}
	case "break", "continue":
		if p.loopDepth == 0 {
			at.fail("只能在循环内使用 %s", at.s)
		}
		s = p.keywordStatement()
	case "if":
		s = p.keywordStatement()
		p.expect("(")
		s.x = p.readExpr(1)
		p.expect(")")
		s.body = p.readStatement(false)
		if p.accept("else") {
			s.other = p.readStatement(false)
		}
		return s
	case "while", "for":
		b := p.beginBlock()
		s = p.keywordStatement()
		p.expect("(")
		if s.op == "for" {
			if p.cpp && p.jit == nil && p.typeStart() && p.rangeForAhead() {
				p.rangeFor(b, s)
				p.endBlock()
				return b
			}
			if !p.accept(";") {
				var init *statement
				if p.typeStart() {
					init = p.localDecl()
				} else {
					init = p.simpleStatement()
				}
				b.list = append(b.list, init)
				p.expect(";")
			}
			if !p.accept(";") {
				s.x = p.readExpr(1)
				p.expect(";")
			}
			if p.here().s != ")" {
				s.step = p.simpleStatement()
			}
		} else {
			s.x = p.readExpr(1)
		}
		p.expect(")")
		p.loopDepth++
		s.body = p.readStatement(false)
		p.loopDepth--
		b.list = append(b.list, s)
		p.endBlock()
		return b
	case "delete":
		if !p.cpp {
			at.fail("delete 仅适用于 C++")
		}
		s = p.keywordStatement()
		if p.accept("[") {
			p.expect("]")
			s.op = "delete[]"
		}
		s.x = p.readExpr(1)
	default:
		if p.typeStart() {
			if !decl {
				at.fail("请在花括号内声明局部变量")
			}
			s = p.localDecl()
		} else {
			s = p.simpleStatement()
		}
	}
	if p.jit != nil && p.jit.Block && p.here().s == "" && len(p.blocks) == 1 {
		if s.op == "eval" {
			s.op = "echo"
		}
		return s
	}
	p.expect(";")
	return s
}

func (p *proofParser) localDecl() *statement {
	t := p.readType()
	first := p.declarator(t)
	if p.here().s != "," {
		return first
	}
	if t.mode != numberForm && t.mode != pointerForm && t.mode != referenceForm {
		p.here().fail("请将多个对象拆成独立的声明")
	}
	group := &statement{at: first.at, op: "block", list: []*statement{first}}
	for p.accept(",") {
		t.mode, t.fixed = numberForm, false
		if !t.logical && p.accept("*") {
			t.mode = pointerForm
			t.fixed = p.accept("const")
		} else if !t.logical && p.cpp && p.accept("&") {
			t.mode = referenceForm
		}
		group.list = append(group.list, p.declarator(t))
	}
	return group
}

func (p *proofParser) declarator(t proofType) *statement {
	if t.ownerRef {
		p.here().fail("独占指针的引用只支持函数形参，局部借用请使用 get()")
	}
	var indirect string
	if t.mode == autoForm && (p.here().s == "*" || p.here().s == "&") {
		indirect = p.pop().s
	}
	v := &variable{typ: t, at: p.pop()}
	proofName(v.at)
	if v.typ.mode == voidForm {
		v.at.fail("局部变量不能声明为 void")
	}
	s := &statement{at: v.at, op: "decl", v: v}
	if v.typ.mode == numberForm && p.accept("[") {
		if v.typ.logical {
			v.at.fail("暂不支持 bool 数组")
		}
		v.typ.mode = arrayForm
		if p.here().s != "]" {
			s.y = p.readExpr(1)
		}
		p.expect("]")
	}
	p.addVar(v)
	if p.accept("=") {
		if p.here().s == "{" {
			s.x = p.localInitList(v.typ)
		} else {
			s.x = p.readExpr(1)
		}
	} else if p.cpp && p.here().s == "{" {
		s.x = p.localInitList(v.typ)
	} else if p.cpp && p.here().s == "(" && (v.typ.mode == vectorForm || v.typ.mode == fixedArrayForm || v.typ.mode == spanForm) {
		s.x = &expression{at: p.here(), op: "construct", args: p.arguments()}
	} else if p.cpp && p.accept("(") {
		s.x = p.readExpr(1)
		p.expect(")")
	}
	if v.typ.mode == autoForm {
		if s.x == nil {
			v.at.fail("auto 缺少初始值")
		}
		switch s.x.op {
		case "first", "last", "subspan", "literal", "cast", "jitCall":
			v.typ = s.x.typ
		case "index", "front", "back", "at", "unary*", "unary&":
			if s.x.x.v == nil {
				v.at.fail("auto 需要具名对象或明确的元素类型")
			}
			v.typ = pointee(s.x.x.v.typ)
			if s.x.op == "unary&" {
				v.typ.mode = pointerForm
			}
		case "make_unique", "make_unique_for_overwrite", "new", "move":
			v.typ = s.x.typ
		case "data", "get", "release":
			if s.x.x.v == nil {
				v.at.fail("auto 需要具名容器")
			}
			v.typ = pointee(s.x.x.v.typ)
			v.typ.mode = pointerForm
		case "size":
			v.typ = p.sizeType()
		case "call":
			v.typ = s.x.callee.result
			if v.typ.mode == referenceForm {
				v.typ.mode = numberForm
			}
			if v.typ.mode == vectorRefForm {
				v.typ.mode = vectorForm
			}
		case "name":
			v.typ = s.x.v.typ
			if v.typ.mode == arrayForm {
				v.typ.mode = pointerForm
			}
			if v.typ.mode == referenceForm {
				v.typ.mode = numberForm
			}
			if v.typ.mode == vectorRefForm {
				v.typ.mode = vectorForm
			}
		default:
			v.at.fail("请使用明确的局部变量类型")
		}
		if v.typ.mode == fixedArrayRefForm {
			v.typ.mode = fixedArrayForm
		}
		if indirect == "*" && v.typ.mode != pointerForm {
			v.at.fail("auto * 必须绑定到指针")
		}
		if indirect == "&" {
			switch v.typ.mode {
			case numberForm:
				v.typ.mode = referenceForm
			case vectorForm:
				v.typ.mode = vectorRefForm
			case fixedArrayForm:
				v.typ.mode = fixedArrayRefForm
			default:
				v.at.fail("auto & 仅支持整数、array 或 vector 左值")
			}
		}
		if v.typ.mode == numberForm || v.typ.mode == vectorForm || v.typ.mode == fixedArrayForm {
			v.typ.readonly = t.readonly
		} else if t.readonly && indirect == "" {
			v.typ.fixed = true
		} else if t.readonly {
			v.typ.readonly = true
		}
	}
	return s
}

func (p *proofParser) simpleStatement() *statement {
	s := &statement{op: "eval", at: p.here()}
	prefix := p.accept("++") || p.accept("--")
	s.x = p.readExpr(1)
	if prefix {
		s.op = s.at.s
		return s
	}
	switch p.here().s {
	case "++", "--":
		if s.x.op == "unary*" && !s.x.grouped {
			s.at.fail("不支持指针自增或自减，请明确使用 (*p)++")
		}
		s.op = p.pop().s
	case "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		s.op = p.pop().s
		s.y = p.readExpr(1)
	}
	return s
}

// Count AST depth even for a left-associative chain. All later passes may
// visit such a chain recursively, independently of parenthesis depth.
func (p *proofParser) readExpr(minPrec int) *expression {
	p.enter()
	defer func() { p.depth-- }()
	x := p.readUnary()
	for n := 0; ; n++ {
		at := p.here()
		prec := binaryOperator(at.s).prec
		if prec < minPrec {
			break
		}
		if n >= 128 {
			at.fail("表达式过长")
		}
		p.pop()
		y := p.readExpr(prec + 1)
		x = &expression{at: at, op: at.s, x: x, y: y, effects: x.effects || y.effects}
	}
	if minPrec == 1 && p.here().s == "?" {
		at := p.pop()
		y := p.readExpr(1)
		p.expect(":")
		z := p.readExpr(1)
		x = &expression{at: at, op: "?:", x: x, y: y, z: z, effects: x.effects || y.effects || z.effects}
	}
	return x
}

func (p *proofParser) readUnary() *expression {
	p.enter()
	defer func() { p.depth-- }()
	at := p.pop()
	e := &expression{at: at, op: at.s}
	switch at.s {
	case "!", "~", "-", "+", "*", "&":
		e.op = "unary" + at.s
		e.x = p.readUnary()
		e.effects = e.x.effects
		return e
	case "sizeof":
		parens := p.accept("(")
		if parens && p.typeStart() {
			e.typ = p.readType()
		} else if parens {
			e.x = p.readExpr(1)
		} else {
			e.x = p.readUnary()
		}
		if parens {
			p.expect(")")
		}
		return e
	case "(":
		if p.typeStart() {
			e.typ = p.readType()
			e.op = "cast"
			p.expect(")")
			e.x = p.readUnary()
			e.effects = e.x.effects
			return e
		}
		e = p.readExpr(1)
		p.expect(")")
		e.grouped = true
	case "static_cast":
		if !p.cpp {
			at.fail("static_cast 仅适用于 C++")
		}
		p.expect("<")
		e.typ = p.readType()
		e.op = "cast"
		p.expect(">")
		p.expect("(")
		e.x = p.readExpr(1)
		p.expect(")")
		e.effects = e.x.effects
	case "new":
		if !p.cpp {
			at.fail("new 仅适用于 C++")
		}
		e.typ = p.elemType()
		e.typ.mode = pointerForm
		e.effects = true
		if p.accept("[") {
			e.typ.slice = true
			e.x = p.readExpr(1)
			p.expect("]")
		}
		if p.here().s == "{" {
			e.y = p.initList()
		} else if p.here().s == "(" {
			e.y = &expression{at: p.here(), op: "list", args: p.arguments()}
		}
	case "nullptr", "NULL":
		if at.s == "nullptr" && !p.cpp {
			at.fail("C 请使用 NULL 或 0")
		}
		e.op = "null"
	case "true", "false":
		if !p.cpp && !p.unit.headers["stdbool.h"] {
			at.fail("C 条件请使用 0 或 1")
		}
		e.op = "literal"
		e.typ.logical = p.cpp
		e.typ.k = i32
		if at.s == "true" {
			e.literal = 1
		}
	case "SIZE_MAX", "INT_MAX", "UINT_MAX", "INT_MIN":
		e.op = "literal"
		switch at.s {
		case "SIZE_MAX":
			e.typ.k = p.size
			e.literal = literalValue(p.size, -1)
		case "UINT_MAX":
			e.typ.k = u32
			e.literal = 1<<32 - 1
		case "INT_MIN":
			e.typ.k = i32
			e.literal = -1 << 31
		case "INT_MAX":
			e.typ.k = i32
			e.literal = 1<<31 - 1
		}
	default:
		if digit(at.s[0]) {
			e.op = "literal"
			e.typ.k, e.literal = integerLiteral(at, p.msvcC)
		} else {
			qualified := at.s == "std" && p.cpp
			if qualified {
				p.expect("::")
				e.at = p.pop()
			}
			if !qualified {
				e.v = p.findVar(at.s)
			}
			if e.v != nil {
				e.op = "name"
			} else {
				p.readCall(e, qualified)
			}
		}
	}
	for n := 0; p.here().s == "[" || p.here().s == "."; n++ {
		if n > 8 {
			p.here().fail("下标或成员访问嵌套过深")
		}
		at := p.pop()
		if at.s == "[" {
			idx := p.readExpr(1)
			p.expect("]")
			e = &expression{at: at, op: "index", x: e, y: idx, effects: e.effects || idx.effects}
		} else {
			if !p.cpp {
				at.fail("仅支持 C++ 独占指针的方法")
			}
			op := p.pop()
			switch op.s {
			case "get", "data", "size", "empty", "at", "front", "back", "first", "last", "subspan", "reset", "release", "push_back", "pop_back", "resize", "reserve", "clear", "fill":
			default:
				op.fail("不支持方法 %s", op.s)
			}
			var result proofType
			var args []*expression
			if op.s == "first" || op.s == "last" || op.s == "subspan" {
				result, args = p.sliceArguments(e, op)
			} else {
				args = p.arguments()
			}
			effects := e.effects
			switch op.s {
			case "reset", "release", "push_back", "pop_back", "resize", "reserve", "clear", "fill":
				effects = true
			}
			for _, a := range args {
				effects = effects || a.effects
			}
			e = &expression{at: op, op: op.s, x: e, args: args, effects: effects, typ: result}
		}
	}
	return e
}

func (p *proofParser) localInitList(t proofType) *expression {
	if t.mode == fixedArrayForm {
		next := p.lexer
		if next.next().s == "{" {
			p.expect("{")
			inner := p.initList()
			p.accept(",")
			p.expect("}")
			return inner
		}
	}
	return p.initList()
}

func (p *proofParser) initList() *expression {
	e := &expression{at: p.here(), op: "list"}
	p.expect("{")
	for !p.accept("}") {
		a := p.readExpr(1)
		e.args = append(e.args, a)
		e.effects = e.effects || a.effects
		if len(e.args) > 4096 {
			e.at.fail("初始值超过 4096 个")
		}
		if p.accept("}") {
			break
		}
		p.expect(",")
	}
	return e
}

func (p *proofParser) arguments() []*expression {
	var args []*expression
	p.expect("(")
	if !p.accept(")") {
		for {
			args = append(args, p.readExpr(1))
			if len(args) > 32 {
				p.here().fail("实参超过 32 个")
			}
			if p.accept(")") {
				break
			}
			p.expect(",")
		}
	}
	return args
}

func (p *proofParser) readCall(e *expression, qualified bool) {
	if p.jit != nil && (!p.jit.regions || p.jitNumericCall(e, qualified)) {
		p.jitCallValue(e, qualified)
		return
	}
	t := e.at
	e.op = t.s
	e.effects = true
	switch t.s {
	case "memset", "memcpy", "memmove":
		if !p.unit.headers["string.h"] && !p.unit.headers["cstring"] {
			t.fail("使用 %s 需要先包含 <string.h> 或 <cstring>", t.s)
		}
	case "malloc", "calloc", "free", "realloc":
		if !p.unit.headers["stdlib.h"] && !p.unit.headers["cstdlib"] {
			t.fail("使用 %s 需要先包含 <stdlib.h> 或 <cstdlib>", t.s)
		}
	case "make_unique", "make_unique_for_overwrite", "move":
		if !qualified {
			p.userCall(e)
			return
		}
		if t.s != "move" {
			if !p.unit.headers["memory"] {
				t.fail("std::%s 需要 <memory>", t.s)
			}
			e.typ = p.uniqueType()
		}
	default:
		if qualified {
			t.fail("不支持 std::%s", t.s)
		}
		p.userCall(e)
		return
	}
	e.args = p.arguments()
	if e.op == "move" {
		if len(e.args) != 1 || e.args[0].op != "name" || e.args[0].v.typ.mode != uniqueForm {
			t.fail("std::move 仅支持具名 unique_ptr")
		}
		e.typ = e.args[0].v.typ
		if e.typ.ownerRef {
			t.unsafe("不能从借用的独占指针移交所有权")
		}
	}
}

func (p *proofParser) userCall(e *expression) {
	e.op = "call"
	name := identifier(e.at)
	e.callee = p.unit.funcs[name]
	if e.callee == nil || name == "main" {
		e.at.fail("无法验证调用 %s，请先提供函数声明和可检查的定义", name)
	}
	e.args = p.arguments()
	if len(e.args) != len(e.callee.params) {
		e.at.fail("%s 的实参与形参数量不符", name)
	}
	p.fn.calls = append(p.fn.calls, e)
}
