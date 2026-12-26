package builtinjit

import "golang.org/x/sys/cpu"

// 识别逐项执行的 s = s*c + x[i]。系数必须是同一个 i32 常量，
// 读取次序和每个展开位置都要匹配，不能重排浮点数或有溢出检查的表达式。
// Recognize s = s*c + x[i] with one constant multiplier and exactly ordered loads.
// Only wrapping i32 arithmetic is eligible.
func (l *WasmLoop) foldFactor(in, next value) (uint32, bool) {
	s := l.stream
	if !cpu.X86.HasSSE41 || in.kind != integer || len(s.regions) != 1 || s.stride%4 != 0 {
		return 0, false
	}
	var factor uint32
	for end := s.stride; end > 0; end -= 4 {
		sum := l.def(next)
		if sum.op != "+" {
			return 0, false
		}
		load, product := l.def(sum.x), l.def(sum.y)
		if load.op == "*" {
			load, product = product, load
		}
		if load.op != "load32" || load.bits != uint64(end-4) || product.op != "*" {
			return 0, false
		}
		x, y := product.x, product.y
		if l.def(x).op == "literal" {
			x, y = y, x
		}
		c := l.def(y)
		if c.op != "literal" || uint32(c.bits) == 0 || factor != 0 && factor != uint32(c.bits) {
			return 0, false
		}
		factor = uint32(c.bits)
		next = x
	}
	return factor, next == in
}

// 16 路各自乘以 c^16 后累加。旧 s 放在第 16 路，最后按原次序以 c 合并，
// 因此每项的权重与逐项执行完全相同。标量尾部继续处理剩余元素。
// Accumulate sixteen independent lanes with multiplier c^16. Seeding the last
// lane with s and folding the lanes with c restores each term's exact weight.
func (a *image) packedFold(r *reduction, s *arrayStream, start int) {
	p := a.packedPrefix(64)
	last := byte(64/p.bytes - 1)
	factor := r.factor
	power := factor
	for range 4 {
		power *= power
	}
	a.emit(0x66)
	a.regOp(integer, location(last), slotAt(r.accumulator.slot), 0x0f, 0x6e)
	a.emit(0xb8)
	a.imm(int(power))
	a.emit(0x66, 0x0f, 0x6e, 0xe0) // movd xmm4,eax
	if p.bytes == 32 {
		a.emit(0xc4, 0xe2, 0x7d, 0x58, 0xe4) // vpbroadcastd ymm4,xmm4
	} else {
		a.emit(0x66, 0x0f, 0x70, 0xe4, 0)
	}
	for j := byte(0); j < last; j++ {
		p.binary(0xef, j, j)
	}
	p.shift(0x73, 7, last, 12) // pslldq
	if p.bytes == 32 {
		a.emit(0xc4, 0xe3, 0x75, 0x46, 0xc9, 8) // vperm2i128 ymm1,ymm1,ymm1,8
	}
	loop := len(a.code)
	for j := byte(0); j <= last; j++ {
		p.binary(0x40, j, 4)
	}
	for j := byte(0); j <= last; j++ {
		p.memory(0x6f, 5, start+int(j)*p.bytes)
		p.binary(0xfe, j, 5)
	}
	a.emit(0x41, 0x83, 0xc0, 64, 0x41, 0x39, 0xc8)
	a.backEdge(0x72, loop)
	order := [4]byte{0, 1, 2, 3}
	if p.bytes == 32 {
		a.emit(0xc4, 0xe3, 0x7d, 0x39, 0xc2, 1, 0xc4, 0xe3, 0x7d, 0x39, 0xcb, 1, 0xc5, 0xf8, 0x77)
		order = [4]byte{0, 2, 1, 3}
	}
	a.emit(0x66, 0x0f, 0x7e, 0xc0) // movd eax,xmm0
	for j := 1; j < 16; j++ {
		a.emit(0x66, 0x0f, 0x3a, 0x16, 0xc2|order[j/4]<<3, byte(j%4)) // pextrd edx,xmm,lane
		if int32(int8(factor)) == int32(factor) {
			a.emit(0x6b, 0xc0, byte(factor))
		} else {
			a.emit(0x69, 0xc0)
			a.imm(int(factor))
		}
		a.emit(1, 0xd0)
	}
	a.regStore(integer, 0, slotAt(r.accumulator.slot))
	p.advance(s.stride, r.steps)
}
