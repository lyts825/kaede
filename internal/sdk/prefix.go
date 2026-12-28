// prefix.go 安全加载、校验并将可迁移的 kaede SDK 安装前缀导入按内容寻址的私有缓存。
// Safely loads, verifies, and imports relocatable kaede SDK install prefixes into a content-addressed cache.

package sdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// maxMetadata 限制需完整读入内存的单份元数据大小。
// maxMetadata caps the size of a single metadata JSON document buffered in memory.
const maxMetadata = 32 << 20

// maxOwnedFiles 限制归属清单能声明的文件数量，与单文件大小限制分别生效。
// maxOwnedFiles caps how many files an ownership manifest may declare, independent of per-file size limits.
const maxOwnedFiles = 65536

// maxMemberBytes 是普通 SDK 成员的读取上限，读取时还会比较实际字节数与文件声明大小。
// maxMemberBytes caps reads of ordinary SDK member files alongside exact size checks.
const maxMemberBytes int64 = 2 << 30

// ErrOwnerMismatch 供调用方区分归属摘要与锁定值不符及其他目录校验错误。
// ErrOwnerMismatch lets callers distinguish an ownership digest mismatch from other verification errors.
var ErrOwnerMismatch = errors.New("SDK ownership SHA-256 mismatch")

// Load 原地核对安装前缀及其中已有的构建记录。返回后原文件仍可能变化，
// 调用方使用时需考虑再次核验。
// Load verifies an install prefix and any present build receipt in place; files may change afterward,
// so callers should re-verify when relying on them later.
func Load(ctx context.Context, prefix, expectedOwnerSHA string) (*model.PrebuiltPackage, error) {
	return loadSDK(ctx, prefix, expectedOwnerSHA, false, nil)
}

// LoadWithReceipt 要求安装中包含构建记录。若提供 verify，则先验证记录的原始字节，
// 再解析回调返回的内容。
// LoadWithReceipt requires a build receipt and, when verify is non-nil, authenticates the raw receipt
// bytes before parsing the returned payload.
func LoadWithReceipt(ctx context.Context, prefix, expectedOwnerSHA string, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	return loadSDK(ctx, prefix, expectedOwnerSHA, true, verify)
}

// loadSDK 为所有前缀校验错误附上路径及统一的错误类别，保留内部原因供调用方匹配。
// loadSDK wraps prefix verification failures with the path and ARTIFACT_UNTRUSTED category while preserving the cause.
func loadSDK(ctx context.Context, prefix, expectedOwnerSHA string, requireReceipt bool, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	pkg, err := load(ctx, prefix, expectedOwnerSHA, requireReceipt, verify)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: SDK prefix %q: %w", prefix, err)
	}
	return pkg, nil
}

