package builtinjit

import (
	"errors"
	"io"

	"golang.org/x/sys/windows"
)

var flushInstructionCache = windows.NewLazySystemDLL("kernel32.dll").NewProc("FlushInstructionCache")

// 只写本进程新分配的可写页。切换为只读可执行并刷新缓存后才返回入口。
// Write only newly allocated RW pages in this process. Publish after RX protection and cache flush.
func mapCode(code []byte) (uintptr, func() error, error) {
	size := uintptr(len(code))
	addr, err := windows.VirtualAlloc(0, size, windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return 0, nil, err
	}
	release := func() error { return windows.VirtualFree(addr, 0, windows.MEM_RELEASE) }
	process := windows.CurrentProcess()
	var written uintptr
	if err = windows.WriteProcessMemory(process, addr, &code[0], size, &written); err == nil && written != size {
		err = io.ErrShortWrite
	}
	if err == nil {
		var old uint32
		err = windows.VirtualProtect(addr, size, windows.PAGE_EXECUTE_READ, &old)
	}
	if err == nil {
		if ok, _, e := flushInstructionCache.Call(uintptr(process), addr, size); ok == 0 {
			err = e
		}
	}
	if err != nil {
		return 0, nil, errors.Join(err, release())
	}
	return addr, release, nil
}
