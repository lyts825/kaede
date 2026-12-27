package kcc

import (
	"fmt"
	"maps"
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
	borrowed      bool      // Monotonic across this object's proof paths.
	parameter     *variable // Only by-value inputs of an inlined JIT call.
}

func (r *region) matches(t proofType) bool {
	return r != nil && r.k == t.k && r.nativeLong == t.nativeLong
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
		at.fail("需要整数值，禁止指针与整数互转")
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
	at.fail("需要指针或空指针常量")
	return view{}
}

type proofState struct {
	rangeProof
	c          *checker
	vars       map[*variable]cell
	mem        map[*region]contents
	flow       string
	exitAt     token
	result     value
	hasLoans   bool
	sharedVars bool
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

func newProofState(c *checker) *proofState {
	return &proofState{c: c, vars: make(map[*variable]cell), mem: make(map[*region]contents)}
}
func (s *proofState) fork(at token) *proofState {
	s.chargeFork(at)
	return s.forkRanges(s.rangeProof.copy())
}

// Account for a branch before proving either direction. Storage sharing
// must not raise the analysis budget for long chains of conditions.
func (s *proofState) chargeFork(at token) {
	s.c.charge(at, 256+len(s.vars)+len(s.mem)+len(s.limits)+len(s.edges)+len(s.computed)+len(s.excluded))
}

func (s *proofState) forkRanges(ranges rangeProof) *proofState {
	s.sharedVars = true
	d := *s
	d.singlePath[0] = nil
	d.rangeProof = ranges
	d.mem = maps.Clone(s.mem)
	return &d
}

// Scalar stores update object contents, not bindings. Keep the binding
// table shared until a path actually declares, moves or retires a loan.
func (s *proofState) mutableVars() map[*variable]cell {
	if s.sharedVars {
		s.vars = maps.Clone(s.vars)
		s.sharedVars = false
	}
	return s.vars
}

func (s *proofState) retire(live liveSet) {
	if !s.hasLoans {
		return
	}
	f := s.c.stack[len(s.c.stack)-1]
	for v, b := range s.vars {
		if b.active && !live[v] && v.fn == f {
			b.active = false
			s.mutableVars()[v] = b
		}
	}
}

func (s *proofState) object(at token, p view) contents {
	if p.obj == nil {
		at.unsafe("可能解引用空指针，请先检查分配结果")
	}
	m, ok := s.mem[p.obj]
	if !ok {
		at.unsafe("%s 的生命周期已经结束，不能使用悬垂指针（声明于 %s）", p.obj.label, p.obj.at)
	}
	if m.freed.s != "" {
		at.unsafe("%s 已在 %s 释放，不能释放后使用", p.obj.label, m.freed)
	}
	return m
}

func (s *proofState) named(at token, v *variable) cell {
	b := s.vars[v]
	if b.moved {
		at.unsafe("%s 的所有权或可变借用已移交（移交于 %s）", v.at.s, b.movedAt)
	}
	if !b.ready {
		at.unsafe("%s 尚未初始化", v.at.s)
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
	m := s.object(at, p)
	if write && p.ro {
		at.unsafe("不能修改只读对象 %s", p.obj.label)
	}
	s.c.charge(at, 1+len(s.vars))
	if !p.obj.borrowed {
		return m
	}
	for v, b := range s.vars {
		if !b.active || b.moved || !write && b.ref.ro || !s.overlap(b.ref, p) || ancestor(b.ref.via, p.via) {
			continue
		}
		at.unsafe("访问 %s 与 %s 的借用冲突（借用于 %s）", p.obj.label, v.at.s, b.ref.via.at)
	}
	return m
}

func (s *proofState) elementAt(at token, p view, index number) view {
	m := s.object(at, p)
	length := p.extent(m)
	if !s.less(num(0), index, false) || !s.less(index, length, true) {
		i, n := s.span(index), s.span(length)
		if s.less(index, num(0), true) || s.less(length, index, false) {
			at.unsafe("%s 数组下标越界，下标范围 [%s, %s]，长度范围 [%s, %s]", p.obj.label, i.lo, i.hi, n.lo, n.hi)
		}
		at.fail("无法证明 %s 的动态下标不会越界，请先确保 0 <= 下标 < 长度（下标范围 [%s, %s]，长度范围 [%s, %s]）", p.obj.label, i.lo, i.hi, n.lo, n.hi)
	}
	if !p.one {
		p.index = s.offset(at, p.index, index)
	}
	p.one, p.limited = true, false
	return p
}

func (s *proofState) initialized(m contents, index number) (number, bool) {
	for _, e := range m.entries {
		if s.equal(index, e.index) {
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
		at.unsafe("%s 的该元素尚未初始化，请先在所有路径写入", p.obj.label)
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
			at.fail("独立元素状态超过 4096 个")
		}
		m.entries = append(m.entries, element{p.index, n})
	}
	s.mem[p.obj] = m
}

func (s *proofState) stackCell(v *variable, length number, all bool) view {
	obj := &region{at: s.site(v.at), label: v.at.s, k: v.typ.k, nativeLong: v.typ.nativeLong, logical: v.typ.logical, array: v.typ.mode == arrayForm}
	p := view{obj: obj, one: !obj.array, ro: v.typ.readonly}
	s.mutableVars()[v] = cell{ref: p, ready: true}
	s.mem[obj] = contents{length: length, all: all}
	return p
}

func (s *proofState) take(at token, v value) {
	if v.from == nil {
		return
	}
	b := s.named(at, v.from)
	if v.from.typ.ownerRef {
		at.unsafe("不能移交借用的独占指针 %s", v.from.at.s)
	}
	if v.from.typ.mode == uniqueForm && !v.transfer {
		at.unsafe("独占指针 %s 需要 std::move 才能移交", v.from.at.s)
	}
	if v.from.typ.mode == uniqueForm && v.from.typ.fixed {
		at.unsafe("不能移交只读独占指针")
	}
	b.moved, b.active, b.owns, b.canFree = true, false, false, false
	// Keep the location out of every live cell until the first move.
	site := s.site(at)
	b.movedAt = &site
	s.mutableVars()[v.from] = b
}

func (s *proofState) bind(at token, dst *variable, v value, param bool) {
	if containerType(dst.typ.mode) {
		s.bindContainer(at, dst, v)
		return
	}
	p := v.address(at)
	t := dst.typ
	if t.mode == referenceForm && p.obj == nil {
		at.unsafe("引用 %s 不能绑定到空指针", dst.at.s)
	}
	if v.typ.mode == uniqueForm && t.mode != uniqueForm {
		at.fail("请使用 get() 借用独占指针或 release() 移交所有权")
	}
	if p.obj != nil {
		if p.obj.family == "" && !p.obj.array {
			m := s.object(at, p)
			if _, ok := s.initialized(m, p.index); !ok {
				at.unsafe("%s 尚未初始化，不能借用", p.obj.label)
			}
		}
		if !p.obj.matches(t) {
			at.fail("指针 %s 与对象的元素类型不同", dst.at.s)
		}
		if p.ro && !t.readonly {
			at.unsafe("不能通过 %s 去掉只读约束", dst.at.s)
		}
	}
	b := cell{ref: p, ready: true}
	switch {
	case t.ownerRef:
		if !param || v.typ.mode != uniqueForm || v.typ.slice != t.slice || v.typ.k != t.k || v.typ.nativeLong != t.nativeLong || v.from == nil || v.transfer {
			at.fail("独占指针引用需要同类型的具名所有者")
		}
		if v.typ.fixed && !t.fixed {
			at.unsafe("不能通过 %s 去掉独占指针的只读约束", dst.at.s)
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
				at.unsafe("独占指针必须接收匹配的 %s 所有权", family)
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
			at.unsafe("临时堆对象没有所有者，请先绑定到独占变量")
		}
		s.access(at, p, !t.readonly)
		b.ref.ro = t.readonly
		b.ref.via = &loan{parent: p.via, at: s.site(at)}
		b.active = true
		b.canFree = param && !t.readonly && t.mode == pointerForm && v.canFree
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
	s.mutableVars()[dst] = b
}

func (s *proofState) dropOwner(at token, v *variable, b cell) {
	if !b.owns || b.moved || b.ref.obj == nil {
		return
	}
	m := s.mem[b.ref.obj]
	if m.freed.s != "" {
		return
	}
	if v.typ.mode != uniqueForm {
		at.unsafe("堆对象在此路径未释放，%s 将丢失所有权（分配于 %s）", v.at.s, b.ref.obj.at)
	}
	if s.flow == "return" && s.result.ref.obj == b.ref.obj {
		at.unsafe("返回的借用指向即将析构的独占指针 %s", v.at.s)
	}
	s.access(at, b.ref, true)
	m.freed = s.site(at)
	s.mem[b.ref.obj] = m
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
		b, ok := s.vars[v]
		if !ok {
			continue
		}
		delete(s.mutableVars(), v)
		s.dropOwner(at, v, b)
		if v.typ.mode != numberForm && v.typ.mode != arrayForm && v.typ.mode != vectorForm {
			continue
		}
		if s.flow == "return" && s.result.ref.obj == b.ref.obj {
			at.unsafe("不能返回局部对象 %s 的地址或引用，生命周期在函数返回时结束（声明于 %d:%d）", v.at.s, v.at.line, v.at.column)
		}
		delete(s.mem, b.ref.obj)
	}
}
