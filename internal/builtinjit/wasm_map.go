package builtinjit

import (
	"math/bits"

	"golang.org/x/sys/cpu"
)

// 每个输出元素由同一串逐元素运算产生。源只能是同位置的加载、
// 不变局部值或常量。狭窄存储只允许不依赖高位的模运算。
// Every output lane must use the same elementwise operations. Sources are
// matching lane loads, invariant locals or literals. Narrow stores can only
// discard high bits when none of the operations depends on them.
type laneSource struct {
	reg    byte // 1 为临时加载，2..5 为广播值。1 for a load, 2..5 for broadcasts.
	offset int
}

type laneOp struct {
	op, shift, amount byte
	src               laneSource
}

type laneFormula struct {
	initial laneSource
	ops     [5]laneOp
	n       int
}

type packedMap struct {
	width uint32
	slots [4]int
	count int
}

func (m *packedMap) source(t *numericLoop, l *WasmLoop, v value, lane uint64) (laneSource, bool) {
	i := l.def(v)
	if v.slot < maxLoopLocals {
		if t.outputs[v.slot] != v {
			return laneSource{}, false
		}
	} else if i.op != "literal" {
		var width uint32
		switch i.op {
		case "load8u", "load8s":
			width = 1
		case "load16u", "load16s":
			width = 2
		case "load32", "load32s":
			width = 4
		case "loadF64", "load64":
			width = 8
		default:
			return laneSource{}, false
		}
		if width != m.width || i.bits%uint64(t.stream.span) != lane {
			return laneSource{}, false
		}
		return laneSource{1, int(i.bits - lane)}, true
	}
	// 各展开位置可能使用不同的常量槽，以实际位模式合并。
	// Unrolled lanes can have distinct literal slots holding identical bits.
	for j, slot := range m.slots[:m.count] {
		if v.slot == slot || slot >= maxLoopLocals && i.op == "literal" && l.code[slot-maxLoopLocals].bits == i.bits {
			return laneSource{reg: byte(2 + j)}, true
		}
	}
	if m.count == len(m.slots) {
		return laneSource{}, false
	}
	m.slots[m.count] = v.slot
	m.count++
	return laneSource{reg: byte(1 + m.count)}, true
}

func (m *packedMap) formula(t *numericLoop, l *WasmLoop, v value, lane uint64) (laneFormula, bool) {
	var f laneFormula
	for {
		if src, ok := m.source(t, l, v, lane); ok {
			f.initial = src
			return f, true
		}
		if f.n == len(f.ops) {
			return f, false
		}
		i := l.def(v)
		op := &f.ops[f.n]
		f.n++
		v = i.x
		if i.dst.kind == real {
			switch i.op {
			case "+":
				op.op = 0x58
			case "-":
				op.op = 0x5c
			case "*":
				op.op = 0x59
			case "/":
				op.op = 0x5e
			default:
				return f, false
			}
		} else {
			index := bits.TrailingZeros32(m.width)
			switch i.op {
			case "+":
				op.op = [...]byte{0xfc, 0xfd, 0xfe, 0xd4}[index]
			case "-":
				op.op = 0xf8 + byte(index)
			case "&":
				op.op = 0xdb
			case "|":
				op.op = 0xeb
			case "^":
				op.op = 0xef
			case "*":
				if m.width == 2 {
					op.op = 0xd5
				} else if m.width == 4 && cpu.X86.HasSSE41 {
					op.op = 0x40
				} else {
					return f, false
				}
			case "shl", "shr_s", "shr_u":
				y := l.def(i.y)
				full := uint32(4)
				if i.x.kind == wide {
					full = 8
				}
				if y.op != "literal" || m.width < 2 || i.op != "shl" && m.width != full {
					return f, false
				}
				op.op = 0x70 + byte(index)
				op.amount = byte(y.bits) & byte(full*8-1)
				op.shift = 6
				if i.op == "shr_u" {
					op.shift = 2
				}
				if i.op == "shr_s" {
					if m.width == 8 {
						return f, false
					}
					op.shift = 4
				}
				continue
			default:
				return f, false
			}
		}
		var ok bool
		if op.src, ok = m.source(t, l, i.y, lane); !ok {
			return f, false
		}
	}
}

