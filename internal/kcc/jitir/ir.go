// Package jitir describes checked KCC script bodies. Keeping this interface
// independent lets the Wasm runner use the native emitter without linking
// the C++ parser or depending on the object compiler.
package jitir

import "errors"

var ErrUnsupported = errors.New("KCC_UNSUPPORTED")
var ErrUnproven = errors.New("KCC_UNPROVEN")

// Template is an immutable KCC definition requiring concrete caller
// lifetimes. It can never be invoked via the ordinary numeric slot ABI.
type Template interface {
	RetainedTokens() int
}

type Type uint8

const (
	I32 Type = iota
	U32
	I64
	U64
)

// Source shares the script scanner with both frontends. Token returns an
// empty spelling at EOF. Lookup exposes only earlier integer functions.
// Global resolves a previously committed REPL integer on demand.
type Source struct {
	Token     func(int) (string, int, int)
	Lookup    func(string) (Type, bool)
	Global    func(string) (Local, bool)
	Borrow    func(string) Template
	Block     bool  // A REPL input instead of a function definition.
	Regions   bool  // Scanner hint only. Never used as proof.
	Tokens    int32 // Remaining tokens, possibly including later functions. Sizing hint only.
	BaseSlots int   // Includes temporaries and non-integer globals of the REPL.
}

type Local struct {
	Name       string
	Slot       int
	Type       Type
	Constant   bool
	NativeLong bool // Keep LP64 long distinct from long long across inputs.
}

type Frontend func(Source) (*Body, error)

type Body struct {
	Name     string
	Result   Type
	Params   int
	Slots    int
	Globals  []Local
	Consumed int
	Template Template
	Proven   []Template
	Code
}

// Code is a read-only view after KCC has erased all borrow markers.
// Branches reference instruction indices. Calls contain only slot numbers.
type Code interface {
	Len() int
	Instruction(pc int) Instruction
	Type(slot int) Type
	Events() []Instruction // Sparse read-only operands, including numeric calls.
}

type Instruction struct {
	Op            string
	Dst, X, Y, To int
	Bits          uint64
	Line, Column  int
	Text          string
	Args          []int
	HeapProven    bool  // Only for a checked element of a specific heap allocation.
	FixedIndex    int32 // One-based literal index only. Never a sampled slot value.
}
