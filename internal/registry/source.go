// 本文件实现归档与逐文件源码输入的逻辑树摘要计算、按规则筛选及暂存物化流程。
// This file implements logical tree digest computation, include filtering, and staging materialization for archive and raw-file source inputs.

package registry

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// SourceFileReference 以逻辑路径和原始内容摘要标识经配方认证的逐文件来源，不依赖下载地址。
// SourceFileReference identifies a recipe-authenticated raw source file by logical path and content digest, independent of download URLs.
type SourceFileReference struct {
	Path   string `toml:"path" json:"path"`     // 包内逻辑相对路径。Logical relative path within the package.
	SHA256 string `toml:"sha256" json:"sha256"` // 原始文件内容的小写 SHA-256 摘要。Lowercase SHA-256 digest of the raw file contents.
}

// SourceFiles 返回经过校验的文件引用副本，调用方可独立整理结果而不改动配方内部状态。
// SourceFiles returns a clone of the validated file references so callers can reorder or inspect them without mutating recipe state.
func (recipe *Recipe) SourceFiles() []SourceFileReference {
	return slices.Clone(recipe.sourceFiles)
}

// sourceFileReferences 统一摘要大小写并按路径排序，使文件引用顺序与配方中的声明顺序无关。
// sourceFileReferences normalizes digest casing and sorts by path so reference order is independent of declaration order in the recipe.
func sourceFileReferences(source model.Source) []SourceFileReference {
	var files []SourceFileReference
	for _, file := range source.Files {
		files = append(files, SourceFileReference{Path: file.Path, SHA256: strings.ToLower(file.SHA256)})
	}
	slices.SortFunc(files, func(a, b SourceFileReference) int { return cmp.Compare(a.Path, b.Path) })
	return files
}

// sourceFileTreeDigest 根据逐文件声明重建逻辑目录树，
// 补齐所有隐式父目录后计算与归档来源相同格式的摘要。
// sourceFileTreeDigest reconstructs the logical directory tree from per-file declarations,
// fills in all implicit parent directories, and computes the same digest format used for archives.
func sourceFileTreeDigest(files []model.SourceFile) string {
	logical := make(tree, len(files))
	for _, file := range files {
		logical[file.Path] = treeEntry{Kind: fileEntry, SHA256: file.SHA256}
		// 自底向上补齐隐式父目录；遇到已登记目录说明其更上层祖先也已存在，可提前结束。
		// Populate implicit parent directories bottom-up; hitting an existing entry means all higher ancestors are already present.
		for dir := path.Dir(file.Path); dir != "."; dir = path.Dir(dir) {
			if _, exists := logical[dir]; exists {
				break
			}
			logical[dir] = treeEntry{Kind: directoryEntry}
		}
	}
	return treeDigest(logical)
}

// sourceFileInput 将逻辑文件引用与本地对象根及其相对文件名配对，
// 区分包内输出位置与实际读取位置。
// sourceFileInput pairs a logical file reference with its local object root and relative filename,
// decoupling package output paths from on-disk read locations.
type sourceFileInput struct {
	SourceFileReference
	root, name string // 本地对象根目录与相对该根的文件名，与包内逻辑路径解耦。Local object root directory and relative filename, decoupled from the logical package path.
}

// sourceInputs 表示物化源码所需的本地输入。归档和逐文件列表走不同读取路径，
// 最终都生成同一种逻辑树记录。
// sourceInputs holds the local inputs needed to materialize source code. Archive and raw-file modes
// take different read paths but produce the same logical tree record.
type sourceInputs struct {
	archive  string            // 非空时按归档模式解包，与 files 互斥。When non-empty, extract as an archive (mutually exclusive with files).
	files    []sourceFileInput // 逐文件来源清单，按逻辑路径写入 tree。Raw-file source list written into tree by logical path.
	plainTar bool              // 归档模式下是否按未压缩 tar 解析。Whether archive mode treats the input as an uncompressed tar stream.
}

// materialize 将归档或逐文件输入写入独立暂存区。逐文件模式逐项核对原始摘要，
// 并在写入目录树记录前验证合计的逻辑树摘要。
// materialize writes archive or raw-file inputs into an isolated staging directory.
// Raw-file mode verifies every file's digest individually and checks the combined logical tree digest
// before writing the tree record.
func (input sourceInputs) materialize(ctx context.Context, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	if input.archive != "" {
		return extractSelectedArchiveFormat(ctx, input.archive, stage, strip, includes, archiveSHA, treeSHA, input.plainTar)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	for _, file := range input.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := x.addSourceFile(file); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source file %q (SHA-256 %s): %w", file.Path, file.SHA256, err)
		}
	}
	if actual := treeDigest(x.entries); treeSHA != "" && actual != treeSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source tree SHA-256 mismatch: expected %s, got %s", treeSHA, actual)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