func (t *numericLoop) mapPrefix(a *image, live []liveValue) {
	s := t.stream
	if s.output < 0 || s.stride > 32 || 32%s.stride != 0 {
		return
	}
	l := WasmLoop{code: t.body, stream: s}
	var steps [maxLoopLocals]int
	for j, in := range t.inputs {
		if in == t.outputs[j] || live[j].last == 0 {
			continue
		}
		id, step := l.increment(t.outputs[j])
		if id != j {
			return
		}
		steps[j] = step
	}
	if t.fillPrefix(a, &l, steps) {
		return
	}
	var m packedMap
	var formula laneFormula
	var seen uint32
	dst := uint64(s.output) * uint64(s.span)
	for _, i := range t.body {
		if i.dst.kind != invalid {
			continue
		}
		var width uint32
		switch i.op {
		case "store8":
			width = 1
		case "store16":
			width = 2
		case "store32":
			width = 4
		case "store64", "storeF64":
			width = 8
		default:
			return
		}
		lane := i.bits - dst
		if m.width != 0 && m.width != width || lane >= uint64(s.stride) || lane%uint64(width) != 0 {
			return
		}
		bit := uint32(1) << (lane / uint64(width))
		if seen&bit != 0 {
			return
		}
		m.width = width
		f, ok := m.formula(t, &l, i.y, lane)
		if !ok || seen != 0 && f != formula {
			return
		}
		formula = f
		seen |= bit
	}
	// 每个元素恰好写一次。原地读必定在生成该元素的唯一写之前。
	// Each lane is stored once. An in-place input precedes its own unique store.
	if seen == 0 || seen != (1<<(s.stride/m.width))-1 {
		return
	}
	p := a.packedPrefix(s.stride)
	for j, slot := range m.slots[:m.count] {
		p.broadcast(byte(2+j), slot, m.width)
	}
	start := (t.slots + 1) * 8
	loop := len(p.code)
	if src := formula.initial; src.reg == 1 {
		p.memory(0x6f, 0, start+src.offset)
	} else {
		p.binary(0x6f, 0, src.reg)
	}
	for j := formula.n - 1; j >= 0; j-- {
		op := formula.ops[j]
		if op.shift != 0 {
			p.shift(op.op, op.shift, 0, op.amount)
			continue
		}
		if op.src.reg == 1 {
			p.memory(0x6f, 1, start+op.src.offset)
		}
		p.binary(op.op, 0, op.src.reg)
	}
	p.memory(0x7f, 0, start+int(dst))
	p.next(loop, false)
	p.advance(s.stride, steps)
}

// 顺序填充允许一个或两个局部量相加，外加展开位置。所有源项每轮的
// 增量之和必须正好等于元素个数，保证跨迭代仍是连续的 i32 序列。
// Match a consecutive i32 sequence, including unrolled copies in any store order.
// The sum of the source increments must equal the number of lanes per iteration.
func (t *numericLoop) fillPrefix(a *image, l *WasmLoop, steps [maxLoopLocals]int) bool {
	s := t.stream
	if len(s.regions) != 1 || s.regions[0].input || s.stride%4 != 0 {
		return false
	}
	lanes := s.stride / 4
	var first arrayAddress
	var seen uint32
	for _, i := range t.body {
		if i.dst.kind != invalid {
			continue
		}
		lane := uint32(i.bits) / 4
		if i.op != "store32" || i.bits%4 != 0 || lane >= lanes || seen&(1<<lane) != 0 {
			return false
		}
		v := arrayAddress{base: [2]int{-1, -1}}
		if !l.address(&v, i.y, 0) || v.base[0] < 0 {
			return false
		}
		if v.base[1] >= 0 && v.base[0] > v.base[1] {
			v.base[0], v.base[1] = v.base[1], v.base[0]
		}
		v.offset = uint64(uint32(v.offset) - lane)
		if seen == 0 {
			first = v
		} else if v != first {
			return false
		}
		seen |= 1 << lane
	}
	if seen != 1<<lanes-1 {
		return false
	}
	inc := steps[first.base[0]]
	if first.base[1] >= 0 {
		inc += steps[first.base[1]]
	}
	if inc != int(lanes) {
		return false
	}
	p := a.packedPrefix(s.stride)
	a.regMove(integer, 0, slotAt(first.base[0]))
	if j := first.base[1]; j >= 0 {
		a.regOp(integer, 0, slotAt(j), 0x03)
	}
	if first.offset != 0 {
		a.emit(0x05)
		a.imm(int(first.offset))
	}
	a.emit(0x66, 0x0f, 0x6e, 0xc0) // movd xmm0,eax
	if p.bytes == 32 {
		a.emit(0xc4, 0xe2, 0x7d, 0x58, 0xc0)
	} else {
		a.emit(0x66, 0x0f, 0x70, 0xc0, 0)
	}
	// 每个 128 位半区分别加上 [0,1,2,3]。高半区再加 4。
	// Add [0,1,2,3] in each 128-bit lane, then another four in the upper half.
	p.binary(0x76, 1, 1)
	p.shift(0x72, 2, 1, 31)
	p.binary(0x6f, 2, 1)
	for range 3 {
		p.shift(0x73, 7, 1, 4)
		p.binary(0xfe, 0, 1)
	}
	p.shift(0x72, 6, 2, 2)
	if p.bytes == 32 {
		a.emit(0xc4, 0xe3, 0x6d, 0x46, 0xca, 8) // vperm2i128 ymm1,ymm2,ymm2,8
		p.binary(0xfe, 0, 1)
		p.binary(0xfe, 2, 2)
	}
	loop := len(a.code)
	p.memory(0x7f, 0, (t.slots+1)*8)
	p.binary(0xfe, 0, 2)
	p.next(loop, false)
	p.advance(s.stride, steps)
	return true
}
