package builtinjit

import (
	"encoding/binary"
	"math/bits"

	"golang.org/x/sys/cpu"
)

// 向量代码只用 XMM/YMM0 至 5。R8D 是唯一的动态地址偏移，
// 上限来自标量入口已校验的副本长度，最后至少留一轮恢复所有局部值。
// Vector instructions use only XMM/YMM0..5. The scalar entry already bounded
// the copy length. R8D is the sole dynamic offset. Keep at least one scalar trip.
type packed struct {
	*image
	bytes int
	skip  int
}

func packedWidth() int {
	if cpu.X86.HasAVX2 {
		return 32
	}
	return 16
}

func (a *image) packedPrefix(stride uint32) packed {
	width := packedWidth()
	a.emit(0x83, 0xe1, byte(-max(width, int(stride))), 0x0f, 0x84) // and ecx,-alignment / jz scalar
	skip := len(a.code)
	a.imm(0)
	return packed{a, width, skip}
}

// 固定 [DI+R8+disp32]。非对齐向量读写不会接触副本之外的字节。
// Unaligned moves use only [DI+R8+disp32] within the private copy.
func (p packed) memory(op, reg byte, disp int) {
	if p.bytes == 32 {
		p.emit(0xc4, 0xa1, 0x7e)
	} else {
		p.emit(0xf3, 0x42, 0x0f)
	}
	p.emit(op, 0x84|reg<<3, 0x07)
	p.imm(disp)
}

// VEX.256.66 或对应的 SSE2/SSE4.1 双操作数编码。PMULLD 和 PMULDQ 使用 0F 38。
// VEX.256.66 or the equivalent two-operand SSE encoding. PMULLD and PMULDQ use 0F 38.
func (p packed) binary(op, dst, src byte) {
	if p.bytes == 32 {
		lhs := dst
		if op == 0x6f {
			lhs = 0 // vmovdqa has no vvvv source
		}
		if op == 0x40 || op == 0x28 {
			p.emit(0xc4, 0xe2, 0x7d-lhs*8)
		} else {
			p.emit(0xc5, 0xfd-lhs*8) // 0F map, only low registers
		}
	} else {
		p.emit(0x66, 0x0f)
		if op == 0x40 || op == 0x28 {
			p.emit(0x38)
		}
	}
	p.emit(op, 0xc0|dst<<3|src)
}

func (p packed) shift(op, group, reg, n byte) {
	p.shiftFrom(op, group, reg, reg, n)
}

// AVX2 can keep the input live without a separate register copy.
func (p packed) shiftFrom(op, group, dst, src, n byte) {
	if p.bytes == 32 {
		p.emit(0xc5, 0xfd-dst*8)
	} else {
		if dst != src {
			p.binary(0x6f, dst, src)
			src = dst
		}
		p.emit(0x66, 0x0f)
	}
	p.emit(op, 0xc0|group<<3|src, n)
}

func (p packed) broadcast(reg byte, slot int, width uint32) {
	if p.bytes == 32 {
		op := [...]byte{0x78, 0x79, 0x58, 0x59}[bits.TrailingZeros32(width)]
		p.regOp(integer, location(reg), slotAt(slot), 0xc4, 0xe2, 0x7d, op)
		return
	}
	k, mask := integer, byte(0)
	if width == 8 {
		k, mask = wide, 0x44
	}
	p.emit(0x66)
	p.regOp(k, location(reg), slotAt(slot), 0x0f, 0x6e)
	if width == 1 {
		p.binary(0x60, reg, reg) // punpcklbw
	}
	if width <= 2 {
		p.binary(0x61, reg, reg) // punpcklwd
	}
	p.emit(0x66, 0x0f, 0x70, 0xc0|reg*9, mask) // pshufd
}

func (p packed) next(loop int, reduce bool) {
	p.emit(0x41, 0x83, 0xc0, byte(p.bytes), 0x41, 0x39, 0xc8) // add r8d,width / cmp r8d,ecx
	p.backEdge(0x72, loop)
	if p.bytes == 32 {
		if reduce {
			p.emit(0xc4, 0xe3, 0x7d, 0x39, 0xc1, 1) // vextracti128 xmm1,ymm0,1
		}
		p.emit(0xc5, 0xf8, 0x77) // vzeroupper
	}
}

func (p packed) advance(stride uint32, steps [maxLoopLocals]int) {
	if stride > 1 {
		p.emit(0xc1, 0xe9, byte(bits.TrailingZeros32(stride)))
	}
	for j, step := range steps {
		if step == 0 {
			continue
		}
		p.regOp(integer, 2, 1, 0x69) // imul edx,ecx,step
		p.imm(step)
		p.regOp(integer, 2, slotAt(j), 0x01)
	}
	binary.LittleEndian.PutUint32(p.code[p.skip:], uint32(len(p.code)-p.skip-4))
}
