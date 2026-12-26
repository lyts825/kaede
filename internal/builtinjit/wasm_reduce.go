package builtinjit

import (
	"encoding/binary"
	"math/bits"

	"golang.org/x/sys/cpu"
)

// 只重排按位宽回绕的整数加法。每轮须恰好包含一次旧累加值，
// 以及覆盖整个步长的单路求和或两路同位置的乘积。
// Reassociate only wrapping integer sums. Require exactly one old accumulator
// and one term per lane, either a load or a product at matching offsets.
type reduction struct {
	accumulator value
	steps       [maxLoopLocals]int
	width       uint32
	lanes       uint32
	seen        bool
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
	offset := i.bits
	if len(l.stream.regions) == 2 {
		if i.op != "*" {
			return false
		}
		x, y := l.def(i.x), l.def(i.y)
		if x.bits > y.bits {
			x, y = y, x
		}
		if x.op != "load32" || y.op != "load32" || x.bits+uint64(l.stream.span) != y.bits {
			return false
		}
		width, offset = 4, x.bits
	} else {
		switch i.op {
		case "load8u":
			width = 1
		case "load32":
			width = 4
		case "load64":
			width = 8
		default:
			return false
		}
	}
	if r.width != 0 && r.width != width || offset >= uint64(l.stream.stride) || offset%uint64(width) != 0 {
		return false
	}
	bit := uint32(1) << (offset / uint64(width))
	if r.lanes&bit != 0 {
		return false
	}
	r.width, r.lanes = width, r.lanes|bit
	return true
}

// 保留最后至少一轮标量运算，恢复每个局部变量的确切结果。
// 跳过的迭代只能携带累加值和固定步长的计数器，临时变量旧值必须已死。
// Leave at least one scalar iteration to restore all outputs. Only the accumulator
// and fixed-step i32 locals may carry state across the vectorized prefix.
func (t *numericLoop) reducePrefix(a *image, live []liveValue) {
	s := t.stream
	if s.output >= 0 || s.stride > 16 || 16%s.stride != 0 {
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
		if r.seen || in.kind == real {
			return
		}
		r.accumulator = in
		budget := 2*maxAccesses + 1
		if !l.reductionTerm(&r, next, &budget) || !r.seen || r.width == 0 || r.lanes != (1<<(s.stride/r.width))-1 {
			return
		}
	}
	if !r.seen || len(s.regions) == 2 && r.accumulator.kind == integer && !cpu.X86.HasSSE41 {
		return
	}
	a.packedSum(&r, s, (t.slots+1)*8)
}

// ECX 已经是验证过的块长减一。向下取整到 16 字节，R8D 仍是唯一动态地址偏移。
// ECX holds the checked byte count minus one. Round down to full vectors.
// R8D is still the only dynamic offset. All loads use unaligned MOVDQU.
func (a *image) packedSum(r *reduction, s *arrayStream, start int) {
	a.emit(0x83, 0xe1, 0xf0, 0x0f, 0x84) // and ecx,-16 / jz scalar
	skip := len(a.code)
	a.imm(0)
	k := r.accumulator.kind
	dot := len(s.regions) == 2
	add := byte(0xfe) // paddd
	if k == wide || r.width == 1 {
		add = 0xd4
	} // paddq
	a.emit(0x66, 0x0f, 0xef, 0xc0) // pxor xmm0,xmm0
	if !dot && (r.width == 1 || r.width == 4 && k == wide) {
		a.emit(0x66, 0x0f, 0xef, 0xdb) // pxor xmm3,xmm3
	}
	loop := len(a.code)
	a.emit(0xf3, 0x42, 0x0f, 0x6f, 0x8c, 0x07) // movdqu xmm1,[rdi+r8+start]
	a.imm(start)
	switch {
	case dot:
		a.emit(0xf3, 0x42, 0x0f, 0x6f, 0x94, 0x07) // movdqu xmm2,[rdi+r8+start+span]
		a.imm(start + int(s.span))
		if k == integer {
			a.emit(0x66, 0x0f, 0x38, 0x40, 0xca) // pmulld xmm1,xmm2
		} else {
			a.emit(0x66, 0x0f, 0x6f, 0xd9)     // movdqa xmm3,xmm1
			a.emit(0x66, 0x0f, 0xf4, 0xca)     // pmuludq xmm1,xmm2
			a.emit(0x66, 0x0f, 0x73, 0xd3, 32) // psrlq xmm3,32
			a.emit(0x66, 0x0f, 0x73, 0xd2, 32) // psrlq xmm2,32
			a.emit(0x66, 0x0f, 0xf4, 0xda)     // pmuludq xmm3,xmm2
			a.emit(0x66, 0x0f, 0xd4, 0xc3)     // paddq xmm0,xmm3
		}
	case r.width == 1:
		a.emit(0x66, 0x0f, 0xf6, 0xcb) // psadbw xmm1,xmm3
	case r.width == 4 && k == wide:
		a.emit(0x66, 0x0f, 0x6f, 0xd1) // movdqa xmm2,xmm1
		a.emit(0x66, 0x0f, 0x62, 0xcb) // punpckldq xmm1,xmm3
		a.emit(0x66, 0x0f, 0x6a, 0xd3) // punpckhdq xmm2,xmm3
		a.emit(0x66, 0x0f, 0xd4, 0xc2) // paddq xmm0,xmm2
	}
	a.emit(0x66, 0x0f, add, 0xc1)
	a.emit(0x41, 0x83, 0xc0, 16, 0x41, 0x39, 0xc8) // add r8d,16 / cmp r8d,ecx
	a.backEdge(0x72, loop)
	a.emit(0x66, 0x0f, 0x70, 0xc8, 0x4e, 0x66, 0x0f, add, 0xc1) // swap and sum 64-bit halves
	if add == 0xfe {
		a.emit(0x66, 0x0f, 0x70, 0xc8, 0xb1, 0x66, 0x0f, add, 0xc1) // pairwise dword sum
	}
	a.emit(0x66)
	a.regOp(k, 0, 0, 0x0f, 0x7e) // movd/movq (e/r)ax,xmm0
	a.regOp(k, 0, slotAt(r.accumulator.slot), 0x01)
	if s.stride > 1 {
		a.emit(0xc1, 0xe9, byte(bits.TrailingZeros32(s.stride))) // shr ecx,log2(stride)
	}
	for j, step := range r.steps {
		if step == 0 {
			continue
		}
		a.regOp(integer, 2, 1, 0x69) // imul edx,ecx,step
		a.imm(step)
		a.regOp(integer, 2, slotAt(j), 0x01)
	}
	binary.LittleEndian.PutUint32(a.code[skip:], uint32(len(a.code)-skip-4))
}
