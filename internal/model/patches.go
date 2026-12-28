// patches.go 定义工作区补丁与配方补丁的数据结构、校验规则及安全的补丁文件读取逻辑。
// 读取工作区补丁时逐层锁定目录句柄并核验文件身份与摘要，防范符号链接逃逸和 TOCTOU 替换。
// patches.go defines data structures, validation rules, and safe file-reading helpers for workspace and recipe patches.
// Workspace patch reads pin directory handles component by component and verify file identity and digests to prevent symlink escapes and TOCTOU swaps.

package model

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// MaxPatchBytes 限制单份补丁的读取量。打开前检查文件大小，读取时再限制流长度。
// MaxPatchBytes caps the size of a single patch file, checked both before opening and while streaming.
const MaxPatchBytes = 16 << 20

// Patch 以工作区相对路径定位补丁，以摘要固定允许应用的具体内容。
// Patch locates a patch by workspace-relative path and pins its exact allowed content by SHA-256 digest.
type Patch struct {
	// Path 为规范化的工作区相对路径。
	// Path is the normalized workspace-relative path to the patch file.
	Path string `toml:"path"`
	// SHA256 为补丁文件原始内容摘要（64 位十六进制，校验时统一转为小写）。
	// SHA256 is the raw content digest (64 hex digits, normalized to lowercase during validation).
	SHA256 string `toml:"sha256"`
}

// SourcePatches 记录已核对的补丁顺序、可选覆盖目录和修改前后的树摘要，供锁文件重放时复核。
// SourcePatches records the verified patch order, optional overlay digest, and before/after tree digests for lockfile replay verification.
type SourcePatches struct {
	// SHA256 按应用顺序记录各补丁文件的内容摘要。
	// SHA256 lists the content digests of patches in application order.
	SHA256 []string
	// OverlaySHA256 为可选覆盖目录的内容摘要；无覆盖目录时省略。
	// OverlaySHA256 is the optional overlay directory digest; omitted when no overlay exists.
	OverlaySHA256 string `json:",omitempty"`
	// OriginalTreeSHA256 为应用补丁前的原始源码树摘要。
	// OriginalTreeSHA256 is the source tree digest before applying patches.
	OriginalTreeSHA256 string
	// EffectiveTreeSHA256 为应用补丁（及覆盖目录）后的生效源码树摘要。
	// EffectiveTreeSHA256 is the resulting source tree digest after applying patches and any overlay.
	EffectiveTreeSHA256 string
}

// validateWorkspacePatches 按注册表和包名定位补丁列表，
// 保持声明顺序并就地统一摘要的大小写。
// validateWorkspacePatches validates patch lists keyed by registry/name,
// preserving declaration order and normalizing digests to lowercase in place.
func validateWorkspacePatches(patches map[string][]Patch) error {
	for _, name := range sortedKeys(patches) {
		registry, pkg, ok := strings.Cut(name, "/")
		if !ok || !ValidName(registry) || !ValidName(pkg) {
			return fmt.Errorf("patches.%q: expected a registry/name package", name)
		}
		entries := patches[name]
		if len(entries) == 0 {
			return fmt.Errorf("patches.%q: declare at least one patch", name)
		}
		for i, entry := range entries {
			if err := validatePatch(entry); err != nil {
				return fmt.Errorf("patches.%q[%d]: %w", name, i, err)
			}
			entries[i].SHA256 = strings.ToLower(entry.SHA256)
		}
	}
	return nil
}

// validatePatch 检查补丁使用规范的工作区相对路径，并要求显式提供完整摘要。
// validatePatch verifies that a patch uses a normalized workspace-relative path and an explicit 64-hex SHA-256 digest.
func validatePatch(patch Patch) error {
	if err := validatePath(patch.Path, false, false); err != nil {
		return err
	}
	if patch.Path == "." || path.Clean(patch.Path) != patch.Path {
		return fmt.Errorf("patch path %q must be a normalized workspace-relative path", patch.Path)
	}
	if !validDigest(patch.SHA256) {
		return fmt.Errorf("patch.sha256 must contain 64 hexadecimal digits")
	}
	return nil
}

