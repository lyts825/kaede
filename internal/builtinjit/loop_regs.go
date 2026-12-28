package builtinjit

import "math/bits"

// 单回边循环的值只有一个定义，最后一次使用后就能复用寄存器。
// 整数只用 AX、DX、R9 至 R11，浮点只用 XMM0 至 XMM4。CX 和 XMM5 用于暂存，
// DI 始终指向独立帧，R8D 用于取消检查或记录块内偏移。
// Loop temporaries have one definition. Recycle registers after the last use.
// Keep CX and XMM5 as scratch, DI for the frame and R8D for polling or block offsets.
type loopRegs struct {
	gp, fp uint16
}

func (r *loopRegs) pool(k kind) *uint16 {
	if k == real {
		return &r.fp
	}
	return &r.gp
}

// 非负值是寄存器号，负值是固定帧槽号的按位取反。地址只能由编译器给出。
// A nonnegative location is a register. Its negative counterpart names a fixed frame slot.
type location int

func slotAt(n int) location { return ^location(n) }

func (r *loopRegs) take(k kind) location {
	p := r.pool(k)
	if *p == 0 {
		return -1
	}
	n := bits.TrailingZeros16(*p)
	*p &^= 1 << n
	return location(n)
}

type liveValue struct {
	loc     location
	literal bool
	last    int // 从 1 开始，0 代表不使用。One-based position, zero if unused.
}

// 数值循环把帧槽与单赋值序号分开。每次迭代先读输入，再并行写回输出。
// A numeric loop maps frame slots to single-assignment values. Outputs commit in parallel.
type numericLoop struct {
	inputs      []value
	outputs     [maxLoopLocals]value
	body        []instruction
	cond        value
	slots, cost int
	checked     bool
	safeStep    int // 已由入口条件限定的计数器更新。Counter update bounded by the entry guard.
	stream      *arrayStream
	repeat      *floatRepeat
}

// Wasm 的末尾是显式的回边赋值、条件和跳转。这里只给纯计算部分分配寄存器。
// Separate Wasm's explicit latch copies and branches before allocating registers.
func (l *WasmLoop) numeric() numericLoop {
	code := l.code[:len(l.code)-2]
	t := numericLoop{stream: l.stream, cond: l.code[len(code)].x, slots: l.slots, cost: len(l.code)}
	for j, typ := range l.types {
		v := value{j, scalarKind(typ)}
		t.inputs = append(t.inputs, v)
		t.outputs[j] = v
	}
	for len(code) > 0 && code[len(code)-1].dst.slot < maxLoopLocals {
		m := code[len(code)-1]
		t.outputs[m.dst.slot] = m.x
		code = code[:len(code)-1]
	}
	t.body = code
	if l.stream == nil {
		t.repeat = l.planRepeat(&t)
	}
	return t
}

func (l *WasmLoop) registerLoop() *image {
	t := l.numeric()
	a := &image{code: make([]byte, 0, 64+len(t.body)*6)}
	if !t.emit(a, l.frame) {
		return nil
	}
	a.emit(0x31, 0xc0, 0xc3) // xor eax,eax; ret
	return a
}

// 寄存器不足或操作不受支持时，调用方丢弃未发布的代码并沿用通用生成器。
// On pressure or unsupported operations, discard the unpublished code and use the slot emitter.
func (t *numericLoop) emit(a *image, frame []uint64) bool {
	return t.emitLoop(a, frame, t.repeat)
}

