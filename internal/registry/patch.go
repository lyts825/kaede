// patch.go 实现配方补丁与工作区补丁的读取校验、内存中源码树差分应用及补丁后源码树物化，
// 保证重放时能够按内容摘要复核中间与最终目录树。
// patch.go implements verification and loading of recipe and workspace patches, in-memory diff application
// over source trees, and materialization of patched trees so replays can verify intermediate and final digests.

package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"kaede/internal/model"
)

// 补丁数量、输入文本和保留在内存中的修改结果分别计量，配方补丁与工作区补丁共用一组上限。
// Patch count, raw input size, and in-memory patched output size are metered separately,
// with recipe patches and workspace patches sharing the same limits.
const (
	// maxPatchSeries 限制单个源码应用阶段允许的配方补丁与工作区补丁总份数。
	// maxPatchSeries limits the combined number of recipe and workspace patches applied to a single source tree.
	maxPatchSeries = 128
	// maxPatchInput 限制所有补丁原文的累计字节数（64 MiB）。
	// maxPatchInput limits the cumulative raw size of all patch inputs (64 MiB).
	maxPatchInput = 64 << 20
	// maxPatchOutput 限制内存中同时保留的补丁后文件内容总字节数（256 MiB）。
	// maxPatchOutput limits the total bytes of patched file contents retained in memory at once (256 MiB).
	maxPatchOutput = 256 << 20
)

// Patch 复用工程模型中声明的补丁路径和摘要，读取时以所属工作区为根。
// Patch reuses the project model's patch path and digest declaration, resolved relative to its workspace root.
type Patch = model.Patch

// verifiedPatch 保存已通过来源与摘要检查的补丁字节，name 用来定位应用失败的具体补丁。
// verifiedPatch holds patch bytes that passed source and digest checks; name identifies the patch if application fails.
type verifiedPatch struct {
	// 补丁来源描述（包含摘要或路径），用于错误定位。 / Human-readable patch source (with digest or path) for error reporting.
	name string
	// 已校验通过的补丁原始字节。 / Verified raw patch bytes.
	data []byte
}

// checkRecipe 检查配方确实由当前快照加载，且对外暴露的版本记录没有被替换。
// checkRecipe ensures the recipe was loaded from this snapshot and its exposed version record was not mutated.
func (s *Snapshot) checkRecipe(recipe *Recipe) error {
	if recipe == nil || recipe.snapshot != s || recipe.version != recipe.Version {
		return fmt.Errorf("recipe does not belong to registry snapshot %s", s.SHA256)
	}
	return nil
}

// VerifyRecipePatches 按配方声明顺序读取并验证补丁内容，不打开源码归档，也不尝试应用补丁。
// VerifyRecipePatches reads and verifies recipe patches in declared order without opening the source archive or applying them.
func (s *Snapshot) VerifyRecipePatches(recipe *Recipe) error {
	if err := s.checkRecipe(recipe); err != nil {
		return err
	}
	_, err := s.readPatches(recipe, "", nil)
	return err
}

