package kcc

import (
	"math"
	"strconv"
)

// Most lookups are single punctuation or the end of an expression.
type operator struct {
	prec int
	op   opcode
}

var singleOperators = [256]operator{
	'|': {3, opOr}, '^': {4, opXor}, '&': {5, opAnd},
	'<': {7, opLT}, '>': {7, opGT},
	'+': {9, opAdd}, '-': {9, opSub},
	'*': {10, opMul}, '/': {10, opDiv}, '%': {10, opRem},
}

func binaryOperator(s string) operator {
	if len(s) == 1 {
		return singleOperators[s[0]]
	}
	switch s {
	case "||":
		return operator{1, opJnz}
	case "&&":
		return operator{2, opJz}
	case "==":
		return operator{6, opEQ}
	case "!=":
		return operator{6, opNE}
	case "<=":
		return operator{7, opLE}
	case ">=":
		return operator{7, opGE}
	case "<<":
		return operator{8, opShl}
	case ">>":
		return operator{8, opShr}
	}
	return operator{}
}

func (p *parser) literal(k kind, n int64) int {
	dst := p.allocate(k)
	p.emit(inst{op: opConst, dst: dst, value: n})
	return dst
}

// A long-long suffix must use the same case for both letters. A single
// L has a platform-dependent width and is left to the external compiler.
func (p *parser) integer(t token) int {
	return p.literal(integerLiteral(t, p.msvcC))
}

func integerLiteral(t token, msvcC bool) (kind, int64) {
	s := t.s
	// Every unsuffixed nonzero decimal with at most nine digits fits
	// signed int on all supported targets. Retain octal and suffix rules.
	if len(s) == 1 && digit(s[0]) {
		return i32, int64(s[0] - '0')
	}
	if len(s) <= 9 && s[0] != '0' {
		var n int64
		for j := 0; j < len(s); j++ {
			if !digit(s[j]) {
				break
			}
			n = n*10 + int64(s[j]-'0')
			if j+1 == len(s) {
				return i32, n
			}
		}
	}
	for len(s) > 0 && (s[len(s)-1]|32 == 'u' || s[len(s)-1]|32 == 'l') {
		s = s[:len(s)-1]
	}
	suffix := t.s[len(s):]
	unsigned := false
	switch suffix {
	case "", "ll", "LL":
	case "u", "U", "ull", "uLL", "Ull", "ULL", "llu", "llU", "LLu", "LLU":
		unsigned = true
	default:
		t.fail("unsupported integer suffix %q", suffix)
	}
	base := 10
	if len(s) > 1 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		base, s = 16, s[2:]
	} else if s[0] == '0' {
		base = 8
	}
	n, err := strconv.ParseUint(s, base, 64)
	if err != nil {
		t.fail("unsupported integer literal %q", t.s)
	}
	if unsigned {
		if len(suffix) == 1 && n <= math.MaxUint32 {
			return u32, int64(n)
		}
		return u64, int64(n)
	}
	if suffix == "" {
		if n <= math.MaxInt32 {
			return i32, int64(n)
		}
		// cl in C mode may assign unsigned int instead of a wider signed
		// type to unsuffixed decimals. Defer this case to the actual driver.
		if msvcC && base == 10 && n <= math.MaxUint32 {
			t.fail("use LL or U to specify the integer literal type in MSVC C mode")
		}
		if base != 10 && n <= math.MaxUint32 {
			return u32, int64(n)
		}
	}
	if n <= math.MaxInt64 {
		return i64, int64(n)
	}
	if base == 10 {
		t.fail("signed decimal integer %q is out of range", t.s)
	}
	return u64, int64(n)
}

// A newly emitted literal owns its slot until another instruction reads it.
// Fold integer casts before emitting the operation so both backends see the
// actual divisor width, e.g. an unsigned long long divided by the literal 7.
func (p *parser) foldLiteral(x int, k kind, op opcode) bool {
	if len(p.code) == 0 {
		return false
	}
	last := &p.code[len(p.code)-1]
	if last.op != opConst || last.dst != x {
		return false
	}
	v := last.value
	if op == opNeg {
		if k == i32 && v == math.MinInt32 || k == i64 && v == math.MinInt64 {
			return false
		}
		v = -v
	} else if op == opNot {
		v = ^v
	}
	p.slots[x], last.value = k, literalValue(k, v)
	// A unary operation or conversion on a folded binary expression would
	// have emitted an instruction. A declaration has already allocated its
	// destination and charges its own move.
	if last.x == foldedExpression && x == len(p.slots)-1 {
		p.chargeInstruction()
	}
	return true
}

func (p *parser) convert(x int, k kind) int {
	if p.slots[x] == k || p.foldLiteral(x, k, opMov) {
		return x
	}
	dst := p.allocate(k)
	p.emit(inst{op: opMov, dst: dst, x: x})
	return dst
}

