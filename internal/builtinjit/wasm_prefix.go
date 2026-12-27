package builtinjit

import "context"

type checkpoint struct {
	count uint32
	value uint64
}

// Per compiled instance, for one set of non-bound arguments. The latest
// result serves identical and growing requests. A bounded history of
// poll frames also lets a smaller request start below its own bound.
type loopPrefix struct {
	index, state int
	args         [3]uint64
	checkpoint
	history [16]checkpoint
	cursor  int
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
			best = c
		}
	}
	return best
}

// Use existing polls, spacing samples over the requested range. There
// is no per-iteration check and no guest-controlled storage allocation.
func (p *loopPrefix) sample(frame []uint64) {
	i, n := uint32(frame[p.index]), uint32(frame[0])
	if i > p.count && i-p.count > n/uint32(len(p.history)) {
		p.save(i, frame[p.state])
	}
}

func (p *loopPrefix) save(n uint32, v uint64) {
	if p.count != 0 {
		p.history[p.cursor] = p.checkpoint
		p.cursor = (p.cursor + 1) % len(p.history)
	}
	p.checkpoint = checkpoint{n, v}
}

func (f *WasmFunction) runPrefix(ctx context.Context, stack []uint64) (uint64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	p := f.prefix
	n := uint32(stack[0])
	var args [3]uint64
	copy(args[:], stack[1:f.params])
	// Keep speculative samples private until the call has succeeded.
	next := loopPrefix{index: p.index, state: p.state, args: args}
	var resume *event
	if p.args == args {
		base := p.before(n)
		if base.count != 0 && base.count == n {
			return base.value, true, nil
		}
		next = *p
		if base.count != 0 {
			f.frame[p.index], f.frame[p.state] = uint64(base.count), base.value
			resume = &f.native.events[0]
		}
	}
	if done, err := f.executeFrom(ctx, nil, nil, resume, &next); !done || err != nil {
		return 0, false, err
	}
	v := f.frame[0]
	if f.result == integer {
		v = uint64(uint32(v))
	}
	next.save(n, v)
	*p = next
	return v, true, nil
}

// Recognize a pure integer reduction with a zero-based unsigned counter.
// The bound must be the first parameter and must affect only the entry
// and latch tests. The other parameters, one state and the counter then
// describe the entire live frame at the beginning of the next iteration.
func (f *WasmFunction) planPrefix() *loopPrefix {
	if f.params < 1 || f.params > 4 || len(f.loops) != 1 || len(f.arrays) != 0 || len(f.tail) != 0 ||
		f.result != integer && f.result != wide || len(f.native.events) != 1 || len(f.code) < 7 {
		return nil
	}
	event := f.native.events[0]
	if event.op != "poll" || event.repeat != nil {
		return nil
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
		return nil
	}
	// No hidden local or argument may need restoring. Initialization can
	// copy constants or arguments into the accumulator, but cannot read n.
	for _, in := range t.inputs {
		if in.kind == real || in.slot >= f.params && in != idx && in != acc ||
			in != idx && in != acc && t.outputs[in.slot] != in {
			return nil
		}
	}
	for _, i := range f.code[:end-7] {
		if i.op != "literal" && i.op != "move" && i.op != "extend_u" ||
			i.x.kind != invalid && i.x.slot == 0 || i.dst.slot < f.locals && i.dst != acc {
			return nil
		}
	}
	b := t.body
	one, inc, latch := b[len(b)-3], b[len(b)-2], b[len(b)-1]
	if one.op != "literal" || one.bits != 1 || inc.op != "+" || inc.x != idx || inc.y != one.dst ||
		t.outputs[idx.slot] != inc.dst || latch.op != "<u" || latch.x != inc.dst || latch.y != bound ||
		t.cond != latch.dst || t.outputs[acc.slot] == t.cond || t.outputs[acc.slot] == bound {
		return nil
	}
	// Target recurrences with multiple uses of the previous state. A
	// select also reads its predicate, independently of its two arms.
	uses := 0
	for _, i := range b[:len(b)-3] {
		if i.x.kind != invalid && i.x.slot == 0 || i.y.kind != invalid && i.y.slot == 0 ||
			i.op == "select" && i.target == 0 || i.when != 0 {
			return nil
		}
		if i.x == acc {
			uses++
		}
		if i.y == acc {
			uses++
		}
	}
	if uses < 2 {
		return nil
	}
	return &loopPrefix{index: idx.slot, state: acc.slot}
}
