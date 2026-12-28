//go:build !windows && !linux && !dragonfly && !freebsd && !netbsd && !openbsd

// 文件 dirlease_other.go 为不支持目录租约的宿主平台提供占位实现，
// 明确返回错误而不是伪装成锁竞争。
// File dirlease_other.go provides stub directory lease functions for hosts without support,
// returning an explicit error instead of pretending the directory is contended.

package platform

import "errors"

// TryDirectoryLease 为已有目录提供与其他平台一致的租约入口，在缺少实现的宿主上明确报错。
// TryDirectoryLease exposes the same directory lease entry point as other platforms
// and reports an explicit error on hosts lacking an implementation.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 无法保证目录互斥时报告不支持，
// 调用方不能将其当作其他进程占用并无限重试。
// tryDirectoryLease reports that directory leases are unsupported when mutual exclusion cannot be guaranteed,
// so callers do not mistake this error for contention by another process and retry forever.
func tryDirectoryLease(string, bool) (func() error, bool, error) {
	return nil, false, errors.New("directory leases are unavailable on this host")
}
