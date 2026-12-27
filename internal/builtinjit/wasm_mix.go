package builtinjit

import (
	"context"
	"errors"
	"math/bits"
)

// Decoded temporaries are allocated in instruction order.
func (t *numericLoop) definition(v value) instruction {
	base := t.slots - len(t.body)
	if v.slot >= base && v.slot < t.slots {
		i := t.body[v.slot-base]
		if i.dst == v {
			return i
		}
	}
	return instruction{}
}

// A typed, precompiled loop body for a common scalar recurrence. Match the
// decoded values, not byte offsets or particular constants. Unknown shapes
// still go through ordinary register allocation and native code publication.
type multiplyMix struct {
	mul, seed    uint64
	shift        uint
	seedParam    int
	block        uint32
	narrow       bool
	index, state uint8 // PlanWasmFunction accepts at most sixteen locals.
	group        mixGroup
	window       *mixWindow
}

func (f *WasmFunction) planMultiplyMix(index, state int) *multiplyMix {
	t := &f.loops[0]
	if t.cost <= 0 || t.repeat != nil {
		return nil
	}
	acc := value{state, f.result}
	idx := value{index, integer}
	out := t.definition(t.outputs[state])
	if out.op != "^" {
		return nil
	}
	add, shift := t.definition(out.x), t.definition(out.y)
	if add.op == "shr_u" {
		add, shift = shift, add
	}
	if add.op != "+" || shift.op != "shr_u" || shift.x != acc {
		return nil
	}
	product, term := t.definition(add.x), add.y
	if product.op != "*" {
		product, term = t.definition(add.y), add.x
	}
	if product.op != "*" {
		return nil
	}
	if f.result == wide {
		if op := t.definition(term); op.op != "extend_u" || op.x != idx {
			return nil
		}
	} else if term != idx {
		return nil
	}
	if product.y == acc {
		product.x, product.y = product.y, product.x
	}
	mul := t.definition(product.y)
	if product.x != acc || mul.op != "literal" {
		return nil
	}
	count := t.definition(shift.y)
	if count.op == "move" || count.op == "extend_u" {
		count = t.definition(count.x)
	}
	if count.op != "literal" {
		return nil
	}
	m := &multiplyMix{index: uint8(index), state: uint8(state), mul: mul.bits, shift: uint(count.bits) & 63,
		block: uint32((65536 + t.cost - 1) / t.cost), narrow: f.result == integer}
	// Accept a zeroed local, an argument (possibly copied), or one
	// constant initializer. Account for the entire prologue.
	pre := f.code[:len(f.code)-7]
	switch {
	case len(pre) == 0:
		if state < f.params {
			m.seedParam = state
		}
	case len(pre) == 1 && pre[0].op == "move" && pre[0].dst == acc &&
		pre[0].x.kind == acc.kind && pre[0].x.slot > 0 && pre[0].x.slot < f.params:
		m.seedParam = pre[0].x.slot
	case len(pre) == 2 && pre[0].op == "literal" && pre[1].op == "move" &&
		pre[0].dst == pre[1].x && pre[1].dst == acc && pre[0].dst.kind == acc.kind:
		m.seed = pre[0].bits
	default:
		return nil
	}
	return m
}

// EvaluateMix folds an already verified two-argument mix at link time.
// No guest function is invoked and no executable pages or histories are
// needed. Use the runtime arithmetic and cancellation interval.
func (f *WasmFunction) EvaluateMix(ctx context.Context, n uint32, seed uint64) (uint64, error) {
	m := f.mix
	if m == nil || m.narrow || m.seedParam != 1 || f.params != 2 {
		return 0, errors.New("invalid constant mix plan")
	}
	for i := uint64(0); i < uint64(n); {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := min(i+uint64(m.block), uint64(n))
		seed = mixBlock(seed, m.shift, m.mul, i, end)
		i = end
	}
	return seed, ctx.Err()
}

func (m *multiplyMix) initial(stack []uint64) uint64 {
	x := m.seed
	if m.seedParam != 0 {
		x = stack[m.seedParam]
	}
	if m.narrow {
		x = uint64(uint32(x))
	}
	return x
}

