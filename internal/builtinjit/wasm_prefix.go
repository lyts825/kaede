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

type prefixResults []prefixResult

func (r prefixResults) before(args [3]uint64, n uint32) checkpoint {
	var best checkpoint
	for _, c := range r {
		if c.args == args && c.count <= n && c.count > best.count {
			if c.count == n {
				return c.checkpoint
			}
			best = c.checkpoint
		}
	}
	return best
}

func (f *WasmFunction) remember(p *loopPrefix) {
	r := f.evicted
	const small = 16 - maxPrefixVariants
	if r == nil {
		r = make(prefixResults, 0, small)
	} else if len(r) == small && f.mix != nil && f.mix.window != nil {
		// A caller streaming independent groups can rotate through more
		// seeds. Grow only after the small ring fills, keeping FIFO order.
		large := make(prefixResults, 0, 64-maxPrefixVariants)
		large = append(large, r[f.evictCursor:]...)
		r = append(large, r[:f.evictCursor]...)
		f.evictCursor = 0
	}
	c := prefixResult{p.args, p.checkpoint}
	if len(r) < cap(r) {
		f.evicted = append(r, c)
		return
	}
	r[f.evictCursor] = c
	f.evictCursor = (f.evictCursor + 1) % len(r)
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
	p.samplePoint(uint32(frame[p.index]), frame[p.state])
}

