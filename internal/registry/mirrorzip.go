// 文件 mirrorzip.go 实现离线注册表 ZIP 镜像的受限导入、元数据区间完整性校验、清单核对与缓存发布。
// File mirrorzip.go implements bounded import, metadata-range integrity verification, manifest
// validation, and cache publishing for offline registry ZIP mirrors.

package registry

import (
	"archive/zip"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// 将输入、索引、单个成员和总展开量分别设限。路径数和深度也要独立约束，
// 不能仅靠 ZIP 文件大小估计内存占用。
// Bound input, central directory, per-member, and total expanded sizes independently, alongside
// path count and depth limits, rather than relying on the compressed ZIP size alone.
const (
	// 原始离线 ZIP 最大输入（2 GiB）。
	// Maximum input size of an offline registry ZIP (2 GiB).
	mirrorZIPMaxInput = 2 << 30
	// 中央目录字节上限（16 MiB）。
	// Maximum central directory byte size (16 MiB).
	mirrorZIPMaxIndex = 16 << 20
	// .kaede-mirror.json 清单上限（8 MiB）。
	// Maximum size of the .kaede-mirror.json manifest (8 MiB).
	mirrorZIPMaxManifest = 8 << 20
	// 单个解压成员上限（1 GiB）。
	// Maximum uncompressed size of a single member (1 GiB).
	mirrorZIPMaxMember = 1 << 30
	// 总展开字节上限（8 GiB）。
	// Maximum total expanded byte count across all members (8 GiB).
	mirrorZIPMaxOutput = 8 << 30
	// 单成员与整包最大允许膨胀倍率。
	// Maximum permitted expansion ratio per member and for the archive as a whole.
	mirrorZIPMaxRatio = 256
	// 镜像最大路径/成员总数（含隐式父目录）。
	// Maximum total paths/entries in a mirror, including implicit parent directories.
	mirrorZIPMaxEntries = 65536
	// 单个成员路径最大字节长度。
	// Maximum byte length of a single member path.
	mirrorZIPMaxPath = 1024
	// 成员路径最大斜杠分隔层级。
	// Maximum slash-separated nesting depth of a member path.
	mirrorZIPMaxDepth = 32
	// 根目录固定文件清单路径。
	// Fixed path of the root mirror manifest file.
	mirrorManifestPath = ".kaede-mirror.json"
)

// mirrorManifestFile 以镜像根目录下的相对路径标识普通文件，摘要针对解压后的内容。
// mirrorManifestFile identifies a regular file by its mirror-relative path and uncompressed SHA-256 digest.
type mirrorManifestFile struct {
	// 镜像根相对路径（正斜杠）。
	// Mirror-relative path using forward slashes.
	Path string `json:"path"`
	// 解压后文件内容的 SHA-256 摘要。
	// SHA-256 digest of the uncompressed file contents.
	SHA256 string `json:"sha256"`
}

// mirrorManifestDocument 定义 ZIP 与目录镜像共用的文件清单。目录由布局描述，
// 清单本身不列入 Files。
// mirrorManifestDocument defines the shared file manifest for ZIP and directory mirrors; directories
// are implied by layout and the manifest itself is excluded from Files.
type mirrorManifestDocument struct {
	// 当前仅接受格式版本 1。
	// Manifest schema version; currently only version 1 is accepted.
	Format int `json:"format"`
	// 除清单自身外所有普通文件的摘要列表。
	// Digest list for every regular file except the manifest itself.
	Files []mirrorManifestFile `json:"files"`
}

// mirrorRange 保存一次随机读取的起始偏移及字节副本，供后续顺序读取 ZIP 时核对。
// mirrorRange records the offset and cloned bytes of a random read for verification during sequential hashing.
type mirrorRange struct {
	// 在原始 ZIP 中的起始字节偏移。
	// Starting byte offset in the raw ZIP input.
	offset int64
	// 该次随机读取返回的字节副本。
	// Cloned bytes returned by that random read.
	data []byte
}

// mirrorZIPReader 在 archive/zip 为目录项分配内存前限制读取量。
// 带清单的镜像还记录已读元数据区间，以便在计算整个 ZIP 的缓存摘要时核对这些字节。
// mirrorZIPReader enforces a read budget before archive/zip allocates for directory entries.
// For manifest-backed mirrors it also captures read metadata ranges to verify while hashing the full ZIP.
type mirrorZIPReader struct {
	// 底层只读输入。
	// Underlying read-only random-access input.
	source io.ReaderAt
	// bounded 为 true 时剩余允许读取的字节数。
	// Remaining allowed read bytes when bounded is true.
	budget int
	// 是否对 ReadAt 执行总读取量限制。
	// Whether ReadAt enforces the cumulative read budget.
	bounded bool
	// 是否缓存实际读取的字节区间供后续散列校验。
	// Whether to record read byte ranges for later hash cross-checking.
	capture bool
	// capture 期间累计的元数据字节区间。
	// Metadata byte ranges accumulated while capture is enabled.
	ranges []mirrorRange
}

// ReadAt 按请求长度扣减读取预算，按实际读取长度保存副本，
// 避免调用方复用缓冲区时改写待核对的数据。
// ReadAt charges the requested length against the budget and clones the bytes actually read so
// caller buffer reuse cannot mutate data awaiting verification.
func (r *mirrorZIPReader) ReadAt(p []byte, off int64) (int, error) {
	if r.bounded {
		if len(p) > r.budget {
			return 0, fmt.Errorf("ZIP metadata exceeds its read limit")
		}
		r.budget -= len(p)
	}
	n, err := r.source.ReadAt(p, off)
	if r.capture && n != 0 {
		r.ranges = append(r.ranges, mirrorRange{offset: off, data: bytes.Clone(p[:n])})
	}
	return n, err
}

// openMirrorZIP 将离线 ZIP 导入内容寻址缓存，
// 统一为读取或校验错误附上原始路径和不可信产物诊断。
// openMirrorZIP imports an offline ZIP into the content-addressed cache, wrapping read or
// validation failures with the source path and ARTIFACT_UNTRUSTED diagnostic.
func openMirrorZIP(cache, file string) (string, error) {
	dir, err := importMirrorZIP(cache, file)
	if err != nil {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: offline registry ZIP %s: %w", file, err)
	}
	return dir, nil
}

// importMirrorZIP 通过同一文件句柄取得大小并读取输入，只接受非空且在导入限制内的普通文件。
// importMirrorZIP stats and reads from a single file handle, accepting only non-empty regular files
// within mirrorZIPMaxInput.
func importMirrorZIP(cache, file string) (string, error) {
	source, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size == 0 || size > mirrorZIPMaxInput {
		return "", fmt.Errorf("expected a regular ZIP file of 1 to %d bytes", int64(mirrorZIPMaxInput))
	}
	return importMirrorReader(cache, source, size)
}

// importMirrorReader 根据是否带清单选择导入方式。带清单时先固定布局与期望摘要，
// 再校验原始 ZIP 字节，最后才解压或复用缓存。
// importMirrorReader dispatches on manifest presence. With a manifest, it locks down the layout
// and expected digests, verifies the raw ZIP bytes, and only then extracts or reuses the cache.
func importMirrorReader(cache string, source io.ReaderAt, size int64) (string, error) {
	input := &mirrorZIPReader{source: source, budget: mirrorZIPMaxIndex, bounded: true, capture: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return "", err
	}
	manifest := mirrorManifestMember(reader.File)
	if manifest == nil {
		// 旧镜像缺少各文件的明文摘要。先把输入流式复制到私有临时文件，后续只解压这份副本，
		// 避免一次将整个归档读入内存。
		// Legacy mirrors lack per-file plaintext digests; stream the input to a private temp file and
		// extract from that snapshot instead of buffering the entire archive in memory.
		input.ranges = nil
		return importLegacyMirror(cache, source, size)
	}
	layout, err := mirrorLayout(reader.File, size)
	if err != nil {
		return "", err
	}
	// 清单读取阶段重设预算为 2 倍清单上限加固定头部余量（64 KiB），以容纳局部文件头及压缩前/后读取。
	// Reset the read budget to 2x manifest limit plus 64 KiB headroom for local headers and I/O framing.
	input.budget = 2*mirrorZIPMaxManifest + 65536
	manifestData, err := readMirrorManifest(manifest, layout)
	if err != nil {
		return "", err
	}
	digest, err := hashMirrorRanges(source, size, input.ranges)
	if err != nil {
		return "", err
	}
	// 索引和清单已与 ZIP 摘要对应。后续内容读取由每个成员的长度与摘要约束，
	// 无需再保存随机读取的副本。
	// Index and manifest are now bound to the ZIP digest; later member reads are bounded by per-member
	// length and digest checks, so stop capturing random reads.
	input.ranges, input.bounded, input.capture = nil, false, false
	members := slices.DeleteFunc(slices.Clone(reader.File), func(file *zip.File) bool { return file == manifest })
	return publishMirror(cache, digest, layout, members, manifestData)
}

// importLegacyMirror 将无清单的旧 ZIP 边复制边散列，再从副本重读目录并确认仍是旧格式，
// 使缓存键与解压输入来自同一份字节。
// importLegacyMirror hashes a manifest-less legacy ZIP while copying it, then re-reads the index
// from the snapshot and confirms it remains legacy so cache key and extracted bytes match.
func importLegacyMirror(cache string, source io.ReaderAt, size int64) (string, error) {
	snapshot, err := os.CreateTemp("", "kaede-registry-*.zip")
	if err != nil {
		return "", err
	}
	defer os.Remove(snapshot.Name())
	defer snapshot.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(snapshot, hash), io.NewSectionReader(source, 0, size+1))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("ZIP size changed while reading")
	}
	input := &mirrorZIPReader{source: snapshot, budget: mirrorZIPMaxIndex, bounded: true}
	reader, err := openMirrorIndex(input, size)
	if err != nil {
		return "", err
	}
	if mirrorManifestMember(reader.File) != nil {
		return "", fmt.Errorf("ZIP manifest changed while reading")
	}
	layout, err := mirrorLayout(reader.File, size)
	if err != nil {
		return "", err
	}
	input.bounded = false
	return publishMirror(cache, fmt.Sprintf("%x", hash.Sum(nil)), layout, reader.File, nil)
}

