// dist.go 管理工作区分发根目录 .kaede/dist 的共享/独占租约、逐级安全创建与清理。
// dist.go manages shared/exclusive leases, safe step-by-step directory creation, and cleanup
// for the workspace distribution root .kaede/dist.

package bundle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	platformfs "kaede/internal/platform"
)

// distLeaseName 是整个工作区分发目录共用的锁文件名，与各应用自己的发布锁分离。
// distLeaseName is the workspace-wide lease filename for the dist directory, separate from each
// application's own publish lock.
const distLeaseName = "dist.lock"

// distributionPath 取得共享分发租约后逐级准备平台和配置目录，检测与旧版平铺布局的冲突。
//
// distributionPath acquires the shared dist lease, creates the target and profile directories
// one level at a time, and detects collisions with the legacy flat distribution layout.
func distributionPath(ctx context.Context, root, target, profile string) (_ string, release func() error, resultErr error) {
	state, err := filepath.Abs(filepath.Join(root, ".kaede"))
	if err != nil {
		return "", nil, err
	}
	if err := makeBundleDirectory(state); err != nil {
		return "", nil, err
	}
	// 获取共享租约以允许多个应用并发打包或运行，同时阻止 CleanDist 在使用期间独占清理。
	// Acquire a shared lease so multiple apps may bundle or run concurrently while preventing
	// CleanDist from taking an exclusive lock and deleting files in use.
	unlock, err := platformfs.LeaseFile(ctx, filepath.Join(state, distLeaseName), platformfs.SharedLease)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, unlock())
		}
	}()
	// 逐级创建普通目录（而非 MkdirAll），避免路径中混入符号链接。
	// Create ordinary directories one level at a time (instead of MkdirAll) to reject symlinks.
	base := state
	for _, name := range []string{"dist", target, profile} {
		base = filepath.Join(base, name)
		if err := makeBundleDirectory(base); err != nil {
			return "", nil, err
		}
	}
	if entry, err := os.Lstat(filepath.Join(base, "bundle.json")); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", nil, err
		}
		// 旧版用普通文件 bundle.json 标识发行根目录，新版允许存在同名的应用目录。
		// Legacy layouts stored a regular bundle.json file here; current layouts allow an app directory of that name.
		if entry.Mode().Type() != os.ModeDir {
			return "", nil, fmt.Errorf("bundle profile directory %s overlaps an existing distribution; run kaede clean --dist", base)
		}
	}
	return base, unlock, nil
}

// CleanDist 尝试独占并清理本工作区的分发目录。正在发布或仍有使用者时返回 busy，
// 保留目录内容。
//
// CleanDist attempts to acquire an exclusive lease and remove the workspace dist directory.
// If any publisher or consumer still holds a lease, it reports busy and leaves the directory intact.
func CleanDist(ctx context.Context, root string) (busy bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	state, err := filepath.Abs(filepath.Join(root, ".kaede"))
	if err != nil {
		return false, err
	}
	if exists, err := bundleDirectoryExists(state); err != nil || !exists {
		return false, err
	}
	// 首次发布者可能已经取得租约但尚未创建 dist，必须先非阻塞试锁再判断目录是否存在。
	// acquired == false 且 err == nil 表示仍有发布者或使用者持有租约。
	// A first publisher may hold the lease before dist exists, so try locking non-blockingly first.
	// acquired == false with err == nil means a publisher or consumer currently holds a lease.
	unlock, acquired, err := platformfs.TryLeaseFile(filepath.Join(state, distLeaseName), platformfs.ExclusiveLease)
	if err != nil || !acquired {
		return err == nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dist := filepath.Join(state, "dist")
	if exists, err := bundleDirectoryExists(dist); err != nil || !exists {
		return false, err
	}
	return false, platformfs.RemoveAll(dist)
}

// makeBundleDirectory 创建单级分发目录，路径已存在时仍需确认它是普通目录。
//
// makeBundleDirectory creates a single directory level and verifies it is an ordinary directory
// even when it already exists.
func makeBundleDirectory(name string) error {
	if err := os.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// Mkdir 返回已存在时仍需 Lstat 复核类型，拦截并发创建的同名文件或符号链接。
	// Recheck with Lstat when Mkdir reports already-exists to catch concurrent files or symlinks.
	if exists, err := bundleDirectoryExists(name); err != nil || !exists {
		if err != nil {
			return err
		}
		return &os.PathError{Op: "stat bundle directory", Path: name, Err: os.ErrNotExist}
	}
	return nil
}

// bundleDirectoryExists 区分目录不存在和路径类型错误，
// 拒绝把目录链接当作可替换或可清理的分发目录。
//
// bundleDirectoryExists distinguishes missing paths from non-directory entries, rejecting
// directory symlinks as replaceable or cleanable bundle directories.
func bundleDirectoryExists(name string) (bool, error) {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().Type() != os.ModeDir {
		return false, fmt.Errorf("expected an ordinary bundle directory at %s", name)
	}
	return true, nil
}