func (p *loopPrefix) samplePoint(i uint32, v uint64) {
	c := &p.samples[i>>p.shift]
	if c.count == 0 {
		*c = checkpoint{i, v}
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

// When the only read of the initial state is the final add, subtract
// or XOR, the zero-seed prefix is valid for every seed. All other inputs
// remain part of the key. No prologue may change or alias the seed.
func (f *WasmFunction) separableSeed(state int) string {
	if state >= f.params || len(f.code) != 7 {
		return ""
	}
	t := &f.loops[0]
	acc := t.inputs[state]
	body := t.body[:len(t.body)-3]
	last := body[len(body)-1]
	if last.dst != t.outputs[state] || (last.x == acc) == (last.y == acc) {
		return ""
	}
	for _, i := range body[:len(body)-1] {
		if i.x == acc || i.y == acc || i.op == "select" && i.target == state {
			return ""
		}
	}
	switch last.op {
	case "+", "^":
		return last.op
	case "-":
		if last.x == acc {
			return "+"
		}
	}
	return ""
}

// Convert between the live Wasm value and the cached zero-seed value.
// Both arithmetic directions wrap at the original operand width.
func (f *WasmFunction) adjustSeed(stack []uint64, v uint64, remove bool) uint64 {
	if f.seedOp == "" {
		return v
	}
	seed := stack[f.prefix.state]
	if f.seedOp == "^" {
		v ^= seed
	} else if remove {
		v -= seed
	} else {
		v += seed
	}
	if f.result == integer {
		return uint64(uint32(v))
	}
	return v
}

// The only observable output is the final accumulator. Include every
// parameter read by the body or initializer, including select conditions.
// SSA temporaries start above all parameter bits. A separable seed is
// applied after lookup, so it never needs a separate history.
func (f *WasmFunction) prefixInputs(state int) uint8 {
	t := &f.loops[0]
	var mask uint8 = 1 << t.outputs[state].slot
	for _, i := range f.code[:len(f.code)-7] {
		mask |= 1 << i.x.slot
	}
	for _, i := range t.body {
		mask |= 1<<i.x.slot | 1<<i.y.slot
		if i.op == "select" {
			mask |= 1 << i.target
		}
	}
	if f.seedOp != "" {
		mask &^= 1 << state
	}
	return mask & ((1 << f.params) - 2) // exclude n and all locals
}

func (f *WasmFunction) prefixArgs(stack []uint64) [3]uint64 {
	// The matched mix reads only the bound and the effective initial
	// value. The latter can be a constant even if a parameter is reused
	// as the state local. Other parameters must not split its history.
	if f.mix != nil {
		return [3]uint64{f.mix.initial(stack)}
	}
	var args [3]uint64
	for inputs := f.keyMask; inputs != 0; inputs &= inputs - 1 {
		j := bits.TrailingZeros8(inputs)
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
	p := f.prefix
	// Mix histories have a single scalar key and need no seed adjustment.
	// Keep their hot hit independent of the general parameter mask.
	if m := f.mix; m != nil {
		seed := m.initial(stack)
		if p.count == n && p.args[0] == seed {
			return p.value, true, nil
		}
		// The first change of seed has no prior state to look up or evict.
		// Fill its new history directly and link it only on success.
		if p.count != 0 && p.older == nil && p.args[0] != seed {
			p = &loopPrefix{index: p.index, state: p.state, older: p}
		}
		if p.count == 0 {
			p.shift = uint(max(0, bits.Len32(n)-sampleBits))
			v, err := m.run(ctx, p, checkpoint{}, n, stack)
			if err != nil {
				*p = loopPrefix{index: p.index, state: p.state}
				return 0, false, err
			}
			p.args[0] = seed
			p.save(n, v)
			f.prefix = p
			return v, true, nil
		}
		return f.resumePrefix(ctx, stack, n, [3]uint64{seed}, checkpoint{})
	}
	args := f.prefixArgs(stack)
	if p.count == n && p.args == args {
		return f.adjustSeed(stack, p.value, false), true, nil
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
		return f.adjustSeed(stack, base.value, false), true, nil
	}
	var next loopPrefix
	if active {
		next = *p
	} else {
		next.index, next.state = f.prefix.index, f.prefix.state
		next.args, next.checkpoint = args, base
	}
	if incoming.count > base.count {
		base = incoming
		base.value = f.adjustSeed(stack, base.value, true)
	}
	next.widen(n)
	v, done, err := f.computePrefix(ctx, stack, n, base, &next)
	if !done || err != nil {
		return 0, false, err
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
	return f.adjustSeed(stack, v, false), true, nil
}

func (f *WasmFunction) computePrefix(ctx context.Context, stack []uint64, n uint32, base checkpoint, next *loopPrefix) (uint64, bool, error) {
	if f.xorStep != 0 {
		v := base.value ^ xorProgression(base.count, n, f.xorStep)
		err := ctx.Err()
		return v, err == nil, err
	}
	if f.mix != nil {
		v, err := f.mix.run(ctx, next, base, n, stack)
		return v, err == nil, err
	}
	copy(f.frame[:f.params], stack)
	clear(f.frame[f.params:f.locals])
	if f.seedOp != "" {
		f.frame[next.state] = 0
	}
	var resume *event
	if base.count != 0 {
		f.frame[next.index], f.frame[next.state] = uint64(base.count), base.value
		resume = &f.native.events[0]
	}
	if done, err := f.executeFrom(ctx, nil, nil, resume, next); !done || err != nil {
		return 0, false, err
	}
	v := f.frame[0]
	if f.result == integer {
		v = uint64(uint32(v))
	}
	return v, true, nil
}

// ResumeLoop transfers a live back edge into the same entry later direct
// calls use. The private loop ABI appends the original arguments after the
// live locals. Do not restart the interpreted part or commit an incomplete run.
func (f *WasmFunction) ResumeLoop(ctx context.Context, l *WasmLoop, stack []uint64) (bool, error) {
	p := f.prefix
	a := &l.abi
	if p == nil || !f.ready() || len(a.Outputs) < 2 || len(stack) < max(len(a.Params)+f.params, len(a.Results)) {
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
		// Additional outputs are write-only temporaries. The verified
		// epilogue consumes only the accumulator. Clear after using args
		// since the import's results can overlap its input arguments.
		if len(a.Outputs) > 2 {
			clear(stack[1:len(a.Results)])
		}
		stack[0], stack[idx], stack[acc] = 0, uint64(n), v
	}
	return done, err
}

func (f *WasmFunction) planPrefix(index, state int) *loopPrefix {
	if len(f.native.events) != 1 || f.native.events[0].op != "poll" || f.native.events[0].repeat != nil {
		return nil
	}
	if state < 0 {
		return nil
	}
	return &loopPrefix{index: index, state: state}
}

// PrefixPlan reports the mutable accumulator for the interpreter-to-native
// transition and whether two-argument calls can share a mix traversal.
// Execution still requires Compile, including for proven hot direct calls.
func (f *WasmFunction) PrefixPlan() (state int, groupable bool) {
	index, state := f.prefixSlots()
	if !Supported || state < 0 || f.params != 2 || f.result != wide {
		return state, false
	}
	// Keep the decoded shape for Compile. No execution history exists
	// until the first actual hot call.
	if f.mix == nil && !f.ready() {
		f.mix = f.planMultiplyMix(index, state)
	}
	return state, f.mix != nil && f.mix.seedParam == 1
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
		if in.kind == real || in.slot < f.params && in != acc && t.outputs[in.slot] != in {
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
		t.cond != latch.dst || t.outputs[acc.slot] == t.cond {
		return -1, -1
	}
	// KCC may spill a subexpression to an extra local. The decoded
	// body refers to its SSA value after the write. An operand still
	// naming a scratch local would depend on the previous iteration.
	forbidden := func(slot int) bool {
		return slot == 0 || slot >= f.params && slot < f.locals && slot != idx.slot && slot != acc.slot
	}
	if forbidden(t.outputs[acc.slot].slot) {
		return -1, -1
	}
	usesState := false
	for _, i := range b[:len(b)-3] {
		if i.x.kind != invalid && forbidden(i.x.slot) || i.y.kind != invalid && forbidden(i.y.slot) ||
			i.op == "select" && forbidden(i.target) || i.when != 0 {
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