// validateRecipePatches 校验已发布配方中的补丁摘要及结果树摘要。即使没有补丁列表，
// 覆盖目录也可能改变源码树，所以允许单独给出结果树摘要。
// validateRecipePatches validates patch digests and the resulting tree digest for published recipes.
// Even without patches, an overlay directory may modify the tree, so patched-tree-sha256 may be given alone.
func validateRecipePatches(source *Source) error {
	// 覆盖目录是否存在，还要由注册表在验证配方目录后确认。
	// Whether an overlay directory actually exists is confirmed later when the registry validates the recipe directory.
	if (len(source.Patches) != 0 || source.PatchedTreeSHA256 != "") && !validDigest(source.PatchedTreeSHA256) {
		return fmt.Errorf("source.patched-tree-sha256 must contain 64 hexadecimal digits for recipe edits")
	}
	source.PatchedTreeSHA256 = strings.ToLower(source.PatchedTreeSHA256)
	for i, patch := range source.Patches {
		if !validDigest(patch) {
			return fmt.Errorf("source.patches[%d] must be a SHA-256 digest", i)
		}
		source.Patches[i] = strings.ToLower(patch)
	}
	return nil
}

// ReadWorkspacePatch 在工作区根句柄下逐层打开路径，拒绝符号链接和打开期间被替换的文件。
// 只返回大小符合限制且内容摘要匹配的补丁。
// ReadWorkspacePatch traverses the patch path within a pinned workspace root handle, rejecting symlinks
// and files replaced during open. It returns bytes only if the size bound and SHA-256 digest match.
func ReadWorkspacePatch(root string, patch Patch) ([]byte, error) {
	if err := validatePatch(patch); err != nil {
		return nil, err
	}
	// 通过 os.OpenRoot 限制所有相对解析留在工作区根内，防止路径逃逸。
	// Restrict all relative lookups inside the workspace root with os.OpenRoot to prevent path traversal.
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	// 闭包在退出时读取最新的 dir。每前进一步立即关闭上一级，避免深路径占用过多句柄。
	// The deferred closure reads the latest dir; each step closes its parent immediately to avoid leaking descriptors.
	defer func() { dir.Close() }()
	parts := strings.Split(patch.Path, "/")
	for _, name := range parts[:len(parts)-1] {
		local, err := openPatchDirectory(dir, name)
		if err != nil {
			return nil, err
		}
		dir.Close()
		dir = local
	}
	name := parts[len(parts)-1]
	// 打开前先用 Lstat（不跟随符号链接）验证目标为普通文件且未超出大小上限。
	// Use Lstat (no symlink following) before opening to verify a regular file within MaxPatchBytes.
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > MaxPatchBytes {
		return nil, fmt.Errorf("patch %q must be an ordinary file of at most %d bytes", patch.Path, MaxPatchBytes)
	}
	file, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	// 对比打开前后的文件身份，防范 Lstat 与 Open 之间文件被替换的 TOCTOU 竞态。
	// Compare file identity before and after open to guard against TOCTOU replacement races.
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("patch %q changed while opening", patch.Path)
	}
	// 多读 1 字节作为哨兵，以便识别打开后文件继续增长至超出 MaxPatchBytes 的情况。
	// Read one sentinel byte past MaxPatchBytes to detect files growing past the limit after open.
	data, err := io.ReadAll(io.LimitReader(file, MaxPatchBytes+1))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	actual := hex.EncodeToString(digest[:])
	if len(data) > MaxPatchBytes || actual != strings.ToLower(patch.SHA256) {
		return nil, fmt.Errorf("patch %q does not match SHA-256 %s (read %s)", patch.Path, patch.SHA256, actual)
	}
	return data, nil
}

// openPatchDirectory 相对已验证的父目录打开下一级，比较打开前后的目录身份，
// 失败时由本层关闭新句柄。
// openPatchDirectory opens the next directory level relative to a verified parent handle,
// confirms directory identity before and after open, and closes the new handle on error.
func openPatchDirectory(parent *os.Root, name string) (*os.Root, error) {
	// Lstat 不跟随符号链接，Mode().Type() == os.ModeDir 同时排除了符号链接与特殊文件。
	// Lstat does not follow symlinks; Mode().Type() == os.ModeDir rejects both symlinks and special files.
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != os.ModeDir {
		return nil, fmt.Errorf("patch directory %q must be an ordinary directory", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// 校验新打开的目录句柄与 Lstat 所见为同一对象，防范并发替换目录。
	// Verify that the opened directory handle matches the Lstat object to prevent concurrent directory swaps.
	opened, err := child.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		child.Close()
		return nil, fmt.Errorf("patch directory %q changed while opening", name)
	}
	return child, nil
}
