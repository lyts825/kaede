package builtinjit

import (
	"encoding/binary"
	"math"
)

// 沿循环前的赋值找一个可能的计数器初值。它只是提示，执行时仍须比较真实槽值。
// A nearby literal is only a hint. A runtime guard checks the actual induction variable.
func counterHint(code []instruction, v value) (int64, bool) {
	sign := int64(1)
	for j := len(code) - 1; j >= max(0, len(code)-16); j-- {
		i := code[j]
		if i.dst != v {
			continue
		}
		switch i.op {
		case "literal":
			x := int64(i.bits)
			return sign * x, x >= math.MinInt32 && x <= math.MaxInt32
		case "neg":
			sign = -sign
		case "move":
		default:
			return 0, false
		}
		v = i.x
		if v.kind != integer && v.kind != wide {
			return 0, false
		}
	}
	return 0, false
}

// 计算 0..n 的前缀和。计数器限于 int32 范围，三角数和商的中间值均能用 int64 表示。
// 平方和先约分再检查乘法，无法证明时放弃这次优化。
// Prefix sum on [0,n] for an int32-sized range. Triangular numbers and quotient
// sums fit in int64. Divide before multiplying the square sum and reject overflow.
func seriesPrefix(term instruction, n int64) (int64, bool) {
	if n < 0 {
		return 0, true
	}
	triangle := n * (n + 1) / 2
	switch term.op {
	case "":
		return triangle, true
	case "scriptConst":
		x := int64(term.bits)
		if int64(int32(x)) != x {
			return 0, false
		}
		return (n + 1) * x, true
	case "divConst", "remConst":
		d := int64(term.bits)
		if d <= 1 {
			return 0, false
		}
		q := n / d
		sum := q*(q-1)/2*d + q*(n%d+1)
		if term.op == "remConst" {
			sum = triangle - sum*d
		}
		return sum, true
	case "*":
		if term.dst.kind == integer && n*n > math.MaxInt32 {
			return 0, false
		}
		factor := 2*n + 1
		if factor%3 == 0 {
			factor /= 3
		} else {
			triangle /= 3
		}
		if triangle > math.MaxInt64/factor {
			return 0, false
		}
		return triangle * factor, true
	}
	return 0, false
}

type series struct {
	counter, acc   value
	initial, final int64
	delta          [2]int64
}

// 只合并单步计数器与一个整数累加器。按符号分开后，每一段对累加器的
// 修改都是单调的。逐段检查溢出，不能让相反方向的更新掩盖中途的异常。
// Accept a unit induction variable and one integer accumulator. Split at zero
// so every segment is monotone and later cancellation cannot hide an overflow.
func (t *numericLoop) series(code []instruction) (series, bool) {
	var s series
	if t.safeStep == 0 || t.cond.slot < maxLoopLocals {
		return s, false
	}
	def := func(v value) instruction {
		if v.slot < maxLoopLocals {
			return instruction{}
		}
		return t.body[v.slot-maxLoopLocals]
	}
	test := def(t.cond)
	bound := def(test.y)
	if test.x.slot != t.safeStep || bound.op != "scriptConst" {
		return s, false
	}
	var acc, index value
	var update instruction
	for j, in := range t.inputs {
		next := t.outputs[j]
		if next.slot == j {
			continue
		}
		if in.kind != integer && in.kind != wide {
			return s, false
		}
		if next.slot == t.safeStep && s.counter.kind == invalid {
			s.counter, index = in, value{j, in.kind}
		} else if s.acc.kind == invalid {
			s.acc, acc, update = in, value{j, in.kind}, def(next)
		} else {
			return s, false
		}
	}
	if index.kind == invalid || update.op != "+" && update.op != "-" {
		return s, false
	}
	if update.op == "+" && update.y == acc {
		update.x, update.y = update.y, update.x
	}
	if update.x != acc {
		return s, false
	}
	base := func(v value) value {
		if i := def(v); i.op == "move" && i.x.kind == integer && v.kind == wide {
			return i.x
		}
		return v
	}
	y := base(update.y)
	term := def(y)
	switch term.op {
	case "":
		if y != index {
			return s, false
		}
	case "scriptConst":
	case "*":
		if base(term.x) != index || base(term.y) != index {
			return s, false
		}
	case "divConst", "remConst":
		if base(term.x) != index {
			return s, false
		}
	default:
		return s, false
	}
	for _, i := range t.body {
		if i.when != 0 {
			return s, false
		}
		if i.op == "scriptConst" || i.op == "move" && i.x.kind == integer && i.dst.kind == wide {
			continue
		}
		if i.dst != test.dst && i.dst != test.x && i.dst != term.dst && i.dst != update.dst {
			return s, false
		}
	}
	start, ok := counterHint(code, s.counter)
	limit := int64(bound.bits)
	if !ok || int64(int32(start)) != start || int64(int32(limit)) != limit {
		return s, false
	}
	down := test.op == ">" || test.op == ">="
	switch test.op {
	case "<=":
		limit++
	case ">=":
		limit--
	case "<", ">":
	default:
		return s, false
	}
	if int64(int32(limit)) != limit {
		return s, false
	}
	s.initial, s.final = start, limit
	low, high := start, limit-1
	if down {
		low, high = limit+1, start
	}
	if high-low < 31 {
		return s, false
	}
	for j, part := range [2][2]int64{{max(1, -high), -low}, {max(0, low), high}} {
		if part[1] < part[0] {
			continue
		}
		hi, ok := seriesPrefix(term, part[1])
		lo, valid := seriesPrefix(term, part[0]-1)
		if !ok || !valid {
			return s, false
		}
		d := hi - lo
		if j == 0 && term.op != "*" && term.op != "scriptConst" {
			d = -d
		}
		if update.op == "-" {
			d = -d
		}
		if acc.kind == integer && int64(int32(d)) != d {
			return s, false
		}
		s.delta[j] = d
	}
	if down {
		s.delta[0], s.delta[1] = s.delta[1], s.delta[0]
	}
	return s, true
}

// 所有检查通过后才提交两个局部槽。失败时原循环从原值开始，保留准确的错误位置。
// Check both segments before committing either slot. On failure, the original
// checked loop starts from the untouched values and reports the exact source location.
func (s series) emit(a *image) int {
	var slow []int
	guard := func(cc byte) { a.emit(0x0f, cc); slow = append(slow, len(a.code)); a.imm(0) }
	a.regOp(wide, 7, slotAt(s.counter.slot), 0x81)
	a.imm(int(s.initial))
	guard(0x85)
	k := s.acc.kind
	a.regMove(k, 0, slotAt(s.acc.slot))
	for _, d := range s.delta {
		if d == 0 {
			continue
		}
		if int64(int32(d)) == d {
			a.regOp(k, 0, 0, 0x81)
			a.imm(int(d))
		} else {
			a.emit(0x48, 0xb9)
			a.code = binary.LittleEndian.AppendUint64(a.code, uint64(d))
			a.emit(0x48, 1, 0xc8)
		}
		guard(0x80)
	}
	if k == integer {
		a.regOp(wide, 0, 0, 0x63)
	}
	a.regStore(k, 0, slotAt(s.acc.slot))
	a.regOp(wide, 0, slotAt(s.counter.slot), 0xc7)
	a.imm(int(s.final))
	a.emit(0xe9)
	end := len(a.code)
	a.imm(0)
	for _, j := range slow {
		a.bindNear(j)
	}
	return end
}

func (a *image) bindNear(j int) {
	binary.LittleEndian.PutUint32(a.code[j:], uint32(len(a.code)-j-4))
}
