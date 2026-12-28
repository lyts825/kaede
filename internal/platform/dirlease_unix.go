//go:build linux || dragonfly || freebsd || netbsd || openbsd

// 文件 dirlease_unix.go 在支持 flock 的类 Unix 平台上直接对目录描述符加锁，
// 无需创建额外锁文件，并在进程退出或关闭描述符时由内核自动释放。
// File dirlease_unix.go implements directory leases on flock-capable Unix platforms
// by locking the directory descriptor directly without extra lock files; the kernel
// releases the lease when the descriptor closes or the process exits.

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// TryDirectoryLease 直接锁定已有目录，不创建额外锁文件。进程异常终止后，
// 内核会随描述符关闭而释放租约。
// TryDirectoryLease locks an existing directory directly without creating a separate lock file.
// If the process terminates abnormally, the kernel releases the lease when the descriptor closes.
func TryDirectoryLease(path string) (func() error, bool, error) {
	return tryDirectoryLease(path, false)
}

// tryDirectoryLease 用不跨 exec 继承的目录描述符尝试独占锁。默认不跟随末级链接，
// 成功时由返回的函数关闭描述符。
// tryDirectoryLease attempts an exclusive lock on a directory descriptor marked close-on-exec.
// By default it does not follow a trailing symlink; on success, the returned closure closes the descriptor.
func tryDirectoryLease(path string, followLinks bool) (func() error, bool, error) {
	// O_CLOEXEC 防止目录描述符经 exec 泄漏给子进程，避免租约在原进程退出后仍被意外持有。
	// O_CLOEXEC prevents the directory descriptor from leaking across exec into child processes
	// and accidentally holding the lease after the original process exits.
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !followLinks {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, false, &os.PathError{Op: "open directory", Path: path, Err: err}
	}
	acquired, err := tryFlock(fd, ExclusiveLease)
	if !acquired {
		_ = unix.Close(fd)
		if err == nil {
			return nil, false, nil
		}
		return nil, false, &os.PathError{Op: "lock directory", Path: path, Err: err}
	}
	// flock 绑定到打开的文件描述，关闭最后一个描述符即释放独占锁。
	// flock is bound to the open file description; closing the last descriptor releases the exclusive lock.
	return func() error { return unix.Close(fd) }, true, nil
}