// addSourceFile 检查目标路径和大小预算，精确复制单个原始文件，
// 并将实际写入字节的摘要与配方声明比对。
// addSourceFile validates the destination path and size budget, copies a single raw file verbatim,
// and compares the written digest against the recipe declaration.
func (x *extractor) addSourceFile(file sourceFileInput) error {
	if len(file.Path) > 1024 || strings.Count(file.Path, "/") >= 64 || !portablePath(file.Path) {
		return fmt.Errorf("unsafe raw file path %q", file.Path)
	}
	in, err := openRegular(file.root, file.name)
	if err != nil {
		return err
	}
	defer in.Close()
	size, err := sourceObjectSize(in, true)
	if err != nil {
		return err
	}
	if err := x.chargeOutput(file.Path, size); err != nil {
		return err
	}
	// 限制读取 size+1 字节，写完后要求恰好剩余 1 字节未读，从而确认实际长度等于预检的 size。
	// Cap reading at size+1 bytes and require exactly 1 byte remaining to prove the file length matched the pre-checked size.
	input := &io.LimitedReader{R: in, N: size + 1}
	if err := x.writeFile(file.Path, input, false); err != nil {
		return err
	}
	if input.N != 1 {
		return fmt.Errorf("file size changed while reading")
	}
	if actual := x.entries[file.Path].SHA256; actual != file.SHA256 {
		return fmt.Errorf("file SHA-256 mismatch: expected %s, got %s", file.SHA256, actual)
	}
	return nil
}

// extractSelectedArchive 在默认压缩格式下按 include-files 选择源码，
// 未指定筛选条件时保留整棵目录树。
// extractSelectedArchive extracts sources filtered by include-files using the default compressed archive format,
// preserving the entire tree when no filter is given.
func extractSelectedArchive(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string) error {
	return extractSelectedArchiveFormat(ctx, archive, stage, strip, includes, archiveSHA, treeSHA, false)
}

// extractSelectedArchiveFormat 根据调用方允许的归档格式解包，再按路径分量匹配筛选规则。
// 最终树只包含命中的非目录条目及其必要祖先目录。
// extractSelectedArchiveFormat extracts according to the allowed archive format and filters entries
// by path-component globs. The final tree contains only matched non-directory entries and their required ancestors.
func extractSelectedArchiveFormat(ctx context.Context, archive, stage string, strip int, includes []string, archiveSHA, treeSHA string, plainTar bool) (err error) {
	if len(includes) == 0 {
		return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, plainTar, nil)
	}
	// 先校验完整归档中的路径与链接，再应用筛选。即使被丢弃的成员发生变化，
	// 也必须能通过原始归档摘要发现。
	// Validate paths and links across the full archive before filtering so modifications even to
	// discarded members are detected via the raw archive digest.
	unfiltered, err := os.MkdirTemp(stage, ".kaede-unfiltered-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, platform.RemoveAll(unfiltered)) }()
	if err := extractArchiveWithLayout(archive, unfiltered, strip, archiveSHA, "", plainTar, nil); err != nil {
		return err
	}
	logical, err := loadSourceTreeRecord(unfiltered)
	if err != nil {
		return err
	}
	patterns := make([][]string, len(includes))
	for i, pattern := range includes {
		patterns[i] = strings.Split(pattern, "/")
	}
	selected := make(tree)
	for _, name := range logical.names() {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := logical[name]
		if entry.Kind == directoryEntry {
			continue
		}
		parts := strings.Split(name, "/")
		if !slices.ContainsFunc(patterns, func(pattern []string) bool {
			return platform.MatchPathGlob(pattern, parts)
		}) {
			continue
		}
		selected[name] = entry
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, exists := selected[dir]; exists {
				break
			}
			selected[dir] = logical[dir]
		}
	}
	if len(selected) == 0 {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source.include-files selected no archive files")
	}
	// 借用 sourceEdits.writeTree 将筛选后的逻辑树和对应文件写出至最终暂存区并校验 treeSHA。
	// Reuse sourceEdits.writeTree to emit the filtered logical tree and files to the final stage and verify treeSHA.
	edit := sourceEdits{base: filepath.Join(unfiltered, "tree"), logical: selected}
	if err := edit.writeTree(stage, treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: filter archive %s: %w", archiveSHA, err)
	}
	return nil
}

// loadSourceTreeRecord 从源码对象读取逻辑树记录。这里只负责解析，
// 调用方需要结合可信摘要或已完成的解包校验使用结果。
// loadSourceTreeRecord reads and parses tree.json from a source object directory;
// callers must pair the result with a trusted digest or completed extraction check.
func loadSourceTreeRecord(dir string) (tree, error) {
	data, err := readRegular(dir, "tree.json")
	if err != nil {
		return nil, err
	}
	var logical tree
	err = json.Unmarshal(data, &logical)
	return logical, err
}
