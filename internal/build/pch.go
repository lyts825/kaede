// 本文件实现 C/C++ 预编译头（PCH）的路径校验、语言筛选、序列化参数与构建任务调度逻辑。
// This file implements path validation, language filtering, serialization flags,
// and build-task scheduling for C/C++ precompiled headers (PCH).

package build

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
)

// nativePCH 保存共享的预编译头任务、下游输入与复核函数。使用后还要检查生成时的依赖。
// nativePCH holds a shared precompiled-header task, its downstream action-cache input,
// and a post-use verification callback that rechecks all dependencies tracked during generation.
type nativePCH struct {
	// task 是构建该 PCH 的调度任务，下游编译任务须在其完成后运行。
	// task is the scheduling task that builds this PCH; downstream compile tasks wait on it.
	task *nativeTask
	// input 指向暂存 PCH 文件及其逻辑路径与缓存产物引用。
	// input points to the staged PCH file along with its logical path and cached artifact reference.
	input actioncache.Input
	// verify 在发布前复核生成 PCH 时跟踪到的全部输入文件。
	// verify rechecks every input file tracked while generating the PCH before publication.
	verify func() error
}

// resolvePCH 在包根目录下逐级检查预编译头路径，拒绝符号链接、非目录中间项和非普通文件。
// resolvePCH validates a precompiled-header path component by component beneath the package root,
// rejecting symlinks, non-directory intermediates, and non-regular target files.
func resolvePCH(directory, name string) (string, error) {
	if !packageRelative(name) || name == "." {
		return "", fmt.Errorf("expected a package-relative header, got %q", name)
	}
	// 限定在包根目录内逐级 Lstat，确保中间目录和目标头均不含符号链接且末端是普通文件。
	// Open the package root and Lstat each segment so no intermediate or target is a symlink
	// and the final entry is a regular file.
	root, err := os.OpenRoot(directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	at := ""
	parts := strings.Split(name, "/")
	for i, part := range parts {
		at = filepath.Join(at, part)
		info, err := root.Lstat(at)
		if err != nil {
			return "", fmt.Errorf("open precompiled header %q: %w", name, err)
		}
		if i == len(parts)-1 && !info.Mode().IsRegular() || i < len(parts)-1 && !info.IsDir() ||
			info.Mode().Type()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("precompiled header %q must be a regular file beneath its package", name)
		}
	}
	return filepath.Join(directory, at), nil
}

// pchLanguage 仅为 C 与 C++ 返回可用的预编译头语言，两者的序列化结果不能互换。
// pchLanguage returns a supported PCH language only for C and C++; their serialized PCH formats are not interchangeable.
func pchLanguage(source string) string {
	switch language := sourceLanguage(source); language {
	case "c", "c++":
		return language
	}
	return ""
}

// pchTextualFlags 以驱动支持的强制包含选项表达预编译头语义，
// 供扫描或不使用二进制预编译头的路径使用。
// pchTextualFlags expresses PCH semantics via the driver's force-include option (/FI for MSVC cl, -include otherwise)
// for dependency scanning and paths that do not use a binary PCH.
func pchTextualFlags(u *unit, source string, flags []string) []string {
	if u.pch == "" || pchLanguage(source) == "" {
		return flags
	}
	if clFlags(flags) {
		return append(slices.Clone(flags), "/FI", u.pch)
	}
	return append(slices.Clone(flags), "-include", u.pch)
}

// canUsePCH 排除非 C/C++ 源文件和参与模块提供或导入的翻译单元，避免混用两种序列化接口。
// canUsePCH excludes non-C/C++ sources and translation units that provide or import C++ modules
// so PCH and module serialization interfaces are not mixed.
func canUsePCH(u *unit, source string, module *moduleUnit) bool {
	return u.pch != "" && pchLanguage(source) != "" && (module == nil || module.provides == "" && len(module.requires) == 0)
}

