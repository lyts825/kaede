package builtinjit

import (
	"math"
	"strconv"
	"strings"
	"text/scanner"
)

var precedence = map[string]int{
	"||": 1, "&&": 2, "|": 3, "^": 4, "&": 5,
	"==": 6, "!=": 6, "<": 7, "<=": 7, ">": 7, ">=": 7,
	"+": 8, "-": 8, "*": 9, "/": 9, "%": 9,
}

// 逻辑运算先跳过不需要的右操作数。即使右侧包含函数调用，也不会产生额外副作用。
// Short-circuit the right operand, including any side effects of inlined calls.
func (c *compiler) expression(minPrec int) value {
	c.enter()
	defer c.leave()
	lhs := c.primary()
	for precedence[c.here().s] >= minPrec {
		op := c.pop()
		prec := precedence[op.s]
		if op.s == "&&" || op.s == "||" {
			dst := c.allocate(boolean)
			c.assign(op.position, dst, lhs)
			branch := "zero"
			if op.s == "||" {
				branch = "nonzero"
			}
			skip := c.branch(branch, dst, 0)
			c.assign(op.position, dst, c.expression(prec+1))
			c.patch(skip)
			lhs = dst
		} else {
			lhs = c.binary(op, lhs, c.expression(prec+1))
		}
	}
	if minPrec == 1 && c.here().s == "?" {
		at := c.pop().position
		// 两个分支先分开生成，得知公共类型后再补上真分支的目标槽。
		// Emit separate arms and fill the true destination once the common type is known.
		other := c.branch("zero", c.convert(at, lhs, boolean), 0)
		yes := c.expression(1)
		first := c.emit(instruction{op: "move", at: at, x: yes})
		end := c.branch("jump", value{}, 0)
		c.expect(":")
		c.patch(other)
		no := c.expression(1)
		lhs = c.allocate(max(yes.kind, no.kind))
		c.code[first].dst = lhs
		c.assign(at, lhs, no)
		c.patch(end)
	}
	return lhs
}

func (c *compiler) integerLiteral(v value) (uint64, bool) {
	if v.kind != integer && v.kind != wide {
		return 0, false
	}
	if c.constants != nil {
		if n, ok := c.constants[v]; ok {
			return n, true
		}
	}
	if len(c.code) > 0 {
		last := &c.code[len(c.code)-1]
		if last.op == "literal" && last.dst == v {
			return last.bits, true
		}
	}
	return 0, false
}

func (c *compiler) binary(op token, x, y value) value {
	k := max(x.kind, y.kind, integer)
	if k == real && (op.s == "%" || op.s == "&" || op.s == "|" || op.s == "^") {
		op.fail("%s requires integer operands", op.s)
	}
	if (op.s == "/" || op.s == "%") && k != real {
		if n, ok := c.integerLiteral(y); ok {
			if name := constantDivision(k, n, false, op.s == "%"); name != "" {
				x = c.convert(op.position, x, k)
				dst := c.allocate(k)
				c.emit(instruction{op: name, at: op.position, dst: dst, x: x, bits: n})
				return dst
			}
		}
	}
	x = c.convert(op.position, x, k)
	y = c.convert(op.position, y, k)
	if precedence[op.s] == 6 || precedence[op.s] == 7 {
		k = boolean
	}
	dst := c.allocate(k)
	c.emit(instruction{op: op.s, at: op.position, dst: dst, x: x, y: y})
	return dst
}

func (c *compiler) unary(op token, x value) value {
	switch op.s {
	case "!":
		x = c.convert(op.position, x, boolean)
	case "sqrt":
		x = c.convert(op.position, x, real)
	case "~":
		if x.kind == real {
			op.fail("~ requires an integer operand")
		}
		fallthrough
	default:
		x = c.convert(op.position, x, max(x.kind, integer))
	}
	if op.s == "+" {
		return x
	}
	if op.s == "-" {
		// Fold only a fresh literal. Keep the runtime overflow guard for -MIN.
		if len(c.code) > 0 && (x.kind == integer || x.kind == wide) {
			v := &c.code[len(c.code)-1]
			if v.op == "literal" && v.dst == x && int64(v.bits) != math.MinInt64 && (x.kind != integer || int32(v.bits) != math.MinInt32) {
				v.bits = -v.bits
				return x
			}
		}
		op.s = "neg"
	}
	dst := c.allocate(x.kind)
	c.emit(instruction{op: op.s, at: op.position, dst: dst, x: x})
	return dst
}

