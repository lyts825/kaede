package builtinjit

import "math/bits"

// Arena setup, indexing expressions and the scalar tail all use canonical
// integer slots. Fold a memory operand into the instruction where possible.
func (a *image) heapBinary(i *instruction, x, y location, literal bool, frame []uint64) bool {
	k := i.dst.kind
	if k != integer && k != wide || i.x.kind != k || i.y.kind != k ||
		!a.regBinary(i.op, k, 0, x, y, literal, frame) {
		return false
	}
	if !i.wrap && (i.op == "+" || i.op == "-" || i.op == "*") {
		a.guard(0x71, i.at, "signed integer overflow")
	}
	if k == integer {
		a.emit(0x48, 0x63, 0xc0)
	}
	return true
}

// Replay one checked iteration, including the values a trap or poll can
// observe. AX retains the last canonical slot, DX holds a heap index.
// match accepts only same-index accesses and bit-preserving moves.
func (a *image) heapScalar(body heapBody, inc *instruction, frame []uint64) {
	var ax value
	for j := range body {
		i := &body[j]
		x, y := slotAt(i.x.slot), slotAt(i.y.slot)
		if i.x == ax {
			x = 0
		}
		switch i.op {
		case "literal":
			continue
		case "move":
			a.regMove(wide, 0, x)
		case "readIndex", "writeIndex":
			if i.op == "readIndex" && j > 0 && body[j-1].op == "writeIndex" && body[j-1].dst == i.y {
				break // AX still contains the value just stored at this index.
			}
			a.regMove(integer, 2, x)
			if i.op == "writeIndex" {
				a.regOp(wide, 2, slotAt(i.dst.slot), 0x03)
				if ax != i.y {
					a.regMove(wide, 0, y)
				}
				a.emit(0x48, 0x89, 0x04, 0xd7) // mov [rdi+rdx*8],rax
				ax = i.y
				continue
			}
			a.regOp(wide, 2, y, 0x03)
			a.emit(0x48, 0x8b, 0x04, 0xd7)
		case "remConst", "uremConst":
			// A proved index is nonnegative and the divisor is a power of two.
			a.regMove(integer, 0, x)
			if i.bits <= 128 {
				a.emit(0x83, 0xe0, byte(i.bits-1))
			} else {
				a.emit(0x25)
				a.imm(int(i.bits - 1))
			}
		default:
			// match has already established a unique definition. Prefer
			// a literal multiplier over a separate load and multiply.
			right := i.y
			if i.op != "-" && (i.y == ax || body[:j].literal(i.x)) {
				x, y, right = y, slotAt(i.x.slot), i.x
				if i.y == ax {
					x = 0
				}
			}
			if !a.heapBinary(i, x, y, body[:j].literal(right), frame) {
				panic("builtinjit: unmatched heap operation")
			}
		}
		a.regStore(wide, 0, slotAt(i.dst.slot))
		ax = i.dst
	}
	// INC sets the same overflow flag as the original add by one.
	// The nonnegative index and its successor both fit a script slot.
	if ax != inc.x {
		a.regMove(inc.x.kind, 0, slotAt(inc.x.slot))
	}
	a.width(inc.x.kind)
	a.emit(0xff, 0xc0)
	if !inc.wrap {
		a.guard(0x71, inc.at, "signed integer overflow")
	}
	a.regStore(wide, 0, slotAt(inc.dst.slot))
	a.regStore(wide, 0, slotAt(inc.x.slot))
}

// Use unaligned moves at [base + rax*8]. RDX and R9 hold arena bases
// reloaded from the current frame after every allocation and poll.
func (p packed) heapAccess(op, reg byte, second bool) {
	base := byte(2) // rdx
	if second {
		base = 1 // r9
		if p.bytes == 32 {
			p.emit(0xc4, 0xc1, 0x7e)
		} else {
			p.emit(0xf3, 0x41, 0x0f)
		}
	} else if p.bytes == 32 {
		p.emit(0xc5, 0xfe)
	} else {
		p.emit(0xf3, 0x0f)
	}
	p.emit(op, 0x04|reg<<3, 0xc0|base)
}

