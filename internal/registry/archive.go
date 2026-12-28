// archive.go 实现源码归档（ZIP 与 TAR 家族）的安全解包、路径规整、预算控制与跨平台链接物化。
// archive.go implements safe extraction, path normalization, resource budgeting, and cross-platform link materialization for source archives (ZIP and TAR families).

package registry

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// sourceArchiveSuffixes 列出旧式本地镜像可能使用的归档后缀，解包器仍按实际文件头选择格式。
// sourceArchiveSuffixes lists archive suffixes that legacy local mirrors may use; the extractor still dispatches by actual file header magic.
var sourceArchiveSuffixes = []string{".zip", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst", ".tar"}

// extractor 记录一次解包的目标目录、已剥离的公共前缀、逻辑条目表、名称冲突表和已分配的输出字节数。
// extractor tracks the destination root, stripped common prefix, logical entry table, collision map, and reserved output byte count for a single extraction.
type extractor struct {
	directory string            // 本次解包的目标根目录（通常为 stage/tree） / Target root directory for this extraction (usually stage/tree)
	strip     int               // 需要剥离的公共顶层目录层数，允许范围为 0..2 / Number of common leading directory components to strip (allowed range 0..2)
	prefix    [2]string         // 首个成员确立的前 strip 层公共目录名，后续成员必须一致 / Common leading directory names established by the first member; all later members must match
	entries   tree              // 跨平台逻辑目录树，用于统一摘要计算和链接解析 / Cross-platform logical directory tree used for canonical digesting and link resolution
	names     map[string]string // 大小写折叠后的路径映射，用于检测跨平台名称冲突 / Case-folded path map used to detect cross-platform name collisions
	output    int64             // 已预扣的常规输出字节总量（不含硬链接重复前已写入的独立份） / Total regular output bytes already charged against the budget
}

// extractArchive 按常规压缩格式展开归档，检查原始文件和结果目录树的摘要，不附加布局变换。
// extractArchive unpacks an archive in standard compressed formats and verifies both the raw archive and resulting tree digests without extra layout transforms.
func extractArchive(archive, stage string, strip int, archiveSHA, treeSHA string) error {
	return extractArchiveWithLayout(archive, stage, strip, archiveSHA, treeSHA, false, nil)
}

// extractArchiveWithLayout 先校验原始归档并读取成员，再允许 layout 选择源码根。
// 布局确定后才解析链接、比对逻辑摘要并写入源码树记录。
// extractArchiveWithLayout verifies the raw archive and reads its members before allowing layout to choose the source root.
// Only after the final layout is determined does it resolve links, check the logical tree digest, and write the source tree record.
func extractArchiveWithLayout(archive, stage string, strip int, archiveSHA, treeSHA string, plainTar bool, layout func(*extractor) error) error {
	if strip < 0 || strip > 2 {
		return fmt.Errorf("invalid strip-components %d", strip)
	}
	file, err := openRegular(filepath.Dir(archive), filepath.Base(archive))
	if err != nil {
		return err
	}
	defer file.Close()
	// 解包前基于同一文件句柄重新校验原始归档摘要，避免下载或暂存后被替换。
	// Re-verify the raw archive digest on the same open file handle before extraction to prevent post-download or post-staging replacement.
	actual, size, err := hashSourceArchive(file)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	if actual != archiveSHA {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive changed before extraction: expected %s, got %s", archiveSHA, actual)
	}
	// 按文件头魔数而非文件名后缀分派格式：PK\x03\x04 为常规 ZIP，PK\x05\x06 为空 ZIP。
	// Dispatch format by header magic bytes rather than filename suffix: PK\x03\x04 is a regular ZIP and PK\x05\x06 is an empty ZIP.
	var magic [6]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: unreadable archive signature: %w", err)
	}
	x := extractor{directory: filepath.Join(stage, "tree"), strip: strip, entries: make(tree), names: make(map[string]string)}
	if err := os.Mkdir(x.directory, 0o755); err != nil {
		return err
	}
	switch {
	case bytes.HasPrefix(magic[:], []byte("PK\x03\x04")) || bytes.HasPrefix(magic[:], []byte("PK\x05\x06")):
		err = x.readZIP(file, size)
	default:
		err = x.readArchiveTar(io.NewSectionReader(file, 0, size), magic, plainTar)
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	// 若调用方提供布局转换（例如直接依赖剥离唯一顶层目录），必须在解析链接前完成，
	// 使链接按最终源码根校验并参与摘要计算。
	// If the caller provides a layout transform (for example stripping the sole top-level directory for a direct dependency),
	// run it before resolving links so links are validated and digested against the final source root.
	if layout != nil {
		if err := layout(&x); err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
		}
	}
	if err := x.materializeLinks(treeSHA); err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: archive %s: %w", archiveSHA, err)
	}
	return writeSourceTreeRecord(stage, x.entries)
}

