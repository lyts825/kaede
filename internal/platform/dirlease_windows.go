// 文件 dirlease_windows.go 在 Windows 上基于目录的卷序列号与文件索引创建命名互斥对象，
// 实现无需锁文件的跨进程目录租约。
// File dirlease_windows.go implements lock-file-free cross-process directory leases on Windows
// using a named mutex keyed by the directory's volume serial number and file index.

package platform

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// TryDirectoryLease 为已有目录创建命名互斥对象，无需写入锁文件。最后一个句柄关闭后，
// 系统自动回收对象。
// TryDirectoryLease creates a named mutex for an existing directory without writing a lock file.
// The OS automatically reclaims the object once the last handle is closed.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 根据目录句柄取得卷序列号和文件索引，
// 确保同一目录的不同路径共用一个互斥对象。默认拒绝末级重解析点。
// tryDirectoryLease obtains the volume serial number and file index from the directory handle
// so different paths to the same directory share one mutex. Trailing reparse points are rejected by default.
func tryDirectoryLease(path string, followLinks bool) (func() error, bool, error) {
	name, err := windowsPath(path)
	if err != nil {
		return nil, false, err
	}
	// Win32 打开目录句柄必须携带 FILE_FLAG_BACKUP_SEMANTICS；
	// 不跟随链接时叠加 FILE_FLAG_OPEN_REPARSE_POINT，使后续属性检查针对条目本身。
	// Win32 requires FILE_FLAG_BACKUP_SEMANTICS to open a directory handle;
	// add FILE_FLAG_OPEN_REPARSE_POINT when not following links so attribute checks inspect the entry itself.
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS)
	if !followLinks {
		flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	// 放开全部共享模式，避免仅读取目录身份时阻塞其他进程的正常读写或删除。
	// Allow all share modes so reading directory identity does not block normal reads, writes, or deletes by other processes.
	dir, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	// 读取卷序列号与文件索引后立即关闭目录句柄，租约期间仅保留命名互斥句柄。
	// Close the directory handle immediately after reading its volume serial and file index; only the mutex handle is kept for the lease.
	defer windows.CloseHandle(dir)
	var identity windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(dir, &identity); err != nil {
		return nil, false, &os.PathError{Op: "identify directory", Path: path, Err: err}
	}
	if identity.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || !followLinks && identity.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, false, fmt.Errorf("expected a local directory at %s", path)
	}
	// 使用 Global\ 命名空间配合“卷序列号 + 64 位文件索引”，
	// 使跨会话、不同大小写或不同别名路径指向同一目录时争用同一个互斥对象。
	// Use the Global\ namespace with the volume serial number and 64-bit file index
	// so cross-session, differently cased, or aliased paths to the same directory contend on the same mutex.
	mutexName, err := windows.UTF16PtrFromString(fmt.Sprintf(`Global\kaede-project-%08x-%08x%08x`,
		identity.VolumeSerialNumber, identity.FileIndexHigh, identity.FileIndexLow))
	if err != nil {
		return nil, false, err
	}
	// 只有首次创建该对象的进程能继续。用句柄存活期表示租约，
	// 避免依赖特定操作系统线程对互斥量的所有权。
	// Only the process that creates the object first may proceed. Handle lifetime represents the lease,
	// avoiding dependence on OS-thread mutex ownership.
	mutex, err := windows.CreateMutex(nil, false, mutexName)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return nil, false, windows.CloseHandle(mutex)
	}
	if err != nil {
		return nil, false, &os.PathError{Op: "lock directory", Path: path, Err: err}
	}
	return func() error { return windows.CloseHandle(mutex) }, true, nil
}