// Register 1 holds the first group of values. Register 2 advances it by a
// vector. No address or trip count is taken from the vector registers.
func (s *heapStream) indices(p packed, counter value) {
	p.broadcast(1, counter.slot, 8)
	p.binary(0x76, 2, 2)          // pcmpeqd
	p.shift(0x73, 2, 2, 63)       // psrlq -> ones
	p.shiftFrom(0x73, 7, 3, 2, 8) // pslldq -> [0,1] in each half
	p.binary(0xd4, 1, 3)
	p.binary(0xd4, 2, 2)
	if p.bytes == 32 {
		p.emit(0xc4, 0xe3, 0x6d, 0x46, 0xda, 0x08) // vperm2i128 -> [0,0,2,2]
		p.binary(0xd4, 1, 3)
		p.binary(0xd4, 2, 2)
	}
	if s.factor.kind != invalid {
		p.broadcast(3, s.factor.slot, 8)
		p.binary(0xf4, 1, 3) // pmuludq: both operands fit in 32 bits
		p.binary(0xf4, 2, 3)
	}
	if s.term.kind != invalid {
		p.broadcast(3, s.term.slot, 8)
		if s.subtract {
			p.binary(0xfb, 1, 3)
		} else {
			p.binary(0xd4, 1, 3)
		}
	}
	if s.maskBits != 0 {
		p.binary(0x76, 3, 3)
		p.shift(0x73, 2, 3, 64-s.maskBits)
	}
}

func (p packed) shuffle(dst, src, order byte) {
	if p.bytes == 32 {
		p.emit(0xc5, 0xfd)
	} else {
		p.emit(0x66, 0x0f)
	}
	p.emit(0x70, 0xc0|dst<<3|src, order) // pshufd
}

// Three-operand form of the 0F-map integer operations used below.
// In the SSE2 case the right operand must survive the copy into dst.
func (p packed) combine(op, dst, left, right byte) {
	if p.bytes == 32 {
		p.emit(0xc5, 0xfd-left*8, op, 0xc0|dst<<3|right)
		return
	}
	if dst != left {
		p.binary(0x6f, dst, left)
	}
	p.binary(op, dst, right)
}

func (s *heapStream) checkedUpdate() bool {
	return !s.wrap && (s.update == "+" || s.update == "-")
}

// Bitwise operations preserve canonical sign extension. For arithmetic,
// check each sign bit before storing any lane. Scalar replay locates
// the exact trap, including an overflow in the middle of a group.
func (s *heapStream) load(p packed, term byte) int {
	op := s.update
	old := byte(0)
	if s.element == wide && s.checkedUpdate() {
		old = 4 // keep the original sign for the overflow test
	}
	if p.bytes == 32 && s.element == integer && s.sequence && op == "+" && !s.wrap {
		// AVX2 accepts unaligned memory operands. A checked wide add
		// still needs its original lanes for the signed overflow test.
		p.emit(0xc5, 0xfd-term*8, 0xd4, 0x04, 0xc2) // vpaddq ymm0,term,[rdx+rax*8]
	} else {
		p.heapAccess(0x6f, old, false)
		switch op {
		case "":
			return 0
		case "&":
			p.binary(0xdb, 0, term)
			return 0
		case "|":
			p.binary(0xeb, 0, term)
			return 0
		case "^":
			p.binary(0xef, 0, term)
			return 0
		case "-":
			p.combine(0xfb, 0, old, term)
		default:
			p.combine(0xd4, 0, old, term)
		}
	}
	if s.wrap {
		if s.element == integer {
			p.shuffle(0, 0, 0x88)
			p.shiftFrom(0x72, 4, 4, 0, 31)
			p.binary(0x62, 0, 4) // punpckldq: restore sign-extended slots
		}
		return 0
	}
	// For int the exact result fits in 33 signed bits. Overflow is
	// exactly a mismatch between bit 31 and the sign of the full sum.
	// Align both signs at bit 63 for the same test as a wide update.
	if s.element == integer {
		p.shiftFrom(0x73, 6, 4, 0, 32)
		p.binary(0xef, 4, 0)
	} else if p.bytes == 32 && s.nonnegative {
		// Adding a nonnegative term makes the signed result smaller
		// only on overflow. Subtraction reverses the comparison.
		if op == "-" {
			p.emit(0xc4, 0xe2, 0x7d, 0x37, 0xe4) // vpcmpgtq ymm4,ymm0,ymm4
		} else {
			p.emit(0xc4, 0xe2, 0x5d, 0x37, 0xe0) // vpcmpgtq ymm4,ymm4,ymm0
		}
		p.emit(0xc4, 0xe2, 0x7d, 0x17, 0xe4) // vptest ymm4,ymm4
		return p.image.skip(0x75)
	} else {
		if op == "-" {
			p.combine(0xef, 5, term, 4) // term ^ old
		} else {
			p.combine(0xef, 5, term, 0) // term ^ result
		}
		p.binary(0xef, 4, 0) // old ^ result
	}
	if p.bytes == 32 {
		// VTESTPD sets ZF when no lane has both sign bits set.
		src := byte(4)
		if s.element == wide {
			src = 5
		}
		p.emit(0xc4, 0xe2, 0x7d, 0x0f, 0xe0|src)
	} else {
		if s.element == wide {
			p.binary(0xdb, 4, 5)
		}
		// MOVMSKPS puts the two qword sign bits at positions 1 and 3.
		p.emit(0x44, 0x0f, 0x50, 0xd4, 0x41, 0xf6, 0xc2, 0x0a)
	}
	return p.image.skip(0x75) // skip the store and loop latch
}

