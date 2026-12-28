package kcc

import (
	"fmt"
	"slices"
)

// A call may have returned long before a stale alias is read. Keep the
// translation unit with each event, independently of the current call stack.
type proofSite struct {
	token
	file string
}

func (s *proofState) site(at token) proofSite { return proofSite{at, s.c.file} }

func (at proofSite) String() string {
	if at.file == "" {
		return fmt.Sprintf("%d:%d", at.line, at.column)
	}
	return fmt.Sprintf("%s:%d:%d", at.file, at.line, at.column)
}

// Regions represent actual objects, including stack cells, not pointer names.
// Each successful allocation creates a distinct identity. A pointer retains
// its identity even after another path through a helper has freed the object.
type region struct {
	at            proofSite
	label, family string // empty family for automatic storage
	k             kind
	nativeLong    bool
	array         bool
	vector        bool
	logical       bool
	borrowed      bool       // Monotonic across this object's proof paths.
	parameter     *variable  // Only by-value inputs of an inlined JIT call.
	jit           *jitObject // Only checked JIT heap allocations.
}

func (r *region) matches(t proofType) bool {
	return r != nil && r.k == t.k && r.nativeLong == t.nativeLong
}

// Build heap labels only for diagnostics. The original allocation site
// stays with the object even after an inlined procedure has returned.
func (r *region) String() string {
	if r.family == "" {
		return r.label
	}
	return fmt.Sprintf("%s(%s)", r.label, r.at)
}

type element struct{ index, n number }
type segment struct{ begin, end number }
type contents struct {
	length  number
	all     bool
	prefix  number // elements [0, prefix) definitely initialized
	entries []element
	written []segment
	freed   proofSite
}

type loan struct {
	parent *loan
	at     proofSite
}
type view struct {
	obj     *region
	index   number
	limit   number
	limited bool
	one, ro bool
	via     *loan
}

func (p view) pointerType() proofType {
	return proofType{mode: pointerForm, k: p.obj.k, nativeLong: p.obj.nativeLong, readonly: p.ro}
}

type cell struct {
	ref                  view
	ready, moved, active bool
	owns, canFree        bool
	movedAt              *proofSite
}

type value struct {
	typ           proofType
	n             number
	ref           view
	from          *variable // non-nil only for a direct named pointer
	owns, canFree bool
	transfer      bool // explicit move of a unique_ptr
}

func numeric(n number) value { return value{typ: proofType{k: n.k}, n: n} }
func (v value) integer(at token) number {
	if v.typ.mode != numberForm {
		at.fail("expected an integer value. Conversion between pointers and integers is unsupported")
	}
	return v.n
}
func (v value) address(at token) view {
	switch v.typ.mode {
	case pointerForm, uniqueForm, arrayForm, referenceForm:
		return v.ref
	case numberForm:
		if v.n.id == nil && v.n.off == 0 {
			return view{}
		}
	}
	at.fail("expected a pointer or null pointer constant")
	return view{}
}

type proofState struct {
	rangeProof
	c          *checker
	vars       proofTable[*variable, cell]
	mem        proofTable[*region, contents]
	flow       string
	exitAt     token
	result     value
	hasLoans   bool
	singlePath [1]*proofState
}

// Most statements produce one successor. Each state can supply that
// immutable one-element slice. Its capacity is one, so appending any
// other successor allocates independent storage for the alternatives.
func (s *proofState) path() paths {
	s.singlePath[0] = s
	return s.singlePath[:]
}

func (p paths) add(s *proofState) paths {
	if p == nil {
		return s.path()
	}
	return append(p, s)
}

// A condition or loop usually has just one reachable successor. Reuse
// the first result without letting later appends modify its backing array.
func (p paths) join(q paths) paths {
	if len(p) == 0 {
		return q[:len(q):len(q)]
	}
	return append(p, q...)
}

