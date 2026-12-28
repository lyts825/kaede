// 文件 fs_windows.go 提供 Windows 平台的文件/目录发布、长路径转换、
// 共享冲突探测与重试判定原语。
// File fs_windows.go provides Windows file/directory publication, long-path conversion,
// sharing-conflict probing, and retry-classification primitives.

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// fileAddSubdirectory 表示目录新增子目录权限位，在 Win32 中与 FILE_APPEND_DATA 复用同一位。
// fileAddSubdirectory represents the directory add-subdirectory access right, sharing the same bit as FILE_APPEND_DATA in Win32.
const fileAddSubdirectory = windows.FILE_APPEND_DATA // 目录的新增子目录权限使用同一位。 / Same bit as adding a subdirectory to a directory.

// renameFile 用允许替换并请求写穿的移动操作更新目标文件。
// renameFile updates the destination using MoveFileEx with replace-existing and write-through flags.
func renameFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

// publishNewFile 不设置替换标志，避免覆盖并发创建的同名目标。
// publishNewFile omits the replace flag to avoid overwriting a concurrently created target with the same name.
func publishNewFile(from, to string) error {
	return moveFile(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

// publishDirectoryStage 用禁止替换的方式发布暂存目录，
// 并单独处理目录移动可能遇到的短暂占用。
// publishDirectoryStage publishes the staging directory without replacement,
// with extra handling for transient locks encountered when moving directories.
func publishDirectoryStage(from, to string) error {
	return retryDirectoryPublication(from, to, publishNewFile)
}

// retryDirectoryPublication 先按通用规则重试。若最终仍被拒绝访问，
// 只在目标缺失、权限足够且源和目标父目录同卷时再试一次。
// retryDirectoryPublication retries using the standard policy first. If access is still denied,
// it performs one extra attempt only when the destination is missing, permissions suffice, and both share a volume.
func retryDirectoryPublication(from, to string, move func(string, string) error) error {
	try := func() error { return move(from, to) }
	err := retryFileOperation(try)
	// 只有确认出现共享或锁冲突时才延长等待。持续占用时保留原目录并返回错误。
	// Extend the bounded wait only for a confirmed sharing or lock
	// conflict. A long-running reader must not force a partial swap.
	if err != nil && retryableFileError(err) {
		err = retryFileOperation(try)
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return err
	}
	// 引发共享冲突的句柄可能已在探测前关闭。移走旧目录和移入新目录时，
	// 额外重试都不能覆盖现有目标。
	// 仅在目标确实不存在、源可删除、目标父目录可建子目录且二者位于同一卷时做一次额外重试，
	// 避免把真实权限错误或目标已存在冲突误当作短暂占用。
	// A handle can close before probing. Neither moving the old tree aside nor
	// installing the staged tree may overwrite an existing destination.
	// Retry once only when the target truly does not exist, the source is deletable, the destination parent
	// allows subdirectory creation, and both reside on the same volume, avoiding masking real permission or existence errors.
	if _, statErr := fileAttributes(to); !errors.Is(statErr, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	volume, ok := directoryVolumeWithAccess(from, windows.DELETE)
	if !ok {
		return err
	}
	destinationVolume, ok := directoryVolumeWithAccess(filepath.Dir(to), fileAddSubdirectory)
	if !ok || volume != destinationVolume {
		return err
	}
	// Allow a short-lived directory lock to clear before the one
	// additional attempt. The move still rejects an existing target.
	time.Sleep(fileRetryDelay)
	return move(from, to)
}

// moveFile 为 MoveFileEx 转换两个路径。失败时保留原始路径和错误，
// 供上层进一步区分权限与共享冲突。
// moveFile converts both paths for MoveFileEx and preserves the original paths and error
// so callers can distinguish permission errors from sharing conflicts.
func moveFile(from, to string, flags uint32) error {
	source, err := windowsPath(from)
	if err == nil {
		var dest *uint16
		dest, err = windowsPath(to)
		if err == nil {
			err = windows.MoveFileEx(source, dest, flags)
		}
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// syncDirectory 在 Windows 上无需额外操作。Win32 缺少目录 fsync，
// 移动操作已通过 MOVEFILE_WRITE_THROUGH 请求写穿。
// syncDirectory is a no-op on Windows because Win32 lacks directory fsync
// and move operations already request MOVEFILE_WRITE_THROUGH.
func syncDirectory(string) error {
	return nil
}

// retryableFileError 判断文件操作是否值得重试。直接识别共享和锁冲突，
// 对笼统的拒绝访问错误再检查相关路径。
// retryableFileError decides whether a file operation is worth retrying.
// Sharing and lock violations qualify directly; generic access-denied errors trigger path probing.
func retryableFileError(err error) bool {
	if sharingConflict(err) {
		return true
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return false
	}
	// 访问控制表或文件属性也可能永久拒绝访问。只请求打开相关路径来探测删除共享情况，
	// 不修改条目。
	// ACLs or file attributes may permanently deny access. Probe delete-sharing by opening the paths without modifying entries.
	var link *os.LinkError
	if errors.As(err, &link) {
		return renameSharingConflict(link.Old, link.New)
	}
	var path *os.PathError
	return errors.As(err, &path) && sharingConflict(probeFileAccess(path.Path, windows.DELETE))
}

// sharingConflict 区分 Windows 明确报告的共享或锁冲突与普通访问错误。
// sharingConflict distinguishes explicit Windows sharing/lock violations from ordinary access errors.
func sharingConflict(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// renameSharingConflict 先检查移动两端的共享情况。只有源目录本身可操作且目标缺失时，
// 才继续排查子项占用。
// renameSharingConflict checks sharing on both endpoints first.
// It inspects child entries only when the source directory is accessible and the destination is absent.
func renameSharingConflict(from, to string) bool {
	fromErr := probeFileAccess(from, windows.DELETE)
	toErr := probeFileAccess(to, windows.DELETE)
	if sharingConflict(fromErr) || sharingConflict(toErr) {
		return true
	}
	// 源目录不可访问或目标已存在时，拒绝访问更可能是真实权限或冲突问题，不再下探子项。
	// If the source is inaccessible or the target exists, access-denied is likely a real permission or conflict error; do not probe children.
	if fromErr != nil || !errors.Is(toErr, os.ErrNotExist) {
		return false
	}
	attrs, err := fileAttributes(from)
	if err != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	// 对目录而言 FILE_APPEND_DATA 对应创建子目录的权限。目标父目录明确拒绝该权限时，
	// 不能因源子项忙碌而反复重试。
	// For directories, FILE_APPEND_DATA corresponds to creating subdirectories.
	// If the destination parent denies it, do not retry due to busy source children.
	if err := probeFileAccess(filepath.Dir(to), fileAddSubdirectory); err != nil {
		return false
	}
	return directorySharingConflict(from)
}

// directorySharingConflict 查找源目录下禁止共享删除的句柄。
// 此类句柄可能让整个目录的移动只报拒绝访问。
// directorySharingConflict searches under the source directory for handles that disallow delete sharing,
// which can cause moving the parent directory to fail with a generic access-denied error.
func directorySharingConflict(root string) bool {
	// 广度优先检查最多 128 个条目以限制大型目录树的探测开销；
	// 跳过重解析点防止越界或循环，只有明确发现共享或锁冲突才允许重试。
	// Breadth-first scan up to 128 entries to bound probing cost on large trees;
	// skip reparse points to avoid escaping or loops, and allow retry only on explicit sharing/lock violations.
	remaining := 128
	dirs := []string{root}
	for len(dirs) != 0 && remaining > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		attrs, err := fileAttributes(dir)
		if err != nil || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			continue
		}
		entries, err := os.Open(dir)
		if err != nil {
			continue
		}
		items, _ := entries.ReadDir(remaining)
		_ = entries.Close()
		remaining -= len(items)
		for _, item := range items {
			path := filepath.Join(dir, item.Name())
			attrs, err := fileAttributes(path)
			if err != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				continue
			}
			if sharingConflict(probeFileAccess(path, windows.DELETE)) {
				return true
			}
			if attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
				dirs = append(dirs, path)
			}
		}
	}
	return false
}

// fileAttributes 通过支持长路径的 Win32 接口读取目录、只读和重解析点等属性。
// fileAttributes reads attributes such as directory, read-only, and reparse-point flags via a long-path-aware Win32 API.
func fileAttributes(path string) (uint32, error) {
	name, err := windowsPath(path)
	if err != nil {
		return 0, err
	}
	return windows.GetFileAttributes(name)
}

// probeFileAccess 临时以指定权限打开路径后立即关闭，探测访问能力而不执行实际改名或删除。
// probeFileAccess briefly opens the path with the requested access and closes it immediately
// to test accessibility without performing an actual rename or delete.
func probeFileAccess(path string, access uint32) error {
	handle, err := openFileForAccess(path, access)
	if err != nil {
		return err
	}
	return windows.CloseHandle(handle)
}

// directoryVolumeWithAccess 在同一个句柄上验证访问权限、目录属性和卷序列号。
// 只读目录、重解析点及无法识别的卷都不参与额外重试。
// directoryVolumeWithAccess validates access rights, directory attributes, and the volume serial number on one handle.
// Read-only directories, reparse points, and unrecognized volumes are excluded from the extra retry.
func directoryVolumeWithAccess(path string, access uint32) (uint32, bool) {
	handle, err := openFileForAccess(path, access|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, false
	}
	const excluded = windows.FILE_ATTRIBUTE_READONLY | windows.FILE_ATTRIBUTE_REPARSE_POINT
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&excluded != 0 {
		return 0, false
	}
	return info.VolumeSerialNumber, info.VolumeSerialNumber != 0
}

// openFileForAccess 打开现有条目本身，允许其他进程共享读、写和删除，
// 避免探测操作引入新的占用。
// openFileForAccess opens the existing entry itself with full read, write, and delete sharing
// so probing does not introduce new contention.
func openFileForAccess(path string, access uint32) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// windowsPath 转换为 Win32 所需的绝对 UTF-16 路径。
// 为较长的本地路径和 UNC 路径分别添加扩展前缀，保留已有设备路径。
// windowsPath converts path to an absolute UTF-16 path suitable for Win32 APIs,
// adding extended-length prefixes for long local and UNC paths while preserving existing device paths.
func windowsPath(path string) (*uint16, error) {
	if path == "" {
		return nil, windows.ERROR_PATH_NOT_FOUND
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// 接近 Win32 MAX_PATH(260) 的目录路径从 248 起附加扩展前缀 \\?\，
	// 并为 UNC 路径转换成 \\?\UNC\ 写法；已带扩展前缀或设备前缀的路径保持原样。
	// Prepend \\?\ starting at length 248 (approaching Win32 MAX_PATH 260),
	// rewriting UNC paths to \\?\UNC\; leave paths that already carry extended or device prefixes untouched.
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if strings.HasPrefix(path, `\\`) {
			path = `\\?\UNC\` + path[2:]
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}
