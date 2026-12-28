//go:build !windows && !linux && !dragonfly && !freebsd && !illumos && !netbsd && !openbsd

// 文件 filelease_other.go 为不支持文件锁的宿主平台提供占位实现，
// 避免在缺乏跨进程锁保护时继续操作共享文件。
// File filelease_other.go provides a stub file-locking implementation on unsupported hosts
// to prevent unprotected access to shared files without cross-process locking.

package platform

import (
	"errors"
	"os"
)

// tryLockFile 返回带锁文件路径的不支持错误，避免在缺少跨进程锁的宿主上无保护地继续操作。
// tryLockFile returns an unsupported error carrying the lock file path so callers do not proceed
// without cross-process locking on unsupported hosts.
func tryLockFile(path string, _ LeaseMode, _ int) (func() error, bool, error) {
	return nil, false, &os.PathError{Op: "lock", Path: path, Err: errors.ErrUnsupported}
}
