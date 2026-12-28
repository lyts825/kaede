// Package toolchain 管理内置、外部和本机工具链的定位、安装与校验，
// 并用租约协调编译、修复和缓存回收。
// Manages discovery, installation, and verification of embedded, external, and local
// toolchains, coordinating builds, repairs, and cache eviction with file leases.
package toolchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"kaede/internal/platform"
)

// 安装完成标记与租约标记都绑定发行摘要。关键文件按固定大小分块校验，工具索引另设大小上限。
// Both completion and lease markers bind to the release digest; critical files are verified in fixed chunks and the tool index is size-capped.
const (
	// indexName 为发布索引文件名，在解包路径校验中被保留，防止归档伪造元数据。
	// indexName is the release index filename, reserved during extraction path validation to prevent archive spoofing.
	indexName = "kaede-toolchain.json"
	// readyName 为安装完成标记，其 mtime 同时供缓存回收判断最近使用时间。
	// readyName is the installation completion marker whose mtime also informs cache eviction LRU checks.
	readyName = ".kaede-complete"
	// leaseName 为安装归属标记，与 readyName 一起确认目录受租约协议管理。
	// leaseName is the lease ownership marker paired with readyName to confirm the directory follows the lease protocol.
	leaseName = ".kaede-lease-v1"
	// chunkSize 为关键文件快速校验的分块大小（4 MiB）。
	// chunkSize is the fixed chunk size (4 MiB) for fast critical-file verification.
	chunkSize = 4 << 20
	// maxIndexSize 限制工具索引 JSON 的最大字节数（1 MiB）。
	// maxIndexSize caps the tool index JSON size (1 MiB).
	maxIndexSize = 1 << 20
)

// bundleSHA256 由发布流程在链接时单独注入，作为验证归档的依据，不从归档自身读取。
// Injected separately at link time by the release pipeline to verify the bundle without trusting data inside it.
var bundleSHA256 string

// BundleDigest 返回当前程序所对应的宿主工具链归档摘要，未注入发布信息的构建可返回空串。
// Returns the host toolchain bundle SHA-256 digest for this binary, or empty when built without injected release metadata.
func BundleDigest() string { return bundleSHA256 }

// indexSHA256 用于在解析工具索引前验证其原始 JSON 字节。
// Authenticates the raw JSON bytes of the embedded tool index before unmarshaling.
var indexSHA256 string

// treeSHA256 固定完整目录树清单的压缩内容，还需与工具索引声明的摘要一致。
// Pins the compressed full directory tree manifest and must also match the digest declared in the tool index.
var treeSHA256 string

// ErrUntrusted 标识发行数据、归档或安装文件未通过可信性检查，
// 调用方可用 errors.Is 区分普通访问错误。
// Sentinel error marking release metadata, archives, or installed files that failed integrity checks.
var ErrUntrusted = errors.New("ARTIFACT_UNTRUSTED")

// Tools 汇集编译、归档和链接工具的路径、默认参数及运行库位置。
// 调用方应在工具与运行文件都不再使用后调用 Close，释放持有的共享租约。
// Bundles paths, default flags, and runtime locations for compiler, archiver, and linker tools.
// Callers must invoke Close once tools and runtime files are no longer needed to release the shared lease.
type Tools struct {
	// Local 记录用户显式选择的本机安装。Visual Studio 工具与 MSVC 目标使用同一份已验证快照。
	// Local holds an explicitly selected host installation; Visual Studio pairings reuse the verified MSVC snapshot.
	Local               *Candidate
	CC, CXX, AR, Linker string
	// CCArgs、CXXArgs、ARArgs 为置在用户参数之前的默认驱动选项。
	// CCArgs, CXXArgs, and ARArgs are default driver flags prepended before user arguments.
	CCArgs, CXXArgs, ARArgs []string
	// ID 为内容/归档摘要（非 MSVC 目标与目录名一致）；Root 为工具链安装根目录。
	// ID is the content or archive digest (matching the directory name for non-MSVC targets); Root is the install root.
	Target, ID, Root, Flavor string
	Version                  string
	CompilerTarget           string
	ClangResourceDir         string
	RuntimeDirs              []string
	DebugRuntimeDirs         []string
	LicenseFiles             []string
	// verifiedFiles 保存打开工具链时已核实的关键或运行库文件元信息，供 VerifiedFile 查询。
	// verifiedFiles stores metadata for critical or runtime files verified on open, backing VerifiedFile queries.
	verifiedFiles map[string]criticalFile
	// release 释放当前工具链目录上的共享读租约；未持锁的本机工具为 nil。
	// release unlocks the shared read lease on the toolchain directory; nil for unleased local tools.
	release func() error
}

