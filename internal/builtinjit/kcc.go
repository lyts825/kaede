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
	if b.Slots > maxSlots || b.Len() > maxOps {
		at.fail("KCC 函数超出内置 JIT 的编译上限")
	}
	base := 0
	if b.Name == "main" {
		// Reserve the usual zero-initialized status slot before all locals.
		c.result = c.allocate(integer)
		base = 1
	}
	if base+b.Slots > maxSlots {
		at.fail("变量和临时值超过 %d 个", maxSlots)
	}
	c.slots = base + b.Slots
	slot := func(n int) value { return value{n + base, scriptType(b.Type(n))} }
	if !block && b.Name != "main" {
		c.result = c.allocate(scriptType(b.Result))
		for j := 0; j < b.Params; j++ {
			c.params = append(c.params, slot(j))
		}
	}

	if len(c.code) == 0 {
		c.code = make([]instruction, 0, b.Len()+2)
	}
	labels := make([]int, b.Len()+1)
	var jumps [8]int
	branches := jumps[:0]
	for pc := 0; pc < b.Len(); pc++ {
		labels[pc] = len(c.code)
		v := b.Instruction(pc)
		pos := sourcePosition(v.Line, v.Column)
		if pos.line == 0 {
			pos = at
		}
		i := instruction{op: v.Op, at: pos}
		switch v.Op {
		case "call":
			f := c.functions[v.Text]
			args := make([]value, len(v.Args))
			for j, id := range v.Args {
				args[j] = slot(id)
				if j < len(f.params) && b.Type(id) == jitir.U32 && f.params[j].kind == wide {
					args[j] = c.allocate(wide)
					c.emit(instruction{op: "extend_u", at: pos, dst: args[j], x: slot(id)})
				}
			}
			result := c.inline(token{s: v.Text, position: pos}, f, args)
			result.kind = scriptType(b.Type(v.Dst))
			c.assign(pos, slot(v.Dst), result)
			continue
		case "echoBool":
			i.op, i.x = "echo", value{v.X, boolean}
		case "alloc", "tryAlloc", "resize":
			i.dst, i.x = slot(v.Dst), slot(v.X)
			if v.Op == "resize" {
				i.y = slot(v.Y)
			}
		case "dispose":
			i.x = slot(v.X)
		case "readIndex", "writeIndex":
			i.dst, i.x, i.y, i.bits = slot(v.Dst), slot(v.X), slot(v.Y), v.Bits
		case "print", "echo", "endl":
			i.text = v.Text
			if v.X >= 0 {
				i.x = slot(v.X)
				i.wrap = unsignedType(b.Type(v.X))
			}
		case "return":
			if n, literal := c.integerLiteral(slot(v.X)); b.Name != "main" || !literal || n != 0 {
				c.assign(pos, c.result, slot(v.X))
			}
			if pc+1 == b.Len() {
				continue
			}
			i.op, i.target = "jump", b.Len()
			branches = append(branches, len(c.code))
		case "jump", "zero", "nonzero":
			i.target, i.loopGuard = v.To, v.Bits != 0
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
			branches = append(branches, len(c.code))
		case "literal":
			i.dst, i.bits = slot(v.Dst), v.Bits
			if i.dst.kind == integer {
				i.bits = uint64(int32(v.Bits))
			}
		case "move":
			i.dst, i.x = slot(v.Dst), slot(v.X)
			if b.Type(v.X) == jitir.U32 && i.dst.kind == wide {
				i.op = "extend_u"
			}
		case "neg", "~", "abs":
			i.dst, i.x = slot(v.Dst), slot(v.X)
			i.wrap = unsignedType(b.Type(v.X))
		default:
			i.dst, i.x, i.y = slot(v.Dst), slot(v.X), slot(v.Y)
			i.wrap = unsignedType(b.Type(v.X))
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
	labels[b.Len()] = len(c.code)
	for _, pc := range branches {
		c.code[pc].target = labels[c.code[pc].target]
	}
}

func (c *compiler) checkedDivision(i *instruction) {
	n, ok := c.integerLiteral(i.y)
	// Widening the dividend can come between a fresh divisor and the
	// divide. Only the immutable literal slot itself is proof of its bits.
	if end := len(c.code); !ok && end >= 2 {
		lit, conv := c.code[end-2], c.code[end-1]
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