// archivePath 规整归档根部的点分量并验证可移植路径。剥离目录时所有成员必须共享相同前缀，
// 仅表示被剥离目录本身的条目返回空路径。
// archivePath normalizes leading dot components and validates a portable archive path.
// When stripping components, every member must share the same prefix; directory entries representing a stripped layer itself return an empty path.
func (x *extractor) archivePath(raw string, directory bool) (string, error) {
	name := raw
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if directory {
		name = strings.TrimSuffix(name, "/")
		if name == "." || name == "" && raw == "./" {
			return "", nil
		}
	}
	// 限制路径字节长度与目录层级，并拒绝不可移植字符或越界分量。
	// Bound path byte length and directory depth, rejecting non-portable characters or escaping components.
	if len(name) > 1024 || strings.Count(name, "/") >= 64 || !portablePath(name) {
		return "", fmt.Errorf("unsafe archive path %q", raw)
	}
	for i := range x.strip {
		prefix, remaining, present := strings.Cut(name, "/")
		// 普通文件至少要位于被剥离目录的下一层；目录条目允许恰好代表被剥离层本身。
		// Regular files must sit below the stripped directory depth; directory entries may represent a stripped layer itself.
		if !present && !directory {
			return "", fmt.Errorf("strip-components = %d requires %d common directory components: %q", x.strip, x.strip, raw)
		}
		if x.prefix[i] == "" {
			x.prefix[i] = prefix
		} else if prefix != x.prefix[i] {
			return "", fmt.Errorf("strip-components = %d requires a common directory prefix, found %q and %q", x.strip, x.prefix[i], prefix)
		}
		if !present {
			return "", nil
		}
		name = remaining
	}
	return name, nil
}

// writeSourceTreeRecord 将跨平台的逻辑目录树单独保存为 tree.json，
// 便于以后复核宿主展开结果。
// writeSourceTreeRecord persists the cross-platform logical directory tree as tree.json so host extraction results can be re-verified later.
func writeSourceTreeRecord(stage string, logical tree) error {
	data, err := json.Marshal(logical)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, "tree.json"), data, 0o644)
}

// reserve 登记条目并递归补齐缺少的父目录。重复的目录声明可以合并，
// 文件覆盖、名称冲突和条目超限一律拒绝。
// reserve registers an entry and recursively creates any missing parent directories.
// Duplicate directory declarations may merge, while file overwrites, name collisions, and entry-count overflows are rejected.
func (x *extractor) reserve(name string, entry treeEntry) error {
	if name == "" && entry.Kind == directoryEntry {
		return nil
	}
	if err := checkPath(x.names, name); err != nil {
		return err
	}
	if existing, ok := x.entries[name]; ok {
		if entry.Kind == directoryEntry && existing.Kind == directoryEntry {
			return nil
		}
		return fmt.Errorf("conflicting archive entry %q", name)
	}
	if parent := path.Dir(name); parent != "." {
		if err := x.reserve(parent, treeEntry{Kind: directoryEntry}); err != nil {
			return err
		}
	}
	if len(x.entries) >= maxSourceArchiveEntries {
		return fmt.Errorf("source archive exceeds %d entries", maxSourceArchiveEntries)
	}
	if entry.Kind == directoryEntry {
		if err := os.Mkdir(x.path(name), 0o755); err != nil {
			return x.creationError(name, err)
		}
	}
	x.entries[name] = entry
	return nil
}

