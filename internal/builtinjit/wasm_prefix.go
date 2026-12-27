package builtinjit

import (
	"context"
	"math/bits"
)

type checkpoint struct {
	count uint32
	value uint64
}

// Keep the four most recently used sets of non-bound arguments per
// instance. Allocate extra histories only after successful calls.
const maxPrefixVariants = 4
const sampleBits = 6

// Keep recent completed requests separate from poll samples. Shorter
// requests must not evict the early parts of a long run. The two arrays
// have fixed capacity and belong to this instance and argument set only.
type loopPrefix struct {
	index, state int
	args         [3]uint64
	checkpoint
	history [32]checkpoint
	cursor  int
	samples [1 << sampleBits]checkpoint
	shift   uint
	older   *loopPrefix
}

// Keep only the endpoint of an evicted history. This avoids thrashing
// when callers cycle through more arguments than fit in the four full
// histories. Allocate the ring on the first eviction, per instance.
type prefixResult struct {
	args [3]uint64
	checkpoint
}

type prefixResults struct {
	entries [12]prefixResult
	cursor  int
}

func (r *prefixResults) before(args [3]uint64, n uint32) checkpoint {
	var best checkpoint
	if r != nil {
		for _, c := range r.entries {
			if c.args == args && c.count <= n && c.count > best.count {
				best = c.checkpoint
			}
		}
	}
	return best
}

func (f *WasmFunction) remember(p *loopPrefix) {
	if f.evicted == nil {
		f.evicted = new(prefixResults)
	}
	r := f.evicted
	r.entries[r.cursor] = prefixResult{p.args, p.checkpoint}
	r.cursor = (r.cursor + 1) % len(r.entries)
}

func (p *loopPrefix) before(n uint32) checkpoint {
	if p.count == n {
		return p.checkpoint
	}
	var best checkpoint
	if p.count < n {
		best = p.checkpoint
	}
	for _, c := range p.history {
		if c.count <= n && c.count > best.count {
			if c.count == n {
				return c
			}
			best = c
		}
	}
	for j := min(int(n>>p.shift), len(p.samples)-1); j >= 0; j-- {
		if c := p.samples[j]; c.count <= n && c.count > 0 {
			if c.count > best.count {
				return c
			}
			break
		}
	}
	return best
}

// Widen the buckets only as the upper bound grows. Merge pairs in place,
// preserving at least one checkpoint in each previously covered interval.
func (p *loopPrefix) widen(n uint32) {
	if n>>p.shift < uint32(len(p.samples)) {
		return
	}
	shift := uint(bits.Len32(n) - sampleBits)
	if p.count == 0 || shift >= p.shift+sampleBits {
		clear(p.samples[:])
		p.shift = shift
		return
	}
	for p.shift < shift {
		for j := range len(p.samples) / 2 {
			c := p.samples[2*j]
			if c.count == 0 {
				c = p.samples[2*j+1]
			}
			p.samples[j] = c
		}
		clear(p.samples[len(p.samples)/2:])
		p.shift++
	}
}

// Sample only at the existing cancellation polls. All samples are private
// to a tentative copy until the whole call succeeds.
func (p *loopPrefix) sample(frame []uint64) {
	i := uint32(frame[p.index])
	c := &p.samples[i>>p.shift]
	if c.count == 0 {
		*c = checkpoint{i, frame[p.state]}
	}
}

func (p *loopPrefix) save(n uint32, v uint64) {
	if p.count != 0 {
		p.history[p.cursor] = p.checkpoint
		p.cursor = (p.cursor + 1) % len(p.history)
	}
	p.checkpoint = checkpoint{n, v}
}

// Promote only completed or exact hits. A canceled run must not evict
// another argument set or publish intermediate poll frames.
func (f *WasmFunction) promote(p, prev *loopPrefix) {
	if prev != nil {
		prev.older = p.older
		p.older = f.prefix
		f.prefix = p
	}
}

