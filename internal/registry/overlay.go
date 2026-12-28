// 文件 overlay.go 处理配方 overlay/ 覆盖层的预算控制、路径校验、摘要固定及与补丁叠加后的逻辑树计算。
// File overlay.go handles budget accounting, path validation, digest pinning, and logical tree
// application for recipe overlay/ directories alongside patches.

package registry

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// overlayBudget 累计配方覆盖层的条目数和文件字节数，避免单个覆盖层耗用整个解包预算。
// overlayBudget tracks entry count and byte usage for a recipe overlay so it cannot exhaust the full extraction budget.
type overlayBudget struct {
	// 已登记的覆盖层条目数（含目录与文件，不含顶层 overlay 目录本身）。
	// Registered overlay entries (files and dirs, excluding the top-level overlay directory itself).
	entries int
	// 已预扣的覆盖层文件字节总数。
	// Cumulative reserved byte size of overlay files.
	bytes int64
}

// record 识别顶层 overlay 目录，校验名称大小写和相对路径，登记其下的条目。
// 返回值指示是否还要对文件内容计量。
// record detects the top-level overlay directory, validates exact casing and relative paths, and
// counts entries; the returned bool indicates whether file contents must be metered.
func (b *overlayBudget) record(name string, directory bool) (bool, error) {
	prefix, relative, _ := strings.Cut(name, "/")
	// 先做大小写折叠匹配，防止 Overlay/OVERLAY 等变体绕过预算检查或在大小写不敏感宿主上冲突。
	// Fold case first so variants like Overlay/OVERLAY cannot bypass budgeting or collide on case-insensitive hosts.
	if foldPath(prefix) != foldPath(overlayDirectory) {
		return false, nil
	}
	if prefix != overlayDirectory || relative == "" && !directory {
		return false, fmt.Errorf("recipe overlay must be a directory named %q", overlayDirectory)
	}
	if relative != "" {
		if !validOverlayPath(relative) {
			return false, fmt.Errorf("unsafe recipe overlay path %q", relative)
		}
		b.entries++
		if b.entries > maxSourceArchiveEntries {
			return false, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
	}
	return !directory, nil
}

// limit 在剩余额度内登记文件大小，并额外留一个探测字节，便于调用方发现读取期间文件变长。
// limit reserves size against the remaining byte budget and wraps file with a size+1 LimitedReader
// so callers detect growth during reading.
func (b *overlayBudget) limit(name string, file io.Reader, size int64) (*io.LimitedReader, error) {
	if size < 0 || size > int64(maxOverlayBytes)-b.bytes {
		return nil, fmt.Errorf("recipe overlay exceeds %d bytes at %q", maxOverlayBytes, name)
	}
	b.bytes += size
	return &io.LimitedReader{R: file, N: size + 1}, nil
}

// 配方只能从固定目录向源码树覆盖内容，所有覆盖文件共用总字节上限。
// Recipes may only overlay source files from a single fixed directory under a shared byte cap.
const (
	// 配方内允许存放覆盖文件的唯一顶层目录名。
	// Sole top-level recipe directory permitted to hold overlay files.
	overlayDirectory = "overlay"
	// 单个配方覆盖层所有文件总字节上限（64 MiB）。
	// Total byte limit across all files in a single recipe overlay (64 MiB).
	maxOverlayBytes = 64 << 20
)

// validOverlayPath 在通用可移植路径约束上进一步限制覆盖项的长度和层级。
// validOverlayPath tightens portablePath with overlay-specific length and nesting depth limits.
func validOverlayPath(name string) bool {
	return len(name) <= 1024 && strings.Count(name, "/") < 64 && portablePath(name)
}

// OverlaySHA256 返回已核实覆盖层自身的树摘要，缺少覆盖内容时为空。
// 该值与修改后的整棵源码树摘要分开记录。
// OverlaySHA256 returns the verified tree digest of the overlay itself (empty when absent),
// tracked separately from the resulting patched source tree digest.
func (r *Recipe) OverlaySHA256() string { return r.overlaySHA256 }

// recipeOverlay 提取覆盖层并核对最终树摘要声明。存在覆盖内容时必须固定修改后摘要，
// 没有覆盖或补丁时不能单独声明该摘要。
// recipeOverlay extracts the overlay and checks patched-tree-sha256 rules: overlays require a
// pinned patched tree digest, whereas unpatched recipes without overlays may not declare one.
func recipeOverlay(entries tree, patchedTree string, patchCount int) (tree, string, error) {
	overlay, err := collectRecipeOverlay(entries)
	if err != nil {
		return nil, "", err
	}
	if len(overlay) == 0 {
		if patchCount == 0 && patchedTree != "" {
			return nil, "", fmt.Errorf("source.patched-tree-sha256 requires an overlay or recipe patches")
		}
		return nil, "", nil
	}
	if !validDigest(patchedTree) {
		return nil, "", fmt.Errorf("source.patched-tree-sha256 is required for a recipe overlay")
	}
	return overlay, treeDigest(overlay), nil
}

// collectRecipeOverlay 剥离 overlay 前缀形成以源码根为基准的相对路径表。
// 只接受可移植目录和常规文件，拒绝大小写变体或链接。
// collectRecipeOverlay strips the overlay prefix into a source-root-relative tree, accepting only
// portable directories and regular files while rejecting case variants and links.
func collectRecipeOverlay(entries tree) (tree, error) {
	var overlay tree
	for _, name := range entries.names() {
		first, relative, _ := strings.Cut(name, "/")
		if foldPath(first) != foldPath(overlayDirectory) {
			continue
		}
		if first != overlayDirectory {
			return nil, fmt.Errorf("recipe overlay must use the exact directory name %q", overlayDirectory)
		}
		entry := entries[name]
		if relative == "" {
			if entry.Kind != directoryEntry {
				return nil, fmt.Errorf("recipe overlay %q must be a directory", name)
			}
			continue
		}
		if !validOverlayPath(relative) || entry.Kind != directoryEntry && entry.Kind != fileEntry {
			return nil, fmt.Errorf("invalid recipe overlay entry %q: expected a portable regular file or directory", name)
		}
		if overlay == nil {
			overlay = make(tree)
		}
		if len(overlay) >= maxSourceArchiveEntries {
			return nil, fmt.Errorf("recipe overlay exceeds %d entries", maxSourceArchiveEntries)
		}
		overlay[relative] = entry
	}
	return overlay, nil
}

// computePatchedTree 在逻辑目录树上模拟配方改动并计算结果摘要，供发布或离线核验时比对。
// computePatchedTree simulates recipe edits on the logical tree and returns the resulting digest
// for publication or offline verification comparisons.
func computePatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch) (string, error) {
	return inspectPatchedTree(base, logical, recipeDir, overlay, patches, nil)
}

