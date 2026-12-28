// cmake_native.go 提供原生 CMake 工程（CMakeLists.txt）的发现、构建图加载以及接入公共构建流程的入口。
// cmake_native.go provides discovery, build graph loading, and common build pipeline integration for native CMake projects (CMakeLists.txt).

package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/cmakeproject"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/resolve"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
)

// errNoCMake 让自动探测流程区分缺少 CMake 工程和已有入口无法访问这两种情况。
// errNoCMake lets auto-detection distinguish a missing CMake project from an inaccessible existing entrypoint.
var errNoCMake = errors.New("no CMakeLists.txt found")

// findCMakeSource 从目录或工程文件定位 CMakeLists.txt。显式起点只检查该目录，
// 隐式查找可向上到达工作区边界或文件系统根。
// findCMakeSource locates CMakeLists.txt starting from a directory or project file. An explicit start path checks
// only that directory, whereas implicit lookup walks upward until the workspace boundary or filesystem root.
func findCMakeSource(start, boundary string) (string, error) {
	dir, err := filepath.Abs(cmp.Or(start, "."))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		// 仅允许以 kaede.toml（大小写不敏感）或精确的 CMakeLists.txt 普通文件作为起点，并回退到其父目录。
		// Only regular kaede.toml (case-insensitive) or exact CMakeLists.txt files are accepted as starting paths, resolving to their parent directory.
		if !info.Mode().IsRegular() || !(strings.EqualFold(filepath.Base(dir), "kaede.toml") || filepath.Base(dir) == "CMakeLists.txt") {
			return "", usageError("project path must point to a directory or project file")
		}
		dir = filepath.Dir(dir)
	}
	for current := dir; ; current = filepath.Dir(current) {
		name := filepath.Join(current, "CMakeLists.txt")
		info, err := os.Stat(name)
		switch {
		case err == nil && info.Mode().IsRegular():
			return current, nil
		case err == nil:
			return "", usageError("%q must be a regular file", name)
		case !errors.Is(err, os.ErrNotExist):
			return "", err
		}
		// 显式指定起点时不向上越界；隐式查找在工作区边界或文件系统根处停止。
		// Do not walk upward when an explicit start path was given; implicit lookup stops at the workspace boundary or filesystem root.
		if start != "" || current == boundary || filepath.Dir(current) == current {
			return "", fmt.Errorf("%w (%s)", errNoCMake, dir)
		}
	}
}

// loadCMakeGraphs 拒绝只对 kaede 依赖解析有意义的选项，
// 确认本机具备相应目标能力后将 CMake 声明读取为公共构建图。
// loadCMakeGraphs rejects flags meaningful only to kaede dependency resolution and loads CMake declarations
// into common build graphs after verifying target support on this host.
func loadCMakeGraphs(ctx context.Context, root string, o options, opt resolve.Options) ([]model.Graph, error) {
	defer timings.Start(ctx, timings.Resolve)()
	for _, flag := range []string{"locked", "frozen", "fetch", "registry-dir", "features", "all-features", "no-default-features", "condition",
		"workspace-package", "allow-native-tools", "script", "with", "edition"} {
		if o.values[flag] != "" {
			return nil, usageError("native CMake builds do not support --%s", flag)
		}
	}
	if !model.SupportedTarget(opt.Target) {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	// 交叉目标仅在本机 MSVC 或发行版内置交叉工具链可用时才允许继续加载构建图。
	// Cross targets are allowed to load build graphs only when local MSVC or a bundled cross toolchain is available.
	if opt.Target != toolchain.HostTarget() && !opt.LocalMSVC && !toolchain.SupportsCross(opt.Target) {
		return nil, fmt.Errorf("TARGET_RESOURCE_MISSING: this release only includes the %s toolchain", toolchain.HostTarget())
	}
	return cmakeproject.Load(ctx, root, opt.Target, opt.Profile, o.cmakeDefinitions)
}

// buildCMakeProject 在共享缓存租约内选定编译器并读取 CMake 工程，
// 将图直接交给公共构建流程，跳过 kaede 清单解析。
// buildCMakeProject selects the compiler and loads the CMake project under a shared cache lease,
// handing the graphs directly to the common build pipeline while skipping kaede manifest resolution.
func buildCMakeProject(ctx context.Context, name, root, executable string, o options, out, errOut io.Writer) (resultErr error) {
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	// 先选定编译器以确定实际 Target 和 LocalMSVC 标志，再加载对应目标平台的 CMake 构建图。
	// Select the compiler first to establish the effective Target and LocalMSVC flags before loading target-specific CMake build graphs.
	if err := o.selectLocalCompiler(ctx, root, &opt, errOut); err != nil {
		return err
	}
	if o.checkedCompiler != nil {
		defer releaseAfter(&resultErr, o.checkedCompiler.Close)
	}
	o.cmakeGraphs, err = loadCMakeGraphs(ctx, root, o, opt)
	if err != nil {
		return err
	}
	opt.Context = ctx
	mode := ""
	if o.values["bundle"] != "" {
		mode = "bundle"
	}
	return buildCommand(ctx, name, mode, root, executable, o, opt, nil, out, errOut)
}
