package builtinjit

import "golang.org/x/sys/cpu"

// 每轮须恰好包含一次旧累加值，以及覆盖整个步长的单路求和或两路同位置的乘积。
// 整数加法按位宽回绕。浮点加法还需逐块证明每个部分和都精确。
// Require one old accumulator and one term per lane, from loads or products
// at matching offsets. Floats also require an exactness check for each block.
type reduction struct {
	accumulator  value
	steps        [maxLoopLocals]int
	width        uint32
	lanes        uint32
	seen, signed bool
	filter       *laneFilter
	factor       uint32
}

// 只接受同一个载入值参与比较和选择，另一分支必须是 0。
// Every lane selects its own loaded value or zero using the same comparison.
type laneFilter struct {
	slot                             int
	bits                             uint32
	unsigned, reverse, invert, equal bool
}

func (l *WasmLoop) filtered(i instruction, r *reduction) (instruction, bool) {
	if r.accumulator.kind != integer || r.lanes != 0 && r.filter == nil {
		return instruction{}, false
	}
	x, y := i.x, i.y
	pred := laneFilter{}
	if l.def(x).op == "literal" {
		x, y = y, x
		pred.invert = true
	}
	load, zero := l.def(x), l.def(y)
	if load.op != "load32" || zero.op != "literal" || uint32(zero.bits) != 0 {
		return instruction{}, false
	}
	cmp := l.def(value{i.target, integer})
	if cmp.y == x {
		cmp.x, cmp.y = cmp.y, cmp.x
		pred.reverse = true
	}
	bound := l.def(cmp.y)
	if cmp.x != x || bound.op != "literal" {
		return instruction{}, false
	}
	pred.slot, pred.bits = cmp.y.slot, uint32(bound.bits)
	switch cmp.op {
	case "==", "!=":
		pred.equal = true
		pred.invert = pred.invert != (cmp.op == "!=")
	case ">", ">u", "<", "<u", ">=", ">=u", "<=", "<=u":
		pred.unsigned = cmp.op[len(cmp.op)-1] == 'u'
		if cmp.op[0] == '<' {
			pred.reverse = !pred.reverse
		}
		if len(cmp.op) > 1 && cmp.op[1] == '=' {
			pred.reverse = !pred.reverse
			pred.invert = !pred.invert
		}
	default:
		return instruction{}, false
	}
	if r.filter == nil {
		r.filter = &pred
	} else {
		pred.slot = r.filter.slot
		if *r.filter != pred {
			return instruction{}, false
		}
	}
	return load, true
}

func (p packed) filterMask(f *laneFilter) {
	// XMM1 保留原值，比较结果是全 0 或全 1。Preserve the loaded bits until masking.
	p.binary(0x6f, 2, 1)
	if f.unsigned {
		p.binary(0xef, 2, 5)
	}
	if f.equal {
		p.binary(0x76, 2, 4) // pcmpeqd
	} else if f.reverse {
		p.binary(0x6f, 3, 4)
		p.binary(0x66, 3, 2) // pcmpgtd
		p.binary(0x6f, 2, 3)
	} else {
		p.binary(0x66, 2, 4)
	}
	if f.invert {
		p.binary(0xdf, 2, 1) // pandn
		p.binary(0x6f, 1, 2)
	} else {
		p.binary(0xdb, 1, 2) // pand
	}
}

func (l *WasmLoop) reductionTerm(r *reduction, v value, budget *int) bool {
	if *budget == 0 {
		return false
	}
	*budget--
	if v == r.accumulator && !r.seen {
		r.seen = true
		return true
	}
	i := l.def(v)
	if i.op == "+" {
		return l.reductionTerm(r, i.x, budget) && l.reductionTerm(r, i.y, budget)
	}
	var width uint32
	var signed bool
	offset := i.bits
	if len(l.stream.regions) == 2 {
		if i.op != "*" {
			return false
		}
		x, y := l.def(i.x), l.def(i.y)
		if x.bits > y.bits {
			x, y = y, x
		}
		signed = x.op == "load32s"
		if x.op != y.op || x.bits+uint64(l.stream.span) != y.bits {
			return false
		}
		offset = x.bits
		switch x.op {
		case "load32", "load32s":
			width = 4
		case "loadF64":
			width = 8
		default:
			return false
		}
	} else {
		if i.op == "select" {
			var ok bool
			if i, ok = l.filtered(i, r); !ok {
				return false
			}
			offset = i.bits
		} else if r.filter != nil {
			return false
		}
		switch i.op {
		case "load8u", "load8s":
			width, signed = 1, i.op == "load8s"
		case "load16u", "load16s":
			width, signed = 2, i.op == "load16s"
		case "load32", "load32s":
			width, signed = 4, i.op == "load32s"
		case "load64", "loadF64":
			width = 8
		default:
			return false
		}
	}
	if r.width != 0 && (r.width != width || r.signed != signed) || offset >= uint64(l.stream.stride) || offset%uint64(width) != 0 {
		return false
	}
	bit := uint32(1) << (offset / uint64(width))
	if r.lanes&bit != 0 {
		return false
	}
	r.width, r.lanes, r.signed = width, r.lanes|bit, signed
	return true
}

