package builtinjit

import (
	"encoding/binary"
	"math"
)

// 循环前的常量仅用于预测。执行时对计数器和浮点累加器分别检查完整的槽值。
// Nearby literals are hints only. Guard the full counter and floating accumulator at run time.
func literalHint(code []instruction, v value) (uint64, bool) {
	floating, negative := v.kind == real, false
	for j := len(code) - 1; j >= max(0, len(code)-16); j-- {
		i := code[j]
		if i.dst != v {
			continue
		}
		switch i.op {
		case "literal":
			if floating {
				x := literalDouble(i)
				if negative {
					x = -x
				}
				return math.Float64bits(x), true
			}
			x := int64(i.bits)
			if negative {
				x = -x
			}
			return uint64(x), int64(int32(x)) == x
		case "neg":
			negative = !negative
		case "move":
		default:
			return 0, false
		}
		v = i.x
		if v.kind != integer && v.kind != wide && !(floating && v.kind == real) {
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
	entry, result  uint64 // 浮点槽按位比较和写入。Guard and store floating slots bitwise.
}

// 只合并单步计数器与一个累加器。按符号分开后，每一段对累加器的
// 修改都是单调的。逐段检查溢出，不能让相反方向的更新掩盖中途的异常。
// Accept a unit induction variable and one accumulator. Split at zero
// so every segment is monotone and later cancellation cannot hide an overflow.
func (t *numericLoop) series(code []instruction) (series, bool) {
	var s series
	if t.safeStep == 0 || t.cond.slot < maxLoopLocals {
		return s, false
	}
	// Inspect definitions in place. Only the term whose multiplier can
	// change needs a private copy. Frame inputs have no local definition.
	var input instruction
	def := func(v value) *instruction {
		if v.slot < maxLoopLocals {
			return &input
		}
		return &t.body[v.slot-maxLoopLocals]
	}
	test := def(t.cond)
	bound := def(test.y)
	if test.x.slot != t.safeStep || bound.op != "scriptConst" {
		return s, false
	}
	var acc, index value
	update := &input
	for j, in := range t.inputs {
		next := t.outputs[j]
		if next.slot == j {
			continue
		}
		if in.kind != integer && in.kind != wide && in.kind != real {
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
	x, y := update.x, update.y
	if update.op == "+" && y == acc {
		x, y = y, x
	}
	if x != acc {
		return s, false
	}
	base := func(v value) value {
		if i := def(v); i.op == "move" && i.x.kind == integer && v.kind == wide {
			return i.x
		}
		return v
	}
	// 仅剥离加项最外层的浮点转换。整数乘法仍按原位宽检查溢出。
	// Strip only the outer conversion. Check integer products at their original width.
	unit := 1.0
	if acc.kind == real {
		if i := def(y); i.op == "neg" {
			y, unit = i.x, -unit
		}
		if i := def(y); i.op == "move" && (i.x.kind == integer || i.x.kind == wide) {
			y = i.x
		}
	}
	y = base(y)
	term := *def(y)
	switch term.op {
	case "":
		if y != index {
			return s, false
		}
	case "scriptConst":
		if acc.kind == real {
			unit *= literalDouble(term)
			term.bits = 1 // 分段只统计次数。Count steps in each segment.
		}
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
	for j := range t.body {
		i := &t.body[j]
		if i.when != 0 {
			return s, false
		}
		if i.op == "scriptConst" || i.op == "move" && i.x.kind == integer && i.dst.kind == wide ||
			acc.kind == real && i.dst.kind == real && (i.op == "neg" || i.op == "move") {
			continue
		}
		if i.dst != test.dst && i.dst != test.x && i.dst != term.dst && i.dst != update.dst {
			return s, false
		}
	}
	hint, ok := literalHint(code, s.counter)
	start, limit := int64(hint), int64(bound.bits)
	if !ok || int64(int32(limit)) != limit {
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
	if acc.kind == real {
		// 没有常量提示时试探常见的 +0，仍逐位校验实际的入口值。
		// With no hint, speculate +0 and still guard the actual entry bit for bit.
		s.entry, _ = literalHint(code, s.acc)
		s.result, ok = exactSeries(s.entry, unit, s.delta)
		if !ok && term.op == "scriptConst" {
			if update.op == "-" {
				unit = -unit
			}
			s.result, ok = repeatDouble(s.entry, unit, high-low+1)
		}
	}
	return s, ok
}

// 所有检查通过后才提交两个局部槽。失败时原循环从原值开始，保留准确的错误位置。
// Check both segments before committing either slot. On failure, the original
// checked loop starts from the untouched values and reports the exact source location.
func (s series) emit(a *image) int {
	var slow []int
	guard := func(cc byte) { slow = append(slow, a.skipNear(0x0f, cc)) }
	a.regOp(wide, 7, slotAt(s.counter.slot), 0x81)
	a.imm(int(s.initial))
	guard(0x85)
	if s.acc.kind == real {
		a.emit(0x48, 0xb8) // movabs rax,entry
		a.code = binary.LittleEndian.AppendUint64(a.code, s.entry)
		a.regOp(wide, 0, slotAt(s.acc.slot), 0x39)
		guard(0x85)
		a.emit(0x48, 0xb8)
		a.code = binary.LittleEndian.AppendUint64(a.code, s.result)
	} else {
		s.addSegments(a, guard)
	}
	a.regStore(wide, 0, slotAt(s.acc.slot))
	a.regOp(wide, 0, slotAt(s.counter.slot), 0xc7)
	a.imm(int(s.final))
	end := a.skipNear(0xe9)
	for _, j := range slow {
		a.bindNear(j)
	}
	return end
}

func (s series) addSegments(a *image, guard func(byte)) {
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
}
