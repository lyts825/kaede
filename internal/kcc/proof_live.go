package kcc

import "maps"

// Borrow liveness is computed on the structured CFG, backwards. Each set is
// immutable once published. Kill a pointer's old binding on reassignment, but
// keep references live on writes through them. Cleanup of owning pointers is
// a separate obligation and is never elided based on this information.
type liveSet map[*variable]bool

func unionLive(a, b liveSet) liveSet {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

func addUses(s liveSet, e *expression) {
	if e == nil {
		return
	}
	if v := e.v; v != nil && v.typ.mode != numberForm {
		s[v] = true
	}
	addUses(s, e.x)
	addUses(s, e.y)
	addUses(s, e.z)
	for _, arg := range e.args {
		addUses(s, arg)
	}
}

func (c *checker) liveness(s *statement, after, brk, cont liveSet) liveSet {
	if s == nil {
		return after
	}
	c.charge(s.at, len(after)+1)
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
		after = nil
	case "if":
		after = unionLive(c.liveness(s.body, after, brk, cont), c.liveness(s.other, after, brk, cont))
	case "for", "while":
		head := after
		for i := 0; ; i++ {
			if i >= 16 {
				s.at.fail("循环借用关系过于复杂，无法证明安全")
			}
			step := c.liveness(s.step, head, after, head)
			body := c.liveness(s.body, step, after, step)
			next := make(liveSet)
			maps.Copy(next, unionLive(after, body))
			addUses(next, s.x)
			if maps.Equal(next, head) {
				s.live = next
				return next
			}
			head = next
		}
	}
	before := make(liveSet, len(after))
	maps.Copy(before, after)
	if s.v != nil {
		delete(before, s.v)
	}
	if s.op == "=" && s.x.v != nil && (s.x.v.typ.mode == pointerForm || s.x.v.typ.mode == spanForm) {
		delete(before, s.x.v)
	} else {
		addUses(before, s.x)
	}
	addUses(before, s.y)
	s.live = before
	return before
}
