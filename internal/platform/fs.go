// Package platform 封装 kaede 共用的宿主差异，
// 包括文件发布与恢复、跨进程租约、进程管理和受限工具执行。
// Package platform encapsulates shared host-specific behavior for kaede,
// including atomic file/directory publishing and recovery, cross-process leases,
// process management, and confined tool execution.
package platform

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// WriteFile 先把完整字节写入目标旁的临时文件，再通过同卷重命名替换目标。
// WriteFile writes all bytes to a temporary file alongside the destination and replaces it via same-volume rename.
func WriteFile(path string, data []byte, mode fs.FileMode) error {
	return AtomicWrite(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	})
}

// AtomicWrite 创建缺失的父目录，在目标所在目录中调用 write。
// 只有写入、设置权限、同步和关闭均成功后才发布新内容。
// AtomicWrite creates missing parent directories and invokes write in the destination's directory.
// New contents are published only after write, chmod, sync, and close all succeed.
func AtomicWrite(path string, mode fs.FileMode, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeStagedFile(path, mode, write, Rename)
}

// CreateFile 仅在目标不存在时发布新文件。若发布后父目录同步失败，仍返回 created=true，
// 调用方不能仅凭错误认定目标未创建。
// CreateFile publishes a new file only if the destination does not already exist.
// If syncing the parent directory fails after publishing, it still returns created=true,
// so callers must not assume the target was not created solely from the error.
func CreateFile(path string, data []byte, mode fs.FileMode) (created bool, err error) {
	err = writeStagedFile(path, mode, func(out io.Writer) error {
		_, err := out.Write(data)
		return err
	}, func(from, to string) error {
		created, err = PublishNewFile(from, to)
		return err
	})
	return created, err
}

// PublishNewFile 将已同步并关闭的暂存文件发布到空闲路径。布尔值反映目标是否已经创建，
// 目录同步错误另行返回。
// PublishNewFile publishes a synced, closed staging file to an unoccupied destination path.
// The boolean indicates whether the target was created; any directory sync error is returned separately.
func PublishNewFile(stage, dest string) (published bool, err error) {
	if err := retryFileOperation(func() error { return publishNewFile(stage, dest) }); err != nil {
		return false, err
	}
	return true, syncDirectory(filepath.Dir(dest))
}

