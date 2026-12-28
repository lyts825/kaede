package builtinjit

import "kaede/internal/kcc/jitir"

// Integer slots retain the script ABI: sign-extended 32-bit values or
// 64-bit bits. Signedness affects operations and widening, not slot size.
func scriptType(k jitir.Type) kind {
	if k == jitir.I32 || k == jitir.U32 {
		return integer
	}
	return wide
}

func unsignedType(k jitir.Type) bool { return k == jitir.U32 || k == jitir.U64 }

func declaredKind(k jitir.Type) kind {
	if k == jitir.U32 {
		return unsignedInt
	}
	if k == jitir.U64 {
		return unsignedWide
	}
	return scriptType(k)
}

// Reserve slots in declaration order. The register and series optimizers
// rely on this order to distinguish loop inputs from private temporaries.
// Relocate only KCC branches: inlined functions already have local labels.
func (c *compiler) lowerChecked(b *jitir.Body, block bool) {
	at := c.here().position
	n := b.Len()
	if b.Slots > maxSlots || b.Params > b.Slots || n > maxOps {
		at.fail("KCC function exceeds the built-in JIT compilation limit")
	}
	base := 0
	if b.Name == "main" {
		// Reserve the usual zero-initialized status slot before all locals.
		c.result = c.allocate(integer)
		base = 1
	}
	if base+b.Slots > maxSlots {
		at.fail("variables and temporaries exceed the limit of %d", maxSlots)
	}
	c.slots = base + b.Slots
	// Fetch the KCC type once when an operation also needs signedness.
	typedSlot := func(n int) (value, jitir.Type) {
		k := b.Type(n)
		return value{n + base, scriptType(k)}, k
	}
	slot := func(n int) value {
		v, _ := typedSlot(n)
		return v
	}
	if !block && b.Name != "main" {
		c.result = c.allocate(scriptType(b.Result))
		if b.Params > cap(c.params) {
			c.params = make([]value, 0, b.Params)
		}
		for j := 0; j < b.Params; j++ {
			c.params = append(c.params, slot(j))
		}
	}

	// A final return of zero in main doesn't emit another instruction.
	// These are capacity hints only. All emissions still check maxOps.
	if len(c.code) == 0 && (cap(c.code) < n-1 || c.functions.count() != 0) {
		c.reserveChecked(b, n)
	}
	// Both the KCC labels and relocated PCs are bounded by maxOps.
	var local [48]int32
	labels := local[:]
	if n >= len(local) {
		labels = make([]int32, n+1)
	}
	labels = labels[:n+1]
	var jumps [8]int32
	branches := jumps[:0]
	for pc := 0; pc < n; pc++ {
		labels[pc] = int32(len(c.code))
		v := b.Instruction(pc)
		pos := sourcePosition(v.Line, v.Column)
		if pos.line == 0 {
			pos = at
		}
		i := instruction{op: v.Op, at: pos}
		switch v.Op {
		case "call":
			c.lowerCall(pos, &v, typedSlot)
			continue
		case "echoBool":
			i.op, i.x = "echo", value{v.X, boolean}
		case "alloc", "tryAlloc", "resize":
			c.native = true
			i.dst, i.x = slot(v.Dst), slot(v.X)
			if v.Op == "resize" {
				i.y = slot(v.Y)
			}
		case "dispose":
			i.x = slot(v.X)
		case "readIndex", "writeIndex":
			i.dst, i.x, i.y, i.bits = slot(v.Dst), slot(v.X), slot(v.Y), v.Bits
			i.heapProven, i.fixedIndex = v.HeapProven, v.FixedIndex
		case "print", "echo", "endl":
			i.text = v.Text
			if v.X >= 0 {
				x, k := typedSlot(v.X)
				i.x, i.wrap = x, unsignedType(k)
			}
		case "return":
			x := slot(v.X)
			if n, literal := c.integerLiteral(x); b.Name != "main" || !literal || n != 0 {
				c.assign(pos, c.result, x)
			}
			if pc+1 == n {
				continue
			}
			i.op, i.target = "jump", n
			branches = append(branches, int32(len(c.code)))
		case "jump", "zero", "nonzero":
			i.target, i.loopGuard = v.To, v.Bits != 0
			if i.target <= pc || i.loopGuard {
				c.native = true
			}
			if v.Op != "jump" {
				i.x = slot(v.X)
				if n := len(c.code); n > 0 && c.code[n-1].dst == i.x && integerCC[c.code[n-1].op] != 0 {
					// A fresh comparison feeds this branch directly.
					c.code[n-1].dst.kind = boolean
					i.x.kind = boolean
				} else if i.loopGuard {
					i.x = c.convert(pos, i.x, boolean)
				}
			}
			branches = append(branches, int32(len(c.code)))
		case "literal":
			i.dst, i.bits = slot(v.Dst), v.Bits
			if i.dst.kind == integer {
				i.bits = uint64(int32(v.Bits))
			}
		case "move":
			x, k := typedSlot(v.X)
			i.dst, i.x = slot(v.Dst), x
			if k == jitir.U32 && i.dst.kind == wide {
				i.op = "extend_u"
			}
		case "neg", "~", "abs":
			x, k := typedSlot(v.X)
			i.dst, i.x, i.wrap = slot(v.Dst), x, unsignedType(k)
		default:
			x, k := typedSlot(v.X)
			i.dst, i.x, i.y, i.wrap = slot(v.Dst), x, slot(v.Y), unsignedType(k)
			switch v.Op {
			case "/", "%":
				c.checkedDivision(&i)
			case "shl", "shr_s":
				if v.Op == "shr_s" && i.wrap {
					i.op = "shr_u"
				}
				width := uint64(32)
				if i.x.kind == wide {
					width = 64
				}
				if n, constant := c.integerLiteral(i.y); !constant || n >= width {
					i.op += "Checked"
				}
			case "<", ">", "<=", ">=":
				if i.wrap {
					i.op += "u"
				}
			}
		}
		c.emit(i)
	}
	labels[n] = int32(len(c.code))
	for _, pc := range branches {
		c.code[pc].target = int(labels[c.code[pc].target])
	}
}