// HostGNU 标识依赖可变宿主头文件和库的本机 GNU 风格工具，
// 缓存策略不能假定整套安装内容不可变。
// Reports whether these are local GNU-style tools backed by mutable host headers and libraries.
func (tools *Tools) HostGNU() bool {
	return tools.Local != nil && tools.Target != platform.MSVCTarget
}

// GCC 判断驱动是否为 GCC，供调用方选择与 Clang 不同的命令行选项。
// Reports whether the compiler driver flavor is GCC rather than Clang.
func (tools *Tools) GCC() bool { return tools.Flavor == "gcc" }

// CL 识别使用 cl 命令行的 MSVC 工具，不能仅凭 Windows 目标三元组推断驱动类型。
// Reports whether the toolchain uses native cl.exe CLI syntax instead of inferring from the Windows target triple alone.
func (tools *Tools) CL() bool { return tools.Flavor == "msvc-cl" }

// LeasedRelease 确认当前工具来自目标对应的已验证发行版，并且关联了安装目录的读租约。
// Reports whether this handle represents a verified release toolchain for its target backed by an active read lease.
func (tools *Tools) LeasedRelease() bool {
	return tools.Local == nil && tools.release != nil && tools.verifiedFiles != nil &&
		tools.ID != "" && tools.ID == DigestForTarget(tools.Target)
}

// VerifiedFile 只返回发行索引已列出、打开工具链时已核实的非空关键文件。
// 向缓存目录额外添加文件不会让它成为可信发行资源。
// Returns only non-empty critical files listed in the index and verified at open time; extra files dropped into cache are never returned.
func (tools *Tools) VerifiedFile(relative string) (string, bool) {
	file, ok := tools.verifiedFiles[relative]
	if !ok || file.Size <= 0 {
		return "", false
	}
	return filepath.Join(tools.Root, filepath.FromSlash(relative)), true
}

// Close 释放安装租约。未持有租约的本机工具无需额外清理。
// Releases the installation lease; a no-op for unleased local tools.
func (tools *Tools) Close() error {
	if tools.release == nil {
		return nil
	}
	return tools.release()
}

