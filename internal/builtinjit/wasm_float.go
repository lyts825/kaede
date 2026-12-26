package builtinjit

import (
	"encoding/binary"
	"math"
)

// 令 B = 2^k + 2^(k-9)。要求 B+x 与 B 高 20 位相同，且减去 B 精确还原 x。
// 每个 |x| 不超过 2^(k-9)，块首累加值的绝对值小于 2^k，且都能被
// 2^(k-52) 整除。最多 512 项的任意部分和小于 2^(k+1)，可用 53 位精确表示。
// Let B = 2^k + 2^(k-9). Require B+x to share B's top 20 bits and (B+x)-B == x.
// The shifted value lies in [2^k, 2^k+2^(k-8)), where one ULP is 2^(k-52)
// and subtraction of B is exact. Thus |x| <= 2^(k-9) on that grid. With
// |carry| < 2^k on the same grid, every partial sum of at most 512 terms
// plus the carry has magnitude below 2^(k+1) and fits in 53 bits.
func (a *image) exactFloatPrefix(r *reduction, s *arrayStream, start int) {
	if s.block > 512*8 {
		return
	}
	// ECX 为块长减一。少于四个向量时直接走标量循环。
	// ECX is the checked block length minus one. Skip short prefixes.
	a.emit(0x83, 0xf9, 0x7f)
	short := a.skipNear(0x0f, 0x86) // jbe scalar
	// 首次失败后仍尝试下一块，以便按新的累加值选择尺度。连续两次失败
	// 则暂缓 16 块，避免对每块反复探测后再按标量重算。
	// Try the next scale after an initial miss. Two consecutive misses skip
	// sixteen probes. This byte is private to the loop, after the copied data.
	retry := start + maxArrayBytes
	a.emit(0x80, 0xbf) // cmp byte [rdi+retry],1
	a.imm(retry)
	a.emit(1)
	probe := a.skip(0x76)
	a.emit(0xfe, 0x8f) // dec byte [rdi+retry]
	a.imm(retry)
	deferProbe := a.skipNear(0xe9)
	a.bind(probe)
	acc := slotAt(r.accumulator.slot)
	a.regMove(wide, 0, acc)
	// 块首累加值的指数为 e。尾数低 10 位为零时用 k=e+10，
	// 否则尝试更精细的 k=e+1，k 上限为 52。+0 初始尝试 k=30。
	// Prefer k=e+10 for cancellation headroom. If the carry needs finer
	// spacing, try k=e+1. Cap at 52. Start at k=30 for +0.
	a.emit(0x48, 0x85, 0xc0) // test rax,rax
	seed := a.skip(0x74)
	// 低三位非零时，直接按原顺序计算，减少对不规则小数的无效尝试。
	// A conservative three-bit screen avoids probing most irregular fractions.
	a.emit(0xa8, 7)
	offGrid := a.skipNear(0x0f, 0x85)
	a.emit(0x89, 0xc2) // mov edx,eax
	a.emit(0x48, 0xc1, 0xe8, 52, 0x25)
	a.imm(2047)
	// 只接受指数在 [-1022,51] 的正规数，排除 -0、非正规数、无穷和 NaN。
	// Only normals with -1022 <= e <= 51, excluding -0, subnormals, infinities and NaNs.
	a.emit(0xff, 0xc8, 0x3d) // dec eax; cmp eax,1073
	a.imm(1073)
	invalid := a.skipNear(0x0f, 0x87)
	a.emit(0x83, 0xc0, 2, 0x44, 0x8d, 0x48, 9) // eax = e+1023+1, r9d = e+1023+10
	a.emit(0xf7, 0xc2)
	a.imm(1023)
	a.emit(0x41, 0x0f, 0x44, 0xc1, 0xba) // cmovz eax,r9d
	a.imm(1075)
	a.emit(0x39, 0xd0, 0x0f, 0x47, 0xc2)                     // min(k+1023,1075)
	a.emit(0x48, 0xc1, 0xe0, 52, 0x48, 0x0f, 0xba, 0xe8, 43) // exponent and fraction of B
	ready := a.skip(0xeb)
	a.bind(seed)
	a.emit(0x48, 0xb8)
	a.code = binary.LittleEndian.AppendUint64(a.code, math.Float64bits(1<<30+1<<21))
	a.bind(ready)
	p := a.packedPrefix(s.stride)
	a.emit(0xc4, 0xe1, 0xf9, 0x6e, 0xe0, 0xc4, 0xe2, 0x7d, 0x59, 0xe4) // vmovq xmm4,rax; vpbroadcastq ymm4,xmm4
	p.binary(0xef, 1, 1)                                               // rejected lanes and changed bits
	a.emit(0xc5, 0xfa, 0x7e, 0x87)                                     // vmovq xmm0,[acc], upper lanes zero
	a.imm(r.accumulator.slot * 8)
	loop := len(a.code)
	p.memory(0x6f, 2, start)
	if len(s.regions) == 2 {
		// 单独舍入乘积。禁止融合乘加。Round each product before summing. No FMA.
		a.emit(0xc4, 0xa1, 0x6d, 0x59, 0x94, 0x07) // vmulpd ymm2,ymm2,[di+r8+disp]
		a.imm(start + int(s.span))
	}
	a.emit(0xc5, 0xed, 0x58, 0xdc)    // vaddpd ymm3,ymm2,ymm4
	a.emit(0xc5, 0xe5, 0x5c, 0xec)    // vsubpd ymm5,ymm3,ymm4
	a.emit(0xc5, 0xd5, 0xc2, 0xea, 4) // vcmpneqpd ymm5,ymm5,ymm2 (unordered also rejects)
	p.binary(0x57, 3, 4)              // vxorpd
	p.binary(0x56, 3, 5)              // vorpd
	p.binary(0x56, 1, 3)
	p.binary(0x58, 0, 2) // vaddpd
	a.emit(0x41, 0x83, 0xc0, 32, 0x41, 0x39, 0xc8)
	a.backEdge(0x72, loop)
	p.shift(0x73, 2, 1, 44)
	a.emit(0xc4, 0xe2, 0x7d, 0x17, 0xc9)                      // vptest ymm1,ymm1
	a.emit(0xc4, 0xe3, 0x7d, 0x19, 0xc1, 1, 0xc5, 0xf8, 0x77) // vextractf128; vzeroupper
	pass := a.skip(0x74)
	// 失败时尚未写入客体槽。标量循环从块首按原顺序重新计算。
	// No guest slot has changed. Restart the block in its original scalar order.
	a.emit(0xc0, 0xa7) // retry = retry*16 + 1 (0 -> 1, 1 -> 17)
	a.imm(retry)
	a.emit(4, 0xfe, 0x87)
	a.imm(retry)
	a.emit(0x45, 0x31, 0xc0) // xor r8d,r8d
	failed := a.skipNear(0xe9)
	a.bind(pass)
	a.emit(0xc6, 0x87) // mov byte [rdi+retry],0
	a.imm(retry)
	a.emit(0)
	a.emit(0x66, 0x0f, 0x58, 0xc1, 0x0f, 0x12, 0xc8, 0xf2, 0x0f, 0x58, 0xc1) // addpd; movhlps; addsd
	a.regStore(real, 0, acc)
	p.advance(s.stride, r.steps)
	for _, j := range []int{short, deferProbe, invalid, offGrid, failed} {
		a.bindNear(j)
	}
}
