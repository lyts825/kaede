package builtinjit

import "math"

// 在原有取消检查处处理跨迭代累加，不给短循环增加运行时分支。
// Reuse the existing native poll. Short loops pay no additional run-time branch.
type floatRepeat struct {
	loopCount
	acc, term int
	copies    int64
	subtract  bool
}

// 只允许改变一个 i32 计数器和一个 f64 累加器。展开的各次加法
// 必须使用同一个只读参数或逐位相同的常量。此处没有访存或宿主调用。
// Only an i32 induction variable and one f64 accumulator may change. Unrolled
// updates must use the same invariant parameter or bit-identical literals.
// The candidate has no memory operations or host calls.
func (l *WasmLoop) planRepeat(t *numericLoop) *floatRepeat {
	acc := -1
	for j, v := range t.inputs {
		if v.kind == real && t.outputs[j] != v {
			if acc >= 0 {
				return nil
			}
			acc = j
		}
	}
	if acc < 0 {
		return nil
	}
	count := l.counted(t.cond, &t.outputs)
	if count == nil {
		return nil
	}
	for j, v := range t.inputs {
		if j != acc && j != count.counter && t.outputs[j] != v {
			return nil
		}
	}
	invariant := func(v value) bool {
		if v.slot < maxLoopLocals {
			return t.outputs[v.slot] == v
		}
		return l.def(v).op == "literal"
	}
	p := floatRepeat{loopCount: *count, acc: acc}
	v := t.outputs[acc]
	for v != t.inputs[acc] {
		i := l.def(v)
		if i.op != "+" && i.op != "-" {
			return nil
		}
		if i.op == "+" && invariant(i.x) {
			i.x, i.y = i.y, i.x
		}
		if !invariant(i.y) {
			return nil
		}
		if p.copies == 0 {
			p.term, p.subtract = i.y.slot, i.op == "-"
		} else if p.subtract != (i.op == "-") {
			return nil
		} else if i.y.slot != p.term {
			// 相同字面量可位于不同的临时槽。两个不同参数不能假定相等。
			// Identical literals may occupy distinct slots. Never equate distinct parameters.
			if p.term < maxLoopLocals || i.y.slot < maxLoopLocals {
				return nil
			}
			if l.def(value{p.term, real}).bits != l.def(i.y).bits {
				return nil
			}
		}
		p.copies++
		v = i.x
	}
	return &p
}

func (p *floatRepeat) advance(frame []uint64) {
	// 留下一轮原生运算，以原来的出口和局部变量写回逻辑结束循环。
	// Always finish with one native trip and its original latch and writes.
	skip := p.trips(frame) - 1
	if skip < 32 {
		return
	}
	step := math.Float64frombits(frame[p.term])
	if p.subtract {
		step = -step
	}
	if sum, ok := repeatDouble(frame[p.acc], step, skip*p.copies); ok {
		frame[p.acc] = sum
		frame[p.counter] = uint64(uint32(frame[p.counter]) + uint32(skip*int64(p.delta)))
	}
}
