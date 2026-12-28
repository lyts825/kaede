package builtinjit

import (
	"maps"
	"strconv"
	"strings"
	"text/scanner"
)

func isType(s string) bool {
	switch s {
	case "int", "long", "double", "bool", "auto":
		return true
	}
	return false
}

func (c *compiler) scalar() kind {
	t := c.pop()
	switch t.s {
	case "int":
		return integer
	case "double":
		return real
	case "bool":
		return boolean
	case "long":
		c.expect("long")
		c.accept("int")
		return wide
	}
	t.fail("expected int, long long, bool, or double, got %q", t.s)
	return invalid
}

func (c *compiler) unit(plan *selection) error {
	for c.here().tag != scanner.EOF {
		if c.accept("#") {
			c.include(plan)
			continue
		}
		if plan != nil {
			done, err := plan.compileUnit(c)
			if err != nil || done {
				return err
			}
		} else if c.builtinUnit() {
			return nil
		}
	}
	if !c.interactive {
		c.here().fail("missing int main() entry point")
	}
	return nil
}

func (c *compiler) include(plan *selection) {
	// 只识别内置名称，不打开任何头文件或执行宏。
	// Recognize built-ins without opening headers or expanding macros.
	c.expect("include")
	c.expect("<")
	h := c.pop()
	if h.s != "iostream" && h.s != "cmath" {
		if plan == nil || plan.mode == Builtin {
			h.fail("the built-in JIT does not support header %q", h.s)
		}
		switch h.s {
		case "memory", "utility", "cstdlib", "new", "cstddef", "cstdint", "climits":
		case "stdlib", "stdint", "stddef", "limits":
			c.expect(".")
			c.expect("h")
		default:
			h.fail("the built-in JIT does not support header %q", h.s)
		}
	}
	c.expect(">")
	if c.here().tag != scanner.EOF && c.here().line == h.line {
		c.here().fail("unexpected text after the include directive")
	}
}

func (c *compiler) builtinUnit() bool {
	if c.interactive && !c.startsFunction() {
		c.statement(true)
		return false
	}
	result := c.scalar()
	name := c.name()
	if name.s != "main" {
		c.function(name, result)
		return false
	}
	if c.interactive || result != integer {
		name.fail("the script entry point must be int main()")
	}
	c.expect("(")
	c.accept("void")
	c.expect(")")
	// Keep the small output buffer for a short main. For longer bodies,
	// include a bounded allowance for inlined helpers.
	if cap(c.code) == 0 || len(c.tokens) > 12 || c.retained != 0 {
		hint := max(len(c.tokens)/2, len(c.tokens)/4+min(c.retained, 32))
		c.code = make([]instruction, 0, min(64, hint+4))
	}
	c.result = c.literal(integer, 0)
	c.body(true)
	if c.here().tag != scanner.EOF {
		c.here().fail("put main at the end of the file")
	}
	return true
}

func (c *compiler) startsFunction() bool {
	if !isType(c.here().s) {
		return false
	}
	i := 1
	if c.here().s == "long" {
		i++
		if len(c.tokens) > i && c.tokens[i].s == "int" {
			i++
		}
	}
	return len(c.tokens) > i+1 && c.tokens[i+1].s == "("
}

func (c *compiler) function(name token, result kind) {
	if c.functions.get(name.s) != nil {
		name.fail("duplicate definition of function %s", name.s)
	}
	if _, ok := c.scopes[0][name.s]; ok {
		name.fail("%s is already a variable", name.s)
	}
	// 参数从槽 0 开始分配，每次调用时由 inline 重定位。
	// Parameter slots start at zero and are relocated by inline at each call site.
	fn := &compiler{routine: c.helper(true), tokens: c.tokens, scopes: []scope{nil}, functions: c.functions}
	fn.expect("(")
	if !fn.accept(")") {
		for {
			constant := fn.accept("const")
			k := fn.scalar()
			param := fn.name()
			v := fn.allocate(k)
			fn.declare(param, binding{v, constant})
			fn.params = append(fn.params, v)
			if fn.accept(")") {
				break
			}
			fn.expect(",")
		}
	}
	fn.result = fn.allocate(result)
	fn.body(false)
	c.tokens = fn.tokens
	c.retain(name, fn.routine)
}