// path 将已验证的逻辑路径转换为本次解包目录中的宿主路径。
// path converts a validated logical slash path into a host filesystem path under this extraction directory.
func (x *extractor) path(name string) string {
	return filepath.Join(x.directory, filepath.FromSlash(name))
}

// creationError 当宿主拒绝创建条目时，用文件身份查找是否与已创建的其他名称冲突，
// 无法确认冲突时保留底层错误。
// creationError checks by file identity whether a failed host creation collides with an already created entry;
// if no collision is confirmed, it preserves the underlying error.
func (x *extractor) creationError(name string, err error) error {
	// 某些宿主文件系统会按自身大小写或 Unicode 规范化规则将不同路径映射到同一条目，
	// 这里通过 os.SameFile 识别并给出更明确的冲突来源。
	// Some host filesystems fold distinct paths to the same entry via case or Unicode normalization rules;
	// use os.SameFile to identify and report the exact colliding name.
	info, statErr := os.Lstat(x.path(name))
	if statErr == nil {
		for _, existing := range x.entries.names() {
			if existing == name {
				continue
			}
			other, err := os.Lstat(x.path(existing))
			if err == nil && os.SameFile(info, other) {
				return fmt.Errorf("path name collision between %q and %q", existing, name)
			}
		}
	}
	return fmt.Errorf("create archive path %q: %w", name, err)
}

// writeFile 先保留逻辑名称，再独占创建文件。复制过程同时计算写入内容的 SHA-256，
// 成功后补入目录树。
// writeFile reserves the logical name first, then exclusively creates the regular file while hashing written bytes with SHA-256;
// on success it records the digest in the tree entry.
func (x *extractor) writeFile(name string, contents io.Reader, executable bool) error {
	entry := treeEntry{Kind: fileEntry, Executable: executable}
	if err := x.reserve(name, entry); err != nil {
		return err
	}
	hash := sha256.New()
	if err := copyRegular(io.TeeReader(contents, hash), x.path(name), fileMode(entry)); err != nil {
		return x.creationError(name, err)
	}
	entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
	x.entries[name] = entry
	return nil
}