func newProofState(c *checker) *proofState {
	// Give a small root its two tables in the same allocation. Forks
	// copy only proofState and share these slices until the first write.
	root := new(struct {
		state  proofState
		vars   [4]proofEntry[*variable, cell]
		mem    [4]proofEntry[*region, contents]
		values [4]element
	})
	c.elements = root.values[:]
	s := &root.state
	s.c, s.vars.items, s.mem.items = c, root.vars[:0], root.mem[:0]
	return s
}
func (s *proofState) fork(at token) *proofState {
	s.chargeFork(at)
	return s.forkRanges(s.rangeProof.copy())
}

// Account for a branch before proving either direction. Storage sharing
// must not raise the analysis budget for long chains of conditions.
func (s *proofState) chargeFork(at token) {
	n := len(s.limits)
	if s.first != nil {
		n++
	}
	s.c.charge(at, 256+len(s.vars.items)+len(s.mem.items)+n+len(s.edges)+len(s.computed)+len(s.excluded))
}

func (s *proofState) forkRanges(ranges rangeProof) *proofState {
	s.vars.shared, s.mem.shared = true, true
	d := *s
	d.singlePath[0] = nil
	d.rangeProof = ranges
	return &d
}

func (s *proofState) retire(live liveSet) {
	if !s.hasLoans {
		return
	}
	f := s.c.stack[len(s.c.stack)-1]
	for _, entry := range s.vars.items {
		v, b := entry.key, entry.val
		if b.active && v.fn == f && v.typ.output == noOutput && !live.has(v) {
			b.active = false
			s.vars.set(v, b)
		}
	}
}

func (s *proofState) object(at token, p view) contents {
	return s.mem.items[s.liveObject(at, p.obj)].val
}

// Return the table index for an immediate read. It is never stored in
// a view and cannot survive a mutation, detach or fork of the table.
func (s *proofState) liveObject(at token, obj *region) int {
	if obj == nil {
		at.unsafe("possible null pointer dereference. Check the allocation result first")
	}
	i := s.mem.find(obj)
	if i < 0 {
		at.unsafe("lifetime of %s has ended. Cannot use a dangling pointer (declared at %s)", obj, obj.at)
	}
	if freed := s.mem.items[i].val.freed; freed.s != "" {
		at.unsafe("%s was freed at %s. Use after free is invalid", obj, freed)
	}
	return i
}

func (s *proofState) named(at token, v *variable) cell {
	b := s.vars.get(v)
	if b.moved {
		at.unsafe("ownership or mutable borrow of %s was transferred (at %s)", v.at.s, b.movedAt)
	}
	if !b.ready {
		at.unsafe("%s has not been initialized", v.at.s)
	}
	return b
}

func (s *proofState) overlap(a, b view) bool {
	if a.obj == nil || a.obj != b.obj {
		return false
	}
	if a.one && b.one {
		return !s.distinct(a.index, b.index)
	}
	if !a.one && !a.limited || !b.one && !b.limited {
		return true
	}
	end := func(p view) number {
		length := p.limit
		if p.one {
			length = num(1)
		}
		return s.offset(p.obj.at.token, p.index, length)
	}
	return !s.less(end(a), b.index, false) && !s.less(end(b), a.index, false)
}

func ancestor(l, via *loan) bool {
	for ; via != nil; via = via.parent {
		if via == l {
			return true
		}
	}
	return false
}

// Access through a reborrow suspends its ancestors. Sibling loans, including
// caller loans, still conflict. A subscript narrows an access to one element.
func (s *proofState) access(at token, p view, write bool) contents {
	i := s.liveObject(at, p.obj)
	if write && p.ro {
		at.unsafe("cannot modify read-only object %s", p.obj)
	}
	s.c.charge(at, 1+len(s.vars.items))
	if p.obj.borrowed {
		s.checkLoans(at, p, write)
	}
	return s.mem.items[i].val
}

