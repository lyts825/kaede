package builtinjit

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// 整个映射在写入后切换为只读可执行。失败路径也要解除映射。
// Switch the complete mapping from RW to RX. Unmap it even on protection failure.
func mapCode(code []byte) (uintptr, func() error, error) {
	mem, err := unix.Mmap(-1, 0, len(code), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return 0, nil, err
	}
	release := func() error { return unix.Munmap(mem) }
	copy(mem, code)
	if err := unix.Mprotect(mem, unix.PROT_READ|unix.PROT_EXEC); err != nil {
		return 0, nil, errors.Join(err, release())
	}
	return uintptr(unsafe.Pointer(&mem[0])), release, nil
}
