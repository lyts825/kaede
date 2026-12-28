// tree.go 解析、验证工具链目录树清单，并在逻辑树中安全展开符号链接与硬链接。
// Parses and validates toolchain directory tree manifests and safely resolves symlinks and hard links within the logical tree.

package toolchain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 分别限制成员数量、单文件大小、索引大小、解压总量和路径长度。
// 下方类型名与发布清单中的字符串逐字对应。
// Enforces limits on member count, single-file size, index size, total expanded size, and path length.
// Entry type constants match the literal strings in the release manifest.
const (
	maxMembers      = 200000   // 目录树最大成员总数。 / Maximum number of entries in the tree manifest.
	maxMemberSize   = 1 << 30  // 单个常规文件上限（1 GiB）。 / Maximum size of a single regular file (1 GiB).
	maxTreeSize     = 64 << 20 // 压缩及解压后的目录树索引上限（64 MiB）。 / Maximum compressed/decoded tree index size (64 MiB).
	maxExpandedSize = 4 << 30  // 归档全部常规文件解压后的总大小上限（4 GiB）。 / Maximum total expanded size of all regular files (4 GiB).
	maxBundleSize   = 1 << 30  // 压缩工具链归档上限（1 GiB）。 / Maximum compressed toolchain bundle size (1 GiB).
	maxPathLength   = 4096     // 成员路径与链接目标文本最大字节长度。 / Maximum byte length for member paths and link targets.
	treeFile        = "file"
	treeDir         = "dir"
	treeSymlink     = "symlink"
	treeHardlink    = "hardlink"
)