// load 以打开的根目录为边界读取归属记录，核验整棵文件树后再解释安装清单与可选的构建记录。
// load reads the ownership record inside an opened root handle, verifies the full directory tree,
// and then parses the install manifest and optional build receipt.
func load(ctx context.Context, prefix, expected string, requireReceipt bool, verify func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 先 Lstat 确认前缀是目录，再以 os.OpenRoot 打开并比对 SameFile，防止打开期间目录被替换。
	// Lstat to confirm prefix is a directory, then open via os.OpenRoot and compare SameFile against directory swaps.
	info, err := os.Lstat(prefix)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("expected a directory")
	}
	root, err := os.OpenRoot(prefix)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		return nil, fmt.Errorf("SDK directory changed while opening")
	}
	var ownerBytes bytes.Buffer
	ownerSHA, ownerMode, err := readOwned(ctx, root, OwnerPath, maxMetadata, &ownerBytes)
	if err != nil {
		return nil, err
	}
	if expected != "" && ownerSHA != expected {
		return nil, fmt.Errorf("%w: expected %s, got %s", ErrOwnerMismatch, expected, ownerSHA)
	}
	var owner ownerRecord
	if err := parseDocument(ownerBytes.Bytes(), &owner); err != nil {
		return nil, fmt.Errorf("invalid SDK ownership record: %w", err)
	}
	if owner.Format != 1 || len(owner.Files) == 0 || len(owner.Files) > maxOwnedFiles {
		return nil, fmt.Errorf("unsupported SDK ownership record format or file count")
	}
	pkg := &model.PrebuiltPackage{Root: prefix, SHA256: ownerSHA, Files: make(map[string]model.PrebuiltFile, len(owner.Files)+1)}
	pkg.Files[OwnerPath] = model.PrebuiltFile{SHA256: ownerSHA, Mode: ownerMode}
	// 从声明文件反推出允许出现的目录。文件和目录共用大小写折叠后的名称表，防止跨平台冲突。
	// Derive permitted directories from owned files, sharing a case-folded name table to prevent cross-platform collisions.
	dirs := map[string]bool{".": true}
	names := map[string]string{strings.ToLower(OwnerPath): OwnerPath}
	for _, file := range owner.Files {
		if !portableSDKPath(file.Path) || !digestValid(file.SHA256) || file.Mode.Perm() != file.Mode {
			return nil, fmt.Errorf("invalid owned SDK file %q", file.Path)
		}
		if _, exists := names[strings.ToLower(file.Path)]; exists {
			return nil, fmt.Errorf("duplicate or conflicting SDK entry %q", file.Path)
		}
		names[strings.ToLower(file.Path)] = file.Path
		pkg.Files[file.Path] = model.PrebuiltFile{SHA256: file.SHA256, Mode: file.Mode}
		for dir := path.Dir(file.Path); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			folded := strings.ToLower(dir)
			if previous, exists := names[folded]; exists && previous != dir {
				return nil, fmt.Errorf("conflicting SDK directory %q", dir)
			}
			if _, exists := pkg.Files[dir]; exists {
				return nil, fmt.Errorf("conflicting SDK file and directory %q", dir)
			}
			names[folded] = dir
			dirs[dir] = true
		}
	}
	var installation, receipt bytes.Buffer
	var count int
	// 遍历实际目录可发现清单以外的内容，最后再按已核实的文件数判断有无缺失。
	// Walk the real directory tree to catch unowned entries, then compare the verified count to detect missing files.
	err = fs.WalkDir(root.FS(), ".", func(name string, dir fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if dir.IsDir() && dirs[name] {
			return nil
		}
		file, exists := pkg.Files[name]
		if !exists || !dir.Type().IsRegular() {
			return fmt.Errorf("unowned or non-regular SDK entry %q", name)
		}
		// 大文件只需流式校验，后续要解析的两份元数据才在同一次读取中保留原始字节。
		// Stream large files without buffering; retain raw bytes in the same pass only for the two JSON metadata files.
		var output io.Writer
		limit := maxMemberBytes
		switch name {
		case InstallPath:
			output, limit = &installation, maxMetadata
		case BuildReceiptPath:
			output, limit = &receipt, maxMetadata
		case OwnerPath:
			limit = maxMetadata
		}
		actual, mode, err := readOwned(ctx, root, name, limit, output)
		if err != nil {
			return err
		}
		// 非 Windows 平台还须核对可执行位（0o111）；Windows 文件系统不区分 POSIX 可执行权限位。
		// Also verify POSIX execute bits (0o111) off Windows, where filesystems do not track them.
		if actual != file.SHA256 || runtime.GOOS != "windows" && mode&0o111 != file.Mode&0o111 {
			return fmt.Errorf("SDK file %q differs from its ownership record", name)
		}
		count++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count != len(pkg.Files) || installation.Len() == 0 {
		return nil, fmt.Errorf("SDK is missing owned files or the install manifest")
	}
	var install installRecord
	if err := parseDocument(installation.Bytes(), &install); err != nil {
		return nil, fmt.Errorf("invalid install manifest: %w", err)
	}
	var build *buildReceipt
	// 旧清单可能没有构建记录。明确要求记录或已声明编译目标的 SDK 则不能省略。
	// Legacy manifests may omit build receipts, but explicit requireReceipt or declared CompilerTarget forbids omission.
	if _, present := pkg.Files[BuildReceiptPath]; present {
		receiptData := receipt.Bytes()
		if verify != nil {
			receiptData, err = verify(receiptData)
			if err != nil {
				return nil, err
			}
		}
		build = new(buildReceipt)
		if err := parseDocument(receiptData, build); err != nil {
			return nil, fmt.Errorf("invalid build receipt: %w", err)
		}
	} else if requireReceipt || install.CompilerTarget != "" {
		return nil, fmt.Errorf("SDK is missing the build receipt")
	}
	if err := projectInstall(pkg, dirs, install, build); err != nil {
		return nil, err
	}
	return pkg, nil
}

// parseDocument 只接受字段全部可识别的单份 JSON 文档，
// 通过 DisallowUnknownFields 与二次 Decode 检查 io.EOF 拒绝未知字段和尾随数据。
// parseDocument decodes a single strict JSON document, rejecting unknown fields and trailing data via a second Decode.
func parseDocument(data []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected data after JSON document")
	}
	return nil
}

