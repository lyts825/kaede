package kcc

import (
	"maps"
	"math/bits"
)

// Liveness is local to one definition. The first 64 declarations have
// distinct bits, never reused at scope exit. Other variables retain their
// pointer identity. Check a loan against the owning function before using
// the mask, including during inlined calls and reborrows.
type liveSet struct {
	mask  uint64
	extra map[*variable]bool
}

func (s liveSet) has(v *variable) bool {
	if v.liveBit != 0 {
		return s.mask&v.liveBit != 0
	}
	return s.extra[v]
}

func unionLive(a, b liveSet) liveSet {
	out := liveSet{mask: a.mask | b.mask}
	switch {
	case len(a.extra) == 0:
		out.extra = b.extra
	case len(b.extra) == 0:
		out.extra = a.extra
	default:
		out.extra = maps.Clone(a.extra)
		maps.Copy(out.extra, b.extra)
	}
	return out
}

// Only the overflow table needs copy-on-write. Sets already attached to
// statements, including the other side of a branch, remain immutable.
type liveEdit struct {
	set     liveSet
	private bool
}

func (s *liveEdit) writable() map[*variable]bool {
	if !s.private {
		if len(s.set.extra) == 0 {
			s.set.extra = make(map[*variable]bool)
		} else {
			s.set.extra = maps.Clone(s.set.extra)
		}
		s.private = true
	}
	return s.set.extra
}

func (s *liveEdit) kill(v *variable) {
	if v == nil {
		return
	}
	if v.liveBit != 0 {
		s.set.mask &^= v.liveBit
	} else if s.set.extra[v] {
		if len(s.set.extra) == 1 {
			s.set.extra, s.private = nil, false
		} else {
			delete(s.writable(), v)
		}
	}
}

func (s *liveEdit) uses(e *expression) {
	if e == nil {
		return
	}
	if v := e.v; v != nil && v.typ.mode != numberForm {
		if v.liveBit != 0 {
			s.set.mask |= v.liveBit
		} else if !s.set.extra[v] {
			s.writable()[v] = true
		}
	}
	s.uses(e.x)
	s.uses(e.y)
	s.uses(e.z)
	for _, arg := range e.args {
		s.uses(arg)
	}
}

func (c *checker) liveness(s *statement, after, brk, cont liveSet) liveSet {
	if s == nil {
		return after
	}
	c.charge(s.at, bits.OnesCount64(after.mask)+len(after.extra)+1)
	s.exit = after
	switch s.op {
	case "block":
		for i := len(s.list) - 1; i >= 0; i-- {
			after = c.liveness(s.list[i], after, brk, cont)
		}
		s.live = after
		return after
	case "break":
		after = brk
	case "continue":
		after = cont
	case "return":
		after = liveSet{}
	case "if":
		after = unionLive(c.liveness(s.body, after, brk, cont), c.liveness(s.other, after, brk, cont))
	case "for", "while":
		head := after
		for i := 0; ; i++ {
			if i >= 16 {
				s.at.fail("loop borrowing relationships are too complex to prove safety")
			}
			step := c.liveness(s.step, head, after, head)
			body := c.liveness(s.body, step, after, step)
			next := liveEdit{set: unionLive(after, body)}
			next.uses(s.x)
			if next.set.mask == head.mask && maps.Equal(next.set.extra, head.extra) {
				s.live = next.set
				return next.set
			}
			head = next.set
		}
	}
	before := liveEdit{set: after}
	before.kill(s.v)
	if s.op == "=" && s.x.v != nil && (s.x.v.typ.mode == pointerForm || s.x.v.typ.mode == spanForm) {
		before.kill(s.x.v)
	} else {
		before.uses(s.x)
	}
	before.uses(s.y)
	s.live = before.set
	return before.set
}