func (c *compiler) body(main bool) {
	c.expect("{")
	for c.here().s != "}" {
		c.statement(false)
	}
	closeBrace := c.pop()
	// main 隐式返回 0。其他函数若执行到末尾则停止，避免读到上一次调用的结果。
	// main implicitly returns zero. Trap fallthrough in helpers instead of reusing a stale result.
	if !main {
		c.emit(instruction{op: "missing", at: closeBrace.position})
	}
	for i := range c.code {
		if c.code[i].op == "return" {
			c.code[i].op = "jump"
			c.patch(i)
		}
	}
}

// File locals never escape the compiler. Keep the first few declarations
// together. Larger scopes switch to the usual maps, as do all REPL inputs.
type fileLocals struct {
	n       int
	entries [4]struct {
		name  string
		depth int
		value binding
	}
}

func (l *fileLocals) find(name string, minDepth int) *binding {
	for i := l.n - 1; i >= 0 && l.entries[i].depth >= minDepth; i-- {
		if l.entries[i].name == name {
			return &l.entries[i].value
		}
	}
	return nil
}

func (l *fileLocals) expand(scopes []scope) {
	for i := range l.entries {
		e := &l.entries[i]
		if scopes[e.depth] == nil {
			scopes[e.depth] = scope{}
		}
		scopes[e.depth][e.name] = e.value
	}
	l.n = -1
}

func (c *compiler) popScope() {
	depth := len(c.scopes) - 1
	if l := c.locals; l != nil {
		for l.n > 0 && l.entries[l.n-1].depth == depth {
			l.n--
		}
	}
	c.scopes = c.scopes[:depth]
}

func (c *compiler) declare(name token, b binding) *binding {
	depth := len(c.scopes) - 1
	local := c.scopes[depth]
	if _, ok := local[name.s]; ok || c.functions.get(name.s) != nil || name.s == "main" {
		name.fail("name %s is already in use", name.s)
	}
	if !c.interactive && c.locals == nil && c.scopes[0] == nil {
		c.locals = new(fileLocals)
	}
	if l := c.locals; l != nil && l.n >= 0 {
		if l.find(name.s, depth) != nil {
			name.fail("name %s is already in use", name.s)
		}
		if l.n < len(l.entries) {
			entry := &l.entries[l.n]
			l.n++
			entry.name, entry.depth, entry.value = name.s, depth, b
			return &entry.value
		}
		l.expand(c.scopes)
		local = c.scopes[depth]
	}
	if local == nil {
		local = scope{}
		c.scopes[depth] = local
	} else if depth == 0 && c.sharedGlobals {
		local = maps.Clone(local)
		c.scopes[0] = local
		c.sharedGlobals = false
	}
	local[name.s] = b
	return nil
}

func (c *compiler) declaration() {
	constant := c.accept("const")
	k := invalid
	if !c.accept("auto") {
		k = c.scalar()
	}
	for {
		name := c.name()
		// 先占用变量名，让自引用初始化报错，不误读外层的同名变量。
		// Reserve the name to catch self-initialization even when shadowing another variable.
		small := c.declare(name, binding{})
		c.expect("=")
		v := c.expression(1)
		typ := k
		if typ == invalid {
			typ = v.kind
		}
		dst := c.allocate(typ)
		if constant && (typ == integer || typ == wide) {
			if n, ok := c.integerLiteral(v); ok {
				if typ == integer {
					n = uint64(int32(n))
				}
				if c.constants == nil {
					c.constants = make(map[value]uint64)
				}
				c.constants[dst] = n
			}
		}
		c.assign(name.position, dst, v)
		if small != nil {
			*small = binding{dst, constant}
		} else {
			c.scopes[len(c.scopes)-1][name.s] = binding{dst, constant}
		}
		if !c.accept(",") {
			return
		}
		if k == invalid {
			name.fail("auto can declare only one variable at a time")
		}
	}
}

func (c *compiler) condition() value {
	t := c.here()
	return c.convert(t.position, c.expression(1), boolean)
}

func (c *compiler) scoped() {
	if c.here().s == "{" {
		c.statement(false) // The block provides its own scope.
		return
	}
	// Allocate names on the first declaration. A body that only
	// updates outer variables needs no new name storage.
	c.scopes = append(c.scopes, nil)
	c.statement(false)
	c.popScope()
}

