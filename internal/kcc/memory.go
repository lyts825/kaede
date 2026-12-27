package kcc

import (
	"errors"
	"fmt"
)

var errNullable = errors.New("可空指针需要检查所有使用路径")

func (t token) unsafe(format string, args ...any) {
	panic(parseError{fmt.Errorf("%d:%d: %w: %s", t.line, t.column, ErrMemorySafety, fmt.Sprintf(format, args...))})
}

// Each binding has a unique identity, even when two names denote the same
// integer slot. No pointer representation reaches either backend.
type lifetime struct {
	name     token
	owner    string
	pointer  bool
	readonly bool
	late     bool // An integer declared without an initializer.
	element  bool // An unused element need not be initialized.
	assigned bool
	uses     []int
}

func (b binding) pointer() bool { return b.life != nil && b.life.pointer }

// opAccess is a parser-only marker. Give even a borrow with no emitted
// arithmetic its own PC, so jumps can enter or skip it unambiguously.
const opAccess opcode = opRet + 1

type access struct {
	at      token
	source  binding
	write   bool
	creates *lifetime
}

func (p *parser) record(a access) {
	if p.proved {
		return // Region and initialization checks ran on the complete source.
	}
	if p.memory == nil && p.jit != nil {
		// A single local borrow usually needs several markers, including
		// subsequent reads through the original name.
		p.memory = make([]access, 0, 8)
	}
	pc := p.emit(inst{op: opAccess, x: len(p.memory)})
	p.memory = append(p.memory, a)
	if l := a.source.life; l != nil {
		if l.late && a.write {
			l.assigned = true
		} else {
			l.uses = append(l.uses, pc)
		}
	}
}

func (p *parser) uninitialized(name token, k kind) binding {
	b := binding{slot: p.allocate(k)}
	l := &lifetime{name: name, late: true}
	p.record(access{at: name, source: b, creates: l})
	b.life = l
	return b
}

// The source must already be in scope. A borrow can only be created in
// a declaration, never reseated, stored in an integer, or returned.
func (p *parser) borrow(name token, k kind, readonly, pointer bool) binding {
	if !p.accept("=") {
		name.fail("借用 %s 必须在声明时绑定到已初始化的局部整数", name.s)
	}
	address := pointer && p.accept("&")
	t := p.pop()
	if pointer && !address && (t.s == "0" || t.s == "nullptr" || t.s == "NULL") {
		if p.jit != nil {
			// Script borrows always refer to a local value slot.
			t.unsafe("借用 %s 不能绑定到空指针", name.s)
		}
		if p.proved {
			t.fail("可空指针需要原生后端")
		}
		panic(parseError{fmt.Errorf("%d:%d: %w", t.line, t.column, errNullable)})
	}
	b := p.lookup(t)
	if b.indexed != nil {
		t.fail("动态元素的借用需要原生后端")
	}
	if b.pointer() != (pointer && !address) {
		t.fail("借用 %s 需要同类型的局部整数或指针", name.s)
	}
	if p.here().s != ";" && p.here().s != "," {
		p.here().fail("借用 %s 只能直接绑定，不能计算地址", name.s)
	}
	// This numeric parser spells a 64-bit type as long long. Declarations
	// of fixed-width aliases go through the typed region parser.
	if p.slots[b.slot] != k || b.nativeLong {
		t.fail("借用 %s 与 %s 的整数类型不同", name.s, t.s)
	}
	if !readonly && b.constant {
		t.unsafe("不能从只读的 %s 创建可写借用 %s", t.s, name.s)
	}
	owner := t.s
	if b.life != nil && !b.life.late {
		owner = b.life.owner
	}
	l := &lifetime{name: name, owner: owner, pointer: pointer, readonly: readonly}
	p.record(access{at: name, source: b, creates: l})
	return binding{slot: b.slot, constant: readonly, life: l}
}

func (p *parser) place(name token, deref bool) binding {
	b := p.lookup(name)
	if deref && !b.pointer() {
		name.fail("%s 不是局部指针", name.s)
	}
	if !deref && b.pointer() {
		name.fail("借用 %s 不能改绑或作为地址传出，请用 *%s 访问整数", name.s, name.s)
	}
	return b
}

func (p *parser) read(name token, b binding) int {
	if b.indexed != nil {
		dst := p.allocate(p.slots[b.slot])
		p.indexAccess(b.indexed, dst, false)
		return dst
	}
	if len(p.memory) != 0 {
		p.record(access{at: name, source: b})
	}
	return b.slot
}