func (f *WasmFunction) prefixArgs(stack []uint64) [3]uint64 {
	var args [3]uint64
	for j := 1; j < f.params; j++ {
		args[j-1] = stack[j]
		if f.loops[0].inputs[j].kind == integer {
			args[j-1] = uint64(uint32(stack[j]))
		}
	}
	return args
}

// Avoid initializing the native frame or allocating a working history
// when the last request repeats.
func (f *WasmFunction) runPrefix(ctx context.Context, stack []uint64) (uint64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	n := uint32(stack[0])
	args := f.prefixArgs(stack)
	if p := f.prefix; p.count == n && p.args == args {
		return p.value, true, nil
	}
	return f.resumePrefix(ctx, stack, n, args, checkpoint{})
}

func (f *WasmFunction) resumePrefix(ctx context.Context, stack []uint64, n uint32, args [3]uint64, incoming checkpoint) (uint64, bool, error) {
	var prev *loopPrefix
	p := f.prefix
	for depth := 1; depth < maxPrefixVariants && p != nil && p.count != 0 && p.args != args; depth++ {
		prev, p = p, p.older
	}

	// A miss selects either an empty history or the least recent one.
	var base checkpoint
	active := p != nil && p.args == args
	if active {
		base = p.before(n)
	}
	// A compact endpoint may still cover a larger bound after the same
	// arguments re-entered the full history with a smaller request.
	if base.count != n && f.evicted != nil {
		if c := f.evicted.before(args, n); c.count > base.count {
			base = c
		}
	}
	if base.count == n {
		if active {
			f.promote(p, prev)
		}
		return base.value, true, nil
	}
	copy(f.frame[:f.params], stack)
	clear(f.frame[f.params:f.locals])
	var next loopPrefix
	if active {
		next = *p
	} else {
		next.index, next.state = f.prefix.index, f.prefix.state
		next.args, next.checkpoint = args, base
	}
	if incoming.count > base.count {
		base = incoming
	}
	next.widen(n)
	var resume *event
	if base.count != 0 {
		f.frame[next.index], f.frame[next.state] = uint64(base.count), base.value
		resume = &f.native.events[0]
	}
	if done, err := f.executeFrom(ctx, nil, nil, resume, &next); !done || err != nil {
		return 0, false, err
	}
	v := f.frame[0]
	if f.result == integer {
		v = uint64(uint32(v))
	}
	next.save(n, v)
	if p == nil {
		p = new(loopPrefix)
	} else if p.count != 0 && p.args != args {
		f.remember(p)
	}
	next.older = p.older
	*p = next
	f.promote(p, prev)
	return v, true, nil
}