// Only a Wasm repeat plan can outlive emission. Pass it separately so
// temporary script instructions and inputs need not escape with it.
func (t *numericLoop) emitLoop(a *image, frame []uint64, repeat *floatRepeat) bool {
	code, cond, out := t.body, t.cond, &t.outputs
	var short [24]liveValue
	live := short[:]
	if t.slots > len(short) {
		live = make([]liveValue, t.slots)
	}
	live = live[:t.slots]
	use := func(v value, pos int) {
		if v.kind != invalid && live[v.slot].last == 0 {
			live[v.slot].last = pos
		}
	}
	for j := range t.inputs {
		use(out[j], len(code)+2)
	}
	if t.stream == nil {
		use(cond, len(code)+1)
	} else if limit := t.stream.limit; limit >= maxLoopLocals {
		// 分块器读取常量边界，即使比较指令已消除，仍须初始化该槽。
		// A literal bound must be initialized even when its comparison is dead.
		use(value{limit, integer}, len(code)+1)
	}
	lastWideDivide := -1
	free := loopRegs{gp: 1<<0 | 1<<2 | 1<<9 | 1<<10 | 1<<11, fp: 0x1f}
	for i := len(code) - 1; i >= 0; i-- {
		v := code[i]
		if live[v.dst.slot].last != 0 || v.dst.kind == invalid {
			if v.dividesConstant() && v.divisionPlan().WideMultiply() {
				// MUL/IMUL writes DX:AX even when its result goes to another register.
				if lastWideDivide < 0 {
					lastWideDivide = i
					free.gp &^= 1<<0 | 1<<2
				}
			}
			use(v.x, i+1)
			use(v.y, i+1)
			if v.op == "select" || v.when != 0 {
				use(value{v.target, integer}, i+1)
			}
		}
	}

	entry := len(a.code)
	a.entry()
	var squareExit int
	if p := t.planSquare(); p != nil {
		squareExit = p.emit(a)
	}
	if t.stream != nil {
		// 块长由 Go 计算。进入循环前独立限制在 [1, block]，上限为步长的整数倍。
		// Check the dynamic length once against the stride-aligned static limit.
		a.emit(0x8b, 0x8f) // mov ecx,[rdi+size]
		a.imm(t.slots * 8)
		a.emit(0xff, 0xc9, 0x81, 0xf9) // dec ecx, cmp ecx,block
		a.imm(int(t.stream.block))
		a.emit(0x72, 6, 0xb8, 1, 0, 0, 0, 0xc3) // jb ready, otherwise return failure
		a.emit(0x45, 0x31, 0xc0)                // xor r8d,r8d
		if t.stream.output < 0 {
			t.reducePrefix(a, live)
		} else {
			t.mapPrefix(a, live)
		}
	}
	var home [maxLoopLocals]location
	for j, in := range t.inputs {
		k := in.kind
		// 只读输入可直接作为内存操作数。Wasm 的局部值和临时值都有独占帧槽。
		// Read invariants as memory operands. Wasm also owns a distinct slot for every temporary.
		r := slotAt(in.slot)
		if out[j].slot != j {
			if reg := free.take(k); reg >= 0 {
				r = reg
			} else if t.checked {
				return false
			}
		}
		home[j], live[j].loc = r, r
		if r >= 0 && live[j].last != 0 {
			a.regMove(k, r, slotAt(in.slot))
		}
	}
	for j, in := range t.inputs {
		if home[j] >= 0 && live[j].last == 0 {
			*free.pool(in.kind) |= 1 << home[j]
		}
	}
	start := len(a.code)
	// 末条比较可直接分支，不必先将标志物化为 i32 再测试。
	// Branch on the final comparison flags without materializing and retesting an i32.
	var exit, selectCC byte
	for i, ins := range code {
		if ins.dst.kind == invalid {
			src := live[ins.y.slot]
			if t.stream == nil || !a.arrayStore(ins, src.loc, (t.slots+1)*8) {
				return false
			}
			if src.last == i+1 && src.loc >= 0 {
				*free.pool(ins.y.kind) |= 1 << src.loc
			}
			continue
		}
		v := &live[ins.dst.slot]
		if v.last == 0 {
			if t.needsGuard(ins) {
				return false // 不可删除可能溢出的操作。Keep possible overflow traps.
			}
			continue
		}
		if ins.op == "scriptConst" {
			v.loc, v.literal = slotAt(ins.x.slot), true
			continue
		}
		if ins.op == "literal" {
			frame[ins.dst.slot] = ins.bits
			v.loc, v.literal = slotAt(ins.dst.slot), true
			continue
		}
		x, y := live[ins.x.slot], live[ins.y.slot]
		// Keep literal integer conversions in the frame. In particular,
		// a Wasm shift by a widened i32 constant can use an immediate.
		if !t.checked && x.literal && x.loc == slotAt(ins.x.slot) && ins.x.kind == integer && ins.dst.kind == wide && (ins.op == "move" || ins.op == "extend_u") {
			n := uint64(uint32(frame[ins.x.slot]))
			if ins.op == "move" {
				n = uint64(int32(n))
			}
			frame[ins.dst.slot] = n
			v.loc, v.literal = slotAt(ins.dst.slot), true
			continue
		}
		// AX and DX may hold this result and all subsequent temporaries.
		// The latch copies outputs to their original homes before reentry.
		if i == lastWideDivide {
			free.gp |= 1<<0 | 1<<2
		}
		pos := i + 1
		// A wrapping i32 result only consumes the low half. Conversely,
		// i32 arithmetic already cleared the high half for a following extend_u.
		if !t.checked && x.loc >= 0 {
			if ins.op == "move" && ins.x.kind == wide && ins.dst.kind == integer && x.last == pos {
				v.loc = x.loc
				continue
			}
			if ins.op == "extend_u" && (x.last == pos || x.last > v.last) && t.zeroHigh(ins.x) {
				// If the original outlives this view, keep the register
				// protected until the original's last use.
				v.loc, v.last = x.loc, max(v.last, x.last)
				continue
			}
		}
		// Forward flags only to the immediately following select, and only
		// when neither arm nor a later instruction needs the predicate value.
		if !t.checked && ins.dst.kind == integer && v.last == pos+1 && pos < len(code) {
			next := code[pos]
			if next.op == "select" && next.target == ins.dst.slot && next.x != ins.dst && next.y != ins.dst {
				if cc := a.selectCompare(ins, x, y, frame); cc != 0 {
					selectCC = cc
					v.loc = slotAt(ins.dst.slot)
					if x.last == pos && x.loc >= 0 {
						free.gp |= 1 << x.loc
					}
					if ins.y.kind != invalid && y.last == pos && y.loc >= 0 {
						free.gp |= 1 << y.loc
					}
					continue
				}
			}
		}
		// Copy the input while the intermediate is being computed, keeping
		// that MOV off the dependency chain when both operands survive.
		if !t.checked && ins.y.slot < len(t.inputs) && ins.x.slot >= len(t.inputs) &&
			y.loc >= 0 && x.last > pos && y.last > pos && (ins.op == "^" || ins.op == "&" || ins.op == "|") {
			x, y = y, x
			ins.x, ins.y = ins.y, ins.x
		}
		// A newly freed AX or DX is a poor destination if the left
		// operand already occupies the accumulator's home.
		inPlace := lastWideDivide >= 0 && ins.x.slot < len(t.inputs) && out[ins.x.slot] == ins.dst
		if ins.when == 0 && ins.x.kind != real && y.loc >= 0 && y.last == pos && (x.last != pos || x.loc < 0 || y.loc < x.loc && !inPlace) {
			switch ins.op {
			case "select":
				if selectCC == 0 {
					break
				}
				selectCC ^= 1
				fallthrough
			case "+", "*", "&", "|", "^":
				x, y = y, x
				ins.x, ins.y = ins.y, ins.x
			}
		}
		last := t.stream == nil && pos == len(code) && ins.dst == cond
		if last && v.last == len(code)+1 {
			if cc := a.regCompare(ins, x.loc, y.loc); cc != 0 {
				exit = (cc - 0x20) ^ 1 // 反转 SETcc 对应的短跳转。Invert the matching short Jcc.
				break
			}
		}
		k := ins.dst.kind
		// An output's home may already be free. Compute into it to avoid
		// a copy or a register cycle at the latch.
		v.loc = -1
		if !t.checked && k != real && v.last == len(code)+2 {
			for j := range t.inputs {
				if dst := home[j]; out[j] == ins.dst && dst >= 0 && free.gp&(1<<dst) != 0 {
					v.loc = dst
					free.gp &^= 1 << dst
					break
				}
			}
		}
		if v.loc < 0 && ins.x.kind != invalid && x.loc >= 0 && x.last == pos && free.pool(ins.x.kind) == free.pool(k) {
			v.loc = x.loc
		} else if v.loc < 0 {
			v.loc = free.take(k)
		}
		if v.loc < 0 {
			if x.loc >= 9 && x.loc <= 11 && t.keepQuotient(i, lastWideDivide, live) {
				a.divideConstant(ins, 0, x.loc)
				a.regMove(wide, 1, 0)
				// CX is borrowed. Never recycle it into the allocation pool.
				v.loc, v.last = 1, 0
				continue
			}
			if t.checked {
				return false
			}
			v.loc = slotAt(ins.dst.slot)
		}
		left := x.loc
		var skip int
		if ins.when != 0 {
			// 假路径只复制旧值，不能触发算术异常。MOV 不修改条件码。
			// The untaken arm only copies the old value. MOV preserves the predicate flags.
			a.regTest(integer, live[ins.target].loc)
			a.regMove(k, v.loc, x.loc)
			left = v.loc
			branch := byte(0x74)
			if ins.when < 0 {
				branch = 0x75
			}
			skip = a.skip(branch)
		}
		if selectCC != 0 {
			a.regSelectCC(k, v.loc, x.loc, y.loc, selectCC)
			selectCC = 0
		} else if ins.op == "select" {
			a.regSelect(k, v.loc, x.loc, y.loc, live[ins.target].loc)
		} else if ins.x.kind == invalid {
			if t.stream == nil || !a.arrayLoad(ins, v.loc, (t.slots+1)*8) {
				return false
			}
		} else if !t.checked && !last && ins.op == "+" && k != real && v.loc >= 0 && x.loc >= 0 && v.loc != x.loc &&
			(y.loc >= 0 || y.literal && int64(int32(frame[^y.loc])) == int64(frame[^y.loc])) {
			a.regAdd(k, v.loc, x.loc, y.loc, frame)
		} else if !a.loopCompute(ins, v.loc, left, y.loc, y.literal, frame) {
			return false
		}
		if t.needsGuard(ins) {
			a.guard(0x71, ins.at, "signed integer overflow")
		}
		if skip != 0 {
			a.bind(skip)
		}
		if last && ins.when == 0 && ins.x.kind != real && (ins.op == "+" || ins.op == "-" || ins.op == "&" || ins.op == "|" || ins.op == "^") {
			exit = 0x74 // 上条运算已经设置 ZF。ZF already reflects the result.
		}
		release := func(arg value, src liveValue) {
			if arg.kind != invalid && src.last == pos && src.loc >= 0 && (src.loc != v.loc || free.pool(arg.kind) != free.pool(k)) {
				*free.pool(arg.kind) |= 1 << src.loc
			}
		}
		release(ins.x, x)
		release(ins.y, y)
		if ins.op == "select" || ins.when != 0 {
			release(value{ins.target, integer}, live[ins.target])
		}
	}
	if exit == 0 && t.stream == nil {
		a.regTest(cond.kind, live[cond.slot].loc)
		exit = 0x74
	}
	// 并行赋值只发出 MOV，保持上面的条件码。退出或让出预算时才保存局部值。
	// Parallel copies use only MOV and preserve the flags. Flush locals on exit or poll.
	var moves [maxLoopLocals]regCopy
	n := 0
	for j, in := range t.inputs {
		src := live[out[j].slot].loc
		if src == home[j] {
			continue
		}
		if home[j] < 0 {
			// Wasm 规划阶段已把所有局部别名快照到临时值，写回不会覆盖其他来源。
			// Wasm's latch snapshots every local alias before any destination is updated.
			if src < 0 {
				r := scratchReg(in.kind)
				a.regMove(in.kind, r, src)
				src = r
			}
			a.regStore(in.kind, src, home[j])
		} else {
			moves[n] = regCopy{in.kind, home[j], src}
			n++
		}
	}
	a.parallelCopies(moves[:n])
	if r := t.stream; r != nil {
		// 已证明迭代次数，块内仅按私有偏移判断回跳。
		// The exact trip count is known. Only the private byte offset controls the latch.
		a.emit(0x41, 0x81, 0xc0) // add r8d,stride
		a.imm(int(r.stride))
		a.emit(0x44, 0x3b, 0x87) // cmp r8d,[rdi+size]
		a.imm(t.slots * 8)
		a.backEdge(0x72, start) // jb
	} else {
		done := a.skip(exit)
		if t.cost <= 127 {
			a.emit(0x41, 0x83, 0xe8, byte(t.cost))
		} else {
			a.emit(0x41, 0x81, 0xe8) // sub r8d,cost
			a.imm(t.cost)
		}
		a.backEdge(0x77, start) // ja
		a.emit(0xb9)            // mov ecx,poll
		a.imm(len(a.events) + 1)
		save := a.skip(0xeb)
		a.bind(done)
		a.emit(0x31, 0xc9)
		a.bind(save)
	}
	for j, in := range t.inputs {
		if home[j] < 0 || out[j].slot == j {
			continue
		}
		if t.checked && in.kind == integer {
			// 恢复脚本的符号扩展槽。Restore sign-extended script slots.
			a.regOp(wide, home[j], home[j], 0x63)
		}
		a.regStore(in.kind, home[j], slotAt(in.slot))
	}
	if t.stream != nil {
		return true
	}
	a.emit(0x85, 0xc9, 0x74, 3, 0x89, 0xc8, 0xc3) // test ecx,ecx; jz continue; mov eax,ecx; ret
	a.events = append(a.events, event{op: "poll", resume: entry, repeat: repeat})
	if squareExit != 0 {
		a.bindNear(squareExit)
	}
	return true
}

