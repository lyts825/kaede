package kcc

import "kaede/internal/x86div"

// The native emitter owns AX, CX and DX across integer division.
func appendDivision(code []byte, k kind, divisor uint64, rem bool) ([]byte, bool) {
	plan, ok := x86div.New(divisor, k.wide(), k.unsigned())
	if !ok {
		return code, false
	}
	return plan.Append(code, 0, rem), true
}
