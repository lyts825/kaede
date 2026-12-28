package builtinjit

// Unproved accesses keep the unsigned check, which also rejects negative
// indices and retired descriptors. A proof never fixes an arena address:
// growth and compaction can change the offset before any access.
func (a *image) indexed(i instruction) {
	base := i.y.slot
	if i.op == "writeIndex" {
		base = i.dst.slot
	}
	if i.heapProven && i.bits == 0 && i.fixedIndex > 0 {
		// Fold only the constant element displacement. The descriptor
		// itself is always reloaded from the current frame.
		a.regMove(wide, 0, slotAt(base))
		base = int(i.fixedIndex) - 1
	} else {
		a.regMove(wide, 0, slotAt(i.x.slot))
		if !i.heapProven {
			if i.bits != 0 {
				a.emit(0x48, 0x3d) // cmp rax, extent
				a.imm(int(i.bits))
			} else {
				a.regOp(wide, 0, slotAt(base+1), 0x3b)
			}
			a.guard(0x72, i.at, "array index out of bounds or object already freed")
		}
		if i.bits == 0 {
			a.regOp(wide, 0, slotAt(base), 0x03)
			base = 0
		}
	}
	op, mod := byte(0x8b), byte(0x04) // mov rax,[rdi+rax*8+disp]
	if i.op == "writeIndex" {
		a.regMove(wide, 1, slotAt(i.y.slot))
		op, mod = 0x89, 0x0c // mov [rdi+rax*8+disp],rcx
	}
	if i.heapProven && base == 0 {
		a.emit(0x48, op, mod, 0xc7)
	} else if base < 16 {
		a.emit(0x48, op, mod|0x40, 0xc7, byte(base*8))
	} else {
		a.emit(0x48, op, mod|0x80, 0xc7)
		a.imm(base * 8)
	}
	if i.op == "readIndex" {
		a.regStore(wide, 0, slotAt(i.dst.slot))
	}
}