// 保留最后至少一轮标量运算，恢复每个局部变量的确切结果。
// 跳过的迭代只能携带累加值和固定步长的计数器，临时变量旧值必须已死。
// Leave at least one scalar iteration to restore all outputs. Only the accumulator
// and fixed-step i32 locals may carry state across the vectorized prefix.
func (t *numericLoop) reducePrefix(a *image, live []liveValue) {
	s := t.stream
	if s.output >= 0 || s.stride > 32 || 32%s.stride != 0 {
		return
	}
	l := WasmLoop{code: t.body, stream: s}
	var r reduction
	for j, in := range t.inputs {
		next := t.outputs[j]
		if in == next || live[j].last == 0 {
			continue
		}
		if id, step := l.increment(next); id == j {
			r.steps[j] = step
			continue
		}
		if r.seen || in.kind == real && !cpu.X86.HasAVX2 {
			return
		}
		r.accumulator = in
		budget := 2*maxAccesses + 1
		if !l.reductionTerm(&r, next, &budget) || !r.seen || r.width == 0 || r.lanes != (1<<(s.stride/r.width))-1 {
			if in.kind == real {
				return
			}
			factor, ok := l.foldFactor(in, next)
			if !ok {
				return
			}
			r.seen, r.factor = true, factor
		}
	}
	if !r.seen || len(s.regions) == 2 && (r.accumulator.kind == integer || r.signed) && !cpu.X86.HasSSE41 {
		return
	}
	if r.accumulator.kind == real {
		a.exactFloatPrefix(&r, s, (t.slots+1)*8)
	} else if r.factor != 0 {
		a.packedFold(&r, s, (t.slots+1)*8)
	} else {
		a.packedSum(&r, s, (t.slots+1)*8)
	}
}

func (a *image) packedSum(r *reduction, s *arrayStream, start int) {
	p := a.packedPrefix(s.stride)
	k := r.accumulator.kind
	dot := len(s.regions) == 2
	add := byte(0xfe) // paddd
	if k == wide && r.width != 2 || r.width == 1 {
		add = 0xd4 // paddq
	}
	p.binary(0xef, 0, 0) // pxor
	// PSADBW 按无符号字节求和，PMADDWD 按有符号半字求和。符号不符时
	// 翻转最高位，最后按实际向量字节数补回偏移。4 KiB 块内两种和均能用 i32 表示。
	// PSADBW takes unsigned bytes and PMADDWD signed words. Flip the sign bit
	// where needed and undo the bias per vectorized byte. Both sums fit in i32 per block.
	bias := 0
	switch {
	case r.width == 1:
		p.binary(0xef, 3, 3)
		if r.signed {
			p.binary(0x76, 4, 4)
			p.shift(0x71, 6, 4, 15)
			p.binary(0x63, 4, 4) // packsswb: -32768 -> -128
			bias = -128
		}
	case r.width == 2:
		p.binary(0x76, 3, 3)
		p.shift(0x71, 2, 3, 15)
		if !r.signed {
			p.binary(0x76, 4, 4)
			p.shift(0x71, 6, 4, 15)
			bias = 1 << 14
		}
	case !dot && r.width == 4 && k == wide && !r.signed:
		p.binary(0xef, 3, 3)
	}
	if f := r.filter; f != nil {
		p.broadcast(4, f.slot, 4)
		if f.unsigned {
			// 翻转符号位，把无符号顺序映射为有符号顺序。Bias unsigned comparisons by flipping the sign bit.
			p.binary(0x76, 5, 5)
			p.shift(0x72, 6, 5, 31)
			p.binary(0xef, 4, 5)
		}
	}
	loop := len(p.code)
	p.memory(0x6f, 1, start)
	if bias != 0 {
		p.binary(0xef, 1, 4)
	}
	switch {
	case r.filter != nil:
		p.filterMask(r.filter)
	case dot:
		p.memory(0x6f, 2, start+int(s.span))
		if k == integer {
			p.binary(0x40, 1, 2) // pmulld
		} else {
			mul := byte(0xf4) // pmuludq
			if r.signed {
				mul = 0x28 // pmuldq
			}
			p.binary(0x6f, 3, 1)
			p.binary(mul, 1, 2)
			p.shift(0x73, 2, 3, 32) // psrlq
			p.shift(0x73, 2, 2, 32)
			p.binary(mul, 3, 2)
			p.binary(0xd4, 0, 3)
		}
	case r.width == 1:
		p.binary(0xf6, 1, 3) // psadbw
	case r.width == 2:
		p.binary(0xf5, 1, 3) // pmaddwd
	case r.width == 4 && k == wide:
		if r.signed {
			p.binary(0xef, 3, 3)
			p.binary(0x66, 3, 1) // pcmpgtd: signed high dwords
		}
		p.binary(0x6f, 2, 1)
		p.binary(0x62, 1, 3) // punpckldq
		p.binary(0x6a, 2, 3) // punpckhdq
		p.binary(0xd4, 0, 2)
	}
	p.binary(add, 0, 1)
	p.next(loop, true)
	if p.bytes == 32 {
		a.emit(0x66, 0x0f, add, 0xc1) // upper + lower 128 bits
	}
	a.emit(0x66, 0x0f, 0x70, 0xc8, 0x4e, 0x66, 0x0f, add, 0xc1)
	if add == 0xfe {
		a.emit(0x66, 0x0f, 0x70, 0xc8, 0xb1, 0x66, 0x0f, add, 0xc1)
	}
	a.emit(0x66)
	a.regOp(k, 0, 0, 0x0f, 0x7e) // movd/movq (e/r)ax,xmm0
	if bias != 0 {
		a.regOp(integer, 2, 1, 0x69)
		a.imm(bias)
		a.emit(1, 0xd0)
	}
	if k == wide && r.width < 4 {
		a.regOp(wide, 0, 0, 0x63)
	}
	a.regOp(k, 0, slotAt(r.accumulator.slot), 0x01)
	p.advance(s.stride, r.steps)
}