// readPatches 先读取按摘要命名的配方补丁，再追加工作区补丁。保留两组内部的声明顺序，
// 区分本地文件缺失与内容不可信。
// readPatches reads content-addressed recipe patches followed by workspace patches, preserving declared order
// within each group and distinguishing missing local files from untrusted content.
func (s *Snapshot) readPatches(recipe *Recipe, workspaceRoot string, workspace []Patch) ([]verifiedPatch, error) {
	if len(recipe.patches)+len(workspace) > maxPatchSeries {
		return nil, fmt.Errorf("source requires more than %d patches", maxPatchSeries)
	}
	cached := filepath.Join(s.store.cache, "ports", recipe.version.PortTreeSHA256)
	patches := make([]verifiedPatch, 0, len(recipe.patches)+len(workspace))
	total := 0
	// 通过减法比较避免 total+len(data) 溢出，同时拒绝空补丁。
	// Subtract instead of adding to avoid integer overflow on total+len(data), and reject empty patches.
	add := func(name string, data []byte) error {
		if len(data) == 0 || len(data) > maxPatchInput-total {
			return fmt.Errorf("empty patch or patch series exceeds %d bytes: %s", maxPatchInput, name)
		}
		total += len(data)
		patches = append(patches, verifiedPatch{name: name, data: data})
		return nil
	}
	// 配方补丁按内容摘要寻址，任何读取或摘要错误都意味着已缓存配方不可信。
	// Recipe patches are content-addressed, so any read or digest error means the cached recipe is untrusted.
	for _, digest := range recipe.patches {
		name := "patches/" + digest + ".patch"
		data, err := model.ReadWorkspacePatch(cached, Patch{Path: name, SHA256: digest})
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe patch SHA-256 %s: %w", digest, err)
		}
		if err := add("recipe patch "+digest, data); err != nil {
			return nil, err
		}
	}
	// 工作区补丁缺失单独标记为离线缺件，其余路径或摘要问题视为不可信。
	// Missing workspace patches are reported as offline missing objects; other path or digest errors are untrusted.
	for _, patch := range workspace {
		if workspaceRoot == "" || !portablePatchPath(patch.Path) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid workspace patch path %q", patch.Path)
		}
		data, err := model.ReadWorkspacePatch(workspaceRoot, patch)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: workspace patch %q (SHA-256 %s): %w", patch.Path, patch.SHA256, err)
			}
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: workspace patch %q: %w", patch.Path, err)
		}
		if err := add("workspace patch "+patch.Path+" ("+patch.SHA256+")", data); err != nil {
			return nil, err
		}
	}
	return patches, nil
}

