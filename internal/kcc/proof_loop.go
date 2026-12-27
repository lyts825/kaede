package kcc

import (
	"math/big"
	"slices"
)

// Keep the original endpoints, not the variables storing them. A change to
// either variable inside the loop cannot retroactively change these values.
type fillLoop struct {
	index      *variable
	begin, end number
	limit      number // exclusive end of the initialized interval
	reverse    bool
}

func (s *proofState) fillCandidate(stmt *statement) *fillLoop {
	e := stmt.x
	if e == nil || e.op != "<" && e.op != ">" && e.op != "!=" && e.op != "<=" && e.op != ">=" ||
		e.x.op != "name" || e.x.v.typ.mode != numberForm || e.x.v.typ.logical {
		return nil
	}
	bound := e.y
	if (bound.op == "+" || bound.op == "-") && bound.y.op == "literal" {
		bound = bound.x
	}
	switch bound.op {
	case "name":
		if bound.v.typ.mode != numberForm || bound.v == e.x.v {
			return nil
		}
	case "literal", "size", "sizeof":
	default:
		return nil
	}
	f := &fillLoop{index: e.x.v, begin: s.integer(e.x), end: s.integer(e.y)}
	if e.op == ">" || e.op == ">=" || e.op == "!=" && s.less(f.end, f.begin, true) {
		f.begin, f.end, f.reverse = f.end, f.begin, true
	}
	if !s.less(num(0), f.begin, false) || !s.less(f.begin, f.end, false) || !s.span(f.end).fits(f.index.typ.k) {
		return nil
	}
	f.limit = f.end
	if e.op == "<=" || e.op == ">=" {
		// Do not turn an inclusive endpoint into a wrapping bound, or
		// assume an unsigned counter can step below zero.
		k := f.index.typ.k
		if s.span(f.end).hi.Cmp(fullRange[k].hi) >= 0 || e.op == ">=" && fullRange[k].lo.Sign() == 0 && !s.less(num(0), f.begin, true) {
			return nil
		}
		f.limit = s.arithmetic(e.at, "+", s.convertNumber(f.end, k), num(1))
	}
	return f
}

func (s *proofState) loopProof(stmt *statement) paths {
	fill := s.fillCandidate(stmt)
	if fill != nil {
		if n, ok := s.exact(fill.end); ok && n <= 16 && stmt.step != nil {
			if out, ok := s.unroll(stmt, int(n)+1); ok {
				return out
			}
		}
	}
	return s.loopFixedPoint(stmt, fill)
}

func (s *proofState) loopFixedPoint(stmt *statement, fill *fillLoop) paths {
	// Re-check from a widened head until it contains the entry and every
	// back edge. Never use facts from a speculative iteration at an exit.
	head := s.fork(stmt.at)
	// Strict inequalities supply one bound inside the body. A != test
	// needs both. A descending stride may leave i below zero on exit.
	lower := fill != nil && (!fill.reverse || stmt.x.op == "!=")
	upper := fill != nil && (fill.reverse || stmt.x.op == "!=")
	widened := make(map[*origin]bool)
	unknownLengths := make(map[*region]bool)
	for iter := 0; iter < 16; iter++ {
		yes, no := head.fork(stmt.at).condition(stmt.x)
		back, done := loopBody(stmt, yes)
		changed := false
		for _, q := range back {
			if fill != nil {
				i := q.inductionValue(fill.index)
				if lower && !q.less(fill.begin, i, false) || upper && !q.less(i, fill.end, false) {
					// This edge disproves the candidate invariant. Restart at
					// the entry, discarding every conclusion based on it.
					return s.loopFixedPoint(stmt, nil)
				}
			}
			if head.widen(stmt.at, q, widened) {
				changed = true
			}
		}
		if fill != nil && changed {
			// Keep only facts true on entry and on every back edge.
			i := head.inductionValue(fill.index)
			if lower && !head.assume(fill.begin, i, "<=") || upper && !head.assume(i, fill.end, "<=") {
				return s.loopFixedPoint(stmt, nil)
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

// Read the abstract scalar without creating a source-level read or a loan.
// Its declaration precedes the loop and its test has checked initialization.
func (s *proofState) inductionValue(v *variable) number {
	p := s.vars[v].ref
	n, ok := s.initialized(s.mem[p.obj], p.index)
	if !ok {
		v.at.fail("无法确定循环变量 %s 的值", v.at.s)
	}
	return n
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
		tracks := fill != nil && !fill.reverse && initial.equal(fill.begin, num(0)) && initial.equal(initial.mem[obj].length, num(0))
		stable := true
		for _, q := range back {
			n := q.mem[obj].length
			if !q.equal(n, m.length) {
				stable = false
			}
			if tracks && !q.equal(n, q.inductionValue(fill.index)) {
				tracks = false
			}
		}
		if stable {
			continue
		}
		var length number
		if tracks {
			length = s.inductionValue(fill.index)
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
	i := s.inductionValue(f.index)
	inclusiveReverse := stmt.x.op == ">="
	// Each back edge must cover the next cell exactly once. This includes
	// continue edges as well as increments performed inside a while body.
	indices := make([]number, len(back))
	for j, q := range back {
		var next number
		if f.reverse {
			if !q.less(f.begin, i, !inclusiveReverse) {
				return
			}
			next = q.arithmetic(at, "-", i, num(1))
			indices[j] = next
			if inclusiveReverse {
				indices[j] = i
			}
		} else {
			if !q.less(i, f.limit, true) {
				return
			}
			next = q.arithmetic(at, "+", i, num(1))
			indices[j] = i
		}
		if !q.equal(q.inductionValue(f.index), next) {
			return
		}
	}
	// Functions can receive a window into a larger allocation. Translate
	// each candidate to absolute element indices, including the offset.
	type window struct {
		obj  *region
		base number
	}
	seen := make(map[window]bool)
	for _, cell := range s.vars {
		p := cell.ref
		obj := p.obj
		if obj == nil || !obj.array || cell.moved || p.one {
			continue
		}
		m, ok := s.mem[obj]
		key := window{obj, p.index}
		if !ok || m.all || m.freed.s != "" || seen[key] || !s.less(f.limit, p.extent(m), false) {
			continue
		}
		seen[key] = true
		filled := true
		for j, q := range back {
			b := q.mem[obj]
			index := q.offset(at, p.index, indices[j])
			q.c.charge(at, 1+len(b.entries))
			if _, ok := q.initialized(b, index); !ok && !q.less(index, b.prefix, true) {
				filled = false
				break
			}
		}
		if !filled {
			continue
		}
		for _, q := range no {
			if f.reverse && !q.less(i, f.begin, inclusiveReverse) || !f.reverse && !q.less(f.limit, i, false) {
				continue
			}
			b := q.mem[obj]
			begin, end := q.offset(at, p.index, f.begin), q.offset(at, p.index, f.limit)
			q.recordInitialized(at, &b, begin, end)
			q.mem[obj] = b
		}
	}
}