// readOwned 从同一文件句柄计算 SHA-256，并按需复制到输出流。打开时核实文件身份，
// 读取时检测长度变化。
// readOwned hashes a file and optionally tees it to output from one open handle, checking identity
// across open and guarding against size changes while reading.
func readOwned(ctx context.Context, root *os.Root, name string, limit int64, output io.Writer) (string, fs.FileMode, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return "", 0, err
	}
	if !before.Mode().IsRegular() || before.Size() > limit {
		return "", 0, fmt.Errorf("invalid or oversized owned SDK file %q", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !os.SameFile(before, info) || !info.Mode().IsRegular() || info.Size() != before.Size() {
		return "", 0, fmt.Errorf("SDK file %q changed while opening", name)
	}
	hash := sha256.New()
	var writer io.Writer = hash
	if output != nil {
		writer = io.MultiWriter(hash, output)
	}
	// 多允许读取一个字节，确保文件增长时不会仅凭未变的前缀通过长度检查。
	// Allow one extra byte so a growing file cannot slip past the size check on an unchanged prefix.
	count, err := io.Copy(writer, io.LimitReader(contextReader{ctx, file}, info.Size()+1))
	if err != nil {
		return "", 0, err
	}
	if count != info.Size() {
		return "", 0, fmt.Errorf("SDK file %q changed while reading", name)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), info.Mode().Perm(), nil
}

// contextReader 在流式校验大文件时让上下文取消信号能在两次读取之间生效。
// contextReader checks context cancellation between reads while streaming large files.
type contextReader struct {
	ctx context.Context
	in  io.Reader
}

// Read 先检查取消状态，再把本次读取交给底层文件或数据流。
// Read checks ctx cancellation before delegating the read to the underlying reader.
func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(p)
}

// digestValid 要求清单摘要是固定长度的小写十六进制 SHA-256。
// digestValid reports whether value is a 64-character lowercase hexadecimal SHA-256 digest.
func digestValid(value string) bool {
	return len(value) == 64 && strings.Trim(value, "0123456789abcdef") == ""
}

// portableSDKPath 检查路径长度、目录深度、字符和各段结尾，
// 跨平台加载时也拒绝 Windows 保留设备名。
// portableSDKPath enforces cross-platform path limits, depth, characters, segment endings,
// and rejects Windows reserved device names on all platforms.
func portableSDKPath(name string) bool {
	// 依次校验长度上限（1024）、fs.ValidPath、目录深度（最多 31 个 "/"）、每段禁用字符及末尾点/空格；
	// 去除扩展名与尾空格并转大写后拦截 Windows 保留设备名（含上标数字变体 COM¹²³/LPT¹²³）。
	// Check length (<=1024), fs.ValidPath, depth (<=31 slashes), forbidden chars, trailing dots/spaces,
	// and Windows reserved device names (including superscript variants COM¹²³/LPT¹²³) after stripping extensions.
	if len(name) > 1024 || !fs.ValidPath(name) || name == "." || strings.Count(name, "/") > 31 {
		return false
	}
	for _, item := range strings.Split(name, "/") {
		if strings.HasSuffix(item, ".") || strings.HasSuffix(item, " ") || strings.ContainsAny(item, `<>:"\|?*`) ||
			strings.ContainsFunc(item, unicode.IsControl) {
			return false
		}
		base, _, _ := strings.Cut(strings.ToUpper(item), ".")
		switch strings.TrimRight(base, " ") {
		case "CON", "PRN", "NUL", "AUX", "CONIN$", "CONOUT$", "COM1", "COM2", "COM3", "COM4", "COM5",
			"COM6", "COM7", "COM8", "COM9", "COM¹", "COM²", "COM³", "LPT1", "LPT2", "LPT3", "LPT4",
			"LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "LPT¹", "LPT²", "LPT³":
			return false
		}
	}
	return true
}

// Open 验证外部前缀并复制到按内容寻址的私有缓存中，调用方负责持有共享缓存租约。
// Open verifies an external prefix and imports it into the private content-addressed cache; callers hold the shared cache lease.
func Open(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string) (*model.PrebuiltPackage, error) {
	return open(ctx, cacheDir, prefix, expectedOwnerSHA, nil)
}

// CacheProtection 由注册表提供平台相关的封存、保护状态检查和清理操作，
// 三者必须适用于同一种目录保护方式。
// CacheProtection provides platform-specific seal, verify, and remove callbacks that must share one directory protection scheme.
type CacheProtection struct {
	Seal, Verify, Remove func(directory string) error
}

// OpenProtected 使用调用方提供的保护机制导入 SDK，新建和复用的缓存目录都要通过相应验证。
// OpenProtected imports an SDK using caller-supplied protection hooks, verifying both new and cached directories.
func OpenProtected(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string, protection CacheProtection) (*model.PrebuiltPackage, error) {
	return open(ctx, cacheDir, prefix, expectedOwnerSHA, &protection)
}