// boundedPatchFile 从受限根内读取常规文件。先按文件元数据预检大小，再限制实际读取量，
// 防止检查后增长的文件突破预算。
// boundedPatchFile reads a regular file under a confined root, pre-checking its metadata size and capping
// the actual read so a file growing after Stat cannot exceed the budget.
func boundedPatchFile(root, name string, maximum int64) ([]byte, error) {
	file, err := openRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maximum {
		return nil, fmt.Errorf("file %q exceeds %d bytes", name, maximum)
	}
	// 最多读取 maximum+1 字节，既避免无界分配，又能发现 Stat 之后文件被并发写大的情况。
	// Read at most maximum+1 bytes to avoid unbounded allocation while still detecting concurrent growth after Stat.
	data, err := io.ReadAll(io.LimitReader(file, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maximum {
		return nil, fmt.Errorf("file %q exceeds %d bytes", name, maximum)
	}
	return data, nil
}

// MaterializePatched 在已认证的基础源码上依次应用配方覆盖、配方补丁和工作区补丁。
// 重放时以 expectedEffective 核对最终目录树，返回构建可用路径与实际有效摘要。
// MaterializePatched applies recipe overlays, recipe patches, and workspace patches on top of the authenticated
// base source tree. On replay, it checks the final tree against expectedEffective and returns the build path and digest.
func (s *Snapshot) MaterializePatched(recipe *Recipe, workspaceRoot string, workspace []Patch, expectedEffective string, hold func(func() error)) (sourceDir, effectiveSHA256 string, err error) {
	if err := s.checkRecipe(recipe); err != nil {
		return "", "", err
	}
	version := recipe.version
	id := version.id(s.Name)
	if expectedEffective != "" && !validDigest(expectedEffective) {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid locked source tree digest for %s", id)
	}
	// 没有任何改动时，锁定的有效摘要必须等于基础树摘要，直接复用原有封存对象。
	// With no edits at all, the locked effective digest must equal the base tree digest and the sealed object is reused directly.
	if len(recipe.overlay)+len(recipe.patches)+len(workspace) == 0 {
		if expectedEffective != "" && expectedEffective != version.SourceTreeSHA256 {
			return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: unexpected effective source tree SHA-256 for %s", id)
		}
		dir, err := s.materializeBase(recipe, hold)
		if err != nil {
			return "", "", err
		}
		return dir, version.SourceTreeSHA256, nil
	}
	patches, err := s.readPatches(recipe, workspaceRoot, workspace)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", id, err)
	}
	// 仅在此处读取基础源码树路径，暂不传入 hold，避免衍生树生成后仍占用基础树的保护资源。
	// Only resolve the base source tree path here without passing hold so base protection handles are not held
	// after the derived patched tree has been generated.
	base, err := s.materializeBase(recipe, nil)
	if err != nil {
		return "", "", err
	}
	metadata, err := readRegular(filepath.Dir(base), "tree.json")
	if err != nil {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: read original source tree: %w", id, err)
	}
	logical, err := decodeSourceTree(metadata, version.SourceTreeSHA256)
	if err != nil {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", id, err)
	}
	editor := newSourceEdits(base, logical)
	// 配方发布者固定的是应用工作区补丁之前的中间结果。先单独核对这一层，
	// 避免后续修改掩盖配方不一致。
	// The recipe publisher pins the intermediate result before workspace patches; verify it separately first
	// so later edits cannot mask a recipe mismatch.
	if len(recipe.overlay)+len(recipe.patches) != 0 {
		recipeDir := filepath.Join(s.store.cache, "ports", version.PortTreeSHA256)
		actual, _, err := editor.applyRecipeEdits(recipeDir, recipe.overlay, patches[:len(recipe.patches)])
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", id, err)
		}
		if actual != recipe.patchedTree {
			return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: recipe patched tree SHA-256 mismatch: expected %s, got %s", id, recipe.patchedTree, actual)
		}
	}
	if err := editor.applyPatches(patches[len(recipe.patches):]); err != nil {
		return "", "", fmt.Errorf("%s: %w", id, err)
	}
	// 工作区修改完成后的摘要才是构建与锁文件使用的身份，派生对象单独缓存，不改动基础源码。
	// The digest after workspace edits is the identity used by builds and lockfiles; the derived tree is cached separately
	// without modifying the base source object.
	effective := treeDigest(logical)
	if expectedEffective != "" && effective != expectedEffective {
		return "", "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: locked effective source tree SHA-256 mismatch: expected %s, got %s", id, expectedEffective, effective)
	}
	dir, err := s.store.cacheSource(id, effective, hold, func(stage string) error {
		return editor.writeTree(stage, effective)
	})
	if err != nil {
		return "", "", err
	}
	return dir, effective, nil
}

// sourceEdits 在内存中维护源码修改视图。logical 保存当前目录与摘要，
// changed 只保留新增或改写的文件内容，其余按需从 base 读取。
// sourceEdits maintains an in-memory overlay view of source edits: logical holds the current tree and digests,
// while changed stores only added or modified file contents and untouched files are read on demand from base.
type sourceEdits struct {
	// 只读基础源码树目录，未修改文件在写出时从此按需读取。 / Read-only base source tree directory used to copy untouched files when writing.
	base string
	// 随每步补丁原地更新的逻辑目录树及文件摘要。 / Logical directory tree and file digests updated in place with each edit.
	logical tree
	// 折叠路径到规范路径的映射，用于检测跨大小写冲突。 / Case-folded path to canonical path map for detecting case conflicts.
	names map[string]string
	// 仅保存新增或修改后的文件内容，删除文件时同步移出。 / Stores only added or modified file contents; removed entries are deleted.
	changed map[string][]byte
	// changed 中全部字节的累计长度，受 maxPatchOutput 约束。 / Total byte length stored in changed, bounded by maxPatchOutput.
	size int
}

// newSourceEdits 接管传入的逻辑树并预建大小写折叠索引，后续编辑会原地更新这份树。
// newSourceEdits takes ownership of the logical tree and pre-builds the case-folded path index;
// subsequent edits mutate this tree in place.
func newSourceEdits(base string, logical tree) *sourceEdits {
	names := make(map[string]string, len(logical))
	for name := range logical {
		names[foldPath(name)] = name
	}
	return &sourceEdits{base: base, logical: logical, changed: make(map[string][]byte), names: names}
}

