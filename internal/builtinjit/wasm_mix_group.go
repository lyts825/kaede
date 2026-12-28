package builtinjit

import (
	"context"
	"slices"
)

// A mixGroup is a hint from consecutive direct calls. The live call
// supplies the first seed. Each subsequent call still runs its own
// dispatch and must match both arguments before it can use a result.
type mixGroup struct {
	bound uint32
	count int
	seeds [4]uint64
}

type mixWindow struct {
	mixGroup
	values  [4]uint64
	samples [4][1 << sampleBits]checkpoint
}

// RunMixGroup can compute up to three later calls alongside the first.
// Only executed calls may update the normal histories and their LRU.
func (f *WasmFunction) RunMixGroup(ctx context.Context, stack, extra []uint64) (uint64, bool, error) {
	m := f.mix
	if m == nil || f.prefix == nil || m.narrow || f.params != 2 || m.seedParam != 1 || len(stack) < 2 ||
		len(extra) == 0 || len(extra) > 3 || uint32(stack[0]) < m.block {
		return f.Run(ctx, stack, nil)
	}
	n := uint32(stack[0])
	if f.hasMixProgress(n, stack[1]) {
		return f.Run(ctx, stack, nil)
	}
	g := mixGroup{bound: n, count: 1}
	g.seeds[0] = stack[1]
	for _, x := range extra {
		if slices.Contains(g.seeds[:g.count], x) || f.hasMixProgress(n, x) {
			continue
		}
		g.seeds[g.count] = x
		g.count++
	}
	if g.count == 1 {
		return f.Run(ctx, stack, nil)
	}
	// The VM owns one function per single-threaded instance. Restrict
	// the hint to this invocation, including cancellation and misses.
	m.group = g
	v, ok, err := f.Run(ctx, stack, nil)
	m.group.count = 0
	return v, ok, err
}

func (f *WasmFunction) hasMixProgress(n uint32, x uint64) bool {
	if w := f.mix.window; w != nil && w.bound <= n && slices.Contains(w.seeds[:w.count], x) {
		return true
	}
	for p := f.prefix; p != nil; p = p.older {
		if p.count != 0 && p.args[0] == x {
			return true
		}
	}
	return f.evicted.before([3]uint64{x}, n).count != 0
}

// Interleave independent chains, retaining the scalar arithmetic and
// overflow order within each lane. Poll at least once per original
// instruction budget across all lanes, and sample at scalar boundaries.
func (m *multiplyMix) runGroup(ctx context.Context, p *loopPrefix) (uint64, error) {
	g := &m.group
	w := mixWindow{mixGroup: *g, values: g.seeds}
	a, b, c, d := w.values[0], w.values[1], w.values[2], w.values[3]
	limit, block := uint64(g.bound), uint64(m.block)
	budget := max(uint64(1), block/uint64(g.count))
	k, mul := m.shift&63, m.mul
	for i := uint64(0); i < limit; {
		stop := min(i+block, limit)
		for i < stop {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			end := min(i+budget, stop)
			switch g.count {
			case 2:
				for ; i < end; i++ {
					a = (a*mul + i) ^ (a >> k)
					b = (b*mul + i) ^ (b >> k)
				}
			case 3:
				for ; i < end; i++ {
					a = (a*mul + i) ^ (a >> k)
					b = (b*mul + i) ^ (b >> k)
					c = (c*mul + i) ^ (c >> k)
				}
			case 4:
				for ; i < end; i++ {
					a = (a*mul + i) ^ (a >> k)
					b = (b*mul + i) ^ (b >> k)
					c = (c*mul + i) ^ (c >> k)
					d = (d*mul + i) ^ (d >> k)
				}
			}
		}
		if i < limit {
			slot := i >> p.shift
			if w.samples[0][slot].count == 0 {
				v := [4]uint64{a, b, c, d}
				for j := range g.count {
					w.samples[j][slot] = checkpoint{uint32(i), v[j]}
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	w.values = [4]uint64{a, b, c, d}
	if m.window == nil {
		m.window = new(mixWindow)
	}
	*m.window = w
	p.samples = w.samples[0]
	return a, nil
}
