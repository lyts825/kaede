//go:build !amd64 || (!linux && !windows)

package builtinjit

const Supported = false

func mapCode([]byte) (uintptr, func() error, error) { return 0, nil, ErrUnsupported }
func enterCode(uintptr, *uint64) uint32             { panic(ErrUnsupported) }
