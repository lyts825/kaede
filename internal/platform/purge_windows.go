// purge_windows.go 实现 Windows 平台上的缓存清理条目属性校验与基于句柄的旧版锁文件租约。
// purge_windows.go implements Windows cache purge entry attribute checks and
// handle-based exclusive leasing for legacy lock files.

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// plainPurgeEntry 排除重解析点和无法确认属性的条目，文件或目录类型由调用方另行核对。
// plainPurgeEntry rejects reparse points and entries whose attributes cannot be
// confirmed; callers verify whether the entry is a file or directory separately.
func plainPurgeEntry(path string) bool {
	attrs, err := fileAttributes(path)
	return err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// tryPurgeFileLease 在同一 Windows 句柄上核实文件类型并申请独占锁。预演只打开已有文件，
// 正式清理还要请求删除权限。
// tryPurgeFileLease verifies the file type and requests an exclusive lock on
// the same Windows handle. Dry-run mode only opens existing files, whereas an
// actual purge also requests DELETE access so the file can be unlinked by handle.
func tryPurgeFileLease(path string, dryRun bool) (*purgeFileLease, bool, error) {
	name, err := windowsPath(path)
	if err != nil {
		return nil, false, err
	}
	// 预演只打开已存在的锁文件而不创建；正式清理叠加 DELETE 权限以供后续按原句柄标记删除。
	// Dry-run opens only existing lock files without creating them; actual purge
	// adds DELETE access so removal can target the exact opened handle.
	access, disposition := uint32(windows.GENERIC_READ), uint32(windows.OPEN_EXISTING)
	if !dryRun {
		access |= windows.DELETE
		disposition = windows.OPEN_ALWAYS
	}
	// FILE_FLAG_OPEN_REPARSE_POINT 避免打开时跟随符号链接或联接。
	// FILE_FLAG_OPEN_REPARSE_POINT prevents following symlinks or junctions on open.
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if dryRun && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if sharingConflict(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, &os.PathError{Op: "open cache lock", Path: path, Err: err}
	}
	// 在已打开的句柄上复核不是重解析点也不是目录，消除路径检查与打开之间的竞态窗口。
	// Re-check via the opened handle that it is neither a reparse point nor a
	// directory, closing the TOCTOU window between path inspection and open.
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(handle)
		if err == nil {
			err = windows.ERROR_INVALID_PARAMETER
		}
		return nil, false, &os.PathError{Op: "verify cache lock", Path: path, Err: err}
	}
	acquired, err := tryWindowsFileLock(handle, ExclusiveLease)
	if !acquired {
		_ = windows.CloseHandle(handle)
		if err == nil {
			return nil, true, nil
		}
		return nil, false, &os.PathError{Op: "lock cache", Path: path, Err: err}
	}
	// 通过原句柄标记删除，避免在释放锁后按路径重新定位到其他进程刚创建的同名文件。
	// Mark the file for deletion through the original handle so we never unlink
	// a newly created file of the same name placed there by another process.
	return &purgeFileLease{close: func() error { return windows.CloseHandle(handle) }, remove: func() error {
		deleteFile := byte(1)
		if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1); err != nil {
			return &os.PathError{Op: "remove cache lock", Path: path, Err: err}
		}
		return nil
	}}, false, nil
}