// DriverDefaults 为同时负责编译和链接的外部驱动配置选定的 CRT、链接器和库目录。
// kaede 自身分开的编译与链接步骤仍使用各自的参数。
// Configures CRT, linker, and library search flags for external drivers that both compile and link.
// kaede's own split compile/link phases continue to use their dedicated arguments.
func (tools *Tools) DriverDefaults(crt string) *Tools {
	if tools.Target != platform.MSVCTarget {
		return tools.WithCompilerDefaults()
	}
	clone := *tools
	// 默认按静态运行库（MT/MTd 或未指定）配置；MD/MDd 切换到动态 CRT。
	// Default to the static CRT (MT/MTd or unspecified); switch to dynamic CRT for MD/MDd.
	runtime := "static"
	switch crt {
	case "MD":
		runtime = "dll"
	case "MDd":
		runtime = "dll_dbg"
	}
	// /Brepro 消除 COFF 时间戳等非确定性字段；显式注入快照内 VC/SDK 库搜索路径。
	// /Brepro strips non-deterministic COFF timestamps; explicitly add snapshot VC/SDK library search paths.
	flags := []string{"-fms-runtime-lib=" + runtime, "-fuse-ld=lld", "-Wno-unused-command-line-argument", "-Xlinker", "/Brepro", "-Xlinker", "/defaultlib:kernel32.lib"}
	for _, dir := range []string{"vc/lib", "sdk/lib/ucrt", "sdk/lib/um"} {
		flags = append(flags, "-Xlinker", "/libpath:"+filepath.Join(tools.Root, filepath.FromSlash(dir)))
	}
	clone.CCArgs = slices.Concat(tools.CCArgs, flags)
	// MSVC 快照中 CC 与 CXX 共用 clang.exe，因此 C++ 额外前置 --driver-mode=g++。
	// Both CC and CXX point to clang.exe in MSVC snapshots, so prepend --driver-mode=g++ for C++.
	clone.CXXArgs = slices.Concat([]string{"--driver-mode=g++"}, tools.CXXArgs, flags)
	// 仅动态 CRT 需随产物携带对应运行库目录，静态链接时清空 RuntimeDirs。
	// Only dynamic CRTs ship runtime DLL directories alongside artifacts; clear RuntimeDirs for static linking.
	switch crt {
	case "MDd":
		clone.RuntimeDirs = tools.DebugRuntimeDirs
	case "MD":
	default:
		clone.RuntimeDirs = nil
	}
	return &clone
}

// WithCompilerDefaults 为直接运行或在 Windows 暂存根中运行的 LLVM-MinGW 补齐驱动参数。
// 需要改动时复制工具描述与参数切片，其他工具链保持原样。
// Populates default driver flags for LLVM-MinGW running directly or from a Windows staging root.
// Clones the descriptor and arg slices when modifying; returns other toolchains unchanged.
func (tools *Tools) WithCompilerDefaults() *Tools {
	if tools.Flavor != "llvm-mingw" || tools.Target != platform.WindowsTarget || tools.Root == "" {
		return tools
	}
	configured := *tools
	resource := configured.ClangResourceDir
	// 未预设资源目录时，仅接受纯数字版本化的驱动名 clang-<ver> 并推导 lib/clang/<ver>。
	// When unset, infer lib/clang/<ver> only from a strictly numeric versioned driver name clang-<ver>.
	if resource == "" {
		version, versioned := strings.CutPrefix(strings.TrimSuffix(filepath.Base(tools.CC), ".exe"), "clang-")
		if !versioned || version == "" || strings.Trim(version, "0123456789") != "" {
			return tools
		}
		resource = filepath.Join(tools.Root, "lib", "clang", version)
	}
	// 用内建头文件确认推导出的资源目录可用，避免把不完整的路径写入编译参数。
	// Confirm the inferred resource directory contains builtin stddef.h before injecting compiler flags.
	header := filepath.Join(resource, "include", "stddef.h")
	if info, err := os.Lstat(header); err != nil || !info.Mode().IsRegular() {
		return tools
	}
	configured.ClangResourceDir = resource
	defaults := []string{"-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off",
		"--sysroot=" + tools.Root, "-resource-dir=" + resource}
	// 克隆切片并仅追加缺失项，保证调用幂等且不改动原始 Tools 的参数。
	// Clone slices and append only missing options so calls are idempotent and leave the receiver untouched.
	add := func(args []string) []string {
		result := slices.Clone(args)
		for _, option := range defaults {
			if !slices.Contains(result, option) {
				result = append(result, option)
			}
		}
		return result
	}
	configured.CCArgs = add(tools.CCArgs)
	configured.CXXArgs = add(tools.CXXArgs)
	return &configured
}

// tool 记录工具在发行目录中的相对路径和应放在用户参数之前的驱动选项。
// Records a tool's relative path inside the release tree and default flags prepended before user arguments.
type tool struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
}

