// Package x86div lowers fixed integer divisors for KCC and the script and Wasm JITs.
// It emits no calls or memory accesses. The caller owns operand widths and liveness.
package x86div

import (
	"encoding/binary"
	"math/bits"
)

type Plan struct {
	n                      uint64
	shift                  byte
	wide, unsigned, negate bool
}

// New refuses both exceptional cases. Each frontend retains its own semantics
// for division by zero and for the minimum signed value divided by -1.
func New(n uint64, wide, unsigned bool) (Plan, bool) {
	if !wide {
		n = uint64(uint32(n))
		if !unsigned {
			n = uint64(int32(n))
		}
	}
	neg := !unsigned && int64(n) < 0
	if n == 0 || neg && n == ^uint64(0) {
		return Plan{}, false
	}
	if neg {
		n = -n
	}
	return Plan{n, byte(bits.Len64(n) - 1), wide, unsigned, neg}, true
}

func (p Plan) power() bool { return p.n&(p.n-1) == 0 }

// WideMultiply needs the implicit RDX:RAX product in addition to scratch RCX.
func (p Plan) WideMultiply() bool { return p.wide && !p.power() }

// Return the multiplier and post-shift. For B=2^(w+s), rounding B/n up
// gives m*n=B+e. We need e<=2^s for unsigned x, or e<=2^(s+1) for
// |x|<=2^(w-1). For signed division, use the spare error budget to make
// m even when possible: cancelling a factor of two makes m signed-positive.
func (p Plan) reciprocal() (m uint64, shift byte, down bool) {
	high := uint64(1) << p.shift
	var r uint64
	if p.wide {
		m, r = bits.Div64(high, 0, p.n)
	} else {
		m, r = (high<<32)/p.n, (high<<32)%p.n
	}
	if p.unsigned && p.n-r > high {
		// Here r<2^s. Multiplying (x+1) by floor(B/n) compensates
		// for rounding down, even at the largest multiple of n.
		down = true
	} else {
		m++
		if !p.unsigned && m&1 != 0 && p.n-r <= 2*high-p.n {
			m++
		}
	}
	k := min(byte(bits.TrailingZeros64(m)), p.shift)
	return m >> k, p.shift - k, down
}

type code []byte

func (a *code) put(b ...byte)  { *a = append(*a, b...) }
func (a *code) imm32(x uint64) { *a = binary.LittleEndian.AppendUint32(*a, uint32(x)) }
func (a *code) imm64(x uint64) { *a = binary.LittleEndian.AppendUint64(*a, x) }
func (a *code) op(wide bool, r, rm byte, op ...byte) {
	rex := byte(0x40)
	if wide {
		rex |= 8
	}
	if r >= 8 {
		rex |= 4
	}
	if rm >= 8 {
		rex |= 1
	}
	if rex != 0x40 {
		a.put(rex)
	}
	a.put(op...)
	a.put(0xc0 | (r&7)<<3 | (rm & 7))
}

func (a *code) shift(wide bool, op, r, k byte) {
	switch k {
	case 0:
		return
	case 1:
		a.op(wide, op, r, 0xd1)
	default:
		a.op(wide, op, r, 0xc1)
		a.put(k)
	}
}

// Append divides the input register in place. RCX is scratch. For a wide
// multiply the caller must also reserve RAX and RDX. No stack is required.
func (p Plan) Append(buf []byte, reg byte, remainder bool) []byte {
	a := code(buf)
	switch {
	case p.n == 1:
		if remainder {
			a.op(false, reg, reg, 0x31)
		}
	case p.power():
		p.byPower(&a, reg, remainder)
	case p.wide:
		p.by64(&a, reg, reg, remainder)
	default:
		p.by32(&a, reg, remainder)
	}
	if p.negate && !remainder {
		a.op(p.wide, 3, reg, 0xf7)
	}
	return a
}

func (p Plan) byPower(a *code, d byte, rem bool) {
	width := byte(32)
	if p.wide {
		width = 64
	}
	shift := func(r, op, k byte) { a.shift(p.wide, op, r, k) }
	if !p.unsigned {
		// Add n-1 for negative dividends so the quotient rounds toward zero.
		a.op(p.wide, 1, d, 0x8b)
		if p.shift != 1 {
			shift(1, 7, width-1)
		}
		shift(1, 5, width-p.shift)
		a.op(p.wide, d, 1, 0x03)
	}
	switch {
	case rem:
		if p.shift <= 7 {
			a.op(p.wide, 4, d, 0x83)
			a.put(byte(p.n - 1))
		} else if p.shift <= 31 {
			a.op(p.wide, 4, d, 0x81)
			a.imm32(p.n - 1)
		} else {
			shift(d, 4, width-p.shift)
			shift(d, 5, width-p.shift)
		}
		if !p.unsigned {
			a.op(p.wide, d, 1, 0x2b)
		}
	case p.unsigned:
		shift(d, 5, p.shift)
	default:
		shift(d, 7, p.shift)
	}
}

