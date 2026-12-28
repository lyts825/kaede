// maintenance.go 提供工具链状态描述及在独占锁内修复托管快照与 MSVC 快照的维护入口。
// maintenance.go provides low-cost toolchain status descriptions and exclusive-lease repair entry points for managed and MSVC snapshots.

package toolchain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"kaede/internal/platform"
)

// Description 用于低成本列出工具链状态。查询不会安装或启动编译器，
// 状态也不能证明编译器可用。
// Description summarizes toolchain status cheaply without installing or launching compilers;
// the reported status alone does not guarantee the compiler is runnable.
type Description struct {
	// Archive 为对应的发行归档文件名（若适用）。
	// Archive is the release archive filename when applicable.
	Archive string `json:"archive,omitempty"`
	// Embedded 为真表示当前可执行文件已内嵌该发行版的工具链归档。
	// Embedded is true when this executable embeds the release archive.
	Embedded bool `json:"embedded"`
	// Target 为目标三元组，Flavor 为工具链家族，Version 为上游版本号。
	// Target is the target triple, Flavor is the toolchain family, and Version is the upstream version.
	Target  string `json:"target"`
	Flavor  string `json:"toolchain"`
	Version string `json:"version,omitempty"`
	// Digest 为缓存寻址身份（WASI 取文件清单摘要，普通发行版取归档摘要）。
	// Digest is the cache-addressing identity (manifest digest for WASI, archive digest for standard releases).
	Digest string `json:"toolchain_digest,omitempty"`
	// Status 取值为 unavailable、requires_host、not_installed、damaged 或 installed。
	// Status is one of unavailable, requires_host, not_installed, damaged, or installed.
	Status string `json:"status"`
	// Root 与 CC/CXX/AR/Linker 分别描述期望的安装根目录和工具二进制路径。
	// Root and CC/CXX/AR/Linker give the expected install root and tool binary paths.
	Root   string `json:"root,omitempty"`
	CC     string `json:"cc,omitempty"`
	CXX    string `json:"cxx,omitempty"`
	AR     string `json:"ar,omitempty"`
	Linker string `json:"linker,omitempty"`
}

// Describe 结合发行索引和现有缓存推导工具位置与安装状态。MSVC 依赖宿主，
// 其他目标只检查标记和必要工具文件是否存在。
// Describe derives tool paths and install status from release indexes and cache state.
// MSVC depends on the host; other targets only inspect markers and required binary files.
func Describe(cache, target string) (Description, error) {
	d := Description{Target: target, Status: "unavailable"}
	// MSVC 身份依赖宿主 Visual Studio 快照，静态描述阶段不触发扫描。
	// MSVC identity depends on the host Visual Studio snapshot; skip scanning during static description.
	if target == platform.MSVCTarget {
		d.Flavor, d.Status = "msvc", "requires_host"
		return d, nil
	}
	d.Digest = DigestForTarget(target)
	if !validDigest(d.Digest) {
		return d, nil
	}
	d.Root = filepath.Join(cache, "toolchains", d.Digest)
	if platform.IsWASI(target) {
		spec, _ := wasiPackage(target)
		d.Version, d.Flavor = spec.Version, "wasi-sdk"
		_, pin := wasiPackage(target)
		d.Archive = pin.Filename
		suffix := ""
		if runtime.GOOS == "windows" {
			suffix = ".exe"
		}
		bin := func(s string) string { return filepath.Join(d.Root, "bin", s+suffix) }
		d.CC, d.CXX, d.AR, d.Linker = bin("clang"), bin("clang"), bin("llvm-ar"), bin("wasm-ld")
	} else {
		m, err := readIndex(target)
		if err != nil {
			return d, fmt.Errorf("%w: %v", ErrUntrusted, err)
		}
		d.Flavor, d.Version = m.Flavor, m.Source.Version
		d.Archive, d.Embedded = archiveName(target), m.release.archive != ""
		toolPath := func(t tool) string { return filepath.Join(d.Root, filepath.FromSlash(t.Path)) }
		d.CC, d.CXX, d.AR = toolPath(m.CC), toolPath(m.CXX), toolPath(m.AR)
		// Zig 自带内建链接器，仅 llvm-mingw 与 clang-linux 单独暴露 ld.lld.exe。
		// Zig uses its built-in linker; only llvm-mingw and clang-linux expose a separate ld.lld.exe.
		if m.Flavor == "llvm-mingw" || m.Flavor == "clang-linux" {
			d.Linker = filepath.Join(d.Root, "bin", "ld.lld.exe")
		}
	}
	d.Status = "not_installed"
	// 使用 Lstat 判断根目录条目存在性，使悬空符号链接或残缺目录被归类为 damaged 而非 not_installed。
	// Use Lstat so dangling symlinks or partial directories report damaged instead of not_installed.
	if _, err := os.Lstat(d.Root); !errors.Is(err, os.ErrNotExist) {
		d.Status = "damaged"
		if published(d.Root, d.Digest) && nativeFile(d.CC) && nativeFile(d.CXX) && nativeFile(d.AR) && (d.Linker == "" || nativeFile(d.Linker)) {
			d.Status = "installed"
		}
	}
	return d, nil
}

// RepairMSVC 从当前宿主 Visual Studio 安装重建受管理的 MSVC 快照，
// 调用方使用完返回的工具后应释放租约。
// RepairMSVC rebuilds the managed MSVC snapshot from the host Visual Studio installation;
// the caller must release the lease once done with the returned Tools.
func RepairMSVC(ctx context.Context, cache string) (*Tools, error) {
	return openStudio(ctx, cache, Candidate{}, true)
}

// Repair 在安装锁内修复按摘要寻址的快照。先验证替换内容再切换目录，
// 不改写无法证明归属的非空目录。
// Repair restores a digest-addressed snapshot under the exclusive install lease,
// verifying replacement contents before switching directories and refusing to overwrite unowned non-empty dirs.
func Repair(ctx context.Context, cache, target string, source Source, progress func(InstallEvent)) error {
	if cache == "" {
		return errors.New("toolchain cache path is empty")
	}
	id := DigestForTarget(target)
	if !validDigest(id) || target != HostTarget() && !platform.IsWASI(target) && !SupportsCross(target) {
		return fmt.Errorf("TOOLCHAIN_MISSING: no release for %s", target)
	}
	root, err := filepath.Abs(filepath.Join(cache, "toolchains", id))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return err
	}
	// 修复必须持有独占租约，确保没有并行构建读取该目录，并先完成上次中断留下的目录切换恢复。
	// Hold an exclusive lease so no concurrent builds read the directory, then recover any interrupted publish first.
	release, err := platform.LeaseFile(ctx, root+".lock", platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	hasDest, err := platform.RecoverDirectory(root, root+".previous")
	if err != nil {
		return err
	}
	// 完成标记损坏时仍可通过租约标记确认归属。两者都无法核实时只允许接管空目录，防止覆盖外部数据。
	// Ownership can still be proven via the lease marker if the ready marker is damaged; otherwise adopt only an empty directory.
	if hasDest && !marker(root, leaseName, id+"\n") && !marker(root, readyName, id+"\n") {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		if len(entries) != 0 {
			return fmt.Errorf("%w: cannot establish ownership of %s", ErrUntrusted, root)
		}
	}
	if platform.IsWASI(target) {
		spec, pin := wasiPackage(target)
		return replaceWASI(ctx, root, spec, pin, source.Fetch, hasDest, progress)
	}
	m, err := readIndex(target)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUntrusted, err)
	}
	if err := checkHost(m); err != nil {
		return err
	}
	m.source = source
	return install(ctx, m, root, hasDest, progress)
}