// inspectPatchedTree 处理覆盖与补丁，并让可选回调检查最终的逻辑视图。
// 没有改动时仍可检查原始源码，返回空摘要表示没有单独的修改后版本。
// inspectPatchedTree applies overlays and patches and lets an optional callback inspect the final
// view. With no edits it still inspects the original source and returns an empty digest.
func inspectPatchedTree(base string, logical tree, recipeDir string, overlay tree, patches []verifiedPatch, inspect func(*sourceEdits) error) (string, error) {
	if len(overlay)+len(patches) == 0 {
		if inspect != nil {
			return "", inspect(newSourceEdits(base, logical))
		}
		return "", nil
	}
	edit := newSourceEdits(base, logical)
	digest, resolved, err := edit.applyRecipeEdits(recipeDir, overlay, patches)
	if err != nil {
		return "", err
	}
	// 仅在包含覆盖层时按全量解包预算核对最终树大小（覆盖文件可能大幅膨胀源码树）。
	// Recheck the full extraction output budget only when an overlay is present, since overlays can inflate the tree.
	if len(overlay) != 0 {
		if err := edit.checkOverlayOutput(resolved); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: overlaid source tree: %w", err)
		}
	}
	if inspect != nil {
		return digest, inspect(edit)
	}
	return digest, nil
}

