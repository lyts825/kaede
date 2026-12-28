// 本文件实现缓存级共享/独占租约与通用文件锁重试机制，支持同上下文内的嵌套借用。
// This file implements shared/exclusive cache leases and generic file lock polling with nested borrowing.

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LeaseMode 指定资源可由多个使用者共享，还是必须由当前操作独占。零值为共享模式。
// LeaseMode specifies whether a resource may be shared across users or must be held exclusively; the zero value is shared.
type LeaseMode bool

// 普通缓存使用者之间可共享租约，清理等需要排他的操作使用独占租约。
// 等待锁时按固定间隔重新尝试并检查取消信号。
// Regular cache users share leases while exclusive operations such as cleanup hold an exclusive lease;
// lock contention retries at a fixed interval while checking context cancellation.
const (
	// SharedLease 允许多个缓存读者并行持有。
	// SharedLease allows multiple cache readers to hold the lease concurrently.
	SharedLease LeaseMode = false
	// ExclusiveLease 仅允许单个回收或清理者独占持有。
	// ExclusiveLease allows only a single collector or cleaner to hold the lease exclusively.
	ExclusiveLease LeaseMode = true
	// leaseInterval 为锁竞争时的轮询重试间隔。
	// leaseInterval is the polling retry delay when contending for a lock.
	leaseInterval = 40 * time.Millisecond
	// cacheLeaseName 为缓存根目录下的固定操作锁文件名。
	// cacheLeaseName is the fixed operation lock filename inside the cache root.
	cacheLeaseName = "cache-operation.lock"
)

// cacheLeaseKey 为上下文中的缓存租约提供包内专用键，避免与其他上下文值冲突。
// cacheLeaseKey is a package-private context key for cache leases to avoid collisions with other values.
type cacheLeaseKey struct{}

// cacheLease 跟踪一条命令及其子操作共用的文件锁。
// path、mode 和 release 在构造后不可变；mu 保护 users 和 closed。
// closed 阻止新的借用，users 归零后才真正解锁。
// cacheLease tracks a file lock shared across a command and its nested operations.
// path, mode, and release are immutable after creation; mu guards users and closed.
// closed blocks new borrows, and the underlying lock is released only when users reaches zero.
type cacheLease struct {
	// path 是绝对锁文件路径。
	// path is the absolute path to the lock file.
	path string
	// mode 记录当前持有锁的共享或独占模式。
	// mode records whether the held lock is shared or exclusive.
	mode LeaseMode
	// release 释放底层文件锁并关闭句柄。
	// release unlocks and closes the underlying file lock.
	release func() error
	// mu 保护 users 引用计数和 closed 关闭标志。
	// mu protects the users reference count and closed flag.
	mu sync.Mutex
	// users 统计当前仍持有该租约（含嵌套借用）的调用方数量。
	// users counts active holders of this lease, including nested borrows.
	users int
	// closed 为 true 后拒绝新的嵌套借用请求。
	// closed rejects new nested borrow requests once the outer holder releases.
	closed bool
}

// LeaseCache 在命令使用缓存期间持有共享租约。为保持加锁顺序，先取得此租约，
// 再申请单个缓存对象的租约。
// It acquires a shared lease for the duration of a cache command; to preserve lock ordering,
// acquire this lease before locking individual cache objects.
func LeaseCache(ctx context.Context, cacheDir string) (func() error, error) {
	_, release, err := LeaseCacheContext(ctx, cacheDir, SharedLease)
	return release, err
}