func (s *proofState) checkLoans(at token, p view, write bool) {
	for _, entry := range s.vars.items {
		v, b := entry.key, entry.val
		if !b.active || b.moved || !write && b.ref.ro || !s.overlap(b.ref, p) || ancestor(b.ref.via, p.via) {
			continue
		}
		at.unsafe("access to %s conflicts with borrow %s (borrowed at %s)", p.obj, v.at.s, b.ref.via.at)
	}
}

func (s *proofState) elementAt(at token, p view, index number) view {
	m := s.object(at, p)
	length := p.extent(m)
	if !s.less(num(0), index, false) || !s.less(index, length, true) {
		i, n := s.span(index), s.span(length)
		if s.less(index, num(0), true) || s.less(length, index, false) {
			at.unsafe("%s array index out of bounds, index range [%s, %s], length range [%s, %s]", p.obj, i.lo, i.hi, n.lo, n.hi)
		}
		at.fail("dynamic index for %s may be out of bounds. Ensure 0 <= index < length (index range [%s, %s], length range [%s, %s])", p.obj, i.lo, i.hi, n.lo, n.hi)
	}
	if !p.one {
		p.index = s.offset(at, p.index, index)
	}
	p.one, p.limited = true, false
	return p
}

func (s *proofState) initialized(m contents, index number) (number, bool) {
	for _, e := range m.entries {
		if index == e.index || s.equal(index, e.index) {
			return e.n, true
		}
	}
	return number{}, false
}
func (s *proofState) load(at token, p view) number {
	m := s.access(at, p, false)
	s.c.charge(at, len(m.entries))
	if m.all && len(m.entries) == 0 {
		return unknownNumber(p.obj.k)
	}
	if n, ok := s.initialized(m, p.index); ok {
		return n
	}
	return s.loadRange(at, p, m)
}

func (s *proofState) loadRange(at token, p view, m contents) number {
	// A dynamic read may select any one of a fully written set of
	// individual cells, for example after unrolling a short fill loop.
	b := s.span(p.index)
	if b.lo.IsInt64() && b.hi.IsInt64() && b.lo.Sign() >= 0 && b.hi.Int64()-b.lo.Int64() < int64(len(m.entries)) {
		lo, hi := b.lo.Int64(), b.hi.Int64()
		covered := make(map[int64]bool)
		var joined interval
		for _, e := range m.entries {
			if i, ok := s.exact(e.index); ok && i >= lo && i <= hi {
				v := s.span(e.n)
				if joined.lo == nil {
					joined = v
				} else {
					joined = interval{lowerInt(joined.lo, v.lo), upperInt(joined.hi, v.hi)}
				}
				covered[i] = true
			}
		}
		if int64(len(covered)) == hi-lo+1 {
			return bounded(p.obj.k, joined.lo, joined.hi)
		}
	}
	if !m.all && !s.less(p.index, m.prefix, true) {
		for _, part := range m.written {
			if s.less(part.begin, p.index, false) && s.less(p.index, part.end, true) {
				return unknownNumber(p.obj.k)
			}
		}
		at.unsafe("this element of %s has not been initialized. Write it on every path first", p.obj)
	}
	return unknownNumber(p.obj.k)
}
func (s *proofState) store(at token, p view, n number) {
	m := s.access(at, p, true)
	if v := p.obj.parameter; v != nil {
		// Record writes through aliases as well as direct assignments.
		// Accumulate across all paths and call sites of this compilation.
		if s.c.jitWrites == nil {
			s.c.jitWrites = make(map[*variable]bool)
		}
		s.c.jitWrites[v] = true
	}
	s.c.charge(at, 1+len(m.entries))
	n = s.typedNumber(n, proofType{k: p.obj.k, logical: p.obj.logical})
	// Scalar cells and newly initialized arrays have no other saved value
	// to invalidate. Install a fresh entry, leaving snapshots untouched.
	if len(m.entries) == 0 || len(m.entries) == 1 && p.index == m.entries[0].index {
		// Each write takes a fresh immutable cell. Limit the slice to one
		// element so extending a later snapshot can never overwrite a peer.
		if len(s.c.elements) == 0 {
			s.c.elements = make([]element, 6)
		}
		m.entries, s.c.elements = s.c.elements[:1:1], s.c.elements[1:]
		m.entries[0] = element{p.index, n}
		s.mem.set(p.obj, m)
		return
	}
	// Entry slices are shared by snapshots. A symbolic write can affect
	// multiple saved values, but it never makes initialized memory invalid.
	m.entries = slices.Clone(m.entries)
	found := false
	for i, e := range m.entries {
		if s.equal(p.index, e.index) {
			m.entries[i].n = n
			found = true
		} else if !s.less(p.index, e.index, true) && !s.less(e.index, p.index, true) {
			m.entries[i].n = unknownNumber(p.obj.k)
		}
	}
	if !found {
		if len(m.entries) >= 4096 {
			at.fail("tracked individual element states exceed 4096")
		}
		m.entries = append(m.entries, element{p.index, n})
	}
	s.mem.set(p.obj, m)
}

