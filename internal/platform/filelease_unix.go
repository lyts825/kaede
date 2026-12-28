//go:build linux || dragonfly || freebsd || illumos || netbsd || openbsd

// 文件 filelease_unix.go 在支持 flock 的类 Unix 平台上实现非阻塞文件锁租约，
// 并兼容部分 NFS 实现对独占锁可写描述符的要求。
// File filelease_unix.go implements non-blocking file lease locking on flock-capable Unix platforms,
// including a fallback for NFS implementations that require writable descriptors for exclusive locks.

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile 打开并尝试锁定文件。成功时保留描述符直到调用方关闭，
// 竞争或出错时立即关闭并保留清理错误。
// tryLockFile opens and attempts to lock the file. On success it keeps the descriptor open until the caller
// releases it; on contention or error it closes the file immediately and preserves any cleanup error.
func tryLockFile(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, false, err
	}
	acquired, err := tryFlock(int(file.Fd()), mode)
	if acquired {
		return file.Close, true, nil
	}
	// 部分 NFS 实现要求独占 flock 使用可写描述符。本地仍优先沿用只读打开，
	// 只有出现相应错误且所有者具备读写权限时才改用读写模式重试；
	// 递归调用已带 O_RDWR，最多重试一次。
	// Some NFS implementations require a writable descriptor for an exclusive flock.
	// Keep opening read-only by default locally, retrying with O_RDWR only on EIO/EBADF when the owner
	// has read/write permissions; the recursive call carries O_RDWR so it retries at most once.
	if mode == ExclusiveLease && flags&os.O_RDWR == 0 && (errors.Is(err, unix.EIO) || errors.Is(err, unix.EBADF)) {
		if info, statErr := file.Stat(); statErr == nil && info.Mode().Perm()&0o600 == 0o600 {
			if err := file.Close(); err != nil {
				return nil, false, err
			}
			return tryLockFile(path, mode, flags|os.O_RDWR)
		}
	}
	if err != nil {
		err = &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return nil, false, errors.Join(err, file.Close())
}

// tryFlock 非阻塞地请求共享或独占锁。系统调用被信号中断时重试，
// 锁已被占用时返回 false 和空错误。
// tryFlock requests a shared or exclusive flock non-blockingly.
// It retries on signal interruption (EINTR) and returns (false, nil) when the lock is already held.
func tryFlock(fd int, mode LeaseMode) (bool, error) {
	flags := unix.LOCK_SH | unix.LOCK_NB
	if mode == ExclusiveLease {
		flags = unix.LOCK_EX | unix.LOCK_NB
	}
	for {
		err := unix.Flock(fd, flags)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		// EWOULDBLOCK（与 Linux/BSD 的 EAGAIN 同值）表示锁正被其他描述符持有，不属于异常错误。
		// EWOULDBLOCK (same value as EAGAIN on Linux/BSD) indicates contention with another descriptor, not an unexpected error.
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}
		return err == nil, err
	}
}
