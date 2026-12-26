package builtinjit

// 只合并无分支、无外部副作用的数值指令。整数运算仍须检查溢出。
// Fuse branch-free numeric operations without external effects. Keep integer overflow checks.
func (i instruction) scriptNumeric() bool {
	if i.dst.kind == boolean || i.x.kind == boolean {
		return false
	}
	switch i.op {
	case "literal", "move", "+", "-", "*", "&", "|", "^", "sqrt", "neg", "abs":
		return true
	case "/":
		return i.x.kind == real
	}
	return false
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
		if v.op == "jump" && v.target > test && v.target < end {
			incoming--
		}
	}
	if incoming != 0 {
		return false
	}
	path := make([]instruction, 0, end-test)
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
	t := numericLoop{slots: maxLoopLocals, cost: end - pc, checked: true, body: make([]instruction, 0, len(path))}
	if !t.renameScript(path, first) {
		return false
	}
	start, events := len(a.code), len(a.events)
	if t.emit(a, frame) {
		return true
	}
	a.code, a.events = a.code[:start], a.events[:events]
	return false
}

// 脚本槽按声明顺序分配。条件表达式之前的槽可能在循环外可见，须在退出和
// 暂停时写回。循环体内的临时槽只在一次迭代内生效。
// Slots allocated before the condition may remain visible after the loop.
// Remap these to frame inputs and keep body temporaries private to each iteration.
func (t *numericLoop) renameScript(path []instruction, limit int) bool {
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
	t.cond = current[path[len(path)-1].dst.slot]
	return true
}