func (c *compiler) statement(top bool) {
	c.enter()
	defer c.leave()
	t := c.here()
	switch t.s {
	case ";":
		c.pop()
		return
	case "{":
		c.pop()
		c.scopes = append(c.scopes, nil)
		for !c.accept("}") {
			c.statement(false)
		}
		c.popScope()
		return
	case "if":
		c.pop()
		c.expect("(")
		skip := c.branch("zero", c.condition(), 0)
		c.expect(")")
		c.scoped()
		if c.accept("else") {
			end := c.branch("jump", value{}, 0)
			c.patch(skip)
			c.scoped()
			c.patch(end)
		} else {
			c.patch(skip)
		}
		return
	case "for", "while":
		c.parseLoop(c.pop().s == "for")
		return
	case "break", "continue":
		c.pop()
		if c.loop == nil {
			t.fail("%s is allowed only inside a loop", t.s)
		}
		if t.s == "break" {
			c.loop.breaks = append(c.loop.breaks, c.branch("jump", value{}, 0))
		} else {
			c.branch("jump", value{}, c.loop.next)
		}
	case "return":
		c.pop()
		if c.result.kind == invalid {
			t.fail("return is allowed only inside a function")
		}
		c.assign(t.position, c.result, c.expression(1))
		c.branch("return", value{}, 0)
	default:
		switch {
		case isType(t.s) || t.s == "const":
			c.declaration()
		case t.s == "std" && len(c.tokens) > 2 && c.tokens[2].s == "cout":
			c.output()
		default:
			c.action(top)
		}
	}
	if !top || c.here().tag != scanner.EOF {
		c.expect(";")
	}
}

// for 的增量段放在条件与循环体之间。首次进入跳过增量，continue 直接回到增量段。
// Place the update before the body. Skip it on first entry, and target it directly on continue.
func (c *compiler) parseLoop(counted bool) {
	c.native = true
	c.scopes = append(c.scopes, nil)
	c.expect("(")
	if counted && !c.accept(";") {
		if isType(c.here().s) || c.here().s == "const" {
			c.declaration()
		} else {
			c.action(false)
		}
		c.expect(";")
	}
	outer := c.loop
	start := len(c.code)
	c.loop = &loop{next: start}
	exit := -1
	if !counted || c.here().s != ";" {
		exit = c.branch("zero", c.condition(), 0)
		c.code[exit].loopGuard = true
	}
	if counted {
		c.expect(";")
		if c.here().s != ")" {
			first := c.branch("jump", value{}, 0)
			c.loop.next = len(c.code)
			c.action(false)
			c.branch("jump", value{}, start)
			c.patch(first)
		}
	}
	c.expect(")")
	c.scoped()
	c.branch("jump", value{}, c.loop.next)
	if exit >= 0 {
		c.patch(exit)
	}
	for _, j := range c.loop.breaks {
		c.patch(j)
	}
	c.loop = outer
	c.popScope()
}

// 输出指令交回 Go 写入，机器码无需持有字符串指针或调用宿主库。
// Hand output back to Go so generated code needs no string pointers or host calls.
func (c *compiler) output() {
	c.expect("std")
	c.expect("::")
	c.expect("cout")
	for {
		c.expect("<<")
		t := c.here()
		i := instruction{op: "print", at: t.position}
		switch {
		case t.tag == scanner.String || t.tag == scanner.Char:
			c.pop()
			s, err := strconv.Unquote(t.s)
			if err != nil || strings.ContainsRune(s, 0) || t.tag == scanner.Char && len(s) != 1 {
				t.fail("unsupported output literal")
			}
			i.text = s
		case t.s == "std" && len(c.tokens) > 2 && c.tokens[2].s == "endl":
			c.expect("std")
			c.expect("::")
			c.expect("endl")
			i.op, i.text = "endl", "\n"
		default:
			// << 的优先级高于比较运算。输出比较结果时要加括号。
			// << binds tighter than comparisons. Parenthesize comparisons in output.
			i.x = c.expression(8)
		}
		c.emit(i)
		if c.here().s != "<<" {
			return
		}
	}
}