// Keep call arguments and relocation scratch space off the common
// lowering path. The callee has already been selected by the frontend.
func (c *compiler) lowerCall(pos position, v *jitir.Instruction, typedSlot func(int) (value, jitir.Type)) {
	f := c.functions.get(v.Text)
	if f == nil {
		pos.fail("undefined function %s", v.Text)
	}
	var small [4]value
	args := small[:]
	if len(v.Args) > len(small) {
		args = make([]value, len(v.Args))
	}
	args = args[:len(v.Args)]
	for j, id := range v.Args {
		arg, k := typedSlot(id)
		args[j] = arg
		if j < len(f.params) && k == jitir.U32 && f.params[j].kind == wide {
			args[j] = c.allocate(wide)
			c.emit(instruction{op: "extend_u", at: pos, dst: args[j], x: arg})
		}
	}
	result := c.inline(token{s: v.Text, position: pos}, f, args)
	dst, _ := typedSlot(v.Dst)
	result.kind = dst.kind
	c.assign(pos, dst, result)
}

func (c *compiler) reserveChecked(b *jitir.Body, n int) {
	// A standalone main normally needs at most one instruction per
	// operation. Leave room for a return move around helper calls.
	hint := n
	hasHelpers := c.functions.count() != 0
	if b.Name != "main" || hasHelpers {
		hint++
	}
	// Only the sparse event list can contain a numeric call. Include
	// its expansion in the first allocation, without walking all IR.
	if hasHelpers {
		events := b.Events()
		for j := range events {
			e := &events[j]
			if e.Op == "call" {
				f := c.functions.get(e.Text)
				if f == nil {
					continue // Report the call at its source location below.
				}
				hint += len(e.Args) + len(f.code)
				if hint >= maxOps {
					break
				}
			}
		}
	}
	c.code = make([]instruction, 0, min(maxOps, hint))
}

func (c *compiler) checkedDivision(i *instruction) {
	n, ok := c.integerLiteral(i.y)
	// Widening the dividend can come between a fresh divisor and the
	// divide. Only the immutable literal slot itself is proof of its bits.
	if end := len(c.code); !ok && end >= 2 {
		lit, conv := &c.code[end-2], &c.code[end-1]
		if lit.op == "literal" && lit.dst == i.y && conv.dst == i.x && (conv.op == "move" || conv.op == "extend_u") {
			n, ok = lit.bits, true
		}
	}
	if ok {
		if i.wrap && i.x.kind == integer {
			n = uint64(uint32(n))
		}
		if op := constantDivision(i.x.kind, n, i.wrap, i.op == "%"); op != "" {
			i.op, i.bits, i.y = op, n, value{}
			return
		}
	}
	if i.wrap {
		i.op += "u"
	}
}
