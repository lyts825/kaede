package builtinjit

import "math"

// 只合并无分支、无外部副作用的数值指令。整数运算仍须检查溢出。
// Fuse branch-free numeric operations without external effects. Keep integer overflow checks.
func (i instruction) scriptNumeric() bool {
	if i.dst.kind == boolean || i.x.kind == boolean {
		return false
	}
	switch i.op {
	case "literal", "move", "+", "-", "*", "&", "|", "^", "sqrt", "neg", "abs",
		"divConst", "remConst", "udivConst", "uremConst", "extend_u", "shl", "shr_s", "shr_u":
		return true
	case "/":
		return i.x.kind == real
	}
	return false
}

// 合并简单条件更新。分支内可提前执行的只有字面量和临时类型转换。
// 加减乘和对应的溢出检查都由原来的条件控制。
// Only literals and temporary conversions may be speculated. Keep each update
// and its overflow trap under the original branch condition.
func conditionalUpdate(path []instruction, arm []instruction, cond value, when int8) ([]instruction, bool) {
	if len(arm) < 2 || len(arm) > 8 {
		return nil, false
	}
	update, store := arm[len(arm)-2], arm[len(arm)-1]
	if store.op != "move" || store.x != update.dst || store.dst != update.x || store.dst.kind != update.dst.kind || store.dst.slot >= cond.slot {
		return nil, false
	}
	switch update.op {
	case "+", "-", "*", "^", "&", "|":
	default:
		return nil, false
	}
	if store.dst.kind != integer && store.dst.kind != wide && store.dst.kind != real {
		return nil, false
	}
	for _, i := range arm[:len(arm)-2] {
		if i.dst.slot <= cond.slot || i.op != "literal" && i.op != "move" || !i.scriptNumeric() {
			return nil, false
		}
		path = append(path, i)
	}
	update.target, update.when = cond.slot, when
	return append(path, update, store), true
}

// 只接受两个分支在同一条指令前合流的 if，内部不能再跳转。
// Require a simple if with a single join and no further branches in either arm.
func scriptIf(path, code []instruction, pc, end int) ([]instruction, int, bool) {
	cmp, branch := code[pc], code[pc+1]
	if cmp.dst.kind != boolean || integerCC[cmp.op] == 0 || branch.op != "zero" || branch.loopGuard || branch.x != cmp.dst || branch.target <= pc+2 || branch.target >= end {
		return nil, 0, false
	}
	thenEnd, join := branch.target, branch.target
	if jump := code[thenEnd-1]; jump.op == "jump" {
		if jump.target <= thenEnd || jump.target >= end {
			return nil, 0, false
		}
		thenEnd--
		join = jump.target
	}
	path = append(path, cmp)
	path, ok := conditionalUpdate(path, code[pc+2:thenEnd], cmp.dst, 1)
	if ok && join != branch.target {
		path, ok = conditionalUpdate(path, code[branch.target:join], cmp.dst, -1)
	}
	return path, join, ok
}

// parseLoop 把 for 的增量放在条件和循环体之间。沿实际跳转顺序收集一条无分支的
// 循环路径，保留原有入口判断，因此零次迭代不会执行循环体。
// Follow parseLoop's jumps (including the for update) to form one linear body.
// The original entry test remains in place, including for zero-trip loops.
func (a *image) scriptLoop(code []instruction, targets []int, test int, frame []uint64) bool {
	end := code[test].target
	if test == 0 || code[test].x.kind != boolean || end <= test+1 || end-test > 128 || code[end-1].op != "jump" {
		return false
	}
	cmp := code[test-1]
	truth := cmp.op == "move" && (cmp.x.kind == integer || cmp.x.kind == wide)
	if cmp.dst != code[test].x || !truth && integerCC[cmp.op] == 0 {
		return false
	}
	// 外部跳转不得进入待替换的内部区间。
	// No external branch may enter the replaced region.
	incoming := 0
	for i := test + 1; i < end; i++ {
		incoming += targets[i]
		v := code[i]
		if (v.op == "jump" || v.op == "zero") && v.target > test && v.target < end {
			incoming--
		}
	}
	if incoming != 0 {
		return false
	}
	path := make([]instruction, 0, end-test+2)
	pc := test + 1
	for steps := 0; pc > test; steps++ {
		if pc >= end || steps >= end-test {
			return false
		}
		ins := code[pc]
		if ins.op == "jump" {
			pc = ins.target
			continue
		}
		if pc+1 < end && ins.dst.kind == boolean {
			var ok bool
			path, pc, ok = scriptIf(path, code, pc, end)
			if !ok {
				return false
			}
			continue
		}
		if !ins.scriptNumeric() {
			return false
		}
		path = append(path, ins)
		pc++
	}
	// 条件表达式的临时值按顺序分配，覆盖范围必须恰好止于本次测试。
	// 每轮重新计算条件，包括变化的边界和可能溢出的算术。
	// The condition must define consecutive temporaries ending in this test.
	// Re-evaluate changing bounds and checked arithmetic at every latch.
	if pc >= test || test-pc > 16 {
		return false
	}
	first := cmp.dst.slot - (test - 1 - pc)
	for k, ins := range code[pc : test-1] {
		if !ins.scriptNumeric() || ins.dst.slot != first+k {
			return false
		}
		path = append(path, ins)
	}
	path = append(path, cmp)
	t := numericLoop{slots: maxLoopLocals, cost: end - pc, checked: true}
	if !t.renameScript(path, first) {
		return false
	}
	t.proveUnitStep(cmp, code[pc:test-1])
	start, events := len(a.code), len(a.events)
	var skip int
	if s, ok := t.series(code[:pc]); ok {
		skip = s.emit(a)
	}
	if t.emit(a, frame) {
		if skip != 0 {
			a.bindNear(skip)
		}
		return true
	}
	a.code, a.events = a.code[:start], a.events[:events]
	return false
}

