//go:build !windows

// purge_other.go 实现非 Windows 平台上的缓存清理条目校验与旧版锁文件独占租约逻辑。
// purge_other.go implements cache purge entry validation and legacy lock-file
// exclusive leasing on non-Windows platforms.

package platform

import (
	"errors"
	"os"
)

// plainPurgeEntry 通过 Lstat 只接受常规文件和目录，不跟随末级链接。
// plainPurgeEntry checks via Lstat that path refers to a regular file or
// directory without following a trailing symlink.
func plainPurgeEntry(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && (info.Mode().IsRegular() || info.IsDir())
}

// tryPurgeFileLease 尝试独占旧版锁文件。预演时不创建缺失的文件，
// 实际清理后可以在仍持锁的情况下移除文件名。
// tryPurgeFileLease attempts to acquire an exclusive lease on a legacy lock
// file. In dry-run mode it avoids creating a missing file; during an actual
// purge it returns a removal callback that unlinks the name while the lock is
// still held.
func tryPurgeFileLease(path string, dryRun bool) (*purgeFileLease, bool, error) {
	flags := os.O_RDONLY
	if !dryRun {
		flags |= os.O_CREATE
	}
	release, acquired, err := tryFileLease(path, ExclusiveLease, flags)
	// 预演模式下锁文件不存在说明没有旧版读者占用，且不得副作用创建该文件。
	// In dry-run mode, a missing lock file means no legacy reader holds it and
	// the file must not be created as a side effect.
	if dryRun && errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	// acquired 为 false 且 err 为 nil 表示正常竞争，返回 busy=true。
	// When acquired is false and err is nil, another holder owns the lock
	// (normal contention), so report busy=true.
	if err != nil || !acquired {
		return nil, err == nil, err
	}
	return &purgeFileLease{close: release, remove: func() error { return Remove(path) }}, false, nil
}
