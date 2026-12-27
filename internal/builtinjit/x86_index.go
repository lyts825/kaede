package builtinjit

// An unsigned comparison also rejects negative indices. The bound is a
// compile-time constant for a frame array and a private descriptor field
// for a heap array. Only an in-bounds index reaches the scaled address.
func (a *image) indexed(i instruction) {
	base := i.y.slot
	if i.op == "writeIndex" {
		base = i.dst.slot
	}
	a.load(i.x)
	if i.bits != 0 {
		a.emit(0x48, 0x3d) // cmp rax, extent
		a.imm(int(i.bits))
	} else {
		a.emit(0x48, 0x3b, 0x87) // cmp rax, [rdi+length]
		a.imm((base + 1) * 8)
	}
	a.guard(0x72, i.at, "数组下标越界或对象已释放")
	if i.bits == 0 {
		a.emit(0x48, 0x03, 0x87) // add rax, [rdi+offset]
		a.imm(base * 8)
		base = 0
	}
	if i.op == "readIndex" {
		a.emit(0x48, 0x8b, 0x84, 0xc7) // mov rax, [rdi+rax*8+disp32]
		a.imm(base * 8)
		a.store(i.dst)
	} else {
		a.emit(0x48, 0x8b, 0x8f) // mov rcx, [rdi+value]
		a.imm(i.y.slot * 8)
		a.emit(0x48, 0x89, 0x8c, 0xc7) // mov [rdi+rax*8+disp32], rcx
		a.imm(base * 8)
	}
}
