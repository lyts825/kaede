package kcc

import (
	"math/big"
	"slices"
)

// A counted loop may initialize a prefix even when the trip count is not
// constant. Discover the induction variable syntactically, then check the
// actual stores and the increment on *every* back edge (including continue).
type fillLoop struct {
	index, limit *variable
	end          number
}

func (s *proofState) fillCandidate(stmt *statement) *fillLoop {
	e, step := stmt.x, stmt.step
	if e == nil || e.op != "<" || e.x.op != "name" || e.x.v.typ.mode != numberForm ||
		step == nil || step.op != "++" || step.x.v != e.x.v {
		return nil
	}
	i := s.load(e.at, s.vars[e.x.v].ref)
	if !s.equal(i, num(0)) {
		return nil
	}
	f := &fillLoop{index: e.x.v}
	switch e.y.op {
	case "name":
		if e.y.v.typ.mode != numberForm || e.y.v == f.index {
			return nil
		}
		f.limit = e.y.v
		f.end = s.load(e.at, s.vars[f.limit].ref)
	case "literal":
		f.end = constantNumber(e.y.typ.k, e.y.literal)
	default:
		return nil
	}
	if !s.less(num(0), f.end, false) {
		return nil
	}
	return f
}

func (s *proofState) loopProof(stmt *statement) paths {
	fill := s.fillCandidate(stmt)
	if fill != nil {
		if n, ok := s.exact(fill.end); ok && n <= 16 {
			if out, ok := s.unroll(stmt, int(n)+1); ok {
				return out
			}
		}
	}
	// Re-check from a widened head until it contains the entry and every
	// back edge. Never use facts from a speculative iteration at an exit.
	head := s.fork(stmt.at)
	widened := make(map[*origin]bool)
	unknownLengths := make(map[*region]bool)
	for iter := 0; iter < 16; iter++ {
		yes, no := head.fork(stmt.at).condition(stmt.x)
		back, done := loopBody(stmt, yes)
		changed := false
		for _, q := range back {
			if head.widen(stmt.at, q, widened) {
				changed = true
			}
		}
		if head.vectorLengths(stmt.at, s, fill, back, unknownLengths) {
			changed = true
		}
		if changed {
			continue
		}
		if fill != nil && len(back) > 0 {
			head.markFilled(stmt, fill, back, no)
		}
		return append(done, no...)
	}
	stmt.at.fail("循环不变量未收敛，无法证明内存访问安全")
	return nil
}

func (s *proofState) unroll(stmt *statement, limit int) (paths, bool) {
	current := paths{s.fork(stmt.at)}
	var out paths
	for i := 0; i < limit && len(current) > 0; i++ {
		var yes paths
		for _, q := range current {
			y, n := q.condition(stmt.x)
			out = append(out, n...)
			yes = append(yes, y...)
		}
		back, done := loopBody(stmt, yes)
		out = append(out, done...)
		if len(back) > 16 || len(out) > 64 {
			return nil, false
		}
		current = back
	}
	return out, len(current) == 0
}

func loopBody(stmt *statement, yes paths) (back, done paths) {
	for _, q := range yes {
		for _, b := range q.execute(stmt.body) {
			switch b.flow {
			case "break":
				b.flow = ""
				b.exitAt = token{}
				done = append(done, b)
			case "return":
				done = append(done, b)
			default:
				b.flow = ""
				b.exitAt = token{}
				back = append(back, b.execute(stmt.step)...)
			}
		}
	}
	return
}