// member 描述一个归档成员。常规文件携带长度和完整 SHA-256，链接保存原始目标文本，
// 目录没有文件负载。
// Describes a single archive member: regular files carry size and SHA-256, links carry raw target text, and directories carry no payload.
type member struct {
	Path   string `json:"path"`
	Type   string `json:"type"`
	Mode   uint32 `json:"mode"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Link   string `json:"link"`
}

// treeIndex 保留归档顺序，
// 同时用 paths 做精确路径查询、用 links 统计每个常规文件额外的硬链接数。
// size 只累计实际文件内容。
// Preserves archive order while indexing exact paths in paths and extra hard-link counts per regular file in links; size counts only regular file bytes.
type treeIndex struct {
	entries []member
	paths   map[string]int
	links   map[string]uint32
	size    int64
}

// readTree 先验证压缩索引的摘要，再限量解压并逐项解析。检查完字段、成员和链接关系后，
// 还要与独立的工具索引交叉核对。
// Authenticates the compressed tree digest, decodes within size limits, validates all entries and links, and cross-checks against the tool index.
func readTree(ctx context.Context, metadata *index) (*treeIndex, error) {
	if err := authenticate(ctx, metadata.release.tree, metadata.release.treeDigest, "tree index", maxTreeSize); err != nil {
		return nil, err
	}
	reader, err := openZstd(metadata.release.tree, maxTreeSize, 1)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	stream := &boundedStream{ctx: ctx, source: reader, limit: maxTreeSize}
	// 手动逐 token 流式解析顶层 JSON，避免一次性读入整份超大清单并严格拒绝未知字段、重复键与尾随数据。
	// Stream-parse top-level JSON tokens to avoid buffering huge manifests while rejecting unknown fields, duplicate keys, and trailing data.
	jsonReader := json.NewDecoder(stream)
	jsonReader.DisallowUnknownFields()
	if tok, err := jsonReader.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("expected a toolchain tree index object: %v", err)
	}
	tree := &treeIndex{paths: make(map[string]int), links: make(map[string]uint32)}
	foldNames := runtime.GOOS == "windows"
	folded := make(map[string]struct{})
	haveFormat, haveEntries := false, false
	for jsonReader.More() {
		key, err := jsonReader.Token()
		if err != nil {
			return nil, err
		}
		switch key {
		case "format":
			var format int
			if err := jsonReader.Decode(&format); err != nil || haveFormat || format != 1 {
				return nil, fmt.Errorf("invalid toolchain tree index format")
			}
			haveFormat = true
		case "entries":
			if haveEntries {
				return nil, fmt.Errorf("duplicate toolchain tree entries")
			}
			haveEntries = true
			if tok, err := jsonReader.Token(); err != nil || tok != json.Delim('[') {
				return nil, fmt.Errorf("expected an array of toolchain tree entries: %v", err)
			}
			for jsonReader.More() {
				if len(tree.entries) >= maxMembers {
					return nil, fmt.Errorf("too many toolchain tree entries")
				}
				var item member
				if err := jsonReader.Decode(&item); err != nil {
					return nil, err
				}
				// 文件系统可能忽略大小写，Windows 上额外检查大小写折叠后的重名，
				// 避免两个归档成员写入同一位置。
				// Check case-folded duplicates on Windows so two archive entries can never collide on a case-insensitive filesystem.
				if foldNames {
					name := strings.ToLower(item.Path)
					if _, exists := folded[name]; exists {
						return nil, fmt.Errorf("case-folded duplicate toolchain path %q", item.Path)
					}
					folded[name] = struct{}{}
				}
				if err := tree.add(item); err != nil {
					return nil, err
				}
			}
			if _, err := jsonReader.Token(); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("unexpected toolchain tree field %q", key)
		}
	}
	if _, err := jsonReader.Token(); err != nil {
		return nil, err
	}
	if err := jsonReader.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, fmt.Errorf("trailing data in toolchain tree index: %v", err)
	}
	if !haveFormat || !haveEntries || len(tree.entries) == 0 {
		return nil, fmt.Errorf("incomplete toolchain tree index")
	}
	// 符号链接可指向后续才出现的成员，等整棵逻辑目录树建立后再统一解析。
	// Resolve symlinks after the full logical tree is loaded because targets may appear later in the manifest.
	for _, entry := range tree.entries {
		if entry.Type == treeSymlink {
			if _, err := tree.resolve(entry.Path); err != nil {
				return nil, err
			}
		}
	}
	if err := tree.checkIndex(metadata); err != nil {
		return nil, err
	}
	return tree, nil
}

// validPath 只接受规范的本地相对路径，保留顶层安装标记和索引名。
// Windows 还排除尾随点或空格可能造成的重名。
// Accepts only canonical local relative paths, reserving top-level markers and indexName; on Windows also rejects trailing dots or spaces.
func validPath(name string) bool {
	if len(name) == 0 || len(name) > maxPathLength || name == "." || path.Clean(name) != name ||
		!validLinkText(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
		return false
	}
	top, _, _ := strings.Cut(name, "/")
	if runtime.GOOS == "windows" {
		// Windows API 会静默裁剪路径分量末尾的点和空格，拒绝此类名称以防两个不同键映射到同一文件。
		// Windows APIs silently strip trailing dots and spaces, so reject them to prevent aliasing distinct keys onto one file.
		for component := range strings.SplitSeq(name, "/") {
			if component != strings.TrimRight(component, ". ") {
				return false
			}
		}
	}
	// 顶层保留发布标记和索引文件名（忽略大小写），防止归档内容覆盖或伪造安装元数据。
	// Reserve top-level publication marker and index filenames case-insensitively so archives cannot overwrite or spoof metadata.
	return !strings.EqualFold(top, readyName) && !strings.EqualFold(top, leaseName) &&
		!strings.EqualFold(top, indexName)
}

// validLinkText 核对链接文本的长度、编码及字符范围。相对链接可以包含父目录分量，
// 是否越界由 resolve 逐级判断。
// Validates link target length, UTF-8 encoding, and allowed characters; relative ".." traversal bounds are checked step-by-step in resolve.
func validLinkText(name string) bool {
	// 排除反斜杠、Windows 保留通配/盘符分隔字符与控制字符，统一采用跨平台可验证的正斜杠相对形式。
	// Reject backslashes, Windows-reserved characters, and control characters to keep a uniform forward-slash relative form.
	return name != "" && len(name) <= maxPathLength && utf8.ValidString(name) &&
		!path.IsAbs(name) && !strings.ContainsAny(name, "\\:<>|\"?*") &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

// find 在已登记的逻辑成员中按原路径精确查找，不访问宿主文件系统，也不展开链接。
// Performs an exact lookup among registered logical entries without touching the host filesystem or following links.
func (tree *treeIndex) find(name string) (member, bool) {
	i, ok := tree.paths[name]
	if !ok {
		return member{}, false
	}
	return tree.entries[i], true
}

// add 逐项校验并登记目录树。父目录和硬链接的常规文件目标必须先出现，
// 只有常规文件可以声明内容大小和摘要。
// Validates and registers a member; parent directories and hard-link regular targets must precede dependents, and only regular files carry size/digest.
func (tree *treeIndex) add(item member) error {
	if !validPath(item.Path) || item.Mode > 0o777 {
		return fmt.Errorf("invalid toolchain path or mode for %q", item.Path)
	}
	if _, exists := tree.paths[item.Path]; exists {
		return fmt.Errorf("duplicate toolchain path %q", item.Path)
	}
	// 要求父目录先于子项登记，既保证归档自顶向下有序，也让解包可按流顺序直接创建条目。
	// Requiring parent directories first keeps the archive top-down ordered for streaming extraction.
	if parent := path.Dir(item.Path); parent != "." {
		dir, exists := tree.find(parent)
		if !exists || dir.Type != treeDir {
			return fmt.Errorf("toolchain entry %q must follow its directory %q", item.Path, parent)
		}
	}
	if item.Type != treeFile && (item.Size != 0 || item.SHA256 != "") {
		return fmt.Errorf("unexpected file data for toolchain entry %q", item.Path)
	}
	switch item.Type {
	case treeFile:
		// 用剩余额度比较本次增量（避免 int64 溢出），检查通过后才累加解压大小。
		// Compare against remaining budget to prevent int64 overflow before accumulating expanded size.
		if item.Size < 0 || item.Size > maxMemberSize || item.Size > maxExpandedSize-tree.size ||
			!validDigest(item.SHA256) || item.Link != "" {
			return fmt.Errorf("invalid toolchain file entry %q", item.Path)
		}
		tree.size += item.Size
	case treeDir:
		if item.Link != "" {
			return fmt.Errorf("unexpected link for toolchain directory %q", item.Path)
		}
	case treeSymlink:
		// Windows 发行归档将别名实体化为常规文件，故拒绝在 Windows 上登记符号链接或硬链接。
		// Windows release archives materialize aliases as regular files, so reject symlinks and hard links on Windows.
		if runtime.GOOS == "windows" || !validLinkText(item.Link) {
			return fmt.Errorf("invalid toolchain symlink %q to %q", item.Path, item.Link)
		}
	case treeHardlink:
		target, exists := tree.find(item.Link)
		if runtime.GOOS == "windows" || !exists || target.Type != treeFile || item.Mode != target.Mode {
			return fmt.Errorf("toolchain hard link %q must follow its regular target %q with the same mode", item.Path, item.Link)
		}
		// 累计目标文件的额外硬链接数，供全量校验核对实际 nlink == 1 + tree.links[path]。
		// Track extra hard links per target so full verification enforces nlink == 1 + tree.links[path].
		tree.links[item.Link]++
	default:
		return fmt.Errorf("unsupported toolchain entry type %q", item.Type)
	}
	tree.paths[item.Path] = len(tree.entries)
	tree.entries = append(tree.entries, item)
	return nil
}

// resolve 在逻辑目录树中逐个分量展开路径。不能预先整体清理，
// 因为符号链接后的双点分量应相对展开后的目标解析。
// Resolves a path component-by-component inside the logical tree without pre-cleaning so ".." after a symlink resolves relative to the symlink target.
func (tree *treeIndex) resolve(name string) (member, error) {
	current := make([]string, 0, 8)
	pending := strings.Split(name, "/")
	followed := 0
	selected := member{Path: ".", Type: treeDir}
	for len(pending) > 0 {
		if selected.Type != treeDir {
			break
		}
		next := pending[0]
		pending = pending[1:]
		switch next {
		case "", ".":
			continue
		case "..":
			if len(current) == 0 {
				return member{}, fmt.Errorf("toolchain link %q escapes the tree", name)
			}
			current = current[:len(current)-1]
			continue
		}
		fullPath := path.Join(strings.Join(current, "/"), next)
		found, exists := tree.find(fullPath)
		if !exists {
			return member{}, fmt.Errorf("missing toolchain link target %q for %q", fullPath, name)
		}
		if found.Type == treeSymlink {
			followed++
			// 沿用 POSIX 常见的 40 次符号链接展开上限，防止成环或恶意深链。
			// Follow the standard POSIX 40-symlink expansion cap to stop cycles and excessively deep chains.
			if followed > 40 {
				return member{}, fmt.Errorf("too many symbolic links in toolchain path %q", name)
			}
			// 相对链接从所在目录开始解释。先处理链接目标，再继续原路径中尚未解析的后缀。
			// Interpret relative links from their parent directory by prepending target components ahead of remaining suffixes.
			pending = append(strings.Split(found.Link, "/"), pending...)
			continue
		}
		current = append(current, next)
		selected = found
	}
	if len(pending) != 0 {
		return member{}, fmt.Errorf("toolchain link %q traverses a nondirectory", name)
	}
	if selected.Type == treeDir {
		// 结尾的点或双点分量可能让当前目录与上次查到的条目不同，需要按最终路径重新取值。
		// Trailing "." or ".." may shift the final directory away from the last fetched entry, so look up again by joined path.
		if len(current) == 0 {
			return member{Path: ".", Type: treeDir}, nil
		}
		selected, _ = tree.find(strings.Join(current, "/"))
	}
	// 硬链接归并到其所指向的常规文件成员，方便调用方统一核对大小与内容摘要。
	// Dereference hard links to their underlying regular file entry for uniform size and digest checks.
	if selected.Type == treeHardlink {
		selected, _ = tree.find(selected.Link)
	}
	return selected, nil
}

// checkIndex 核对关键文件的最终路径与大小、工具可执行性、许可证和运行库目录。
// 仅当文件只有一个分块时，整文件摘要才能与该分块直接比较。
// Cross-checks critical file canonical paths/sizes, tool executability, licenses, and runtime dirs; compares the whole-file digest only for single-chunk files.
func (tree *treeIndex) checkIndex(metadata *index) error {
	for name, expected := range metadata.CriticalFiles {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || file.Path != expected.target(name) || file.Size != expected.Size ||
			len(expected.Chunks) == 1 && file.SHA256 != expected.Chunks[0] {
			return fmt.Errorf("toolchain tree does not match the critical file index for %q", name)
		}
	}
	for _, name := range []string{metadata.CC.Path, metadata.CXX.Path, metadata.AR.Path} {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || runtime.GOOS != "windows" && file.Mode&0o100 == 0 {
			return fmt.Errorf("required executable %q is missing from the toolchain tree", name)
		}
	}
	for _, name := range metadata.Licenses {
		file, err := tree.resolve(name)
		if err != nil || file.Type != treeFile || file.Size == 0 {
			return fmt.Errorf("required license %q is missing from the toolchain tree", name)
		}
	}
	for _, name := range metadata.RuntimeDirs {
		dir, err := tree.resolve(name)
		if err != nil || dir.Type != treeDir {
			return fmt.Errorf("required runtime directory %q is missing from the toolchain tree", name)
		}
	}
	return nil
}
