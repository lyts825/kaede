package kcc

// The proof pass can visit a statement zero, one or many times. The lowered
// program, however, contains one copy per inlined call path. Keep evidence
// for precisely that copy. Never annotate a template retained by the REPL.
type jitBounds struct {
	calls map[*expression]*jitBounds
	sites map[*expression]*jitObject
}

// An allocation expression and the subscripts proved against it share an
// identity. Lowering binds it to one descriptor (or promoted frame range).
// A release or resize invalidates saved proofs, even when emitted on a
// sibling path. Only a new proof for a live object can bind the new epoch.
type jitObject struct {
	begin, end int // one-based base, exclusive end; end == 0 for the arena
	epoch      int // bounded by the number of operations during lowering
}

func (c *checker) heapSites() map[*expression]*jitObject {
	if c.jitHere == nil {
		scope := &c.jitRoot
		for _, call := range c.trace {
			if scope.calls == nil {
				scope.calls = make(map[*expression]*jitBounds)
			}
			child := scope.calls[call]
			if child == nil {
				child = new(jitBounds)
				scope.calls[call] = child
			}
			scope = child
		}
		c.jitHere = scope
		if scope.sites == nil {
			scope.sites = make(map[*expression]*jitObject)
		}
	}
	return c.jitHere.sites
}

// Called only after the allocator's element count, initialization list and
// byte conversions were checked. Scalar new always becomes a single slot.
func (c *checker) heapAllocation(e *expression) *jitObject {
	sites := c.heapSites()
	if sites[e] == nil {
		sites[e] = new(jitObject)
	}
	return sites[e]
}

func (s *proofState) indexedPlace(e *expression, base view, index number) view {
	p := s.elementAt(e.at, base, index)
	if s.c.jitUses != nil {
		obj := p.obj.jit
		// elementAt proves the index relative to the borrowed view. For an
		// interior pointer also require an absolute proof for the final
		// scaled address. A non-heap or inconclusive path permanently
		// vetoes elision for this occurrence, regardless of visit order.
		sites := s.c.heapSites()
		if prev, ok := sites[e]; obj == nil || ok && prev != obj ||
			(base.limited || base.one) && (!s.less(num(0), p.index, false) || !s.less(p.index, s.mem.get(p.obj).length, true)) {
			obj = nil
		}
		sites[e] = obj
	}
	return p
}

func (b *jitBounds) site(e *expression) *jitObject {
	if b == nil {
		return nil
	}
	return b.sites[e]
}

func (b *jitBounds) callee(e *expression) *jitBounds {
	if b == nil {
		return nil
	}
	return b.calls[e]
}

func (l *regionCompiler) heapPlace(e *expression, p jitPlace) jitPlace {
	if obj := l.bounds.site(e); obj != nil {
		p.object = obj
		obj.begin = p.base + 1
		obj.epoch++
		if p.size > 0 {
			obj.end = p.base + p.size
		} else if p.size == jitHeap {
			p.fixedIndex = 1 // The start of the allocation.
		}
	}
	return p
}

func (p jitPlace) provedIndex() bool {
	obj := p.object
	if p.proof == 0 || obj == nil || p.proof != obj.epoch {
		return false
	}
	if p.size == jitHeap {
		return obj.end == 0 && obj.begin == p.base+1
	}
	return p.size > 0 && p.base+1 >= obj.begin && p.base+p.size == obj.end
}

func (p jitPlace) retire() {
	if p.object != nil {
		p.object.epoch++
	}
}