// LeaseCacheContext 返回携带缓存租约的上下文，嵌套操作可借用同一把锁。
// 外层释放后不再接受新借用，最后一个已有使用者退出时才释放底层锁。
// It returns a context carrying the cache lease so nested operations can borrow the same lock.
// After the outer release, new borrows are rejected; the underlying lock is freed when the last user exits.
func LeaseCacheContext(ctx context.Context, cacheDir string, mode LeaseMode) (context.Context, func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, err
	}
	// 上下文已持有缓存租约时直接借用，避免重复争用底层文件锁并校验模式兼容性。
	// If the context already carries a cache lease, borrow it directly after checking path and mode compatibility.
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, mode)
		return ctx, release, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	// 非阻塞尝试并在竞争时按 leaseInterval 退避轮询，以便及时响应上下文取消。
	// Poll non-blockingly with leaseInterval backoff on contention so context cancellation stays responsive.
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		release, acquired, err := tryCacheOperation(path, mode)
		if err != nil {
			return nil, nil, err
		}
		if acquired {
			ctx, release := withCacheLease(ctx, path, mode, release)
			return ctx, release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryCollectCache 仅在没有其他使用者时取得独占租约。
// 整个回收过程及各项子清理都必须在该租约内完成。
// It acquires an exclusive lease only when no other user holds one;
// the entire collection pass and all sub-cleanups must complete within that lease.
func TryCollectCache(cacheDir string) (release func() error, acquired bool, err error) {
	_, release, acquired, err = TryCollectCacheContext(context.Background(), cacheDir)
	return release, acquired, err
}

// TryCollectCacheContext 只尝试一次独占缓存，并向子清理返回可复用的上下文。
// 正常竞争时 acquired 为 false，错误为空。
// It attempts once to acquire an exclusive cache lease and returns a reusable context for sub-cleanups.
// On ordinary contention, acquired is false and err is nil.
func TryCollectCacheContext(ctx context.Context, cacheDir string) (context.Context, func() error, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	path, err := cacheLeasePath(cacheDir)
	if err != nil {
		return nil, nil, false, err
	}
	// 嵌套借用若因路径不一致、模式不足或已释放而报错，acquired 必须为 false，
	// 防止调用方把语义错误当作普通锁竞争。
	// When a nested borrow fails (wrong path, insufficient mode, or closed lease), acquired must be false
	// so callers do not confuse semantic errors with normal lock contention.
	if lease, ok := ctx.Value(cacheLeaseKey{}).(*cacheLease); ok {
		release, err := lease.borrow(path, ExclusiveLease)
		return ctx, release, err == nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, false, err
	}
	release, acquired, err := tryCacheOperation(path, ExclusiveLease)
	if !acquired || err != nil {
		return nil, nil, false, err
	}
	ctx, release = withCacheLease(ctx, path, ExclusiveLease, release)
	return ctx, release, true, nil
}

// withCacheLease 把首次获取计为一个使用者，返回的释放函数只生效一次，
// 并在减少计数前关闭新的借用入口。
// It wraps the initial acquisition with user count 1; the returned release function runs at most once
// and marks the lease closed before decrementing the count.
func withCacheLease(ctx context.Context, path string, mode LeaseMode, release func() error) (context.Context, func() error) {
	lease := &cacheLease{path: path, mode: mode, release: release, users: 1}
	return context.WithValue(ctx, cacheLeaseKey{}, lease), sync.OnceValue(func() error {
		lease.mu.Lock()
		defer lease.mu.Unlock()
		lease.closed = true
		return lease.releaseUser()
	})
}

// borrow 只复用相同路径且权限足够的活动租约。拒绝在嵌套调用中将共享锁升级为独占锁，
// 避免等待自身释放。
// It reuses only an active lease for the same path with sufficient mode, refusing to upgrade
// a shared lock to exclusive in a nested call to avoid self-deadlock.
func (l *cacheLease) borrow(path string, mode LeaseMode) (func() error, error) {
	if path != l.path {
		return nil, fmt.Errorf("cache %s is outside the lease for %s", filepath.Dir(path), filepath.Dir(l.path))
	}
	if mode == ExclusiveLease && l.mode != ExclusiveLease {
		return nil, fmt.Errorf("exclusive cache lease required for %s", filepath.Dir(path))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, fmt.Errorf("cache lease has been released for %s", filepath.Dir(path))
	}
	l.users++
	return sync.OnceValue(func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.releaseUser()
	}), nil
}

// releaseUser 由持有 mu 的调用方执行。只有最后一个使用者负责释放底层锁并接收释放错误。
// Callers must hold mu. Only the last active user releases the underlying lock and returns its error.
func (l *cacheLease) releaseUser() error {
	l.users--
	if l.users == 0 {
		return l.release()
	}
	return nil
}