func (p *parser) binary(op opcode, x, y int) int {
	// Materialize a named divisor at its use, so Wasm sees a literal on the
	// operand stack even when the declaration precedes the loop.
	if op == opDiv || op == opRem {
		if n, ok := p.constants[y]; ok {
			if n.folded {
				// Keep the original conversions in the budget. The copy of
				// the newly folded divisor is introduced only by lowering.
				x = p.convert(x, max(p.slots[x], p.slots[y]))
				y = p.allocate(p.slots[y])
				p.code = append(p.code, inst{op: opConst, dst: y, x: foldedExpression, value: n.value})
			} else {
				y = p.literal(p.slots[y], n.value)
			}
		}
	}
	// Capture the inputs before conversions. Only two fresh, adjacent
	// literals can be removed without crossing a control-flow boundary.
	end, left, right := len(p.code), x, y
	fresh := left+1 == right && right == len(p.slots)-1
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
	// Emit first so even a completely folded expression consumes its
	// original instruction budget, including any implicit conversions.
	if !fresh || end < 2 || op < opAdd || op > opShr {
		return dst
	}
	a, b := p.code[end-2], p.code[end-1]
	if a.op != opConst || a.dst != left || b.op != opConst || b.dst != right {
		return dst
	}
	v, ok := foldInteger(op, k, a.value, b.value)
	if !ok {
		return dst
	}
	p.slots = p.slots[:left+1]
	p.slots[left] = k
	p.code = p.code[:end-1]
	p.code[end-2] = inst{op: opConst, dst: left, x: foldedExpression, value: v}
	return left
}

func (p *parser) expression(minPrec int) int {
	p.enter()
	defer func() { p.depth-- }()
	start := len(p.code)
	// KCC represents both bool and int in an i32 slot. A REPL echo still
	// needs the type of the expression, even after a no-op cast or fold.
	echo := p.jit != nil && p.jit.Block
	logical, group := false, false
	if echo {
		t := p.here().s
		logical = t == "true" || t == "false" || t == "!"
		group = t == "(" && !scalarStart(p.jit.peek(1).s)
	}
	x := p.primary()
	if group {
		logical = p.jit.logical
	}
	for {
		operator := binaryOperator(p.here().s)
		if operator.prec < minPrec {
			break
		}
		at := p.pop()
		if echo {
			logical = operator.op == opJz || operator.op == opJnz || operator.op >= opEQ && operator.op <= opGE
		}
		if operator.op == opJz || operator.op == opJnz {
			// Initialize the result for the short-circuit path. The right
			// operand is only evaluated on the other path.
			var result int64
			if operator.op == opJnz {
				result = 1
			}
			dst := p.literal(i32, result)
			if p.jit != nil {
				// JIT literals live in immutable frame slots. Reinitialize
				// the mutable short-circuit result on every iteration.
				tmp := p.allocate(i32)
				p.emit(inst{op: opMov, dst: tmp, x: dst})
				dst = tmp
			}
			skip := p.emit(inst{op: operator.op, x: x})
			y := p.expression(operator.prec + 1)
			p.emit(inst{op: opNE, dst: dst, x: y, y: p.literal(p.slots[y], 0)})
			p.patch(skip)
			x = dst
		} else {
			x = p.binaryAt(at, operator.op, x, p.expression(operator.prec+1))
		}
	}
	if minPrec == 1 && p.accept("?") {
		other := p.emit(inst{op: opJz, x: x})
		fresh := len(p.slots)
		yes := p.expression(1)
		yesLogical := echo && p.jit.logical
		first := p.emit(inst{op: opMov, x: yes})
		end := p.emit(inst{op: opJmp})
		p.expect(":")
		p.patch(other)
		no := p.expression(1)
		logical = yesLogical && p.jit.logical
		x = p.allocate(max(p.slots[yes], p.slots[no]))
		p.code[first].dst = x
		p.emit(inst{op: opMov, dst: x, x: no})
		p.patch(end)
		p.selectValue(start, other, fresh, true)
	}
	if echo {
		p.jit.logical = logical
	}
	return x
}

func (p *parser) primary() int {
	t := p.pop()
	switch t.s {
	case "std":
		if p.jit != nil {
			return p.jitAbs()
		}
	case "*":
		name := p.pop()
		return p.read(name, p.place(name, true))
	case "&":
		t.fail("a local address can only initialize a borrow. It cannot be used as an integer or return value")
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
		if p.foldLiteral(x, k, op) {
			return x
		}
		dst := p.allocate(k)
		p.emit(inst{op: op, dst: dst, x: x})
		if p.jit != nil {
			p.jitSite(t)
		}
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
	if p.jit != nil && p.here().s == "(" {
		return p.jitCall(t)
	}
	return p.read(t, p.place(t, false))
}

// Keep mutations in statements and for clauses. Expressions never change
// an operand that another subexpression might still read.
func (p *parser) action() {
	op := p.here()
	prefix := p.accept("++") || p.accept("--")
	paren := p.accept("(")
	deref := p.accept("*")
	name := p.pop()
	b := p.place(name, deref)
	if paren {
		p.expect(")")
	}
	if !prefix {
		op = p.pop()
		if deref && !paren && (op.s == "++" || op.s == "--") {
			op.fail("pointer increment and decrement are unsupported. Use (*%s)%s to modify the integer", name.s, op.s)
		}
	}
	if b.constant {
		if b.life != nil {
			name.unsafe("read-only borrow %s cannot modify %s", name.s, b.life.owner)
		}
		name.fail("cannot modify constant %s", name.s)
	}
	var x int
	switch op.s {
	case "++", "--":
		x = p.binaryAt(op, singleOperators[op.s[0]].op, p.read(name, b), p.literal(i32, 1))
	case "=":
		x = p.expression(1)
	case "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "<<=", ">>=":
		x = p.binaryAt(op, binaryOperator(op.s[:len(op.s)-1]).op, p.read(name, b), p.expression(1))
	default:
		op.fail("expected assignment, increment, or decrement operator, got %q", op.s)
	}
	if b.indexed != nil {
		p.indexAccess(b.indexed, x, true)
		return
	}
	if len(p.memory) != 0 {
		p.record(access{at: name, source: b, write: true})
	}
	p.emit(inst{op: opMov, dst: b.slot, x: x})
}