// criticalFile 描述快速校验所需的文件大小和有序分块摘要。
// Resolved 在逻辑名称与最终文件路径不同时记录后者。
// Describes the expected size and ordered chunk digests for fast verification; Resolved records the canonical target path for aliases.
type criticalFile struct {
	Size     int64    `json:"size"`
	Chunks   []string `json:"chunks"`
	Resolved string   `json:"resolved,omitempty"`
}

// target 返回内容校验使用的最终路径，未配置解析目标时直接使用索引中的名称。
// Returns the canonical path used for content verification, defaulting to the index key when Resolved is empty.
func (file criticalFile) target(name string) string {
	if file.Resolved != "" {
		return file.Resolved
	}
	return name
}

// index 汇集发行格式、目标、工具入口和关键文件元数据。
// 未导出的 release 与 source 由宿主选择，解析 JSON 时不能被覆盖。
// Aggregates release format, target, tool entrypoints, and critical-file metadata.
// Unexported release and source fields are chosen by the host and cannot be overwritten via JSON.
type index struct {
	release       distribution
	source        Source
	ArchiveSize   int64                   `json:"archive_size"` // 压缩归档精确字节数，用于外部读取/下载的长度约束。 / Exact compressed archive byte size for bounded reads/downloads.
	Format        int                     `json:"format"`       // 索引格式版本，当前仅接受 2。 / Index schema version; only 2 is accepted.
	Target        string                  `json:"target"`
	Flavor        string                  `json:"flavor"` // 仅接受 llvm-mingw、zig 或 clang-linux。 / Accepted values: llvm-mingw, zig, or clang-linux.
	CC            tool                    `json:"cc"`
	CXX           tool                    `json:"cxx"`
	AR            tool                    `json:"ar"`
	RuntimeDirs   []string                `json:"runtime_dirs"`
	Licenses      []string                `json:"licenses"`
	TreeSHA256    string                  `json:"tree_sha256"` // 完整目录树压缩文件的 SHA-256，须与链接期 treeDigest 一致。 / SHA-256 of the compressed tree manifest; must match link-time treeDigest.
	CriticalFiles map[string]criticalFile `json:"critical_files"`
	Source        struct {
		Version        string `json:"version"`
		CompilerTarget string `json:"compiler_target"`
	} `json:"source"`
}

// HostTarget 返回平台层选定的原生目标，当前宿主无受支持的原生目标时返回空串。
// Returns the native target selected by the platform package, or empty on unsupported hosts.
func HostTarget() string {
	return platform.HostTarget()
}

// Open 以默认校验策略打开工具链，空目标选择宿主原生工具。
// 使用结束后调用方负责关闭返回的 Tools。
// Opens a toolchain with default verification policy (empty target selects the host native toolchain). Callers must Close the returned Tools.
func Open(cacheDir, target string) (*Tools, error) {
	return OpenContext(context.Background(), cacheDir, target, false)
}

// InstallEvent 报告内嵌或外部 SDK 的安装进度。External 标识外部来源，
// Done 为真时发布已完成，可读取总耗时。
// Reports installation progress for embedded or external SDKs; External marks non-embedded sources and Done signals completed publication with Duration.
type InstallEvent struct {
	Target   string
	Flavor   string
	External bool
	Done     bool
	Files    int
	Total    int
	Duration time.Duration
}

// OpenContext 在共享租约下验证已安装的工具链。普通发行版默认校验关键文件，
// verifyFull 还核对完整目录树，并在归档已内嵌时校验该归档。
// Verifies an installed toolchain under a shared lease; regular releases check critical files by default, while verifyFull also validates the entire tree and embedded archive.
func OpenContext(ctx context.Context, cacheDir, target string, verifyFull bool) (*Tools, error) {
	return OpenContextWithProgress(ctx, cacheDir, target, verifyFull, nil)
}