// tryCacheOperation 先取得目录租约，再尝试锁定缓存操作文件。
// 两步中的任一步失败都要回收已取得的资源。
// It first takes a short directory lease and then tries to lock the cache operation file,
// rolling back any acquired resource if either step fails.
func tryCacheOperation(lockPath string, mode LeaseMode) (func() error, bool, error) {
	// 清空缓存时可能替换旧锁文件。短期目录租约防止新命令在切换期间锁到另一个文件，
	// 允许跟随末级链接以兼容被重定向的缓存根目录；成功后立即释放目录租约，只长期保留文件租约。
	// Purging may replace the old lock file. The short directory lease prevents new commands from locking
	// a different inode during the swap (following a trailing link for redirected cache roots), and is
	// released immediately afterward so only the file lease stays held.
	admit, acquired, err := tryDirectoryLease(filepath.Dir(lockPath), true)
	if err != nil || !acquired {
		return nil, false, err
	}
	release, acquired, err := TryLeaseFile(lockPath, mode)
	if err := errors.Join(err, admit()); err != nil {
		// 若文件锁已取得但释放目录租约失败，仍须回滚文件锁避免句柄泄漏。
		// If the file lock was acquired before releasing the directory lease failed, unlock it to avoid leaks.
		if release != nil {
			err = errors.Join(err, release())
		}
		return nil, false, err
	}
	return release, acquired, nil
}

// cacheLeasePath 用缓存目录的绝对路径定位固定锁文件。拒绝空路径，
// 以免隐式使用当前工作目录。
// It resolves the fixed lock file path under the absolute cache directory, rejecting empty paths
// to avoid implicitly using the current working directory.
func cacheLeasePath(cacheDir string) (string, error) {
	if cacheDir == "" {
		return "", errors.New("cache directory is empty")
	}
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(cacheDir, cacheLeaseName), nil
}

// LeaseFile 等待文件租约或上下文取消。父目录必须存在，
// 其他进程可能使用锁文件期间应保持其路径不变。
// It waits until the file lease is acquired or ctx is canceled. The parent directory must exist,
// and the lock file path must remain stable while other processes may use it.
func LeaseFile(ctx context.Context, path string, mode LeaseMode) (func() error, error) {
	return LeaseFileWithFlags(ctx, path, mode, os.O_RDONLY|os.O_CREATE)
}

// LeaseFileWithFlags 由调用方按 os.OpenFile 的约定选择创建和访问标志。只在竞争时等待，
// 打开或加锁失败直接返回。
// It lets callers specify os.OpenFile creation and access flags; it waits only on lock contention
// and returns open or locking errors immediately.
func LeaseFileWithFlags(ctx context.Context, path string, mode LeaseMode, flags int) (func() error, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, acquired, err := tryFileLease(path, mode, flags)
		if err != nil || acquired {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(leaseInterval):
		}
	}
}

// TryLeaseFile 在与 LeaseFile 相同的固定文件上尝试一次加锁，
// 用 acquired 区分正常竞争和实际错误。
// It makes a single non-blocking lock attempt on the same file convention as LeaseFile,
// using acquired to distinguish ordinary contention from real errors.
func TryLeaseFile(path string, mode LeaseMode) (release func() error, acquired bool, err error) {
	return tryFileLease(path, mode, os.O_RDONLY|os.O_CREATE)
}

// tryFileLease 加锁前拒绝已存在的非常规文件。成功后包装释放函数，
// 避免重复解锁或关闭同一个句柄。
// It rejects existing non-regular files before locking and wraps the release callback with sync.OnceValue
// so the handle is never unlocked or closed twice.
func tryFileLease(path string, mode LeaseMode, flags int) (func() error, bool, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("expected a regular lock file at %s", path)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	release, acquired, err := tryLockFile(path, mode, flags)
	if acquired {
		release = sync.OnceValue(release)
	}
	return release, acquired, err
}
