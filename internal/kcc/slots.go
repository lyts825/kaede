package kcc

func (op opcode) hasX() bool   { return op != opConst && op != opJmp }
func (op opcode) hasY() bool   { return op >= opAdd && op <= opSelect }
func (op opcode) hasDst() bool { return op <= opSelect }

// operands lists the slots in read-before-write order. Jump targets and
// immediates share no namespace with stack slots.
func (i *inst) operands() (slots [4]*int) {
	if i.op.hasX() {
		slots[0] = &i.x
	}
	if i.op.hasY() {
		slots[1] = &i.y
	}
	if i.op == opSelect {
		slots[2] = &i.to
	}
	if i.op.hasDst() {
		slots[3] = &i.dst
	}
	return slots
}

// Use a fresh stack buffer for short functions. Larger inputs use an
// exactly sized allocation and retain the same source and frame limits.
func localSlice[T any](n int, local []T) []T {
	if n <= len(local) {
		return local[:n:n]
	}
	return make([]T, n)
}

// reuseSlots keeps parameters and values crossing a basic block boundary in
// dedicated slots. Values confined to one block are dead after their last use,
// even if a loop later re-enters the block. This bounds scratch space for long
// straight-line expressions without relying on instruction order across jumps.
func reuseSlots(f *function) {
	leaders := blockStarts(f.code, make([]bool, 65))
	type lifetime struct {
		block, last, physical int
		kind                  kind
	}
	life := localSlice(len(f.slots), make([]lifetime, 64))
	block := 1
	for pc := range f.code {
		if leaders[pc] {
			block++
		}
		mark := func(s int) {
			l := &life[s]
			if l.block == 0 {
				l.block = block
			} else if l.block != block {
				l.block = -1
			}
			l.last = pc
		}
		i := &f.code[pc]
		if i.op.hasX() {
			mark(i.x)
		}
		if i.op.hasY() {
			mark(i.y)
		}
		if i.op == opSelect {
			mark(i.to)
		}
		if i.op.hasDst() {
			mark(i.dst)
		}
	}
	// Compact in place. The original type is needed until the last use.
	frame := f.slots[:0]
	for s, k := range f.slots {
		l := &life[s]
		l.kind, l.physical = k, -1
		if s < f.params || l.block < 0 {
			l.physical = len(frame)
			l.block = -1
			frame = append(frame, k)
		}
	}
	var free [4][]int
	var pool [4][8]int
	for k := range free {
		free[k] = pool[k][:0]
	}
	for pc := range f.code {
		// Free only after visiting all operands, including repeated reads (x*x).
		var release [4]int
		n := 0
		i := &f.code[pc]
		for _, s := range i.operands() {
			if s == nil {
				continue
			}
			l := &life[*s]
			k := l.kind
			if l.physical < 0 {
				// Two-address arithmetic can take ownership of its dying
				// left operand. Both reads have already been assigned.
				if s == &i.dst && n > 0 && release[0] == i.x && frame[i.x] == k &&
					(i.op >= opAdd && i.op <= opMul || i.op >= opAnd && i.op <= opXor) {
					l.physical = i.x
					n--
					release[0] = release[n]
				} else if size := len(free[k]); size > 0 {
					l.physical = free[k][size-1]
					free[k] = free[k][:size-1]
				} else {
					l.physical = len(frame)
					frame = append(frame, k)
				}
			}
			if l.block > 0 && l.last == pc {
				release[n] = l.physical
				n++
				l.last = -1
			}
			*s = l.physical
		}
		for _, s := range release[:n] {
			k := frame[s]
			free[k] = append(free[k], s)
		}
	}
	f.slots = frame
}

func blockStarts(code []inst, local []bool) []bool {
	leaders := localSlice(len(code)+1, local)
	for pc := range code {
		i := &code[pc]
		if i.op >= opJmp && i.op <= opJnz {
			leaders[i.to] = true
		}
		if i.op >= opJmp {
			leaders[pc+1] = true
		}
	}
	return leaders
}