// OpenContextWithProgress 使用默认来源打开工具链，需要实际解包时通过 progress 报告进度。
// 可传 nil 省略回调。
// Opens a toolchain from the default source, invoking progress (if non-nil) when extraction is required.
func OpenContextWithProgress(ctx context.Context, cacheDir, target string, verifyFull bool, progress func(InstallEvent)) (*Tools, error) {
	return OpenFrom(ctx, cacheDir, target, verifyFull, Source{}, progress)
}

// OpenFrom 选择目标对应的安装路径。普通发行版按摘要定位缓存，缺失时争取独占安装，
// 之后重新取得读租约并核验文件，成功才把租约交给调用方。
// Selects the installation path for target. Regular releases locate cache by digest, acquire an exclusive lease to install when missing,
// then reacquire a shared lease to verify before transferring lease ownership to the caller.
func OpenFrom(ctx context.Context, cacheDir, target string, verifyFull bool, source Source, progress func(InstallEvent)) (*Tools, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host := HostTarget()
	if host == "" {
		return nil, fmt.Errorf("toolchain is unavailable for host %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if target == "" {
		target = host
	}
	if target == platform.MSVCTarget {
		return openMSVC(ctx, cacheDir)
	}
	if platform.IsWASI(target) {
		return OpenWASI(ctx, cacheDir, target, source.Fetch, progress)
	}
	if target != host && !SupportsCross(target) {
		return nil, fmt.Errorf("toolchain target %q is unavailable on %s", target, host)
	}
	if target == host && embeddedBundle == "" && embeddedIndex == "" && embeddedTree == "" {
		return nil, errors.New("this kaede build has no embedded C/C++ toolchain. Use the kaede release executable for your platform")
	}
	metadata, err := readIndex(target)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUntrusted, err)
	}
	if err := checkHost(metadata); err != nil {
		return nil, err
	}
	if cacheDir == "" {
		return nil, errors.New("toolchain cache path is empty")
	}
	base, err := filepath.Abs(filepath.Join(cacheDir, "toolchains"))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("create toolchain cache: %w", err)
	}
	metadata.source = source
	root := filepath.Join(base, metadata.release.digest)
	lockPath := root + ".lock"
	retryDelay := 10 * time.Millisecond
	// 共享读锁/独占写锁循环：确保已安装工具链可被多进程并发复用，而冷安装仅由一个进程执行。
	// Shared/exclusive lease loop: allows concurrent reuse of installed toolchains while serializing cold installation to one process.
	for {
		release, err := platform.LeaseFile(ctx, lockPath, platform.SharedLease)
		if err != nil {
			return nil, fmt.Errorf("lock toolchain for reading: %w", err)
		}
		if !published(root, metadata.release.digest) {
			if err := release(); err != nil {
				return nil, err
			}
			// 不阻塞等待写锁。其他进程安装完成后可能立即长期持有读锁进行编译，
			// 回到读锁路径即可复用其成果。
			// Avoid blocking on the exclusive lease; another installer may immediately hold a long read lease so looping back to shared lease reuses its work.
			write, acquired, err := platform.TryLeaseFile(lockPath, platform.ExclusiveLease)
			if err != nil {
				return nil, fmt.Errorf("lock toolchain for installation: %w", err)
			}
			if acquired {
				err := ensureInstalled(ctx, root, metadata, progress)
				if err := errors.Join(err, write()); err != nil {
					return nil, err
				}
			} else {
				// 安装尚未完成时也可能有其他读者短暂占锁，按指数退避（10ms 起，封顶 50ms）重试并支持取消。
				// Retry with cancellable exponential backoff (10ms start, capped at 50ms) while other processes hold the lock.
				timer := time.NewTimer(retryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
				retryDelay = min(2*retryDelay, 50*time.Millisecond)
			}
			continue
		}
		// 校验失败时先释放共享锁，再优先透传调用方取消原因；否则提示使用 repair 修复。
		// Release the shared lease before returning verification failure, preferring caller cancellation or guiding the user to repair.
		if err := verifyInstalled(ctx, root, metadata, verifyFull); err != nil {
			_ = release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: %v. Run kaede compiler repair --target %s to reinstall %s", ErrUntrusted, err, target, root)
		}
		tools := metadata.tools(root)
		if metadata.Flavor == "llvm-mingw" && tools.ClangResourceDir == "" {
			_ = release()
			return nil, fmt.Errorf("%w: Clang resource directory is missing from toolchain %s", ErrUntrusted, root)
		}
		tools.release = release
		return tools, nil
	}
}

