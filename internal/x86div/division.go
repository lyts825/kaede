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

// For s=floor(log2(n)), round 2^(w+s)/n up. The rounding error is
// less than 2^(s+1), so this always works on the signed half-range.
// For unsigned dividends, take an extra bit if the error exceeds 2^s.
// The returned multiplier then omits its implicit leading 1.
func (p Plan) reciprocal() (uint64, bool) {
	high := uint64(1) << p.shift
	var m, r uint64
	if p.wide {
		m, r = bits.Div64(high, 0, p.n)
	} else {
		m, r = (high<<32)/p.n, (high<<32)%p.n
	}
	extra := p.unsigned && p.n-r > high
	if extra {
		m *= 2
		if r >= p.n-r {
			m++
		}
	}
	return m + 1, extra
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
		p.by64(&a, reg, remainder)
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
	shift := func(r, op, k byte) { a.op(p.wide, op, r, 0xc1); a.put(k) }
	if !p.unsigned {
		// Add n-1 for negative dividends so the quotient rounds toward zero.
		a.op(p.wide, 1, d, 0x8b)
		shift(1, 7, width-1)
		shift(1, 5, width-p.shift)
		a.op(p.wide, d, 1, 0x03)
	}
	switch {
	case rem:
		if p.shift <= 31 {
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
	m, extra := p.reciprocal()
	if p.unsigned {
		a.op(false, 1, d, 0x8b)
		a.op(false, 0, d, 0xc7)
		a.imm32(m)
		a.op(true, d, 1, 0x0f, 0xaf)
		if extra {
			a.op(true, 5, d, 0xc1)
			a.put(32)
			a.op(true, d, 1, 0x03)
			a.op(true, 5, d, 0xc1)
			a.put(p.shift + 1)
		} else {
			a.op(true, 5, d, 0xc1)
			a.put(p.shift + 32)
		}
	} else {
		a.op(true, 1, d, 0x63) // movsxd rcx,d
		a.op(true, d, 1, 0x69)
		a.imm32(m)
		a.op(true, 7, d, 0xc1)
		a.put(32)
		a.op(false, d, 1, 0x03) // add back the sign-extended multiplier's missing 2^32
		a.op(false, 7, d, 0xc1)
		a.put(p.shift)
		a.put(0x81, 0xf9, 0, 0, 0, 0x80) // cmp ecx,0x80000000
		a.op(false, 3, d, 0x83)
		a.put(0xff) // sbb d,-1
	}
	if rem {
		a.op(false, d, d, 0x69)
		a.imm32(-p.n)
		a.op(false, d, 1, 0x03)
	}
}

func (p Plan) by64(a *code, d byte, rem bool) {
	m, extra := p.reciprocal()
	a.op(true, 1, d, 0x8b) // rcx = x
	a.put(0x48, 0xb8)
	a.imm64(m)
	if p.unsigned {
		a.put(0x48, 0xf7, 0xe1) // mul rcx
		if extra {
			// Include the carry in the 65-bit sum before dividing it by two.
			a.put(0x48, 0x01, 0xca, 0x48, 0xd1, 0xda) // add rdx,rcx; rcr rdx,1
		}
		a.put(0x48, 0xc1, 0xea, p.shift, 0x48, 0x89, 0xd0)
	} else {
		a.put(0x48, 0xf7, 0xe9, 0x48, 0x01, 0xca) // imul rcx; add rdx,rcx
		a.put(0x48, 0xc1, 0xfa, p.shift)
		a.put(0x48, 0x89, 0xc8, 0x48, 0xc1, 0xe8, 63, 0x48, 0x01, 0xd0)
	}
	if rem {
		if p.n <= 1<<31 {
			a.put(0x48, 0x69, 0xc0)
			a.imm32(-p.n)
		} else {
			a.put(0x48, 0xba)
			a.imm64(-p.n)
			a.put(0x48, 0x0f, 0xaf, 0xc2)
		}
		a.put(0x48, 0x01, 0xc8)
	}
	if d != 0 {
		a.op(true, d, 0, 0x8b)
	}
}
