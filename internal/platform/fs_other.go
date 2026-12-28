//go:build !windows

// 文件 fs_other.go 提供非 Windows 平台的文件与目录发布、目录同步及重试判定原语。
// File fs_other.go provides file and directory publication, directory syncing,
// and retry-classification primitives on non-Windows platforms.

package platform

import (
	"errors"
	"os"
)

// renameFile 按宿主系统的重命名语义在同一文件系统中切换路径。
// renameFile switches paths within the same filesystem using the host's rename semantics.
func renameFile(from, to string) error {
	return os.Rename(from, to)
}

// publishNewFile 用硬链接原子地创建目标名称，已有目标会使操作失败。暂存名称由调用方清理。
// publishNewFile atomically creates the destination via a hard link, failing if it already exists.
// The caller cleans up the staging name.
func publishNewFile(from, to string) error {
	return os.Link(from, to)
}

// publishDirectoryStage 在调用方持有目标锁的前提下，将暂存目录重命名到最终位置。
// publishDirectoryStage renames the staging directory into place while the caller holds the target lock.
func publishDirectoryStage(from, to string) error {
	return rename(from, to)
}

// syncDirectory 同步文件名或目录项变更，关闭句柄时的错误也一并返回。
// syncDirectory flushes directory entry changes and also returns any error from closing the handle.
func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// retryableFileError 非 Windows 平台直接报告文件操作错误，
// 不套用 Windows 的共享冲突重试规则。
// retryableFileError reports file operation errors directly on non-Windows platforms
// without applying Windows sharing-conflict retry rules.
func retryableFileError(error) bool {
	return false
}