// Incoming i32 registers are loaded with MOV r32. On the back edge a
// local may stay in place, so require a 32-bit writer on every iteration.
func (t *numericLoop) zeroHigh(v value) bool {
	if v.slot < len(t.inputs) {
		v = t.outputs[v.slot]
	}
	if i := v.slot - (t.slots - len(t.body)); i >= 0 && i < len(t.body) && t.body[i].dst == v {
		switch t.body[i].op {
		case "+", "-", "*", "&", "|", "^":
			return true
		}
	}
	return false
}

func scratchReg(k kind) location {
	if k == real {
		return 5
	}
	return 1
}

func (t *numericLoop) needsGuard(i instruction) bool {
	return t.checked && !i.wrap && i.dst.slot != t.safeStep && i.x.kind != real && (i.op == "+" || i.op == "-" || i.op == "*" || i.op == "neg" || i.op == "abs")
}

type regCopy struct {
	k        kind
	dst, src location
}

// 先覆盖不再作为源的寄存器。成环时用保留的 CX 或 XMM5 暂存旧值。
// Overwrite only registers no longer used as sources. Break cycles with
// the reserved scratch register. A source can be wider than its replacement.
func (a *image) parallelCopies(moves []regCopy) {
	for len(moves) > 0 {
		pick := -1
		for i, m := range moves {
			needed := false
			for _, n := range moves {
				if (m.k == real) == (n.k == real) && m.dst == n.src {
					needed = true
					break
				}
			}
			if !needed {
				pick = i
				break
			}
		}
		if pick < 0 {
			m := moves[0]
			tmp, k := scratchReg(m.k), m.k
			if k != real {
				k = wide
			}
			a.regMove(k, tmp, m.dst)
			for j, n := range moves {
				if (m.k == real) == (n.k == real) && n.src == m.dst {
					moves[j].src = tmp
				}
			}
			continue
		}
		m := moves[pick]
		a.regMove(m.k, m.dst, m.src)
		moves[pick] = moves[len(moves)-1]
		moves = moves[:len(moves)-1]
	}
}