// applyPatches 逐份应用已验证的补丁，后一份以此前的修改结果为基准。失败时附带补丁来源。
// applyPatches applies verified patches sequentially on top of prior edits, annotating errors with the patch source.
func (edit *sourceEdits) applyPatches(patches []verifiedPatch) error {
	for _, patch := range patches {
		if err := edit.apply(patch.data); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: apply %s: %w", patch.name, err)
		}
	}
	return nil
}

// apply 解析单份补丁中的文件差异，同一路径及其大小写变体在这一份补丁中只能出现一次。
// apply parses file diffs from a single patch, rejecting duplicate paths or case variants within the same patch.
func (edit *sourceEdits) apply(data []byte) error {
	parser := patchParser{rest: data}
	seen := make(map[string]bool)
	for len(parser.rest) != 0 {
		diff, err := parser.nextFile()
		if err != nil {
			return err
		}
		key := foldPath(diff.name)
		if seen[key] {
			return fmt.Errorf("duplicate patch file %q", diff.name)
		}
		seen[key] = true
		if err := edit.applyFile(diff); err != nil {
			return err
		}
	}
	return nil
}

// applyFile 根据新增、修改或删除检查路径和原始模式。优先使用已有修改内容，
// 首次读取原文件时重新校验摘要，再应用差异并更新逻辑树。
// applyFile validates the path and original mode for add, modify, or remove operations.
// It prefers prior in-memory edits, re-verifies the digest on the first read from base, applies the diff, and updates the logical tree.
func (edit *sourceEdits) applyFile(diff fileDiff) error {
	if err := edit.validateParents(diff.name, diff.add); err != nil {
		return err
	}
	entry, exists := edit.logical[diff.name]
	current, modified := edit.changed[diff.name]
	if diff.add {
		// 新增文件不能与已有条目重名或大小写冲突，权限位来自补丁声明。
		// Added files must not collide with existing names or case variants; executable mode comes from the patch header.
		if exists {
			return fmt.Errorf("new patch file %q already exists", diff.name)
		}
		if err := checkPath(edit.names, diff.name); err != nil {
			return err
		}
		entry = treeEntry{Kind: fileEntry, Executable: diff.executable}
	} else {
		if !exists || entry.Kind != fileEntry {
			return fmt.Errorf("patch path %q is not an ordinary source file", diff.name)
		}
		// 若补丁显式声明了 Git 模式位，则要求与当前逻辑树中的可执行位一致。
		// If the patch specifies an explicit Git file mode, it must match the executable bit in the logical tree.
		if diff.gitMode != "" && entry.Executable != (diff.gitMode == "100755") {
			return fmt.Errorf("patch mode differs from source at %q", diff.name)
		}
		// 首次修改原文件时从基础树限量读取并复核摘要，防止应用期间底层文件被替换。
		// On the first edit to an original file, perform a bounded read from base and re-verify its digest
		// to guard against underlying file replacement during patching.
		if !modified {
			var err error
			current, err = boundedPatchFile(edit.base, filepath.FromSlash(diff.name), maxPatchedFileBytes)
			if err != nil {
				return err
			}
			if digestBytes(current) != entry.SHA256 {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: original source file %q changed while applying the patch", diff.name)
			}
		}
	}
	after, err := applyDiff(current, diff)
	if err != nil {
		return err
	}
	// 同一文件可能被不同补丁反复修改。先扣除上一版占用的内存，只对当前仍保留的内容计费。
	// A file may be modified by multiple patches; subtract the prior version's memory before charging the retained result.
	edit.size -= len(edit.changed[diff.name])
	if diff.remove {
		delete(edit.changed, diff.name)
		delete(edit.logical, diff.name)
		delete(edit.names, foldPath(diff.name))
		return nil
	}
	if len(after) > maxPatchOutput-edit.size {
		return fmt.Errorf("patched contents exceed %d bytes", maxPatchOutput)
	}
	if !exists && len(edit.logical) >= maxSourceArchiveEntries {
		return fmt.Errorf("patched tree exceeds %d entries", maxSourceArchiveEntries)
	}
	edit.size += len(after)
	entry.SHA256 = digestBytes(after)
	edit.logical[diff.name] = entry
	edit.changed[diff.name] = after
	return nil
}

