package kcc

import "kaede/internal/x86div"

// Allocation and emission must agree on which fixed divisors need RDX:RAX.
func (p x86Step) division(k kind) (x86div.Plan, bool) {
	if !p.hasLiteral {
		return x86div.Plan{}, false
	}
	return x86div.New(uint64(p.literal), k.wide(), k.unsigned())
}