// Check the entire batch before its first write. A uniform fill has
// monotonic partial sums even for negative values. A nonnegative
// sequence instead uses the maximum term times the number of terms.
func (s *heapStream) checkForward(p packed) (product, bound int) {
	p.emit(0x89, 0xca, 0x29, 0xc2) // edx = end - i
	if !s.sequence {
		p.regOp(wide, 2, slotAt(s.term.slot), 0x0f, 0xaf)
		if s.sum.kind == wide {
			product = p.skipNear(0x0f, 0x80) // jo
		}
	} else if s.maskBits != 0 {
		p.emit(0x48, 0x69, 0xd2) // imul rdx,rdx,mask
		p.imm(1<<s.maskBits - 1)
	} else {
		p.emit(0x44, 0x8d, 0x51, 0xff) // lea r10d,[rcx-1]
		if s.factor.kind != invalid {
			p.regOp(integer, 10, slotAt(s.factor.slot), 0x0f, 0xaf)
		}
		if s.term.kind != invalid {
			p.regOp(integer, 10, slotAt(s.term.slot), 0x03)
		}
		p.emit(0x49, 0x0f, 0xaf, 0xd2) // imul rdx,r10
	}
	p.regOp(wide, 2, slotAt(s.sum.slot), 0x03)
	if s.sum.kind == wide {
		return product, p.skipNear(0x0f, 0x80)
	}
	p.emit(0x4c, 0x63, 0xd2, 0x4c, 0x39, 0xd2) // movsxd r10,edx / cmp rdx,r10
	return 0, p.skipNear(0x0f, 0x85)
}

// R8D starts at 65536 and a depleted budget always polls before reentry.
// With 0 <= n = R8D-1 < 65536 and 2 <= cost <= 24, rounding the reciprocal
// up adds less than 1/65536 to n/cost, strictly less than 1/cost. The high
// half of this unsigned product is therefore exactly floor(n/cost).
func (p packed) limitTrips(cost int) {
	p.emit(0x41, 0x8d, 0x50, 0xff) // lea edx,[r8-1]
	if cost&(cost-1) == 0 {
		p.emit(0xc1, 0xea, byte(bits.TrailingZeros(uint(cost)))) // shr edx,log2(cost)
	} else {
		p.emit(0xb8)
		p.imm(int(0xffffffff/uint64(cost) + 1))
		p.emit(0xf7, 0xe2) // mul edx
	}
	// Most short inner loops fit the budget. Keep their trip count
	// independent of the preceding iteration's remaining budget.
	p.emit(0x39, 0xd1, 0x76, 0x02, 0x89, 0xd1) // cmp ecx,edx / jbe +2 / mov ecx,edx
}