// validateParents 递归核对父目录，只有新增文件时才允许补建缺失的层级。
// 新目录也受路径冲突和总条目数约束。
// validateParents recursively validates parent directories, creating missing levels only when adding new files.
// Newly created directories are also subject to path-conflict and entry-count limits.
func (edit *sourceEdits) validateParents(name string, newFile bool) error {
	parent := path.Dir(name)
	if parent == "." {
		return nil
	}
	if existing, found := edit.logical[parent]; found {
		if existing.Kind != directoryEntry {
			return fmt.Errorf("patch path %q has a nondirectory parent %q", name, parent)
		}
		return nil
	}
	if !newFile {
		return fmt.Errorf("missing patch directory %q", parent)
	}
	if err := edit.validateParents(parent, true); err != nil {
		return err
	}
	if err := checkPath(edit.names, parent); err != nil {
		return err
	}
	if len(edit.logical) >= maxSourceArchiveEntries {
		return fmt.Errorf("patched tree exceeds %d entries", maxSourceArchiveEntries)
	}
	edit.logical[parent] = treeEntry{Kind: directoryEntry}
	return nil
}

// writeTree 将内存改动和未修改文件组合成全新的暂存树，按解包规则检查名称、大小与链接，
// 最后保存对应的逻辑清单。
// writeTree combines in-memory edits and untouched base files into a new staging tree, enforcing extraction
// rules on names, sizes, and links before saving the corresponding tree.json manifest.
func (edit *sourceEdits) writeTree(stage, expected string) error {
	x := extractor{directory: filepath.Join(stage, "tree"), entries: make(tree, len(edit.logical)), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	// 按字典序先写入所有目录和常规文件（修改过的使用内存字节，其余从基础树复制），
	// 最后统一物化链接并核对 expected 摘要，避免顺序依赖或路径冲突。
	// Write directories and regular files in sorted order first (using in-memory bytes for edits and copying untouched files),
	// then materialize links and verify the expected tree digest to avoid ordering dependencies or path conflicts.
	for _, name := range edit.logical.names() {
		entry := edit.logical[name]
		if err := x.reserve(name, entry); err != nil {
			return err
		}
		if entry.Kind == fileEntry {
			if data, ok := edit.changed[name]; ok {
				if err := x.chargeOutput(name, int64(len(data))); err != nil {
					return err
				}
				if err := copyRegular(bytes.NewReader(data), x.path(name), fileMode(entry)); err != nil {
					return err
				}
			} else if err := edit.copyOriginal(&x, name, entry); err != nil {
				return err
			}
		}
	}
	if err := x.materializeLinks(expected); err != nil {
		return err
	}
	data, err := json.Marshal(x.entries)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, "tree.json"), data, 0o644)
}

// copyOriginal 从只读基础树复制未修改的文件，按其大小占用本轮输出额度。
// copyOriginal copies an unmodified file from the read-only base tree, charging its size against the extraction output budget.
func (edit *sourceEdits) copyOriginal(x *extractor, name string, entry treeEntry) error {
	input, err := openRegular(edit.base, filepath.FromSlash(name))
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if err := x.chargeOutput(name, info.Size()); err != nil {
		return err
	}
	// 即使原来两个路径互为硬链接，也要分别创建独立文件。暂存树核验时还会重新计算副本摘要。
	// Create independent files even if two original paths were hard-linked; staging verification re-hashes each copy.
	return copyRegular(io.LimitReader(input, info.Size()), x.path(name), fileMode(entry))
}