// Keep the original back-edge budget, including the last partial block.
// Widen before adding the block size so a uint32 bound cannot wrap.
func (m *multiplyMix) run(ctx context.Context, p *loopPrefix, base checkpoint, n uint32, stack []uint64) (uint64, error) {
	x := base.value
	if base.count == 0 {
		x = m.initial(stack)
		if m.group.count != 0 {
			return m.runGroup(ctx, p)
		}
		if w := m.window; w != nil {
			for j, seed := range w.seeds[:w.count] {
				if seed == x {
					if w.bound == n {
						if p.count == 0 {
							p.samples = w.samples[j]
						}
						return w.values[j], nil
					}
					// A grouped traversal may end on either side of this
					// request. Only retain checkpoints at or before n, and
					// reindex them for the current sampling interval.
					if w.bound < n {
						base = checkpoint{w.bound, w.values[j]}
					}
					for _, c := range w.samples[j] {
						if c.count == 0 || c.count > n {
							continue
						}
						if c.count > base.count {
							base = c
						}
						if p.count == 0 {
							p.samplePoint(c.count, c.value)
						}
					}
					if base.count != 0 {
						x = base.value
						if p.count == 0 && base.count < n {
							p.checkpoint = base
						}
					}
					break
				}
			}
		}
	}
	i, limit := uint64(base.count), uint64(n)
	for i < limit {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end := min(i+uint64(m.block), limit)
		if m.narrow {
			x = uint64(mixBlock(uint32(x), m.shift, uint32(m.mul), i, end))
		} else {
			x = mixBlock(x, m.shift, m.mul, i, end)
		}
		i = end
		if i < limit {
			p.samplePoint(uint32(i), x)
		}
	}
	return x, nil
}

// Constant multipliers of the form 1+2^k, k in [1,3], fit a
// single scaled address calculation on amd64. Select once per poll
// block so the loop-carried value need not wait on a multiply.
// Keep the shift count in CX across iterations on amd64.
func mixBlock[T uint32 | uint64](x T, shift uint, a T, i, end uint64) T {
	k := shift & 63
	if ^T(0) == 0xffffffff {
		k &= 31
	}
	switch a {
	case 3:
		for ; i < end; i++ {
			x = (x*3 + T(i)) ^ (x >> k)
		}
	case 5:
		for ; i < end; i++ {
			x = (x*5 + T(i)) ^ (x >> k)
		}
	case 9:
		for ; i < end; i++ {
			x = (x*9 + T(i)) ^ (x >> k)
		}
	default:
		for ; i < end; i++ {
			x = (x*a + T(i)) ^ (x >> k)
		}
	}
	return x
}

// A nonzero result proves x ^= uint32(i * constant), optionally
// zero-extending the product before the XOR. A 64-bit multiplication
// has different overflow semantics and must take the ordinary path.
func (f *WasmFunction) xorStride(index, state int) uint32 {
	t := &f.loops[0]
	out := t.definition(t.outputs[state])
	term := out.x
	if term == t.inputs[state] {
		term = out.y
	}
	if f.result == wide {
		op := t.definition(term)
		if op.op != "extend_u" {
			return 0
		}
		term = op.x
	}
	if term == t.inputs[index] {
		return 1
	}
	product := t.definition(term)
	if product.op != "*" {
		return 0
	}
	if product.y == t.inputs[index] {
		product.x, product.y = product.y, product.x
	}
	mul := t.definition(product.y)
	if product.x != t.inputs[index] || mul.op != "literal" {
		return 0
	}
	return uint32(mul.bits)
}

// XOR bit k is the parity of sum(floor((step*i+offset)/2^k)).
// Reduce step and offset modulo m, then count the same lattice points
// by rows. Swapping step and m gives the Euclidean algorithm. After
// reduction step, offset, m and n are at most 32 bits, so y fits in 64.
func floorParity(n, m, step, offset uint64) uint64 {
	var parity uint64
	for {
		// n*(n-1)/2 is odd exactly when bit one of n is set.
		parity ^= (n >> 1) & (step / m)
		parity ^= n & (offset / m)
		step, offset = step%m, offset%m
		y := step*n + offset
		if y < m {
			return parity & 1
		}
		n, offset, m, step = y/m, y%m, step, m
	}
}

func xorProgression(from, to, step uint32) uint64 {
	n := to - from
	offset := from * step
	var result uint32
	if n < 4096 {
		for range n {
			result ^= offset
			offset += step
		}
		return uint64(result)
	}
	for bit := bits.TrailingZeros32(step); bit < 32; bit++ {
		result |= uint32(floorParity(uint64(n), 1<<bit, uint64(step), uint64(offset))) << bit
	}
	return uint64(result)
}