// Leave at least one scalar trip, and never cross the back edge that
// would exhaust the remaining budget.
func (s *heapStream) emit(p packed, cmp instruction, cost int, reversed bool) {
	lanes := p.bytes / 8
	var direction int
	if cmp.op == "!=" {
		// Inequality by itself does not say which way the counter
		// is going. Reject backward and oversized distances at full width.
		p.regMove(wide, 1, slotAt(cmp.y.slot))
		p.regOp(wide, 1, slotAt(cmp.x.slot), 0x2b)
		p.emit(0x48, 0xff, 0xc9)
		p.emit(0x48, 0x81, 0xf9)
		p.imm(maxHeapCells - 1)
		direction = p.skipNear(0x0f, 0x87)
	} else {
		// regCompare loads the original left operand into ECX. The only
		// entry is through that comparison, including after a poll. A proved
		// forward interval fits in the arena even for a wide counter.
		inclusive := cmp.op == "<=" || cmp.op == "<=u"
		if reversed {
			p.regOp(integer, 1, slotAt(cmp.x.slot), 0x2b)
			if !inclusive {
				p.emit(0xff, 0xc9) // dec ecx
			}
		} else {
			if inclusive {
				p.emit(0xf7, 0xd9) // neg ecx
			} else {
				p.emit(0xf7, 0xd1) // not ecx = -i-1
			}
			p.regOp(integer, 1, slotAt(cmp.y.slot), 0x03)
		}
	}
	p.limitTrips(cost)
	p.emit(0x83, 0xe1, byte(-lanes))
	empty := p.skipNear(0x0f, 0x84)
	// A plain fill, copy, bit operation or wrapping sum always finishes
	// the batch. Charge ECX directly before turning it into the end index.
	// Checked arithmetic can replay a partial batch, so charge it later.
	reduce := s.sum.kind != invalid
	deferCharge := s.checkedUpdate() || reduce && !s.wrap
	if !deferCharge {
		p.emit(0x6b, 0xd1, byte(cost), 0x41, 0x29, 0xd0) // imul edx,ecx,cost / sub r8d,edx
	}
	p.regMove(integer, 0, slotAt(cmp.x.slot))
	p.emit(0x01, 0xc1) // add ecx,eax
	forward := reduce && s.write.kind != invalid
	check32 := !s.wrap && !forward && s.sum.kind == integer
	check64 := !s.wrap && !forward && s.sum.kind == wide
	wideTerms := check64 && s.element == wide
	var product, bound int
	if forward && !s.wrap {
		product, bound = s.checkForward(p)
	} else if check64 {
		// Require -2^62 <= initial < 2^62. A batch has fewer than
		// 2^16 terms. Limit wide terms to [-2^46,2^46) below.
		p.regMove(wide, 2, slotAt(s.sum.slot))
		p.emit(0x48, 0xc1, 0xfa, 62, 0xff, 0xc2, 0x83, 0xfa, 1)
		bound = p.skipNear(0x0f, 0x87)
	}
	base := s.read
	if base.kind == invalid {
		base = s.write
	}
	p.regMove(wide, 2, slotAt(base.slot))
	p.emit(0x48, 0x8d, 0x14, 0xd7) // lea rdx,[rdi+rdx*8]
	second := s.write.kind != invalid && s.write != base
	if second {
		p.regMove(wide, 9, slotAt(s.write.slot))
		p.emit(0x4e, 0x8d, 0x0c, 0xcf)
	}
	if s.sequence {
		s.indices(p, cmp.x)
	} else if s.term.kind != invalid {
		p.broadcast(1, s.term.slot, 8)
	}
	if reduce {
		p.binary(0xef, 4, 4)
		if check32 || wideTerms {
			p.binary(0xef, 5, 5)
		}
	}
	loop := len(p.code)
	data := byte(1)
	if s.maskBits != 0 && s.sequence {
		p.combine(0xdb, 5, 1, 3)
		data = 5
	}
	var overflow int
	if s.read.kind != invalid && !forward {
		overflow = s.load(p, data)
		data = 0
	}
	if s.write.kind != invalid {
		p.heapAccess(0x7f, data, second)
	}
	if reduce {
		p.binary(0xd4, 4, data)
		if check32 {
			p.shiftFrom(0x72, 4, 1, data, 31) // psrad, signed int slots
			p.binary(0xdb, 1, data)
			p.binary(0xd4, 5, 1)
		} else if wideTerms {
			p.shuffle(1, data, 0xf5) // replicate each upper dword
			p.shift(0x72, 4, 1, 31)
			p.binary(0xef, 1, data) // x for positive, ^x for negative
			p.binary(0xeb, 5, 1)
		}
	}
	if s.sequence {
		p.binary(0xd4, 1, 2)
	}
	p.emit(0x83, 0xc0, byte(lanes), 0x39, 0xc8) // add eax,lanes / cmp eax,ecx
	p.backEdge(0x72, loop)
	if overflow != 0 {
		p.bind(overflow)
	}
	if p.bytes == 32 {
		if reduce {
			p.emit(0xc4, 0xe3, 0x7d, 0x39, 0xe1, 1) // vextracti128 xmm1,ymm4,1
			if check32 || wideTerms {
				p.emit(0xc4, 0xe3, 0x7d, 0x39, 0xea, 1)
			}
		}
		p.emit(0xc5, 0xf8, 0x77) // vzeroupper
	}
	var lo, hi int
	if reduce {
		lo, hi = p.commitSum(s.sum, check32, wideTerms)
	}
	if deferCharge {
		// Charge only completed groups. The scalar tail performs the poll.
		p.emit(0x89, 0xc2)
		p.regOp(integer, 2, slotAt(cmp.x.slot), 0x2b)
		p.emit(0x6b, 0xd2, byte(cost), 0x41, 0x29, 0xd0)
	}
	p.regStore(wide, 0, slotAt(cmp.x.slot))
	for _, exit := range [...]int{lo, hi} {
		if exit != 0 {
			p.bind(exit)
		}
	}
	// Bind vector exits from the inside out. Each displaced suffix is
	// self-contained: all its relative branches move with their targets.
	// The prefix has no events or externally reachable labels.
	for _, exit := range [...]int{bound, product, empty, direction} {
		if exit != 0 {
			p.bindTail(exit)
		}
	}
}