// ensureInstalled 在独占租约下重新检查发布标记，优先恢复上次切换留下的备份。
// 恢复后仍未就绪才重新安装。
// Under an exclusive lease, rechecks publication markers and recovers any backup from an interrupted swap before installing.
func ensureInstalled(ctx context.Context, root string, metadata *index, progress func(InstallEvent)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := metadata.release.digest
	if published(root, id) {
		return nil
	}
	hasDest, err := platform.RecoverDirectory(root, root+".previous")
	if err != nil {
		return fmt.Errorf("recover toolchain %s: %w", id, err)
	}
	if hasDest && published(root, id) {
		return nil
	}
	if err := install(ctx, metadata, root, hasDest, progress); err != nil {
		return fmt.Errorf("install toolchain %s: %w", id, err)
	}
	return nil
}

// readIndex 先核对发行摘要和索引大小，再解析并验证目标、格式、工具路径与关键文件分块信息。
// Authenticates release digests and index size bounds, then parses and validates target, schema, tool paths, and critical-file chunk metadata.
func readIndex(target string) (*index, error) {
	dist := distributionFor(target)
	if !validDigest(dist.digest) || !validDigest(dist.indexDigest) || !validDigest(dist.treeDigest) || len(dist.index) > maxIndexSize {
		return nil, errors.New("invalid embedded toolchain identifiers")
	}
	// 反序列化前先校验 JSON 原文长度与链接期注入的 SHA-256。
	// Verify raw JSON bytes against the link-time SHA-256 before unmarshaling.
	checksum := sha256.Sum256([]byte(dist.index))
	if hex.EncodeToString(checksum[:]) != dist.indexDigest {
		return nil, errors.New("embedded toolchain index SHA-256 does not match the release")
	}
	metadata := index{release: dist}
	if err := json.Unmarshal([]byte(dist.index), &metadata); err != nil {
		return nil, fmt.Errorf("parse embedded toolchain index: %w", err)
	}
	if metadata.Format != 2 || metadata.Target != target ||
		(metadata.Flavor != "llvm-mingw" && metadata.Flavor != "zig" && metadata.Flavor != "clang-linux") || len(metadata.Licenses) == 0 {
		return nil, errors.New("embedded toolchain index does not describe the requested platform")
	}
	// 索引中记录的树摘要必须与链接期固定的 treeDigest 完全一致。
	// The tree digest recorded in the index must exactly match the link-time treeDigest pin.
	if metadata.TreeSHA256 != dist.treeDigest {
		return nil, errors.New("toolchain tree SHA-256 does not match the release index")
	}
	names := []string{metadata.CC.Path, metadata.CXX.Path, metadata.AR.Path}
	if metadata.Flavor == "llvm-mingw" || metadata.Flavor == "clang-linux" {
		names = append(names, "bin/ld.lld.exe")
	}
	for _, name := range names {
		if indexed, ok := metadata.CriticalFiles[name]; !ok || indexed.Size <= 0 {
			return nil, fmt.Errorf("toolchain index has no SHA-256 for required tool %q", name)
		}
	}
	if len(metadata.CriticalFiles) > 256 {
		return nil, errors.New("too many critical toolchain files")
	}
	// 多个入口可能指向同一个文件。按最终路径归并并检查大小与分块摘要（按 chunkSize 向上取整），
	// 避免不同别名给出矛盾的校验依据。
	// Multiple aliases may reference one file; deduplicate by resolved path and verify sizes and chunk counts (ceil by chunkSize) agree.
	byTarget := make(map[string]criticalFile)
	for name, file := range metadata.CriticalFiles {
		parts := file.Size / chunkSize
		if file.Size%chunkSize != 0 {
			parts++
		}
		target := file.target(name)
		if !validPath(name) || !validPath(target) || file.Size < 0 || file.Size > maxMemberSize || int64(len(file.Chunks)) != parts {
			return nil, fmt.Errorf("invalid critical file entry for %q", name)
		}
		if previous, ok := byTarget[target]; ok && (previous.Size != file.Size || !slices.Equal(previous.Chunks, file.Chunks)) {
			return nil, fmt.Errorf("inconsistent critical file metadata for %q", target)
		}
		byTarget[target] = file
		for _, digest := range file.Chunks {
			if !validDigest(digest) {
				return nil, fmt.Errorf("invalid critical file digest for %q", name)
			}
		}
	}
	names = append(names, metadata.RuntimeDirs...)
	names = append(names, metadata.Licenses...)
	for _, name := range names {
		if !validPath(name) {
			return nil, fmt.Errorf("invalid path %q in embedded toolchain index", name)
		}
	}
	return &metadata, nil
}

