// publish.go 实现带应用级独占锁、中断恢复与暂存目录原子替换的分发发布流程。
// publish.go implements transactional bundle publishing with per-app exclusive locks,
// crash recovery, and staged directory replacement.

package bundle

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	platformfs "kaede/internal/platform"
)

// publish 按应用名取得独占锁，恢复可能中断的发布，写好完整暂存目录后再替换目标。
// 成功时把锁的释放权交给使用方，失败时由当前调用负责解锁。
//
// publish acquires an exclusive per-application lock, recovers any interrupted publication,
// writes into a fresh staging directory, and swaps it into place. On success ownership of the
// unlock function transfers to the caller; on failure publish releases the lock itself.
func publish(ctx context.Context, base, name string, write func(string) error) (release func() error, resultErr error) {
	dest := filepath.Join(base, name)
	// 按小写应用名的 SHA-256 前 8 字节构造隔离工作目录，既避免大小写冲突也避开合法应用名空间。
	// Derive the work directory from the first 8 bytes of SHA-256(lower(name)) to avoid case
	// collisions and stay outside the valid application namespace.
	id := sha256.Sum256([]byte(strings.ToLower(name)))
	work := filepath.Join(base, fmt.Sprintf(".kaede-publish-%x", id[:8]))
	if err := makeBundleDirectory(work); err != nil {
		return nil, err
	}
	// 调用方已持有外层 dist.lock 共享租约，这里再取内层应用级独占锁；失败时由 defer 解锁。
	// The caller already holds the shared dist.lock; acquire the inner exclusive app lock and
	// release it via defer if anything fails.
	unlock, err := platformfs.LeaseFile(ctx, filepath.Join(work, "lock"), platformfs.ExclusiveLease)
	if err != nil {
		return nil, fmt.Errorf("lock distribution %s: %w", dest, err)
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, unlock())
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	backup := filepath.Join(work, "previous")
	for _, dir := range []string{dest, backup} {
		if _, err := bundleDirectoryExists(dir); err != nil {
			return nil, err
		}
	}
	// 先恢复旧版本再清理上次遗留的暂存目录，避免在新版本写入失败时丢失可用版本。
	// Recover any previous version before cleaning stale staging data so a failed rebuild never
	// loses the last working bundle.
	hasDest, err := platformfs.RecoverDirectory(dest, backup)
	if err != nil {
		return nil, err
	}
	// 在全新暂存目录内构建发行物，defer 确保写入或取消失败时清理未发布的半成品。
	// Build the bundle inside a fresh stage directory and clean up partial output on return.
	stage := filepath.Join(work, "stage")
	if _, err := bundleDirectoryExists(stage); err != nil {
		return nil, err
	}
	if err := platformfs.RemoveAll(stage); err != nil {
		return nil, err
	}
	if err := os.Mkdir(stage, 0o755); err != nil {
		return nil, err
	}
	defer platformfs.RemoveAll(stage)
	if err := write(stage); err != nil {
		return nil, err
	}
	unchanged := hasDest && sameBundle(ctx, stage, dest)
	// 替换前再次检查取消状态，减少被取消调用落地新版本的机会。
	// Recheck context cancellation right before swapping to avoid publishing after cancellation.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if unchanged {
		return unlock, nil
	}
	if err := platformfs.PublishDirectory(stage, dest, backup, hasDest); err != nil {
		return nil, err
	}
	return unlock, nil
}
