package kcc

import "math"

// Narrow storage kinds belong only to the safety checker. Every supported
// target promotes them to int before ordinary arithmetic. The object emitter
// continues to receive the four original IR kinds exclusively.
const (
	signedByte kind = u64 + 1 + iota
	unsignedByte
	signedShort
	unsignedShort
	plainChar
)

var fixedKinds = map[string]kind{
	"int8_t": signedByte, "uint8_t": unsignedByte,
	"int16_t": signedShort, "uint16_t": unsignedShort,
	"int32_t": i32, "uint32_t": u32, "int64_t": i64, "uint64_t": u64,
}

func promoted(k kind) kind {
	if k > u64 {
		return i32
	}
	return k
}
func byteWidth(k kind) int64 {
	switch k {
	case signedByte, unsignedByte, plainChar:
		return 1
	case signedShort, unsignedShort:
		return 2
	case i64, u64:
		return 8
	default:
		return 4
	}
}
func narrowLiteral(k kind, n int64) number {
	switch k {
	case signedByte:
		n = int64(int8(n))
	case unsignedByte:
		n = int64(uint8(n))
	case signedShort:
		n = int64(int16(n))
	case unsignedShort:
		n = int64(uint16(n))
	case plainChar:
		if n < 0 || n > math.MaxInt8 {
			return unknownNumber(plainChar)
		}
	}
	return number{k: k, off: n}
}

// On Linux x86-64 int64_t is long. WASI uses unsigned long for size_t
// even though both unsigned long and unsigned int are 32 bits. A reference
// conversion between different integer types materializes a temporary.
func (p *proofParser) sizeType() proofType {
	return proofType{k: p.size, nativeLong: p.lp64 || p.size == u32}
}

func (p *proofParser) fixedType() proofType {
	if p.accept("size_t") {
		return p.sizeType()
	}
	k, ok := fixedKinds[p.here().s]
	if !ok || !p.unit.headers["cstdint"] && !p.unit.headers["stdint.h"] {
		p.here().fail("fixed-width integers require <stdint.h> or <cstdint>")
	}
	p.pop()
	return proofType{k: k, nativeLong: p.lp64 && k.wide()}
}

func (p *proofParser) elemType() proofType {
	if p.cpp && p.accept("std") {
		p.expect("::")
		return p.fixedType()
	}
	if _, fixed := fixedKinds[p.here().s]; fixed || p.here().s == "size_t" {
		return p.fixedType()
	}
	return proofType{k: p.integerKind()}
}

func (p *proofParser) integerKind() kind {
	if p.accept("char") {
		return plainChar
	}
	if p.accept("short") {
		p.accept("int")
		return signedShort
	}
	if sign := p.here().s; sign == "signed" || sign == "unsigned" {
		l := p.lexer
		switch l.next().s {
		case "char":
			p.pop()
			p.pop()
			if sign == "unsigned" {
				return unsignedByte
			}
			return signedByte
		case "short":
			p.pop()
			p.pop()
			p.accept("int")
			if sign == "unsigned" {
				return unsignedShort
			}
			return signedShort
		}
	}
	return p.scalar()
}