// Shorten a 0F 8x rel32 jump to 7x rel8 when the whole suffix fits.
func (p packed) bindTail(exit int) {
	n := len(p.code) - exit - 4
	if n > 127 {
		p.bindNear(exit)
		return
	}
	p.code[exit-2], p.code[exit-1] = p.code[exit-1]-0x10, byte(n)
	copy(p.code[exit:], p.code[exit+4:])
	p.code = p.code[:len(p.code)-4]
}

// For signed int inputs, even maxHeapCells terms fit exactly in int64.
// initial + sum(negative) and initial + sum(positive) enclose *all* ordered
// partial sums. If either is out of range, replay from the unchanged frame.
func (p packed) commitSum(sum value, check32, wideTerms bool) (lo, hi int) {
	narrow := packed{image: p.image, bytes: 16}
	if p.bytes == 32 {
		narrow.binary(0xd4, 4, 1)
		if check32 {
			narrow.binary(0xd4, 5, 2)
		} else if wideTerms {
			narrow.binary(0xeb, 5, 2)
		}
	}
	narrow.shuffle(1, 4, 0x4e)
	narrow.binary(0xd4, 4, 1)
	p.emit(0x66, 0x48, 0x0f, 0x7e, 0xe2) // movq rdx,xmm4
	if check32 {
		narrow.shuffle(2, 5, 0x4e)
		narrow.binary(0xd4, 5, 2)
		p.emit(0x66, 0x49, 0x0f, 0x7e, 0xe9) // movq r9,xmm5
		p.emit(0x4c, 0x29, 0xca)             // sub rdx,r9
		p.regMove(wide, 1, slotAt(sum.slot))
		p.emit(0x48, 0x01, 0xca) // add rdx,rcx
		p.emit(0x48, 0x81, 0xfa)
		p.imm(1<<31 - 1)
		hi = p.image.skip(0x7f)
		p.emit(0x4c, 0x01, 0xc9) // add rcx,r9
		p.emit(0x48, 0x81, 0xf9)
		p.imm(-1 << 31)
		lo = p.image.skip(0x7c)
		p.emit(0x4c, 0x01, 0xca) // add rdx,r9
	} else {
		if wideTerms {
			narrow.shuffle(2, 5, 0x4e)
			narrow.binary(0xeb, 5, 2)
			p.emit(0x66, 0x48, 0x0f, 0x7e, 0xe9) // movq rcx,xmm5
			p.emit(0x48, 0xc1, 0xe9, 46)
			hi = p.image.skip(0x75)
		}
		p.regOp(wide, 2, slotAt(sum.slot), 0x03)
		if sum.kind == integer {
			p.emit(0x48, 0x63, 0xd2)
		}
	}
	p.regStore(wide, 2, slotAt(sum.slot))
	return lo, hi
}