// validDigest 只接受固定长度的小写十六进制 SHA-256 表示，保证摘要可直接比较并用作目录名。
// Accepts only fixed-length lowercase hexadecimal SHA-256 strings so digests are safe for direct comparison and directory names.
func validDigest(value string) bool {
	return len(value) == sha256.Size*2 && strings.Trim(value, "0123456789abcdef") == ""
}

// tools 将已验证索引中的相对路径展开到当前安装根，并附加目标所需的驱动默认参数。
// 租约由打开流程在核验后设置。
// Expands relative paths from the verified index under root and attaches target driver defaults; the lease is attached after verification.
func (metadata *index) tools(root string) *Tools {
	tools := &Tools{
		Root: root, ID: metadata.release.digest, Target: metadata.Target, Flavor: metadata.Flavor,
		Version:        metadata.Source.Version,
		CompilerTarget: metadata.Source.CompilerTarget,
		verifiedFiles:  metadata.CriticalFiles,
		CC:             filepath.Join(root, filepath.FromSlash(metadata.CC.Path)), CCArgs: metadata.CC.Args,
		CXX: filepath.Join(root, filepath.FromSlash(metadata.CXX.Path)), CXXArgs: metadata.CXX.Args,
		AR: filepath.Join(root, filepath.FromSlash(metadata.AR.Path)), ARArgs: metadata.AR.Args,
	}
	for _, dir := range metadata.RuntimeDirs {
		tools.RuntimeDirs = append(tools.RuntimeDirs, filepath.Join(root, filepath.FromSlash(dir)))
	}
	for _, license := range metadata.Licenses {
		tools.LicenseFiles = append(tools.LicenseFiles, filepath.Join(root, filepath.FromSlash(license)))
	}
	if tools.Flavor == "clang-linux" {
		tools.linuxDriverDefaults()
	}
	return tools.WithCompilerDefaults()
}

// marker 按类型、长度和完整内容检查安装标记。无法读取或条目类型不符时都视为标记无效。
// Checks an installation marker by type, exact length, and full content; unreadable or non-regular entries are invalid.
func marker(root, name, content string) bool {
	file := filepath.Join(root, name)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	value, err := os.ReadFile(file)
	return err == nil && string(value) == content
}

// published 快速判断真实目录中的完成标记是否与目标摘要一致。该检查不能代替文件内容校验。
// Quickly checks whether a real directory carries a completion marker matching identity; does not replace file content verification.
func published(root, identity string) bool {
	info, err := os.Lstat(root)
	return err == nil && info.IsDir() && marker(root, readyName, identity+"\n")
}