func (s *proofState) stackCell(v *variable, length number, all bool) view {
	obj := &region{at: s.site(v.at), label: v.at.s, k: v.typ.k, nativeLong: v.typ.nativeLong, logical: v.typ.logical, array: v.typ.mode == arrayForm || v.typ.mode == fixedArrayForm}
	p := view{obj: obj, one: !obj.array, ro: v.typ.readonly}
	s.vars.set(v, cell{ref: p, ready: true})
	s.mem.set(obj, contents{length: length, all: all})
	return p
}

func (s *proofState) take(at token, v value) {
	if v.from == nil {
		return
	}
	b := s.named(at, v.from)
	if v.from.typ.ownerRef {
		at.unsafe("cannot transfer borrowed owning pointer %s", v.from.at.s)
	}
	if v.from.typ.mode == uniqueForm && !v.transfer {
		at.unsafe("owning pointer %s requires std::move to transfer ownership", v.from.at.s)
	}
	if v.from.typ.mode == uniqueForm && v.from.typ.fixed {
		at.unsafe("cannot transfer a read-only owning pointer")
	}
	b.moved, b.active, b.owns, b.canFree = true, false, false, false
	// Keep the location out of every live cell until the first move.
	site := s.site(at)
	b.movedAt = &site
	s.vars.set(v.from, b)
}

