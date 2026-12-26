// Package kcc implements Kaede's private, ahead-of-time integer compiler.
package kcc

// kind identifies the width and signedness after integer promotions.
type kind uint8

const (
	i32 kind = iota
	u32
	i64
	u64
)

func (k kind) wide() bool     { return k == i64 || k == u64 }
func (k kind) unsigned() bool { return k == u32 || k == u64 }

type opcode uint8

const (
	opConst opcode = iota // dst = value
	opMov                 // dst = convert(x) from slots[x] to slots[dst]
	opNeg
	opNot // bitwise ~
	opAdd
	opSub
	opMul
	opDiv
	opRem
	opAnd
	opOr
	opXor
	opShl
	opShr
	opEQ // comparisons return an i32 0 or 1
	opNE
	opLT
	opLE
	opGT
	opGE
	opJmp // pc = to
	opJz  // if x == 0, pc = to
	opJnz
	opRet // return x, already converted to result
)

// All arithmetic and comparisons use the type of x. Except for shifts, both
// operands have the same type. A jump target is a zero-based instruction index.
type inst struct {
	op            opcode
	dst, x, y, to int
	value         int64
}

type function struct {
	name   string
	result kind
	params int // slots [0,params) are the parameters in order (max 4)
	slots  []kind
	code   []inst
}

type symbol struct {
	name string
	code []byte
	// If nonzero, the function starts with sub rsp,frame (48 81 ec imm32).
	frame int
}