// A 32-bit dividend and multiplier fit in a single 64-bit product.
// Keep the original dividend in ECX for sign correction and remainders.
func (p Plan) by32(a *code, d byte, rem bool) {
	m, s, down := p.reciprocal()
	if p.unsigned {
		a.op(false, 1, d, 0x8b)
		if down {
			a.put(0x48, 0xff, 0xc1) // inc rcx, including 0xffffffff -> 0x100000000
		}
		if int32(m) > 0 {
			a.op(true, d, 1, 0x69)
			a.imm32(m)
		} else {
			a.op(false, 0, d, 0xc7)
			a.imm32(m)
			a.op(true, d, 1, 0x0f, 0xaf)
		}
		a.shift(true, 5, d, s+32)
		if down && rem {
			a.put(0xff, 0xc9) // restore ecx
		}
	} else {
		a.op(true, 1, d, 0x63) // movsxd rcx,d
		a.op(true, d, 1, 0x69)
		a.imm32(m)
		if int32(m) < 0 {
			a.shift(true, 7, d, 32)
			a.op(false, d, 1, 0x03) // add back the multiplier's missing 2^32
			a.shift(false, 7, d, s)
		} else {
			a.shift(true, 7, d, 32+s)
		}
		if rem {
			a.put(0x81, 0xf9, 0, 0, 0, 0x80) // cmp ecx,0x80000000
			a.op(false, 3, d, 0x83)
			a.put(0xff) // sbb d,-1
		} else {
			a.put(0xc1, 0xe9, 31)
			a.op(false, d, 1, 0x03)
		}
	}
	if rem {
		a.scale(false, d, d, p.n)
		a.op(false, d, 1, 0x03)
	}
}

// Multiply the quotient by -n, using the short immediate when it fits.
func (a *code) scale(wide bool, dst, src byte, n uint64) {
	if n <= 128 {
		a.op(wide, dst, src, 0x6b)
		a.put(byte(-n))
	} else {
		a.op(wide, dst, src, 0x69)
		a.imm32(-n)
	}
}

const (
	rax byte = 0
	rcx byte = 1
	rdx byte = 2
)

// AppendFrom reads a preserved register (R8-R11) and returns the result
// in RAX. Requires WideMultiply. A remainder clobbers only RAX and RDX,
// so RCX may carry a quotient across a subsequent remainder.
func (p Plan) AppendFrom(buf []byte, src byte, remainder bool) []byte {
	a := code(buf)
	p.by64(&a, rax, src, remainder)
	if p.negate && !remainder {
		a.op(true, 3, rax, 0xf7)
	}
	return a
}

func (p Plan) by64(a *code, d, x byte, rem bool) {
	m, s, down := p.reciprocal()
	if x == d && (d == rax || d == rdx) && (rem || !p.unsigned) {
		x = rcx
		a.op(true, x, d, 0x8b) // preserve x across RDX:RAX = x*m
	}
	if p.unsigned {
		a.unsignedProduct(d, x, m, down, rem)
		a.shift(true, 5, rdx, s)
		if !rem {
			if d != rdx {
				a.op(true, d, rdx, 0x8b)
			}
			return
		}
	} else {
		a.put(0x48, 0xb8)
		a.imm64(m)
		a.op(true, 5, x, 0xf7) // imul x
		if int64(m) < 0 {
			a.op(true, rdx, x, 0x03) // restore the missing 2^64
		}
		a.shift(true, 7, rdx, s)
		// Add the sign bit for truncation toward zero. Only a remainder
		// needs the full dividend after this step.
		if !rem {
			if x != d && x != rcx {
				a.op(true, d, x, 0x8b)
				x = d
			}
			a.shift(true, 5, x, 63)
			if x == d {
				a.op(true, d, rdx, 0x03)
			} else {
				a.put(0x48, 0x8d, 0x04|d<<3, 0x11) // lea d,[rcx+rdx]
			}
			return
		}
		a.op(true, rax, x, 0x8b)
		a.shift(true, 5, rax, 63)
		a.op(true, rdx, rax, 0x03)
	}

	// q is in RDX. Multiply it by -n in a scratch register, then add x.
	dst, src := rdx, rax
	if d == rax {
		dst, src = rax, rdx
	}
	if p.n <= 1<<31 {
		a.scale(true, dst, rdx, p.n)
	} else {
		a.put(0x48, 0xb8)
		a.imm64(-p.n)
		a.op(true, dst, src, 0x0f, 0xaf)
	}
	if d == x {
		a.op(true, d, dst, 0x03)
	} else {
		a.op(true, d, x, 0x03)
	}
}

// Form x*m or (x+1)*m in RDX:RAX. For the latter, a quotient can add m
// to the full product. A remainder instead keeps x and increments a copy.
func (a *code) unsignedProduct(d, x byte, m uint64, down, rem bool) {
	if !down && x != rax {
		a.put(0x48, 0xb8)
		a.imm64(m)
		a.op(true, 4, x, 0xf7)
		return
	}
	if d != rax || x != rax && x != rcx {
		a.op(true, rax, x, 0x8b)
	}
	if down && !rem {
		a.put(0x48, 0xb9)
		a.imm64(m)
		a.put(0x48, 0xf7, 0xe1)                      // mul rcx
		a.put(0x48, 0x01, 0xc8, 0x48, 0x83, 0xd2, 0) // add rax,rcx; adc rdx,0
		return
	}
	if down {
		// Saturate x+1 at UINT64_MAX. In the round-down case n cannot
		// divide UINT64_MAX (that would imply r=2^s), so q is unchanged.
		a.put(0x48, 0xff, 0xc0)        // inc rax
		a.op(true, rax, x, 0x0f, 0x44) // cmovz rax,x
	}
	a.put(0x48, 0xba)
	a.imm64(m)
	a.put(0x48, 0xf7, 0xe2) // mul rdx
}
