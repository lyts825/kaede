// Package kcc implements Kaede's private, ahead-of-time integer compiler for x86-64 and Wasm.
package kcc

import "fmt"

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
	opSelect // dst = to != 0 ? x : y, where to is a predicate slot
	opJmp    // pc = to
	opJz     // if x == 0, pc = to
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

func (f function) validate() error {
	if f.params < 0 || f.params > 4 || f.params > len(f.slots) || f.result > u64 || len(f.code) == 0 {
		return fmt.Errorf("function %q has invalid intermediate representation", f.name)
	}
	for _, k := range f.slots {
		if k > u64 {
			return fmt.Errorf("function %q has invalid stack slot type %d", f.name, k)
		}
	}

	checkEnd := f.code[len(f.code)-1].op != opRet
	for pc, i := range f.code {
		if !f.validInst(i) {
			return fmt.Errorf("function %q has invalid intermediate instruction %d (opcode %d)", f.name, pc, i.op)
		}
		if i.op >= opJmp && i.op <= opJnz && i.to == len(f.code) {
			checkEnd = true
		}
	}
	if checkEnd && fallsThrough(f.code) {
		return fmt.Errorf("function %q has an intermediate instruction path with no return value", f.name)
	}

	return nil
}

func (f function) validInst(i inst) bool {
	valid := func(s int) bool { return s >= 0 && s < len(f.slots) }
	if i.op <= opSelect && !valid(i.dst) {
		return false
	}
	if i.op != opConst && i.op != opJmp && !valid(i.x) {
		return false
	}
	if i.op >= opAdd && i.op <= opSelect {
		if !valid(i.y) || (i.op != opShl && i.op != opShr && f.slots[i.x] != f.slots[i.y]) {
			return false
		}
	}
	switch {
	case i.op <= opMov:
		return true
	case i.op <= opShr:
		return f.slots[i.dst] == f.slots[i.x]
	case i.op <= opGE:
		return f.slots[i.dst] == i32
	case i.op == opSelect:
		return valid(i.to) && f.slots[i.dst] == f.slots[i.x]
	case i.op <= opJnz:
		return i.to >= 0 && i.to <= len(f.code)
	case i.op == opRet:
		return f.slots[i.x] == f.result
	}
	return false
}

// Jump indices have already been checked. The one-past-end label is legal
// only on dead edges. A reachable edge there would lack a return value.
func fallsThrough(code []inst) bool {
	return reachablePCs(code)[len(code)]
}

// Include the one-past-end label. Both IR validation and the borrow
// checker need the same fallthrough, branch and return semantics.
func reachablePCs(code []inst) []bool {
	seen := make([]bool, len(code)+1)
	pending := []int{0}
	for len(pending) != 0 {
		pc := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[pc] {
			continue
		}
		seen[pc] = true
		if pc == len(code) {
			continue
		}
		i := code[pc]
		if i.op >= opJmp && i.op <= opJnz {
			pending = append(pending, i.to)
		}
		if i.op != opRet && i.op != opJmp {
			pending = append(pending, pc+1)
		}
	}
	return seen
}
