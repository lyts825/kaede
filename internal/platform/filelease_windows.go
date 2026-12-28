// 文件 filelease_windows.go 在 Windows 上通过 LockFileEx/UnlockFileEx 的单字节区间锁
// 实现跨进程文件租约，释放时先显式解锁再关闭句柄。
// File filelease_windows.go implements cross-process file leases on Windows via a single-byte
// range lock using LockFileEx/UnlockFileEx, explicitly unlocking before closing the handle.

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// tryLockFile 将租约绑定到打开的文件句柄，释放时先解除字节区间锁再关闭文件，
// 并合并两步可能产生的错误。
// tryLockFile binds the lease to the open file handle; releasing unlocks the byte-range lock
// before closing the file and joins any errors from both steps.
func tryLockFile(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, false, err
	}
	handle := windows.Handle(file.Fd())
	acquired, err := tryWindowsFileLock(handle, mode)
	if !acquired {
		if err != nil {
			err = &os.PathError{Op: "lock", Path: path, Err: err}
		}
		return nil, false, errors.Join(err, file.Close())
	}
	return func() error {
		// 先显式解锁再关闭句柄，确保即使句柄被意外复制也能确定性地释放字节区间锁。
		// Unlock explicitly before closing the handle so the byte-range lock is released deterministically
		// even if the handle was duplicated elsewhere.
		err := windows.UnlockFileEx(handle, 0, 1, 0, &windows.Overlapped{})
		return errors.Join(err, file.Close())
	}, true, nil
}

// tryWindowsFileLock 以立即返回模式申请字节区间锁。
// 共享冲突、锁冲突和未立即完成的请求都按竞争处理。
// tryWindowsFileLock requests a byte-range lock in fail-immediately mode.
// Sharing violations, lock violations, and pending I/O are all treated as contention.
func tryWindowsFileLock(handle windows.Handle, mode LeaseMode) (bool, error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if mode == ExclusiveLease {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	// 沿用早期 kaede 版本从偏移 0 开始的单字节锁区间，保证不同版本之间仍能互斥。
	// Retain the single-byte lock range at offset 0 from earlier kaede versions for mutual exclusion across versions.
	err := windows.LockFileEx(handle, flags, 0, 1, 0, &windows.Overlapped{})
	if sharingConflict(err) || errors.Is(err, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return err == nil, err
}