// All objects that can be named in this subset have automatic storage,
// including by-value parameters. Returning an alias outlives its owner.
func (p *parser) rejectIndirectReturn() {
	ref := p.indirectResult.s == "&"
	address := !ref && p.accept("&")
	deref := ref && p.accept("*")
	t := p.pop()
	if p.here().s == ";" || p.here().s == "[" {
		b := p.lookup(t)
		if p.here().s == ";" && b.pointer() == (deref || !ref && !address) {
			owner := t.s
			if b.life != nil && !b.life.late {
				owner = b.life.owner
			}
			t.unsafe("不能返回局部变量 %s 的地址或引用，函数返回后借用将失效", owner)
		}
	}
	t.fail("KCC 不支持返回指针或引用")
}

// Walk backwards from each use to the declaration, stopping at a write
// for delayed initialization. The union of these paths is precisely where
// a loan must remain available. One visited set per declaration (shared
// across its uses) handles back edges, including moves inside a loop.
func (p *parser) checkMemory() {
	code := p.code
	reachable := reachablePCs(code)
	// One branch has at most one target. Store incoming edges in a single
	// array, encoding PC+1 so zero is the end of the list. Reverse insertion
	// preserves source order even when several branches share a target.
	edges := make([]int, 2*len(code)+1)
	first, next := edges[:len(code)+1], edges[len(code)+1:]
	for pc := len(code) - 1; pc >= 0; pc-- {
		i := code[pc]
		if reachable[pc] && i.op >= opJmp && i.op <= opJnz {
			next[pc], first[i.to] = first[i.to], pc+1
		}
	}
	seen := make([]*lifetime, len(code))
	pending := make([]int, 0, 8)
	predecessors := func(pc int) {
		if pc > 0 && reachable[pc-1] && code[pc-1].op != opJmp && code[pc-1].op != opRet {
			pending = append(pending, pc-1)
		}
		for edge := first[pc]; edge != 0; edge = next[edge-1] {
			pending = append(pending, edge-1)
		}
	}
	// Bound analysis work independently of source size. A long list of
	// overlapping shared borrows must not force quadratic compile times.
	budget := 8 << 20
	for _, decl := range p.memory {
		l := decl.creates
		if l == nil {
			continue
		}
		if l.late && !l.element && !l.assigned && len(l.uses) == 0 {
			l.name.fail("局部变量 %s 缺少初始化", l.name.s)
		}
		for _, use := range l.uses {
			if !reachable[use] {
				continue
			}
			predecessors(use)
			for len(pending) > 0 {
				pc := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				budget--
				if budget < 0 {
					l.name.fail("内存检查超过分析上限，请拆分函数")
				}
				if seen[pc] == l {
					continue
				}
				seen[pc] = l
				if i := code[pc]; i.op == opAccess {
					a := p.memory[i.x]
					if a.source.slot == decl.source.slot && a.stops(l, p.memory[code[use].x].at) {
						continue
					}
				}
				predecessors(pc)
			}
		}
	}

	// Erase the markers, remapping forward, backward and end labels.
	out := code[:0]
	labels := first // Incoming edges are no longer needed.
	for pc, i := range code {
		labels[pc] = len(out)
		if i.op != opAccess {
			out = append(out, i)
		}
	}
	labels[len(code)] = len(out)
	for pc, i := range out {
		if i.op >= opJmp && i.op <= opJnz {
			out[pc].to = labels[i.to]
		}
	}
	p.code = out
}

func (a access) stops(l *lifetime, use token) bool {
	if l.late {
		if a.creates == l {
			use.unsafe("变量 %s 在这条路径上尚未初始化（声明于 %d:%d）", l.name.s, l.name.line, l.name.column)
		}
		return a.write
	}
	if a.creates == l {
		return true
	}
	// Access through another loan is checked at its creation, where the
	// two lifetimes first overlap. A later access may follow a legal move.
	if via := a.source.life; via != nil && !via.late {
		if via == l && a.creates != nil && !l.readonly {
			use.unsafe("可写借用 %s 已在 %d:%d 移交给 %s，不能再次使用", l.name.s, a.at.line, a.at.column, a.at.s)
		}
		return false
	}
	if l.readonly && !a.write && (a.creates == nil || a.creates.readonly) {
		return false
	}
	mode := "独占可写"
	if l.readonly {
		mode = "共享只读"
	}
	action := "读取 " + a.at.s
	if a.creates != nil {
		action = "创建借用 " + a.at.s
	} else if a.write {
		action = "修改 " + a.at.s
	}
	a.at.unsafe("%s 与 %s 的%s借用 %s 冲突（借用于 %d:%d，仍在 %d:%d 使用）",
		action, l.owner, mode, l.name.s, l.name.line, l.name.column, use.line, use.column)
	return false
}