// pchSerializationFlags 取消预编译头时间戳并嵌入文件内容，
// 减少对原始文件时间及临时输入目录的依赖。
// pchSerializationFlags disables PCH timestamps and embeds file contents in Clang serialized headers
// to reduce sensitivity to source mtimes and temporary input directories.
func pchSerializationFlags(flags []string) []string {
	return append(flags, "-Xclang", "-fno-pch-timestamp", "-Xclang", "-fmodules-embed-all-files")
}

// pchTask 为等价的编译环境复用同一预编译头任务。布尔值表示是否新建，
// 供调用方决定是否加入调度队列。
// pchTask deduplicates and returns a shared PCH build task for equivalent compile environments.
// The boolean result reports whether a new task was created so the caller knows whether to enqueue it.
func (b executor) pchTask(p *plan, u *unit, source, tool string, flags []string,
	configured map[*unit]*nativeTask, all map[string]*nativePCH) (*nativePCH, bool) {
	language := pchLanguage(source)
	if u.pch == "" || language == "" {
		return nil, false
	}
	command := append([]string{u.dir, u.pch, tool}, flags...)
	arguments := actioncache.LogicalArguments(actioncache.Action{Workspace: b.opt.Root, CacheDir: b.opt.CacheDir,
		Directory: u.dir, StagingRoot: b.stage, ImmutableRoots: b.compileRoots(u), Args: command})
	// 逻辑键用于跨目录的动作命名，本次任务的去重键再纳入真实目录，避免不同位置共享同一实例。
	// logicalKey names the action portably across directories; the deduplication key also includes u.dir
	// so distinct package locations never share the same in-process task instance.
	logicalKey := digest(fmt.Sprintf("%q\n%q\n%q", []string{u.key, p.runtime, language}, arguments, u.compileFeatures))
	key := digest(logicalKey + "\x00" + u.dir)
	if existing := all[key]; existing != nil {
		return existing, false
	}
	output := filepath.Join(b.stage, "h", key[:24], "header.pch")
	pch := &nativePCH{input: actioncache.Input{
		Path: output, LogicalPath: b.logical(p, u, "pch-"+language+"-"+logicalKey[:24]+".pch"), Kind: "pch",
	}}
	pch.task = &nativeTask{kind: "pch", name: u.pkg + "/" + u.name + "/" + language}
	pch.task.run = func(ctx context.Context) (bool, error) {
		return b.buildPCH(ctx, p, u, source, language, tool, flags, pch)
	}
	afterConfigure(pch.task, u, configured)
	all[key] = pch
	return pch, true
}