// writeStagedFile 统一执行暂存、同步和清理。
// 由 publish 决定是替换旧文件还是要求目标不存在，失败时也尝试清理临时名称。
// writeStagedFile coordinates staging, syncing, and cleanup.
// The publish callback decides whether to replace an existing file or require absence,
// and the temporary name is removed on both success and failure.
func writeStagedFile(path string, mode fs.FileMode, write func(io.Writer) error, publish func(string, string) error) error {
	// 临时文件建在目标同目录内，确保后续重命名位于同一文件系统或卷。
	// Create the temp file in the destination directory so the subsequent rename stays on the same filesystem or volume.
	file, err := os.CreateTemp(filepath.Dir(path), ".kaede-write-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	// 无论失败还是发布（例如 POSIX 硬链接发布仍会保留临时名称），退出时都关闭并清理暂存路径。
	// Always close and remove the staging path on exit, whether publishing fails or leaves the temp name behind (as with POSIX hard links).
	defer func() {
		_ = file.Close()
		_ = retryFileOperation(func() error { return os.Remove(temp) })
	}()
	if err := write(file); err != nil {
		return err
	}
	// 先改权限再 Sync，确保内容与元数据一起落盘；发布前必须关闭句柄并检查 Close 错误。
	// Apply permissions before Sync so data and metadata hit disk together; close the handle and check Close errors before publishing.
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return publish(temp, path)
}

// Rename 通过同卷重命名发布文件或目录。移动成功后同步父目录仍可能出错，
// 因此错误不一定代表原路径还在。
// Rename publishes a file or directory via a same-volume rename.
// Syncing the parent directory may still fail after the move succeeds, so an error does not imply the source still exists.
func Rename(from, to string) error {
	if err := rename(from, to); err != nil {
		return err
	}
	return syncRename(from, to)
}

// rename 只执行带重试的重命名，让目录发布逻辑能区分移动失败和移动后的同步失败。
// rename performs only the retried rename so directory publishing can distinguish move failures from post-move sync failures.
func rename(from, to string) error {
	return retryFileOperation(func() error { return renameFile(from, to) })
}

// syncRename 同目录移动只同步一次。跨目录移动则分别同步新增和移除条目的目录，
// 并保留双方错误。
// syncRename syncs the directory once for intra-directory moves.
// For cross-directory moves, it syncs both the destination and source directories and joins any errors.
func syncRename(from, to string) error {
	sourceDir, destinationDir := filepath.Dir(from), filepath.Dir(to)
	if sourceDir == destinationDir {
		return syncDirectory(destinationDir)
	}
	return errors.Join(syncDirectory(destinationDir), syncDirectory(sourceDir))
}

// Remove 删除一个文件或空目录，成功后同步父目录中的条目变更。
// Remove deletes a file or empty directory and syncs the entry removal in its parent directory.
func Remove(path string) error {
	if err := retryFileOperation(func() error { return os.Remove(path) }); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// RemoveAll 递归删除目录树，Windows 上遇到暂时的共享冲突时有限重试。
// RemoveAll recursively removes a directory tree, retrying transiently on Windows sharing conflicts.
func RemoveAll(path string) error {
	return retryFileOperation(func() error { return os.RemoveAll(path) })
}

// RecoverDirectory 在目标锁内修复上次发布中断的状态。新目录已就位时清理旧备份，
// 只有备份时恢复原目录。返回值指示目标目录是否存在。
// RecoverDirectory repairs an interrupted publish while holding the target lock.
// If the new directory is in place it removes the stale backup; if only the backup exists it restores it.
// The boolean reports whether the destination directory exists afterwards.
func RecoverDirectory(dest, backup string) (bool, error) {
	hasDest, err := DirectoryExists(dest)
	if err != nil {
		return false, err
	}
	hasBackup, err := DirectoryExists(backup)
	if err != nil || !hasBackup {
		return hasDest, err
	}
	// 同时存在说明上次发布已完成且仅剩旧备份；只有备份说明上次在移走旧目录后中断，需恢复原位。
	// Both existing means the prior publish completed and only the old backup remains;
	// only the backup existing means the prior publish stopped after moving the old directory away, so restore it.
	if hasDest {
		return true, RemoveAll(backup)
	}
	return true, Rename(backup, dest)
}

// PublishNewDirectory 将已验证的暂存目录移到目标位置。
// 调用方应持有对应的目标锁并已确认目标不存在。
// PublishNewDirectory moves a verified staging directory to the destination path.
// Callers must hold the target lock and confirm the destination does not exist.
func PublishNewDirectory(stage, dest string) error {
	if err := syncDirectory(stage); err != nil {
		return err
	}
	if err := publishDirectoryStage(stage, dest); err != nil {
		return err
	}
	return syncRename(stage, dest)
}

// PublishDirectory 安装暂存目录，移动失败时保留或尝试恢复旧目录。
// 调用前需在同一把锁下用 RecoverDirectory 确认原目录状态。
// PublishDirectory installs a staging directory, preserving or attempting to restore the previous directory on failure.
// Callers must first confirm the existing state with RecoverDirectory under the same lock.
func PublishDirectory(stage, dest, backup string, hasDest bool) error {
	return PublishDirectoryAnd(stage, dest, backup, hasDest, nil)
}

// PublishDirectoryAnd 保留旧目录，直至新目录就位且可选的 commit 成功。
// 调用方须在整个发布和回滚期间持有同一把目标锁。
// PublishDirectoryAnd preserves the old directory until the new directory is in place and the optional commit succeeds.
// Callers must hold the same target lock throughout publishing and rollback.
func PublishDirectoryAnd(stage, dest, backup string, hasDest bool, commit func() error) error {
	restore := func(err error) error {
		if hasDest {
			if recoverErr := Rename(backup, dest); recoverErr != nil {
				return errors.Join(err, fmt.Errorf("restore previous directory from %s: %w", backup, recoverErr))
			}
		}
		return err
	}
	// 阶段 1：先把暂存目录的目录项刷盘，避免目录切换后暴露未持久化的内容。
	// Phase 1: Sync the staging directory entries so unpersisted contents are not exposed after the swap.
	if err := syncDirectory(stage); err != nil {
		return err
	}
	// 阶段 2：若存在旧目录，先移至备份路径并同步父目录；同步失败则尝试将备份移回原位。
	// Phase 2: If an old directory exists, move it to the backup path and sync parent dirs; on sync failure, try restoring it.
	if hasDest {
		// A freshly executed cached binary can still hold the old tree.
		// Like the stage, the backup must move to an absent destination.
		if err := publishDirectoryStage(dest, backup); err != nil {
			return err
		}
		if err := syncRename(dest, backup); err != nil {
			return restore(err)
		}
	}
	// 阶段 3：把新目录发布到目标路径（Windows 下使用禁止替换语义）；失败则恢复旧目录。
	// Phase 3: Publish the new directory to the destination (using no-replace semantics on Windows); restore the old directory on failure.
	if err := publishDirectoryStage(stage, dest); err != nil {
		return restore(err)
	}
	// 此时新目录已占据目标路径。先撤回到暂存位置，再恢复备份，保留原错误以及回滚过程中的错误。
	// The new directory now occupies dest. Move it back to stage before restoring the backup, keeping both original and rollback errors.
	revert := func(err error) error {
		if revertErr := rename(dest, stage); revertErr != nil {
			return errors.Join(err, fmt.Errorf("revert published directory %s: %w", dest, revertErr))
		}
		return restore(errors.Join(err, syncRename(dest, stage)))
	}
	// 阶段 4：同步目录切换并执行可选的 commit 钩子；任一步失败均回滚至旧目录。
	// Phase 4: Sync the swap and invoke the optional commit hook; roll back to the previous directory if either step fails.
	if err := syncRename(stage, dest); err != nil {
		return revert(err)
	}
	if commit != nil {
		if err := commit(); err != nil {
			return revert(err)
		}
	}
	// Windows 上读者仍可能占用旧目录。新内容已经提交，备份清理可留给下次发布时的恢复步骤。
	// On Windows readers may still hold the old directory open. Since new content is committed, backup cleanup can wait for the next recovery.
	_ = RemoveAll(backup)
	return nil
}

// DirectoryExists 只接受路径本身是目录的情况。缺失返回 false 和空错误，
// 链接及其他类型均视为异常。
// DirectoryExists returns true only when the path itself is an ordinary directory.
// Missing paths return (false, nil); symlinks and other entry types are treated as errors.
func DirectoryExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("expected a local directory at %s", path)
	}
	return true, nil
}

const fileRetryDelay = 15 * time.Millisecond

// retryFileOperation 只对平台识别为暂时性的错误重试，等待时间从 15 毫秒开始逐次翻倍
// （依次为 15/30/60/120/240/480 毫秒），首次调用之外最多再试六次。
// retryFileOperation retries only errors classified by the platform as transient,
// doubling the backoff from 15 ms (15/30/60/120/240/480 ms) for up to six retries after the initial attempt.
func retryFileOperation(operation func() error) error {
	const maxRetries = 6
	for attempt := 0; ; attempt++ {
		err := operation()
		if err == nil || attempt == maxRetries || !retryableFileError(err) {
			return err
		}
		time.Sleep(fileRetryDelay << attempt)
	}
}
