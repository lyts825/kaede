// prebuilt_export.go 实现镜像中预编译 SDK 变体的完整性核验与离线导出暂存逻辑。
// prebuilt_export.go implements integrity verification of mirrored prebuilt SDK variants
// and offline export staging logic.

package registry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"kaede/internal/model"
)

// verifyMirrorPrebuilt 查找镜像实际携带的预编译变体并逐项核验。允许镜像只带部分目标，
// 但声明了产物的配方至少要有一个可验证的归档。
// verifyMirrorPrebuilt locates prebuilt variants actually present in the mirror and verifies each one.
// A mirror may carry only a subset of targets, but a recipe declaring artifacts must have at least one verifiable archive.
func (s *Snapshot) verifyMirrorPrebuilt(ctx context.Context, recipe *Recipe) error {
	if len(recipe.artifacts) == 0 {
		return nil
	}
	verified := false
	for _, artifact := range recipe.artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 依次探测稀疏布局路径、无后缀归档路径和带已知压缩后缀的归档路径。
		// Probe the sparse layout path, unsuffixed archive path, and known compressed archive suffixes in order.
		paths := []string{sparseArchivePath(artifact.SHA256), filepath.Join("archives", artifact.SHA256)}
		for _, suffix := range sourceArchiveSuffixes {
			paths = append(paths, filepath.Join("archives", artifact.SHA256+suffix))
		}
		for _, path := range paths {
			file, err := openRegular(s.store.local, path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt SDK %s: %w", artifact.SHA256, err)
			}
			if err := file.Close(); err != nil {
				return err
			}
			// 任一候选路径命中后即完整物化核验；同一变体无需重复检验其余别名。
			// Once any candidate path matches, materialize and verify it fully; no need to re-check remaining aliases for the same variant.
			if _, err := s.MaterializePrebuilt(recipe, &artifact, "", nil); err != nil {
				return err
			}
			verified = true
			break
		}
	}
	if !verified {
		return s.store.missing(recipe.version.id(s.Name), "prebuilt SDK archive", "")
	}
	return nil
}

// OfflineArtifact 将选中的 SDK 变体、构建目标和已认证配方关联起来，
// 作为离线导出的核验依据。
// OfflineArtifact pairs a selected SDK variant with its target triple and authenticated recipe
// as the verification basis for offline export.
type OfflineArtifact struct {
	// 所属的已认证配方快照，用于验证变体归属。 / Owning authenticated recipe snapshot used to verify variant ownership.
	Recipe *Recipe
	// 本次离线导出选中的 SDK 变体。 / Prebuilt SDK variant selected for this offline export.
	Variant *model.PrebuiltArtifact
	// 目标三元组，物化时用于校验 SDK 兼容性。 / Target triple checked for SDK compatibility during materialization.
	Target string
}

// stageOfflineArtifacts 先验证选定变体属于当前仓库并满足目标，再按摘要去重复制原始归档。
// 存在分离回执证明时一并导出。
// stageOfflineArtifacts verifies each selected variant belongs to the current store and satisfies its target,
// copies raw archives deduplicated by digest, and exports detached receipt proofs when present.
func (s *Store) stageOfflineArtifacts(ctx context.Context, stage string, artifacts []OfflineArtifact) error {
	// 预先登记暂存区已有的归档，避免与之前导出阶段写入的对象重复复制。
	// Pre-register archives already in staging to avoid duplicating objects written by earlier export steps.
	objects := make(map[string]bool)
	if entries, err := os.ReadDir(filepath.Join(stage, "archives")); err == nil {
		for _, entry := range entries {
			objects[filepath.Join("archives", entry.Name())] = true
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, selected := range artifacts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.ownsOfflineRecipe(selected.Recipe) || selected.Variant == nil {
			return fmt.Errorf("LOCK_INVALID: offline prebuilt artifact lacks its authenticated recipe")
		}
		recipe, variant := selected.Recipe, selected.Variant
		if _, err := recipe.snapshot.MaterializePrebuilt(recipe, variant, selected.Target, nil); err != nil {
			return err
		}
		relative := filepath.Join("archives", variant.SHA256)
		if !objects[relative] {
			source, err := recipe.snapshot.prebuiltArchive(recipe, variant)
			if err != nil {
				return err
			}
			destination := filepath.Join(stage, relative)
			if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
				return err
			}
			if err := copyOfflineSource(ctx, source, destination, variant.SHA256, false); err != nil {
				return err
			}
			objects[relative] = true
		}
		if variant.ReceiptProofSHA256 != "" {
			if err := s.stageSignatureProof(ctx, stage, variant.ReceiptProofSHA256, objects); err != nil {
				return err
			}
		}
	}
	return nil
}
