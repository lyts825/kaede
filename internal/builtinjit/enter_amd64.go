//go:build linux || windows

package builtinjit

const Supported = true

//go:noescape
func enterCode(entry uintptr, slots *uint64) uint32