// ResumeLoop transfers a live back edge into the same entry later direct
// calls use. The private loop ABI appends the original arguments after the
// live locals. Do not restart the interpreted part or commit an incomplete run.
func (f *WasmFunction) ResumeLoop(ctx context.Context, l *WasmLoop, stack []uint64) (bool, error) {
	p := f.prefix
	a := &l.abi
	if p == nil || f.entry == 0 || len(a.Outputs) != 2 || len(stack) < max(len(a.Params)+f.params, len(a.Results)) {
		return false, nil
	}
	args := stack[len(a.Params):]
	n := uint32(args[0])
	var start checkpoint
	var state bool
	for j, id := range a.Inputs {
		switch int(l.indices[id]) {
		case p.index:
			start.count = uint32(stack[j])
		case p.state:
			start.value, state = stack[j], true
		}
	}
	if !state || start.count >= n {
		return false, nil
	}
	idx, acc := -1, -1
	for j, id := range a.Outputs {
		switch int(l.indices[id]) {
		case p.index:
			idx = j + 1
		case p.state:
			acc = j + 1
		}
	}
	if idx < 0 || acc < 0 {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	v, done, err := f.resumePrefix(ctx, args, n, f.prefixArgs(args), start)
	if done && err == nil {
		stack[0], stack[idx], stack[acc] = 0, uint64(n), v
	}
	return done, err
}

func (f *WasmFunction) planPrefix() *loopPrefix {
	if len(f.native.events) != 1 || f.native.events[0].op != "poll" || f.native.events[0].repeat != nil {
		return nil
	}
	index, state := f.prefixSlots()
	if state < 0 {
		return nil
	}
	return &loopPrefix{index: index, state: state}
}

// PrefixState identifies the one mutable accumulator for the VM's
// interpreter-to-native transition. Execution still requires planPrefix.
func (f *WasmFunction) PrefixState() int {
	_, state := f.prefixSlots()
	return state
}

// Recognize a pure integer reduction with a zero-based unsigned counter.
// The bound must be the first parameter and must affect only the entry
// and latch tests. The other parameters, one state and the counter then
// describe the entire live frame at the beginning of the next iteration.
func (f *WasmFunction) prefixSlots() (int, int) {
	if f.params < 1 || f.params > 4 || len(f.loops) != 1 || len(f.arrays) != 0 || len(f.tail) != 0 ||
		f.result != integer && f.result != wide || len(f.code) < 7 {
		return -1, -1
	}
	t := &f.loops[0]
	bound := value{0, integer}
	end := len(f.code)
	zero, init := f.code[end-7], f.code[end-6]
	test, invert, skip, loop, ret := f.code[end-5], f.code[end-4], f.code[end-3], f.code[end-2], f.code[end-1]
	idx, acc := init.dst, ret.x
	if zero.op != "literal" || zero.bits != 0 || init.op != "move" || init.x != zero.dst ||
		idx.kind != integer || idx.slot < f.params || idx.slot >= f.locals ||
		test.op != "<u" || test.x != idx || test.y != bound || invert.op != "eqz" || invert.x != test.dst ||
		skip.op != "nonzero" || skip.x != invert.dst || skip.target != end-1 || loop.op != "loop" ||
		ret.op != "move" || ret.dst.slot != 0 || acc.kind != f.result || acc.slot == 0 ||
		acc.slot >= f.locals || acc.slot == idx.slot || len(t.body) < 4 {
		return -1, -1
	}
	// No hidden local or argument may need restoring. Initialization can
	// copy constants or arguments into the accumulator, but cannot read n.
	for _, in := range t.inputs {
		if in.kind == real || in.slot >= f.params && in != idx && in != acc ||
			in != idx && in != acc && t.outputs[in.slot] != in {
			return -1, -1
		}
	}
	for _, i := range f.code[:end-7] {
		if i.op != "literal" && i.op != "move" && i.op != "extend_u" ||
			i.x.kind != invalid && i.x.slot == 0 || i.dst.slot < f.locals && i.dst != acc {
			return -1, -1
		}
	}
	b := t.body
	one, inc, latch := b[len(b)-3], b[len(b)-2], b[len(b)-1]
	if one.op != "literal" || one.bits != 1 || inc.op != "+" || inc.x != idx || inc.y != one.dst ||
		t.outputs[idx.slot] != inc.dst || latch.op != "<u" || latch.x != inc.dst || latch.y != bound ||
		t.cond != latch.dst || t.outputs[acc.slot] == t.cond || t.outputs[acc.slot] == bound {
		return -1, -1
	}
	// A single use of the incoming state suffices for a recurrence.
	// The loop bound must not affect any operand, including predicates.
	usesState := false
	for _, i := range b[:len(b)-3] {
		if i.x.kind != invalid && i.x.slot == 0 || i.y.kind != invalid && i.y.slot == 0 ||
			i.op == "select" && i.target == 0 || i.when != 0 {
			return -1, -1
		}
		if i.x == acc || i.y == acc {
			usesState = true
		}
	}
	if !usesState {
		return -1, -1
	}
	return idx.slot, acc.slot
}