// 对 i < limit 循环，执行循环体时 i 必小于所在位宽的最大值。
// 非严格比较还要验证常量边界。只认原计数器自身的单步更新，其他算术保留检查。
// In i < limit the guarded i cannot be maximal. For inclusive tests also
// check the literal bound. Only i's own unit step is covered by this proof.
func (t *numericLoop) proveUnitStep(test instruction, prefix []instruction) {
	if test.x.kind != integer && test.x.kind != wide || test.x.kind != test.y.kind {
		return
	}
	op := "+"
	switch test.op {
	case "<", "<=":
	case ">", ">=":
		op = "-"
	default:
		return
	}
	if test.op == "<=" || test.op == ">=" {
		if len(prefix) != 1 || prefix[0].op != "literal" || prefix[0].dst != test.y {
			return
		}
		bound := int64(prefix[0].bits)
		lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
		if test.x.kind == integer {
			lo, hi = math.MinInt32, math.MaxInt32
		}
		if op == "+" && bound >= hi || op == "-" && bound <= lo {
			return
		}
	}
	for j, in := range t.inputs {
		next := t.outputs[j]
		if in != test.x || next.slot < maxLoopLocals {
			continue
		}
		inc := t.body[next.slot-maxLoopLocals]
		if inc.when != 0 || inc.op != op || inc.x.slot != j || inc.y.slot < maxLoopLocals {
			return
		}
		step := t.body[inc.y.slot-maxLoopLocals]
		if step.op == "scriptConst" && step.bits == 1 {
			t.safeStep = next.slot
		}
		return
	}
}

// 脚本槽按声明顺序分配。条件表达式之前的槽可能在循环外可见，须在退出和
// 暂停时写回。循环体内的临时槽只在一次迭代内生效。
// Slots allocated before the condition may remain visible after the loop.
// Remap these to frame inputs and keep body temporaries private to each iteration.
func (t *numericLoop) renameScript(path []instruction, limit int) bool {
	// Each input emits at most one instruction. Compact this private
	// path in place, saving the original condition before overwriting it.
	condition := path[len(path)-1].dst.slot
	t.body = path[:0]
	current := make(map[int]value, len(path))
	input := func(x value) (value, bool) {
		if x.kind == invalid {
			return value{}, true
		}
		if v, ok := current[x.slot]; ok {
			return v, v.kind == x.kind
		}
		if x.slot >= limit || len(t.inputs) >= maxLoopLocals {
			return value{}, false
		}
		v := value{len(t.inputs), x.kind}
		t.inputs = append(t.inputs, x)
		current[x.slot] = v
		return v, true
	}
	for _, ins := range path {
		dst := ins.dst
		if ins.op == "literal" {
			ins.op = "scriptConst"
			ins.x = value{slot: dst.slot} // 已在帧内初始化。Already initialized in the frame.
		} else {
			if ins.when != 0 {
				cond, ok := current[ins.target]
				if !ok || cond.kind != boolean {
					return false
				}
				ins.target = cond.slot
			}
			var ok bool
			if ins.x, ok = input(ins.x); !ok {
				return false
			}
			if ins.y, ok = input(ins.y); !ok {
				return false
			}
			if dst.slot < limit {
				if _, ok := input(dst); !ok {
					return false
				}
			}
			// 已符号扩展的整数常量可直接作为宽立即数，常见于 long long 的 ++ 和 --。
			// Reuse a sign-extended int literal directly, e.g. the unit step of a long long counter.
			if ins.op == "move" && ins.x.kind == integer && dst.kind == wide && ins.x.slot >= maxLoopLocals {
				lit := t.body[ins.x.slot-maxLoopLocals]
				if lit.op == "scriptConst" && int64(int32(lit.bits)) == int64(lit.bits) {
					current[dst.slot] = value{ins.x.slot, wide}
					continue
				}
			}
			// 末尾的整数真值判断直接测试原位宽，避免先转换为布尔值。
			// The terminal truth test can use the original integer width directly.
			if ins.op == "move" && (ins.x.kind == dst.kind || dst.kind == boolean) {
				current[dst.slot] = ins.x
				continue
			}
		}
		ins.dst.slot = t.slots
		t.slots++
		t.body = append(t.body, ins)
		current[dst.slot] = ins.dst
	}
	for i, v := range t.inputs {
		t.outputs[i] = current[v.slot]
	}
	t.cond = current[condition]
	return true
}