// hashMirrorRanges 顺序计算整个 ZIP 的 SHA-256，并逐块核对先前解析过的元数据区间。
// 长度变化或区间未完全覆盖都会使导入失败。
// hashMirrorRanges sequentially computes the full ZIP SHA-256 while verifying every previously
// parsed metadata range chunk by chunk; size changes or unconsumed ranges fail import.
func hashMirrorRanges(source io.ReaderAt, size int64, ranges []mirrorRange) (string, error) {
	slices.SortFunc(ranges, func(a, b mirrorRange) int { return cmp.Compare(a.offset, b.offset) })
	hash := sha256.New()
	buf := make([]byte, 256<<10)
	reader := io.NewSectionReader(source, 0, size+1)
	for offset := int64(0); ; {
		n, err := reader.Read(buf)
		end := offset + int64(n)
		if end > size {
			return "", fmt.Errorf("ZIP size changed while reading")
		}
		for _, item := range ranges {
			if item.offset >= end {
				break
			}
			// 元数据可能跨越多个缓冲块或相互重叠。只比较与本块重合的部分，保留尚未读完的区间给下一轮。
			// Metadata ranges may span chunks or overlap; compare only the overlap with this buffer and
			// keep unfinished ranges for subsequent iterations.
			left, right := max(offset, item.offset), min(end, item.offset+int64(len(item.data)))
			if right > left && !bytes.Equal(buf[left-offset:right-offset], item.data[left-item.offset:right-item.offset]) {
				return "", fmt.Errorf("ZIP metadata changed at offset %d", left)
			}
		}
		for len(ranges) > 0 && ranges[0].offset+int64(len(ranges[0].data)) <= end {
			ranges = ranges[1:]
		}
		hash.Write(buf[:n])
		offset = end
		if err == io.EOF {
			if offset != size || len(ranges) != 0 {
				return "", fmt.Errorf("ZIP size changed while reading")
			}
			return fmt.Sprintf("%x", hash.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

// publishMirror 以 ZIP 原始摘要定位镜像并复核缓存内容。带清单时直接使用其中的摘要，
// 旧镜像在需要核验时才解压计算期望值。
// publishMirror publishes and verifies a mirror keyed by the raw ZIP digest. Manifest mirrors use
// the manifest digests directly; legacy mirrors decompress expected digests only when needed.
func publishMirror(cache, digest string, layout tree, files []*zip.File, manifest []byte) (string, error) {
	dest := filepath.Join(cache, "mirrors", digest)
	expected := layout
	var err error
	verify := func(dir string) error {
		if expected == nil {
			expected, err = readMirrorEntries(layout, files, "")
			if err != nil {
				return err
			}
		}
		return verifyMirror(dir, expected, files, manifest)
	}
	if manifest == nil {
		expected = nil
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		if err != nil {
			return "", err
		}
		return dest, nil
	}
	create := func(dir string) error {
		expected, err = readMirrorEntries(layout, files, dir)
		if err == nil && manifest != nil {
			err = os.WriteFile(filepath.Join(dir, mirrorManifestPath), manifest, 0o644)
		}
		return err
	}
	if err := publishObject(dest, verify, create); err != nil {
		return "", err
	}
	return dest, nil
}

// mirrorLayout 在写盘前检查成员类型、路径、存储位置及展开上限，
// 同时生成包含隐式父目录的布局。清单单独处理，不作为业务文件。
// mirrorLayout validates entry types, paths, storage ranges, and expansion limits before writing to
// disk, producing a tree with implicit parent directories while treating the manifest separately.
func mirrorLayout(files []*zip.File, size int64) (tree, error) {
	if len(files) == 0 || len(files) > mirrorZIPMaxEntries {
		return nil, fmt.Errorf("expected 1 to %d ZIP entries", mirrorZIPMaxEntries)
	}
	layout := make(tree)
	seen := make(map[string]bool, len(files))
	names := make(map[string]string)
	// memberRange 记录单个非空 ZIP 成员的压缩数据字节区间，用于检测成员重叠。
	// memberRange tracks the compressed byte span of a non-empty ZIP member for overlap detection.
	type memberRange struct {
		// start 为压缩数据起始偏移，end 为结束偏移（开区间）。
		// start is the inclusive start offset; end is the exclusive end offset of compressed data.
		start, end int64
		// name 为成员逻辑路径，用于冲突报错。
		// name is the member logical path reported on overlap errors.
		name string
	}
	var ranges []memberRange
	var output uint64
	for _, file := range files {
		mode := file.Mode()
		dir := mode.Type() == fs.ModeDir
		// 加密 ZIP 成员（通用标志位 bit 0）及非常规类型一律拒绝。
		// Reject encrypted ZIP entries (general purpose flag bit 0) and non-regular, non-directory entries.
		if (!dir && !mode.IsRegular()) || file.Flags&1 != 0 {
			return nil, fmt.Errorf("unsupported ZIP entry %q", file.Name)
		}
		name := strings.TrimSuffix(file.Name, "/")
		manifest := name == mirrorManifestPath
		if len(name) > mirrorZIPMaxPath || strings.Count(name, "/") >= mirrorZIPMaxDepth ||
			!portablePath(name) || (!manifest && !validMirrorPath(name, dir)) || (manifest && dir) {
			return nil, fmt.Errorf("invalid registry mirror path %q", file.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate ZIP entry %q", file.Name)
		}
		seen[name] = true
		// 先检查起始偏移，再按剩余空间约束压缩长度，避免把越界区间传给解压器。
		// Validate the start offset first and bound compressed size by remaining space before extraction.
		offset, err := file.DataOffset()
		if err != nil || offset < 0 || offset > size || file.CompressedSize64 > uint64(size-offset) {
			return nil, fmt.Errorf("invalid ZIP storage range for entry %q", file.Name)
		}
		if file.CompressedSize64 != 0 {
			ranges = append(ranges, memberRange{start: offset, end: offset + int64(file.CompressedSize64), name: name})
		}
		if dir && (file.UncompressedSize64 != 0 || file.CRC32 != 0) {
			return nil, fmt.Errorf("ZIP directory %q contains data", file.Name)
		}
		if file.UncompressedSize64 > uint64(mirrorZIPMaxMember) || (manifest && file.UncompressedSize64 > mirrorZIPMaxManifest) {
			return nil, fmt.Errorf("oversized ZIP entry %q", file.Name)
		}
		if file.UncompressedSize64 > file.CompressedSize64*mirrorZIPMaxRatio {
			return nil, fmt.Errorf("ZIP compression ratio exceeds %d at %q", mirrorZIPMaxRatio, file.Name)
		}
		if file.UncompressedSize64 > uint64(mirrorZIPMaxOutput)-output {
			return nil, fmt.Errorf("expanded ZIP exceeds %d bytes at %q", uint64(mirrorZIPMaxOutput), file.Name)
		}
		output += file.UncompressedSize64
		if manifest {
			continue
		}
		entry := treeEntry{Kind: directoryEntry}
		if !dir {
			entry = treeEntry{Kind: fileEntry, Executable: runtime.GOOS != "windows" && mode.Perm()&0o111 != 0}
		}
		if err := reserveMirrorPath(layout, names, name, entry); err != nil {
			return nil, err
		}
	}
	if len(layout) == 0 || output > uint64(size)*mirrorZIPMaxRatio {
		return nil, fmt.Errorf("invalid registry mirror size")
	}
	// 即便每个成员都在边界内，也可能有多个成员复用同一片压缩数据。
	// 按起点排序后检查相邻区间即可发现重叠。
	// Even in-bounds members could share compressed bytes; sort by start offset and check adjacent spans.
	slices.SortFunc(ranges, func(a, b memberRange) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(ranges); i++ {
		if ranges[i-1].end > ranges[i].start {
			return nil, fmt.Errorf("overlapping ZIP entries %q and %q", ranges[i-1].name, ranges[i].name)
		}
	}
	return layout, nil
}

// mirrorManifestMember 查找根目录下的固定清单名。
// 返回 nil 时由导入逻辑按旧镜像格式继续检查。
// mirrorManifestMember finds the fixed root manifest entry; returning nil signals the caller to
// treat the archive as a legacy mirror.
func mirrorManifestMember(files []*zip.File) *zip.File {
	for _, file := range files {
		if file.Name == mirrorManifestPath {
			return file
		}
	}
	return nil
}

// readMirrorManifest 核对清单长度、CRC 和 JSON 结构，再将摘要填回布局。
// 清单与普通文件必须一一对应，不能重复、漏列或引用目录。
// readMirrorManifest validates manifest size, CRC, and JSON schema, then populates digests into
// layout. Entries must map one-to-one with regular files (no duplicates, omissions, or directories).
func readMirrorManifest(file *zip.File, layout tree) ([]byte, error) {
	if file == nil {
		return nil, fmt.Errorf("missing ZIP mirror manifest")
	}
	source, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer source.Close()
	data, err := io.ReadAll(io.LimitReader(source, int64(file.UncompressedSize64)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != file.UncompressedSize64 || crc32.ChecksumIEEE(data) != file.CRC32 {
		return nil, fmt.Errorf("invalid ZIP mirror manifest bytes")
	}
	var manifest mirrorManifestDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("invalid ZIP mirror manifest: %w", err)
	}
	// 允许仅含空 registries 目录的镜像使用空文件列表，其他布局都需要明确列出文件。
	// Allow an empty file list only for a mirror containing solely an empty registries directory.
	if decoder.Decode(new(any)) != io.EOF || manifest.Format != 1 || manifest.Files == nil ||
		len(manifest.Files) == 0 && (len(layout) != 1 || layout["registries"].Kind != directoryEntry) {
		return nil, fmt.Errorf("invalid ZIP mirror manifest format")
	}
	for _, file := range manifest.Files {
		entry, ok := layout[file.Path]
		if !ok || entry.Kind != fileEntry || entry.SHA256 != "" || !validDigest(file.SHA256) {
			return nil, fmt.Errorf("invalid ZIP mirror manifest entry %q", file.Path)
		}
		entry.SHA256 = file.SHA256
		layout[file.Path] = entry
	}
	for name, entry := range layout {
		if entry.Kind == fileEntry && entry.SHA256 == "" {
			return nil, fmt.Errorf("ZIP mirror manifest omits %q", name)
		}
	}
	return data, nil
}

// validMirrorPath 按历史仓库和稀疏仓库各自的布局限制允许导入的路径。
// 分片对象须能从摘要或包名反推出完全相同的路径。
// validMirrorPath enforces allowed mirror paths for both legacy and sparse layouts; sharded objects
// must match the canonical path derived from their digest or package name.
func validMirrorPath(name string, dir bool) bool {
	parts := strings.Split(name, "/")
	if len(parts) == 1 {
		return !dir && name == "config.json" || dir && (name == "archives" || name == "ports" || name == "registries" || name == "proofs" || name == "index")
	}
	if (parts[0] == "ports" || parts[0] == "archives") && parts[1] == "sha256" {
		// 稀疏仓库内容寻址布局：ports/sha256/<两hex>/<sha256>.tar.zst 或 archives/sha256/<两hex>/<sha256>。
		// Sparse content-addressed layout: ports/sha256/<2-hex>/<sha256>.tar.zst or archives/sha256/<2-hex>/<sha256>.
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && len(parts[2]) == 2 && strings.Trim(parts[2], "0123456789abcdef") == ""
		case 4:
			if parts[0] == "archives" {
				return !dir && validDigest(parts[3]) && sparseArchivePath(parts[3]) == name
			}
			digest, ok := strings.CutSuffix(parts[3], ".tar.zst")
			return !dir && ok && validDigest(digest) && sparsePortPath(digest) == name
		}
		return false
	}
	switch parts[0] {
	case "index":
		// 稀疏单包索引分片布局：index/<前缀>/<包名>.json。
		// Sparse per-package sharded index layout: index/<prefix>/<package>.json.
		if len(parts) == 2 {
			return dir && len(parts[1]) <= 2 && strings.ToLower(parts[1]) == parts[1]
		}
		if len(parts) != 3 || dir {
			return false
		}
		pkg, ok := strings.CutSuffix(parts[2], ".json")
		return ok && isRegistryName(pkg) && sparseIndexPath(pkg) == name
	case "archives":
		if dir || len(parts) != 2 {
			return false
		}
		for _, suffix := range sourceArchiveSuffixes {
			if digest, ok := strings.CutSuffix(parts[1], suffix); ok {
				return validDigest(digest)
			}
		}
		return validDigest(parts[1])
	case "ports":
		return validDigest(parts[1]) && (len(parts) > 2 || dir)
	case "proofs":
		if parts[1] != "sha256" {
			return false
		}
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && len(parts[2]) == 2 && strings.Trim(parts[2], "0123456789abcdef") == ""
		case 4:
			return !dir && SignatureProofPath(parts[3]) == name
		}
	case "registries":
		if !isRegistryName(parts[1]) {
			return false
		}
		switch len(parts) {
		case 2:
			return dir
		case 3:
			return dir && parts[2] == "snapshots" || !dir && (parts[2] == "index.json" || parts[2] == "signed.json")
		case 4:
			digest, json := strings.CutSuffix(parts[3], ".json")
			return !dir && parts[2] == "snapshots" && json && validDigest(digest)
		}
	}
	return false
}

// reserveMirrorPath 递归登记缺省的父目录，拒绝路径冲突及文件和目录混用。
// 隐式目录也占用镜像路径名额。
// reserveMirrorPath recursively registers missing parent directories while rejecting path collisions
// and file/directory conflicts; implicit directories also count toward mirrorZIPMaxEntries.
func reserveMirrorPath(layout tree, names map[string]string, name string, entry treeEntry) error {
	if err := checkPath(names, name); err != nil {
		return err
	}
	if existing, ok := layout[name]; ok {
		if existing.Kind == directoryEntry && entry.Kind == directoryEntry {
			return nil
		}
		return fmt.Errorf("conflicting ZIP entry %q", name)
	}
	if parent := path.Dir(name); parent != "." {
		if err := reserveMirrorPath(layout, names, parent, treeEntry{Kind: directoryEntry}); err != nil {
			return err
		}
	}
	if len(layout) >= mirrorZIPMaxEntries {
		return fmt.Errorf("registry mirror exceeds %d paths", mirrorZIPMaxEntries)
	}
	layout[name] = entry
	return nil
}

// readMirrorEntries 逐个读取成员，核对清单中的摘要并补齐旧镜像缺失的摘要。
// dir 为空时只计算校验值，不创建文件。
// readMirrorEntries reads every member, checks manifest digests, and fills missing digests for
// legacy mirrors. When dir is empty, it hashes without writing files to disk.
func readMirrorEntries(layout tree, files []*zip.File, dir string) (tree, error) {
	for _, name := range layout.names() {
		if dir != "" && layout[name].Kind == directoryEntry {
			if err := os.Mkdir(filepath.Join(dir, filepath.FromSlash(name)), 0o755); err != nil {
				return nil, err
			}
		}
	}
	for _, file := range files {
		if file.Mode().IsDir() {
			continue
		}
		entry := layout[file.Name]
		var destination string
		if dir != "" {
			destination = filepath.Join(dir, filepath.FromSlash(file.Name))
		}
		actual, err := readMirrorEntry(file, destination, fileMode(entry))
		if err != nil {
			return nil, fmt.Errorf("ZIP entry %q: %w", file.Name, err)
		}
		if entry.SHA256 != "" && entry.SHA256 != actual {
			return nil, fmt.Errorf("ZIP mirror manifest SHA-256 differs for %q", file.Name)
		}
		entry.SHA256 = actual
		layout[file.Name] = entry
	}
	return layout, nil
}

// readMirrorEntry 在一次解压中同时计算 SHA-256 和 CRC，并按需写出普通文件。
// 实际展开长度必须与 ZIP 声明完全一致。
// readMirrorEntry computes SHA-256 and CRC in a single decompression pass, optionally writing the
// regular file, and enforces exact match with the declared uncompressed size.
func readMirrorEntry(file *zip.File, destination string, mode fs.FileMode) (string, error) {
	source, err := file.Open()
	if err != nil {
		return "", err
	}
	defer source.Close()
	// 多留一个字节让合法成员读到 EOF 并触发 ZIP 校验。若数据超长也会立即耗尽余量，
	// 无需继续展开。
	// Allow one probe byte so valid members reach EOF and trigger ZIP checks while overlong streams
	// exhaust the limit immediately without full decompression.
	limited := &io.LimitedReader{R: source, N: int64(file.UncompressedSize64) + 1}
	hash := sha256.New()
	crc := crc32.NewIEEE()
	checksums := io.MultiWriter(hash, crc)
	if destination == "" {
		_, err = io.Copy(checksums, limited)
	} else {
		err = copyRegular(io.TeeReader(limited, checksums), destination, mode)
	}
	if err != nil {
		return "", err
	}
	if limited.N != 1 {
		// 初始额度为 UncompressedSize64 + 1；剩余不为 1 说明实际解压字节少于或多于声明长度。
		// Initial allowance is UncompressedSize64 + 1; any remainder other than 1 means a length mismatch.
		return "", fmt.Errorf("uncompressed size differs from declared %d bytes", file.UncompressedSize64)
	}
	if crc.Sum32() != file.CRC32 {
		return "", zip.ErrChecksum
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

// verifyMirror 对照预期布局遍历缓存镜像，检查清单原文、文件类型、长度、执行位和内容摘要。
// 最后核对条目总数以发现缺失路径。
// verifyMirror walks a cached mirror against expected layout, verifying raw manifest bytes, file
// types, sizes, executable bits, and digests, then compares entry count to catch missing paths.
func verifyMirror(dir string, expected tree, files []*zip.File, manifest []byte) error {
	if manifest != nil {
		file, err := openRegular(dir, mirrorManifestPath)
		if err != nil {
			return err
		}
		actual, err := io.ReadAll(io.LimitReader(file, int64(len(manifest))+1))
		file.Close()
		if err != nil || !bytes.Equal(actual, manifest) {
			return fmt.Errorf("cached mirror manifest differs from the original ZIP")
		}
	}
	members := make(map[string]*zip.File, len(files))
	for _, file := range files {
		members[file.Name] = file
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || manifest != nil && name == mirrorManifestPath {
			return err
		}
		want, ok := expected[name]
		if !ok || entry.IsDir() != (want.Kind == directoryEntry) || !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected registry mirror entry %q", name)
		}
		seen++
		if entry.IsDir() {
			return nil
		}
		file, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		executable := runtime.GOOS != "windows" && info.Mode().Perm()&0o111 != 0
		member := members[name]
		if member == nil || !info.Mode().IsRegular() || info.Size() != int64(member.UncompressedSize64) || executable != want.Executable {
			return fmt.Errorf("registry mirror metadata differs for %q", name)
		}
		hash := sha256.New()
		crc := crc32.NewIEEE()
		if _, err := io.Copy(io.MultiWriter(hash, crc), io.LimitReader(file, int64(member.UncompressedSize64)+1)); err != nil {
			return err
		}
		if crc.Sum32() != member.CRC32 || fmt.Sprintf("%x", hash.Sum(nil)) != want.SHA256 {
			return fmt.Errorf("registry mirror content differs for %q", name)
		}
		return nil
	})
	// 遍历完毕后核对条目总数，捕获未出现在磁盘上但预期布局要求存在的缺失文件或目录。
	// Verify the total visited count to catch expected files or directories missing from disk.
	if err == nil && seen != len(expected) {
		return fmt.Errorf("registry mirror is incomplete")
	}
	return err
}