// open 按归属记录摘要独占单代缓存。已有目录先复核，新目录先复制、封存并重新验证，
// 最后一次性发布。
// open exclusively manages one content-addressed SDK cache slot: re-verifying existing entries, or
// copying, sealing, re-verifying, and atomically publishing new ones.
func open(ctx context.Context, cacheDir, prefix, expectedOwnerSHA string, protection *CacheProtection) (_ *model.PrebuiltPackage, resultErr error) {
	pkg, err := Load(ctx, prefix, expectedOwnerSHA)
	if err != nil {
		return nil, err
	}
	base := filepath.Join(cacheDir, "sdk")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(base); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("invalid SDK cache directory %q", base)
	}
	// 按归属摘要定位内容寻址缓存并加独占锁；已有目录直接复核，否则导入到 .import-* 暂存区后再原子发布。
	// Key the cache directory by ownership digest under an exclusive lock; re-verify hits or stage into .import-* and publish atomically.
	destination := filepath.Join(base, pkg.SHA256)
	release, err := platform.LeaseFile(ctx, destination+".lock", platform.ExclusiveLease)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	if _, err := os.Lstat(destination); err == nil {
		return loadCached(ctx, destination, pkg.SHA256, protection)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	stage, err := os.MkdirTemp(base, ".import-")
	if err != nil {
		return nil, err
	}
	remove := removeStage
	if protection != nil {
		remove = protection.Remove
	}
	defer func() {
		if stage != "" {
			resultErr = errors.Join(resultErr, remove(stage))
		}
	}()
	if err := copyPrefix(ctx, stage, pkg, protection != nil); err != nil {
		return nil, err
	}
	if protection != nil {
		if err := protection.Seal(stage); err != nil {
			return nil, err
		}
	}
	authenticated, err := loadCached(ctx, stage, pkg.SHA256, protection)
	if err != nil {
		return nil, err
	}
	if err := platform.PublishNewDirectory(stage, destination); err != nil {
		return nil, err
	}
	// 成功发布后目录已改名，取消暂存清理，并让返回的组件从新位置读取。
	// After publishing succeeds the staged dir has been renamed; disarm cleanup and point Root at destination.
	stage = ""
	authenticated.Root = destination
	return authenticated, nil
}

// copyPrefix 按文件名顺序复制并重新计算摘要，捕获初次验证后发生的修改。
// 保留可执行位供后续平台核对。
// copyPrefix copies owned files in sorted order while re-hashing to catch post-load tampering,
// preserving execute bits for subsequent verification.
func copyPrefix(ctx context.Context, stage string, pkg *model.PrebuiltPackage, seal bool) error {
	source, err := os.OpenRoot(pkg.Root)
	if err != nil {
		return err
	}
	defer source.Close()
	names := make([]string, 0, len(pkg.Files))
	for name := range pkg.Files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		file := pkg.Files[name]
		// 无平台封存回调时直接落盘为只读（保留可执行位）；有封存回调时临时保留写位供 Seal 修改属性。
		// Write read-only (keeping execute bits) when no Seal callback is used; keep owner-write while Seal adjusts attributes.
		mode := fs.FileMode(0o444) | file.Mode&0o111
		if seal {
			mode |= 0o200
		}
		if err := platform.AtomicWrite(filepath.Join(stage, filepath.FromSlash(name)), mode, func(out io.Writer) error {
			actual, _, err := readOwned(ctx, source, name, maxMemberBytes, out)
			if err == nil && actual != file.SHA256 {
				err = fmt.Errorf("ARTIFACT_UNTRUSTED: SDK file %q changed while copying", name)
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// loadCached 核对缓存内容后再检查目录保护。没有平台回调时逐文件拒绝任何可写权限位。
// loadCached verifies cached contents and directory protection, rejecting any writable mode bit when no callback is provided.
func loadCached(ctx context.Context, destination, expected string, protection *CacheProtection) (*model.PrebuiltPackage, error) {
	pkg, err := Load(ctx, destination, expected)
	if err != nil {
		return nil, err
	}
	if protection != nil {
		if err := protection.Verify(destination); err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %w", err)
		}
		return pkg, nil
	}
	// 无平台保护回调时，逐文件确认缓存处于只读状态（所有写权限位 0o222 均未置位）。
	// Without a platform Verify hook, confirm every cached file has no write bits (0o222) set.
	for name := range pkg.Files {
		info, err := os.Lstat(filepath.Join(destination, filepath.FromSlash(name)))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: cached SDK file %q is not read-only", name)
		}
	}
	return pkg, nil
}

// removeStage 清理未发布的私有暂存区。Windows 删除只读文件前需先恢复普通文件的可写属性。
// removeStage removes an unpublished staging directory, restoring writable bits on regular files on Windows before deletion.
func removeStage(stage string) error {
	if runtime.GOOS == "windows" {
		if err := filepath.WalkDir(stage, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			return os.Chmod(name, 0o666)
		}); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return platform.RemoveAll(stage)
}
