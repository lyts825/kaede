package kcc

import (
	"math"
	"strconv"
	"strings"
)

var operators = map[string]struct {
	prec int
	op   opcode
}{
	"||": {1, opJnz}, "&&": {2, opJz},
	"|": {3, opOr}, "^": {4, opXor}, "&": {5, opAnd},
	"==": {6, opEQ}, "!=": {6, opNE},
	"<": {7, opLT}, "<=": {7, opLE}, ">": {7, opGT}, ">=": {7, opGE},
	"<<": {8, opShl}, ">>": {8, opShr},
	"+": {9, opAdd}, "-": {9, opSub},
	"*": {10, opMul}, "/": {10, opDiv}, "%": {10, opRem},
}

func (p *parser) literal(k kind, n int64) int {
	dst := p.allocate(k)
	p.emit(inst{op: opConst, dst: dst, value: n})
	return dst
}

// A long-long suffix must use the same case for both letters. A single
// L has a platform-dependent width and is left to the external compiler.
var normalizeSuffix = strings.NewReplacer("u", "U", "ll", "LL")

func (p *parser) integer(t token) int {
	s := strings.TrimRight(t.s, "uUlL")
	suffix := normalizeSuffix.Replace(t.s[len(s):])
	switch suffix {
	case "", "U", "LL", "ULL", "LLU":
	default:
		t.fail("不支持的整数后缀 %q", suffix)
	}
	base := 10
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		base, s = 16, s[2:]
	} else if s[0] == '0' {
		base = 8
	}
	n, err := strconv.ParseUint(s, base, 64)
	if err != nil {
		t.fail("不支持的整数字面量 %q", t.s)
	}
	if strings.Contains(suffix, "U") {
		if suffix == "U" && n <= math.MaxUint32 {
			return p.literal(u32, int64(n))
		}
		return p.literal(u64, int64(n))
	}
	if suffix == "" {
		if n <= math.MaxInt32 {
			return p.literal(i32, int64(n))
		}
		// cl in C mode may assign unsigned int instead of a wider signed
		// type to unsuffixed decimals. Defer this case to the actual driver.
		if p.msvcC && base == 10 && n <= math.MaxUint32 {
			t.fail("MSVC C 模式下请用 LL 或 U 明确整数字面量的类型")
		}
		if base != 10 && n <= math.MaxUint32 {
			return p.literal(u32, int64(n))
		}
	}
	if n <= math.MaxInt64 {
		return p.literal(i64, int64(n))
	}
	if base == 10 {
		t.fail("十进制有符号整数 %q 超出范围", t.s)
	}
	return p.literal(u64, int64(n))
}

func (p *parser) convert(x int, k kind) int {
	if p.slots[x] == k {
		return x
	}
	dst := p.allocate(k)
	p.emit(inst{op: opMov, dst: dst, x: x})
	return dst
}

func (p *parser) binary(op opcode, x, y int) int {
	k := p.slots[x]
	if op != opShl && op != opShr {
		// The four kinds are ordered by the usual arithmetic conversions:
		// i64 can represent every u32, but u32 takes precedence over i32.
		k = max(k, p.slots[y])
		x, y = p.convert(x, k), p.convert(y, k)
	}
	if op >= opEQ && op <= opGE {
		k = i32
	}
	dst := p.allocate(k)
	p.emit(inst{op: op, dst: dst, x: x, y: y})
	return dst
}

func (p *parser) expression(minPrec int) int {
	p.enter()
	defer func() { p.depth-- }()
	x := p.primary()
	for {
		operator := operators[p.here().s]
		if operator.prec < minPrec {
			break
		}
		p.pop()
		if operator.op == opJz || operator.op == opJnz {
			// Initialize the result for the short-circuit path. The right
			// operand is only evaluated on the other path.
			var result int64
			if operator.op == opJnz {
				result = 1
			}
			dst := p.literal(i32, result)
			skip := p.emit(inst{op: operator.op, x: x})
			y := p.expression(operator.prec + 1)
			p.emit(inst{op: opNE, dst: dst, x: y, y: p.literal(p.slots[y], 0)})
			p.patch(skip)
			x = dst
		} else {
			x = p.binary(operator.op, x, p.expression(operator.prec+1))
		}
	}
	if minPrec == 1 && p.accept("?") {
		other := p.emit(inst{op: opJz, x: x})
		yes := p.expression(1)
		first := p.emit(inst{op: opMov, x: yes})
		end := p.emit(inst{op: opJmp})
		p.expect(":")
		p.patch(other)
		no := p.expression(1)
		x = p.allocate(max(p.slots[yes], p.slots[no]))
		p.code[first].dst = x
		p.emit(inst{op: opMov, dst: x, x: no})
		p.patch(end)
	}
	return x
}

func (p *parser) primary() int {
	t := p.pop()
	switch t.s {
	case "(":
		if scalarStart(p.here().s) {
			k := p.scalar()
			p.expect(")")
			return p.convert(p.expression(11), k)
		}
		x := p.expression(1)
		p.expect(")")
		return x
	case "+", "-", "!", "~":
		x := p.expression(11)
		k := p.slots[x]
		if t.s == "+" {
			return x
		}
		if t.s == "!" {
			return p.binary(opEQ, x, p.literal(k, 0))
		}
		op := opNeg
		if t.s == "~" {
			op = opNot
		}
		dst := p.allocate(k)
		p.emit(inst{op: op, dst: dst, x: x})
		return dst
	case "true", "false":
		if p.cpp {
			if t.s == "true" {
				return p.literal(i32, 1)
			}
			return p.literal(i32, 0)
		}
	case "static_cast":
		if p.cpp {
			p.expect("<")
			k := p.scalar()
			p.expect(">")
			p.expect("(")
			x := p.expression(1)
			p.expect(")")
			return p.convert(x, k)
		}
	}
	if digit(t.s[0]) {
		return p.integer(t)
	}
	return p.lookup(t).slot
}

// Keep mutations in statements and for clauses. Expressions never change
// an operand that another subexpression might still read.
func (p *parser) action() {
	name := p.pop()
	var op token
	if name.s == "++" || name.s == "--" {
		op, name = name, p.pop()
	} else {
		op = p.pop()
	}
	b := p.lookup(name)
	if b.constant {
		name.fail("不能修改常量 %s", name.s)
	}
	var x int
	switch op.s {
	case "++", "--":
		x = p.binary(operators[op.s[:1]].op, b.slot, p.literal(i32, 1))
	case "=":
		x = p.expression(1)
	case "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		x = p.binary(operators[strings.TrimSuffix(op.s, "=")].op, b.slot, p.expression(1))
	default:
		op.fail("需要赋值或自增减运算符，读到 %q", op.s)
	}
	p.emit(inst{op: opMov, dst: b.slot, x: x})
}