// readZIP 在限定中央目录读取量的前提下打开 ZIP，再逐个处理目录、文件与链接。
// 成员数据另按文件及总输出预算限制。
// readZIP opens a ZIP archive under a central-directory read budget and processes directories, files, and symlinks in turn.
// Member payloads are separately bounded by per-file and total output budgets.
func (x *extractor) readZIP(file *os.File, size int64) error {
	input := &mirrorZIPReader{source: file, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return err
	}
	// 中央目录校验并读取完毕后关闭元数据读取预算，后续成员正文由单文件与总输出预算约束。
	// Disable the metadata read budget after validating the central directory; member payloads are governed by file and total output budgets.
	input.bounded = false
	for _, entry := range reader.File {
		mode := entry.Mode()
		name, err := x.archivePath(entry.Name, mode.IsDir())
		if err != nil {
			return err
		}
		switch {
		case mode.IsDir():
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case mode.IsRegular(), mode&os.ModeSymlink != 0:
			err = x.readZIPFile(entry, name)
		default:
			err = fmt.Errorf("unsupported ZIP entry %q", entry.Name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readZIPFile 普通文件先占用展开预算再写入。符号链接只限量读取目标文本，
// 等全部成员登记后才解析。
// readZIPFile charges the output budget before writing regular files. For symlinks it reads only a bounded target string,
// deferring resolution until all archive members are registered.
func (x *extractor) readZIPFile(entry *zip.File, name string) error {
	if entry.UncompressedSize64 > uint64(maxSourceArchiveFile) {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	// 仅普通文件提前占用输出预算；符号链接目标 text 另设 64 KiB 上限，待全部成员登记后再展开。
	// Charge the output budget upfront only for regular files; symlink target text has a separate 64 KiB cap and is materialized after all entries are registered.
	if entry.Mode().IsRegular() {
		if err := x.chargeOutput(name, int64(entry.UncompressedSize64)); err != nil {
			return err
		}
	}
	file, err := entry.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	if entry.Mode().IsRegular() {
		return x.writeFile(name, file, entry.Mode().Perm()&0o111 != 0)
	}
	const maxLinkText = 1 << 16
	data, err := io.ReadAll(io.LimitReader(file, maxLinkText+1))
	if err != nil {
		return err
	}
	if len(data) > maxLinkText {
		return fmt.Errorf("ZIP link target is too long: %q", name)
	}
	return x.reserve(name, treeEntry{Kind: symlinkEntry, Target: string(data)})
}

// readTar 在解码总量上限内读取 TAR。文件直接写入，链接暂存为逻辑条目，
// 直到归档结束才统一解析。
// readTar reads a TAR stream within the decoded-byte limit, writing regular files immediately and staging links as logical entries until EOF.
func (x *extractor) readTar(source io.Reader) error {
	decoded := &tarStream{source: source, limit: maxSourceArchiveDecoded}
	reader := tar.NewReader(decoded)
	globalHeaders := 0
	for {
		start := decoded.read
		header, err := reader.Next()
		if err == io.EOF {
			// archive/tar 即使缺少一个或两个结束块也可能返回 EOF，
			// 因此还要检查本次读取量及连续零字节数。
			// archive/tar may return EOF even when one or both end-of-archive blocks are missing,
			// so verify both the bytes read on this call and the trailing zero run.
			if decoded.read-start < 1024 || decoded.tailZeros < 1024 {
				return fmt.Errorf("tar archive is missing its end marker: %w", io.ErrUnexpectedEOF)
			}
			return decoded.checkPadding()
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			// 全局 PAX 记录计入解码预算，但其伪路径不进入源码树，另设记录数量上限。
			// Global PAX records count toward the decoded budget but their pseudo-paths do not enter the source tree, so enforce a separate record count limit.
			globalHeaders++
			if globalHeaders > maxSourceArchiveEntries {
				return fmt.Errorf("tar exceeds %d PAX global headers", maxSourceArchiveEntries)
			}
			if err := validateGlobalPAX(header.PAXRecords); err != nil {
				return err
			}
			continue
		}
		name, err := x.archivePath(header.Name, header.Typeflag == tar.TypeDir)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = x.reserve(name, treeEntry{Kind: directoryEntry})
		case tar.TypeReg, tar.TypeRegA:
			if err := x.chargeOutput(name, header.Size); err != nil {
				return err
			}
			err = x.writeFile(name, reader, header.Mode&0o111 != 0)
		case tar.TypeSymlink:
			err = x.reserve(name, treeEntry{Kind: symlinkEntry, Target: header.Linkname})
		case tar.TypeLink:
			target, pathErr := x.archivePath(header.Linkname, false)
			if pathErr != nil {
				return pathErr
			}
			err = x.reserve(name, treeEntry{Kind: hardlinkEntry, Target: target})
		default:
			err = fmt.Errorf("unsupported tar entry %q (type %q)", header.Name, header.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

// validateGlobalPAX 检查全局 PAX 元数据，禁止它为后续成员隐式指定路径、大小或稀疏布局。
// validateGlobalPAX checks global PAX metadata and forbids it from implicitly setting paths, sizes, or sparse layouts for subsequent members.
func validateGlobalPAX(records map[string]string) error {
	// 标准字段合并失败时 archive/tar 可能不返回 PAXRecords，不能把这种情况当作空的合法元数据。
	// archive/tar may leave PAXRecords nil when standard header merging fails; do not treat that as empty valid metadata.
	if records == nil {
		return fmt.Errorf("invalid PAX global metadata: %w", tar.ErrHeader)
	}
	if records["path"] != "" || records["linkpath"] != "" || records["size"] != "" {
		return fmt.Errorf("PAX global metadata cannot set file paths or sizes")
	}
	for key, value := range records {
		if value != "" && strings.HasPrefix(key, "GNU.sparse.") {
			return fmt.Errorf("PAX global metadata cannot set sparse file layout")
		}
	}
	return nil
}

// materializeLinks 核实链接关系并把硬链接规范化为文件内容，再比对逻辑树摘要。
// Windows 展开符号链接副本，其他平台保留原始相对链接。
// materializeLinks validates links, normalizes hard links to file entries, and verifies the logical tree digest.
// On Windows symlinks are materialized as copies; on other platforms original relative symlinks are preserved.
func (x *extractor) materializeLinks(expected string) error {
	// 先在逻辑树中统一解析所有链接并拦截目录环，再落地硬链接副本。
	// Resolve all links and reject directory cycles in the logical tree before materializing hard-link targets.
	resolved, err := x.entries.resolveLinks()
	if err != nil {
		return err
	}
	for _, name := range x.entries.names() {
		if x.entries[name].Kind != hardlinkEntry {
			continue
		}
		target := resolved[name]
		if err := x.chargeLinkedFile(name, target); err != nil {
			return err
		}
		// 无论宿主能否创建硬链接，逻辑条目都采用目标文件的摘要和执行位，使复制回退不改变内容身份。
		// Regardless of whether the host can create a hard link, copy the target's digest and executable bit so copy fallback preserves content identity.
		x.entries[name] = x.entries[target]
		if err := os.Link(x.path(target), x.path(name)); err != nil {
			if err := x.copyFile(name, target, x.entries[target]); err != nil {
				return err
			}
		}
		delete(resolved, name)
	}
	// 在按平台物化符号链接之前核对逻辑树摘要，确保 Windows 副本展开不影响跨平台树摘要。
	// Verify the logical tree digest before platform-specific symlink materialization so Windows copy expansion does not alter the cross-platform digest.
	if actual := treeDigest(x.entries); expected != "" && actual != expected {
		return fmt.Errorf("source tree SHA-256 mismatch: expected %s, got %s", expected, actual)
	}
	if runtime.GOOS == "windows" {
		// Windows 上将符号链接展开为普通目录与文件副本，并把新增副本字节计入输出预算。
		// On Windows, expand symlinks into regular directory and file copies and charge copied bytes against the output budget.
		visible, copies, err := x.entries.copyLayout(resolved)
		if err != nil {
			return err
		}
		for _, name := range visible.names() {
			if visible[name].Kind == directoryEntry && x.entries[name].Kind != directoryEntry {
				if err := os.Mkdir(x.path(name), 0o755); err != nil {
					return x.creationError(name, err)
				}
			}
			if source, ok := copies[name]; ok {
				if err := x.chargeLinkedFile(name, source); err != nil {
					return err
				}
				if err := x.copyFile(name, source, visible[name]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, name := range x.entries.names() {
		if link := x.entries[name]; link.Kind == symlinkEntry {
			if err := os.Symlink(link.Target, x.path(name)); err != nil {
				return fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: %q -> %q: %w", name, link.Target, err)
			}
		}
	}
	return nil
}

// chargeLinkedFile 按目标文件的实际长度计入额外输出，防止别名展开绕过文件总量限制。
// chargeLinkedFile charges the target file's actual size as additional output so alias expansion cannot bypass the total output cap.
func (x *extractor) chargeLinkedFile(name, target string) error {
	info, err := os.Stat(x.path(target))
	if err != nil {
		return err
	}
	return x.chargeOutput(name, info.Size())
}

// chargeOutput 在写入前核对单个文件和剩余总预算，比较剩余空间以避免先累加再检查造成溢出。
// chargeOutput checks the per-file cap and remaining total budget before writing, comparing against remaining headroom to avoid integer overflow.
func (x *extractor) chargeOutput(name string, size int64) error {
	if size < 0 || size > maxSourceArchiveFile {
		return fmt.Errorf("source archive entry %q exceeds %d bytes", name, maxSourceArchiveFile)
	}
	if size > maxSourceArchiveOutput-x.output {
		return fmt.Errorf("source archive expands beyond %d bytes at %q", int64(maxSourceArchiveOutput), name)
	}
	x.output += size
	return nil
}

// copyFile 以常规文件方式复制已解析的目标，适用于硬链接创建失败及需要展开链接的宿主。
// copyFile copies a resolved target as a regular file, used when hard-linking fails or on hosts that expand symlinks.
func (x *extractor) copyFile(destination, source string, entry treeEntry) error {
	file, err := openRegular(x.directory, filepath.FromSlash(source))
	if err != nil {
		return err
	}
	defer file.Close()
	if err := copyRegular(file, x.path(destination), fileMode(entry)); err != nil {
		return x.creationError(destination, err)
	}
	return nil
}