// Widen each changed cell independently. New origins share no predicates with
// the pre-loop value. An entry initialized only by the loop is not available
// at its head, and allocation identity must be invariant across back edges.
func (s *proofState) widen(at token, q *proofState, widened map[*origin]bool) bool {
	for v, b := range s.vars {
		end := q.vars[v]
		end.active = b.active
		if end != b {
			at.fail("循环回边改变了 %s 的借用或所有权，请在单次迭代内管理它", v.at.s)
		}
	}
	changed := false
	for obj, m := range s.mem {
		next, ok := q.mem[obj]
		if !ok || m.freed != next.freed {
			at.unsafe("循环可能在释放后再次访问或释放 %s", obj.label)
		}
		if !obj.vector && !s.equal(m.length, next.length) {
			at.fail("循环回边改变了 %s 的长度，无法建立固定范围", obj.label)
		}
		if m.freed.s != "" {
			continue
		}
		copied := false
		for j, el := range m.entries {
			s.c.charge(at, 1+len(next.entries))
			n, ok := q.initialized(next, el.index)
			if !ok {
				if obj.vector {
					m.entries = nil
					changed = true
					break
				}
				at.fail("循环无法保持 %s 的初始化状态", obj.label)
			}
			if n == el.n || q.equal(el.n, n) {
				continue
			}
			a, b := s.span(el.n), q.span(n)
			lo, hi := a.lo, a.hi
			if b.lo.Cmp(lo) < 0 {
				lo = fullRange[obj.k].lo
			}
			if b.hi.Cmp(hi) > 0 {
				hi = fullRange[obj.k].hi
			}
			if widened[el.n.id] && lo == a.lo && hi == a.hi {
				continue
			}
			if !copied {
				m.entries = slices.Clone(m.entries)
				copied = true
			}
			val := bounded(obj.k, lo, hi)
			if val.id != nil {
				widened[val.id] = true
			}
			m.entries[j].n = val
			changed = true
		}
		s.mem[obj] = m
	}
	return changed
}

// An initially empty vector that grows once per counted iteration has
// size()==i at the loop head. Check both the base case and every back edge
// before preserving that relation. Otherwise forget the length and values.
func (s *proofState) vectorLengths(at token, initial *proofState, fill *fillLoop, back paths, unknown map[*region]bool) bool {
	changed := false
	for obj, m := range s.mem {
		if !obj.vector || unknown[obj] {
			continue
		}
		tracks := fill != nil && initial.equal(initial.mem[obj].length, num(0))
		stable := true
		for _, q := range back {
			n := q.mem[obj].length
			if !q.equal(n, m.length) {
				stable = false
			}
			if tracks && !q.equal(n, q.load(at, q.vars[fill.index].ref)) {
				tracks = false
			}
		}
		if stable {
			continue
		}
		var length number
		if tracks {
			length = s.load(at, s.vars[fill.index].ref)
			tracks = s.less(num(0), length, false)
		}
		if !tracks {
			limit := new(big.Int).Quo(fullRange[s.c.size].hi, big.NewInt(byteWidth(obj.k)))
			length = bounded(s.c.size, zeroInt, limit)
			unknown[obj] = true
		}
		if m.length != length || len(m.entries) != 0 {
			m.length, m.entries = length, nil
			s.mem[obj] = m
			changed = true
		}
	}
	return changed
}

func (s *proofState) markFilled(stmt *statement, f *fillLoop, back, no paths) {
	at := stmt.at
	ref := s.vars[f.index].ref
	i := s.load(at, ref)
	if !s.less(num(0), i, false) {
		return
	}
	if f.limit != nil && !s.equal(f.end, s.load(at, s.vars[f.limit].ref)) {
		return
	}
	for _, q := range back {
		if !q.less(i, f.end, true) || q.span(i).hi.Cmp(fullRange[i.k].hi) >= 0 {
			return
		}
		next := q.arithmetic(at, "+", i, num(1))
		if !q.equal(q.load(at, ref), next) {
			return
		}
	}
	for obj, m := range s.mem {
		if !obj.array || m.all || m.freed.s != "" {
			continue
		}
		filled := true
		for _, q := range back {
			b := q.mem[obj]
			if _, ok := q.initialized(b, i); !ok && !q.less(i, b.prefix, true) {
				filled = false
				break
			}
		}
		if !filled {
			continue
		}
		for _, q := range no {
			if !q.less(f.end, i, false) {
				continue
			}
			b := q.mem[obj]
			if q.less(b.length, f.end, false) {
				b.all = true
			} else {
				b.prefix = f.end
			}
			q.mem[obj] = b
		}
	}
}