// buildPCH 以强制跟踪输入的动作构造预编译头。即使命中缓存，
// 也必须取得产物和后续可调用的复核函数。
// buildPCH constructs a precompiled header through an action with mandatory input tracking.
// Even on a cache hit, it must obtain both the cached artifact handle and a callable verify callback.
func (b executor) buildPCH(ctx context.Context, p *plan, u *unit, source, language, tool string, flags []string, pch *nativePCH) (bool, error) {
	preamble, err := b.pchPreamble(u.pch, pch.input.Path)
	if err != nil {
		return false, fmt.Errorf("PCH_FAILED: %s (%s): %w", u.key, language, err)
	}
	// Windows 托管工具链下 preamble 为空外层输入文件，需要显式强制包含真实头文件。
	// Under the managed Windows toolchain, preamble is an empty wrapper input so the real header must be force-included.
	flags = slices.Clone(flags)
	if preamble != u.pch {
		flags = append(flags, "-include", u.pch)
	}
	flags = pchSerializationFlags(append(flags, "-x", language+"-header"))
	a := b.action(tool, "pch", u.name+"/"+language, p, u, compileArguments(flags, preamble, pch.input.LogicalPath, ""))
	// 强制跟踪所有间接包含输入，确保缓存命中时仍能拿到产物句柄和发布前复核函数。
	// Require full tracking of transitive header inputs so cache hits still return an artifact handle and verify callback.
	a.RequireTracked = true
	a.StagingRoot = b.stage
	a.Inputs = []actioncache.Input{{Path: u.pch, Kind: "source"}}
	if preamble != u.pch {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: preamble, Kind: "source"})
	}
	for _, header := range u.generatedHeaders() {
		a.Inputs = append(a.Inputs, actioncache.Input{Path: header, Kind: "generated-header"})
	}
	includes, _ := u.compileInterface()
	a.SearchRoots = unique(append([]string{u.dir, filepath.Dir(u.pch)}, includes...))
	// Clang 序列化的文件身份与位置有关。命令仍用可迁移的逻辑路径，
	// 另以搜索目录摘要限制语法树的复用。
	// Clang serializes location-sensitive file identities; keep logical paths in the command while
	// binding AST reuse to a digest of the physical search roots.
	a.Settings = append(a.Settings, actioncache.Setting{
		Name: "pch.location-sha256", Value: digest(strings.Join(a.SearchRoots, "\x00")),
	})
	a.ImmutableRoots = b.compileRoots(u)
	if generated, ok := u.syntheticSources[source]; ok {
		a.ImmutableRoots = append(a.ImmutableRoots, generated.root)
		a.Settings = append(a.Settings, generated.settings...)
	}
	a.Outputs = []string{pch.input.Path}
	a.Scan = func(ctx context.Context, dep string) error {
		return b.scanCompileInputs(ctx, u.dir, tool, flags, preamble, dep, false)
	}
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		return b.command(ctx, u.dir, tool, compileArguments(flags, preamble, outputs[0], dep))
	}
	result, err := b.runAction(ctx, a)
	if err != nil {
		return false, fmt.Errorf("PCH_FAILED: %s (%s): %w", u.key, language, err)
	}
	pch.input.Artifact = b.artifact(pch.input.Path)
	pch.verify = result.Verify
	if pch.input.Artifact == nil || pch.verify == nil {
		return false, fmt.Errorf("PCH_FAILED: no verified precompiled header for %s (%s)", u.key, language)
	}
	return result.Hit, nil
}

// pchPreamble 在 Windows 托管工具链下创建空的外层输入，其他环境可直接使用原始头文件。
// pchPreamble creates an empty outer preamble wrapper on the managed Windows toolchain;
// other environments pass the original header path directly.
func (b executor) pchPreamble(header, output string) (string, error) {
	if runtime.GOOS != "windows" || b.opt.Tools.Root == "" {
		return header, nil
	}
	if err := b.scratch.prepare(); err != nil {
		return "", err
	}
	// 驱动通过宿主文件系统检查外层输入，前端通过沙箱只读文件映射读取真实头文件。
	// 保持输入目录稳定，使带 pragma once 的文件在不同调用间具有同一名称。
	// The driver checks the wrapper via the host filesystem while the frontend reads the real header via sandbox mapping.
	// Keeping the directory stable preserves canonical names for headers using #pragma once across invocations.
	wrapper := filepath.Join(filepath.Dir(output), "input", "preamble.h")
	return wrapper, platform.WriteFile(wrapper, nil, 0o644)
}

// nativePCHFlags 用指定的预编译头替换文本包含。输入一致性由动作的依赖跟踪和后续复核负责。
// nativePCHFlags replaces textual inclusion with the specified binary PCH (-include-pch).
// Input consistency is enforced by action dependency tracking and post-use verification.
func nativePCHFlags(u *unit, flags []string, name string) []string {
	result := make([]string, 0, len(flags)+4)
	for i := 0; i < len(flags); i++ {
		// C ABI 头已按实际参数强制包含在预编译头中，再次包含会改变没有防重保护的声明。
		// The C ABI header is already force-included inside the PCH; including it again would alter unguarded declarations.
		if u.cABI != nil && flags[i] == "-include" && i+1 < len(flags) && flags[i+1] == u.cABI.header {
			i++
			continue
		}
		result = append(result, flags[i])
	}
	return append(result, "-include-pch", name, "-Xclang", "-fno-validate-pch")
}