func (s *proofState) bind(at token, dst *variable, v value, param bool) {
	if containerType(dst.typ.mode) {
		s.bindContainer(at, dst, v)
		return
	}
	p := v.address(at)
	t := dst.typ
	if t.mode == referenceForm && p.obj == nil {
		at.unsafe("reference %s cannot bind to a null pointer", dst.at.s)
	}
	if v.typ.mode == uniqueForm && t.mode != uniqueForm {
		at.fail("use get() to borrow from the owning pointer or release() to transfer ownership")
	}
	if p.obj != nil {
		if p.obj.family == "" && !p.obj.array {
			m := s.object(at, p)
			if _, ok := s.initialized(m, p.index); !ok {
				at.unsafe("%s has not been initialized and cannot be borrowed", p.obj)
			}
		}
		if !p.obj.matches(t) {
			at.fail("pointer %s and the object have different element types", dst.at.s)
		}
		if p.ro && !t.readonly {
			at.unsafe("cannot remove the read-only qualifier through %s", dst.at.s)
		}
	}
	b := cell{ref: p, ready: true}
	switch {
	case t.ownerRef:
		if !param || v.typ.mode != uniqueForm || v.typ.slice != t.slice || v.typ.k != t.k || v.typ.nativeLong != t.nativeLong || v.from == nil || v.transfer {
			at.fail("a reference to an owning pointer requires a named owner of the same type")
		}
		if v.typ.fixed && !t.fixed {
			at.unsafe("cannot remove the owning pointer's read-only qualifier through %s", dst.at.s)
		}
		if p.obj != nil {
			s.access(at, p, !t.readonly)
			b.ref.ro = t.readonly
			b.ref.via = &loan{parent: p.via, at: s.site(at)}
			b.active = true
		}
	case t.mode == uniqueForm:
		if p.obj != nil {
			family := "new"
			if t.slice {
				family = "new[]"
			}
			if !v.owns || p.obj.family != family {
				at.unsafe("the owning pointer must take ownership of a matching %s", family)
			}
			s.access(at, p, true)
		}
		s.take(at, v)
		b.owns, b.canFree = p.obj != nil, p.obj != nil
	case p.obj == nil:
	case !param && v.owns && !t.readonly:
		s.access(at, p, true)
		s.take(at, v)
		b.owns, b.canFree = true, true
	case !param && !t.readonly && v.from != nil && v.from.typ.mode == pointerForm:
		s.access(at, p, true)
		s.take(at, v)
		b.canFree = v.canFree
		b.active = p.via != nil
	default:
		if v.owns && v.from == nil {
			at.unsafe("the temporary heap object has no owner. Bind it to an owning variable first")
		}
		s.access(at, p, !t.readonly)
		b.ref.ro = t.readonly
		b.ref.via = &loan{parent: p.via, at: s.site(at)}
		b.active = true
		b.canFree = param && !t.readonly && t.mode == pointerForm && v.canFree
	}
	if t.output != noOutput && !b.owns {
		// Forwarding a borrowed pointer cannot grant deallocation rights.
		b.canFree = false
	}
	s.bindCell(dst, b)
}

// Forked states share the region identity. Once a loan exists on any
// path, every subsequent access to that object checks this path's loans.
// Unrelated scalar cells never need a linear scan of all live variables.
func (s *proofState) bindCell(dst *variable, b cell) {
	if b.active {
		s.hasLoans = true
		b.ref.obj.borrowed = true
	}
	s.vars.set(dst, b)
}

func (s *proofState) dropOwner(at token, v *variable, b cell) {
	if !b.owns || b.moved || b.ref.obj == nil {
		return
	}
	m := s.mem.get(b.ref.obj)
	if m.freed.s != "" {
		return
	}
	if v.typ.mode != uniqueForm {
		at.unsafe("the heap object is not freed on this path and %s will lose ownership (allocated at %s)", v.at.s, b.ref.obj.at)
	}
	if s.flow == "return" && s.result.ref.obj == b.ref.obj {
		at.unsafe("the returned borrow refers to owning pointer %s, which is about to be destroyed", v.at.s)
	}
	s.access(at, b.ref, true)
	m.freed = s.site(at)
	s.mem.set(b.ref.obj, m)
}

func (s *proofState) leave(block *statement) {
	at := block.end
	if s.exitAt.s != "" {
		at = s.exitAt
	}
	if at.s == "" {
		at = block.at
	}
	for i := len(block.vars) - 1; i >= 0; i-- {
		v := block.vars[i]
		if v.typ.output != noOutput {
			// This binding outlives the callee. Check it after local teardown.
			continue
		}
		b, ok := s.vars.lookup(v)
		if !ok {
			continue
		}
		s.vars.remove(v)
		s.dropOwner(at, v, b)
		if v.typ.mode != numberForm && v.typ.mode != arrayForm && v.typ.mode != fixedArrayForm && v.typ.mode != vectorForm {
			continue
		}
		if s.flow == "return" && s.result.ref.obj == b.ref.obj {
			at.unsafe("cannot return the address of or a reference to local object %s. Its lifetime ends when the function returns (declared at %d:%d)", v.at.s, v.at.line, v.at.column)
		}
		s.mem.remove(b.ref.obj)
	}
}