// applyRecipeEdits 按先覆盖文件、再按序应用配方补丁的规则修改逻辑树，
// 重新解析链接后返回树摘要及每个链接的最终目标。
// applyRecipeEdits applies overlays first and recipe patches in order, re-resolves links, and
// returns the patched tree digest and resolved link targets.
func (edit *sourceEdits) applyRecipeEdits(recipeDir string, overlay tree, patches []verifiedPatch) (string, map[string]string, error) {
	if err := edit.applyOverlay(recipeDir, overlay); err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: apply recipe overlay: %w", err)
	}
	if err := edit.applyPatches(patches); err != nil {
		return "", nil, err
	}
	resolved, err := edit.logical.resolveLinks()
	if err != nil {
		return "", nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe edits produced an invalid source link: %w", err)
	}
	return treeDigest(edit.logical), resolved, nil
}

// checkOverlayOutput 汇总已修改文件的内存大小与未改文件的实际长度，
// 按解包输出预算检查完整结果。
// checkOverlayOutput totals in-memory modified file sizes and on-disk unchanged file sizes against
// the extraction output budget.
func (edit *sourceEdits) checkOverlayOutput(resolved map[string]string) error {
	var output extractor
	fileSizes := make(map[string]int64)
	for _, name := range edit.logical.names() {
		if edit.logical[name].Kind != fileEntry {
			continue
		}
		data, changed := edit.changed[name]
		size := int64(len(data))
		if !changed {
			info, err := os.Lstat(filepath.Join(edit.base, filepath.FromSlash(name)))
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("original source path %q is no longer an ordinary file", name)
			}
			size = info.Size()
		}
		if err := output.chargeOutput(name, size); err != nil {
			return err
		}
		fileSizes[name] = size
	}
	// Windows 会把源码链接物化为普通目录和文件，副本增加的文件字节也需计入总量。
	// Windows materializes source links as copied files and dirs, so charge those extra bytes too.
	if runtime.GOOS == "windows" && len(resolved) != 0 {
		_, copies, err := edit.logical.copyLayout(resolved)
		if err != nil {
			return err
		}
		for name, original := range copies {
			if err := output.chargeOutput(name, fileSizes[original]); err != nil {
				return err
			}
		}
	}
	return nil
}

// applyOverlay 按稳定路径顺序合并覆盖层。允许新增和同类型替换，禁止文件与目录互换。
// 实际读取时重新核对每个文件的摘要。
// applyOverlay merges overlay entries in sorted order, allowing additions and same-kind replacements
// while rejecting file/directory swaps and re-verifying every file digest when read.
func (edit *sourceEdits) applyOverlay(recipeDir string, overlay tree) error {
	remaining := int64(maxOverlayBytes)
	for _, name := range overlay.names() {
		entry := overlay[name]
		if err := edit.validateParents(name, true); err != nil {
			return err
		}
		if err := checkPath(edit.names, name); err != nil {
			return err
		}
		previous, exists := edit.logical[name]
		if exists && previous.Kind != entry.Kind {
			return fmt.Errorf("overlay entry %q conflicts with an existing source file type", name)
		}
		// 仅新增条目计入目录树条目上限，同类型覆盖不增加条目总数。
		// Only new entries consume the tree entry cap; same-kind replacements leave the count unchanged.
		if !exists && len(edit.logical) >= maxSourceArchiveEntries {
			return fmt.Errorf("overlaid tree exceeds %d entries", maxSourceArchiveEntries)
		}
		if entry.Kind == fileEntry {
			file := filepath.Join(overlayDirectory, filepath.FromSlash(name))
			data, err := boundedPatchFile(recipeDir, file, remaining)
			if err != nil {
				return fmt.Errorf("read overlay file %q: %w", name, err)
			}
			if digestBytes(data) != entry.SHA256 {
				return fmt.Errorf("overlay file %q changed after recipe verification", name)
			}
			remaining -= int64(len(data))
			edit.changed[name] = data
			edit.size += len(data)
		}
		edit.logical[name] = entry
	}
	return nil
}
