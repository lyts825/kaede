package wasirun

import (
	"bytes"
	"encoding/binary"
)

// The original Wasm signature stays unchanged. Only a private import
// with grouped callers receives a hint and three extra i64 values.
func (f *functionSite) hostParams() section {
	p := f.sig.params
	if !f.grouped {
		return p
	}
	return append(p[:len(p):len(p)], 0x7f, 0x7e, 0x7e, 0x7e)
}

type mixCall struct {
	bound section
	extra [3]section
	count byte
}

func (f *functionSite) callHost(out []byte, call mixCall) []byte {
	if f.grouped {
		out = append(out, 0x41, call.count)
		for _, src := range call.extra {
			if len(src) == 0 {
				out = append(out, 0x42, 0)
			} else {
				out = append(out, src...)
			}
		}
	}
	return binary.AppendUvarint(append(out, 0x10), uint64(f.index))
}

// Decode a delimited i32.const, including negative and padded LEBs.
func mixBound(ins section) uint32 {
	var n uint32
	for j, b := range ins[1:] {
		n |= uint32(b&127) << uint(7*j)
		if b&128 == 0 {
			if b&64 != 0 {
				n |= ^uint32(0) << uint(7*j+7)
			}
			break
		}
	}
	return n
}

func unchangedMixArg(ins section, written uint64) bool {
	if ins[0] != 0x20 {
		return true
	}
	id, _ := binary.Uvarint(ins[1:])
	return id < 64 && written&(1<<id) == 0
}

// Only duplicate constants and reads of unchanged locals. Keep every
// original call, store, conditional exit and trap in program order.
// An exit can leave unused values in the private window. Subsequent
// calls still have to match both live arguments to use them.
func (p *inlinePass) planMixCalls(bodies []loopBody) {
	remaining := p.calls
	for i := range bodies {
		b := &bodies[i]
		for _, off := range b.refs {
			if remaining <= 0 {
				return
			}
			if p.mixTarget(b.ops[off:]) != nil {
				remaining -= b.scanMixCalls(p, remaining)
				if b.repeatEnd > 0 && remaining > 0 {
					b.planMixLoop(p)
					remaining--
				}
				break
			}
		}
	}
}

func (b *loopBody) scanMixCalls(p *inlinePass, budget int) int {
	var target *functionSite
	var bound, prev, last section
	var seeds [4]section
	var written uint64
	var count, start, used int
	lastRef := int(b.refs[len(b.refs)-1])
	for s := b.ops; len(s) != 0 && used < budget; {
		off := len(b.ops) - len(s)
		if off > lastRef {
			break
		}
		src := s
		if _, err := s.instruction(); err != nil {
			break
		}
		ins := src[:len(src)-len(s)]
		op := ins[0]
		switch op {
		case 0x21, 0x22:
			id, _ := binary.Uvarint(ins[1:])
			written |= 1 << id
		case 0x10:
			f := p.mixTarget(ins)
			if len(prev) == 0 || (prev[0] != 0x41 && prev[0] != 0x20) || (last[0] != 0x42 && last[0] != 0x20) ||
				f == nil ||
				(prev[0] == 0x41 && mixBound(prev) <= hotBackEdges) {
				count = 0
				break
			}
			if b.mixes == nil {
				b.mixes = make(map[int]mixCall)
			}
			used++
			if prev[0] == 0x41 {
				b.mixes[off] = mixCall{bound: prev}
			}
			if f != target || !bytes.Equal(prev, bound) || count == len(seeds) ||
				!unchangedMixArg(prev, written) || !unchangedMixArg(last, written) {
				count = 0
			}
			for _, x := range seeds[:count] {
				if bytes.Equal(x, last) {
					count = 0
					break
				}
			}
			if count == 0 {
				target, start, bound, written = f, off, prev, 0
			} else {
				group := b.mixes[start]
				group.bound = bound
				group.extra[count-1] = last
				group.count = byte(count)
				b.mixes[start] = group
				f.grouped = true
			}
			seeds[count] = last
			count++
		default:
			if op != 0x0d && op != 0x1a && op != 0x1b && !(op >= 0x20 && op <= 0x3e) && !(op >= 0x41 && op <= 0xc4) {
				count = 0
			}
		}
		prev, last = last, ins
	}
	return used
}

// A counted loop can revisit one call site with consecutive seeds. In
// this form the private arguments carry the counter and exclusive end.
// Use the distance at run time so a short final group never overreads.
const mixSequence = 4

func mixFollowers(stack []uint64) []uint64 {
	n := stack[2]
	if n > mixSequence {
		return nil
	}
	if n == mixSequence {
		n = min(uint64(3), stack[4]-stack[3]-1)
		for j := range n {
			stack[3+j] = stack[1] + j + 1
		}
	}
	return stack[3 : 3+n]
}

func (p *inlinePass) mixTarget(ins section) *functionSite {
	if ins[0] != 0x10 {
		return nil
	}
	idx, _ := binary.Uvarint(ins[1:])
	j := uint32(idx) - p.first
	if j >= uint32(len(p.funcs)) {
		return nil
	}
	f := p.funcs[j].target
	if f == nil || !f.mix {
		return nil
	}
	return f
}

// Recognize a single direct call in a straight-line loop ending with
// ++i != end. The seed must be i or i plus a loop-invariant offset.
// The original body still checks every result and executes every store.
func (b *loopBody) planMixLoop(p *inlinePass) {
	var ins [48]section
	var written uint64
	var n, call, off int
	var f *functionSite
	for s := b.ops[b.repeatStart:b.repeatEnd]; len(s) > 0; {
		src := s
		if _, err := s.instruction(); err != nil || n == len(ins) {
			return
		}
		op := src[0]
		ins[n] = src[:len(src)-len(s)]
		switch op {
		case 0x10:
			if f != nil {
				return
			}
			f = p.mixTarget(ins[n])
			if f == nil {
				return
			}
			call, off = n, b.repeatEnd-len(src)
		case 0x21, 0x22:
			id, _ := binary.Uvarint(src[1:])
			if id >= 64 || written&(1<<id) != 0 {
				return
			}
			written |= 1 << id
		default:
			if op < 0x1a || op > 0xc4 {
				return
			}
		}
		n++
	}
	if f == nil || call < 2 || call >= n-6 {
		return
	}
	t := ins[n-6 : n]
	if t[0][0] != 0x20 || !bytes.Equal(t[1], []byte{0x42, 1}) || t[2][0] != 0x7c ||
		t[3][0] != 0x22 || !bytes.Equal(t[3][1:], t[0][1:]) || t[4][0] != 0x42 || t[5][0] != 0x52 {
		return
	}
	bound := ins[call-2]
	if !bytes.Equal(ins[call-1], t[0]) {
		if call < 4 || ins[call-1][0] != 0x7c {
			return
		}
		x, y := ins[call-3], ins[call-2]
		if bytes.Equal(y, t[0]) {
			x, y = y, x
		}
		if !bytes.Equal(x, t[0]) || (y[0] != 0x20 && y[0] != 0x42) || !unchangedMixArg(y, written) {
			return
		}
		bound = ins[call-4]
	}
	if bound[0] != 0x41 || mixBound(bound) <= hotBackEdges {
		return
	}
	if b.mixes == nil {
		b.mixes = make(map[int]mixCall)
	}
	b.mixes[off] = mixCall{bound: bound, count: mixSequence, extra: [3]section{t[0], t[4]}}
	f.grouped = true
	// The generic outer batch would inline a scalar copy of the callee
	// after 32 trips and bypass both the group and its histories.
	b.repeatEnd = 0
}