func (c *compiler) primary() value {
	t := c.pop()
	switch t.s {
	case "(":
		v := c.expression(1)
		c.expect(")")
		return v
	case "+", "-", "!", "~":
		return c.unary(t, c.expression(10))
	case "true":
		return c.literal(boolean, 1)
	case "false":
		return c.literal(boolean, 0)
	case "static_cast":
		c.expect("<")
		k := c.scalar()
		c.expect(">")
		c.expect("(")
		x := c.expression(1)
		c.expect(")")
		return c.convert(t.position, x, k)
	case "std":
		c.expect("::")
		fn := c.pop()
		if fn.s != "abs" && fn.s != "sqrt" {
			fn.fail("the built-in JIT does not support std::%s", fn.s)
		}
		c.expect("(")
		x := c.expression(1)
		c.expect(")")
		return c.unary(fn, x)
	}
	switch t.tag {
	case scanner.Int:
		s := strings.TrimSuffix(t.s, "LL")
		n, err := strconv.ParseInt(s, 0, 64)
		if err != nil || strings.Contains(s, "_") || strings.HasPrefix(strings.ToLower(s), "0o") {
			t.fail("unsupported integer literal %q", t.s)
		}
		if s == t.s && n > math.MaxInt32 && s[0] == '0' {
			t.fail("unsupported integer literal %q", t.s)
		}
		k := integer
		if n > math.MaxInt32 || s != t.s {
			k = wide
		}
		return c.literal(k, uint64(n))
	case scanner.Float:
		n, err := strconv.ParseFloat(t.s, 64)
		if err != nil || strings.Contains(t.s, "_") {
			t.fail("unsupported floating-point literal %q", t.s)
		}
		return c.literal(real, math.Float64bits(n))
	case scanner.Ident:
		if !c.accept("(") {
			return c.lookup(t).value
		}
		f := c.functions.get(t.s)
		if f == nil {
			t.fail("function %s is not yet defined or is called recursively", t.s)
		}
		if f.result.kind == unsignedInt || f.result.kind == unsignedWide {
			t.fail("the builtin backend accepts only signed integer results. Add a KCC function that returns a signed integer for %s", t.s)
		}
		var args []value
		if !c.accept(")") {
			for {
				args = append(args, c.expression(1))
				if c.accept(")") {
					break
				}
				c.expect(",")
			}
		}
		return c.inline(t, f, args)
	default:
		t.fail("expected a numeric expression, got %q", t.s)
		return value{}
	}
}

func (c *compiler) resolve(name string) (binding, bool) {
	if l := c.locals; l != nil && l.n >= 0 {
		if b := l.find(name, 0); b != nil {
			return *b, true
		}
		return binding{}, false
	}
	for i := len(c.scopes) - 1; i >= 0; i-- {
		if b, ok := c.scopes[i][name]; ok {
			return b, true
		}
	}
	return binding{}, false
}

func (c *compiler) lookup(t token) binding {
	b, ok := c.resolve(t.s)
	if !ok {
		t.fail("variable %s has not been declared", t.s)
	}
	if b.kind == invalid {
		t.fail("variable %s has not been initialized", t.s)
	}
	if b.kind == unsignedInt || b.kind == unsignedWide || b.kind == nativeUnsignedLong {
		t.fail("unsigned variable %s can only be used in KCC integer expressions", t.s)
	}
	if b.kind == nativeLong {
		b.kind = wide
	}
	return b
}

// 赋值和自增减只允许用作独立语句或 for 子句，避免表达式内不明确的求值顺序。
// Limit mutation to statements and for clauses so operand evaluation has no ambiguous writes.
func (c *compiler) action(echo bool) {
	t := c.here()
	var name, op token
	if t.s == "++" || t.s == "--" {
		op, name = c.pop(), c.name()
	} else if t.tag == scanner.Ident {
		switch c.tokens[1].s {
		case "++", "--", "=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=":
			name, op = c.name(), c.pop()
		}
	}
	if op.s == "" {
		v := c.expression(1)
		if echo && c.here().tag == scanner.EOF {
			c.emit(instruction{op: "echo", at: t.position, x: v})
		}
		return
	}
	b := c.lookup(name)
	if b.constant {
		name.fail("cannot modify constant %s", name.s)
	}
	var x value
	if op.s == "++" || op.s == "--" {
		if b.kind == boolean {
			op.fail("bool does not support increment or decrement")
		}
		x = c.literal(integer, 1)
	} else {
		x = c.expression(1)
	}
	if op.s != "=" {
		op.s = op.s[:1]
		x = c.binary(op, b.value, x)
	}
	c.assign(op.position, b.value, x)
}
