// compiler.go 实现 kaede compiler 子命令分发与工具链配置主流程（configure、check、prepare、repair、pin、unpin）。
// compiler.go implements kaede compiler subcommand dispatch and the main toolchain configuration workflow (configure, check, prepare, repair, pin, unpin).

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

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// compilerResult 汇总编译器操作的实际工具链身份、自检复用情况和驱动参数。
// 配置模式还会返回生成的环境、构建目录或编译数据库位置。
// compilerResult summarizes the resolved toolchain identity, self-check cache reuse, and driver arguments for compiler operations.
// Configure mode also populates the generated environment, build directory, and compilation database paths.
type compilerResult struct {
	Version         string               `json:"version,omitempty"`              // 实际工具链版本字符串。Effective toolchain version string.
	CRT             string               `json:"crt,omitempty"`                  // 生效的运行库（MSVC 目标缺省为 "MT"）。Effective C runtime library (defaults to "MT" for MSVC targets).
	CheckCached     bool                 `json:"check_cached"`                   // 本次是否直接复用了已通过的自检缓存记录。Whether a previously passed self-check cache record was reused.
	Operation       string               `json:"operation"`                      // 子命令名：configure、check、prepare、repair 或 pin。Subcommand name: configure, check, prepare, repair, or pin.
	Compiler        *toolchain.Candidate `json:"compiler,omitempty"`             // 选用本机编译器时记录候选元数据，发行工具链为 nil。Candidate metadata when a local compiler is used; nil for release toolchains.
	Mode            string               `json:"mode"`                           // 生效的配置模式（原生 CMake 在输出中归一化为 "cmake"）。Effective configuration mode (normalized to "cmake" in output for native CMake).
	Project         string               `json:"project"`                        // 工程根或独立环境目录的绝对路径。Absolute path of the project root or standalone environment directory.
	Target          string               `json:"target"`                         // 目标平台三元组。Target platform triple.
	Profile         string               `json:"profile"`                        // 构建配置名（如 debug、release）。Build profile name (e.g., debug, release).
	Toolchain       string               `json:"toolchain"`                      // 工具链类型（Flavor）。Toolchain flavor identifier.
	ToolchainDigest string               `json:"toolchain_digest"`               // 工具链身份摘要（ID）。Toolchain identity digest (ID).
	CC              string               `json:"cc"`                             // C 编译器路径（外部环境模式下指向 shim）。Path to the C compiler (points to the shim in external environment mode).
	CXX             string               `json:"cxx"`                            // C++ 编译器路径（外部环境模式下指向 shim）。Path to the C++ compiler (points to the shim in external environment mode).
	CCArgs          []string             `json:"cc_args,omitempty"`              // kaede/cmake-native 模式下 C 驱动默认参数。Default C driver arguments in kaede/cmake-native modes.
	CXXArgs         []string             `json:"cxx_args,omitempty"`             // kaede/cmake-native 模式下 C++ 驱动默认参数。Default C++ driver arguments in kaede/cmake-native modes.
	Environment     string               `json:"environment,omitempty"`          // 外部配置模式生成的虚拟环境目录。Virtual environment directory generated in external configure modes.
	ToolchainFile   string               `json:"cmake_toolchain_file,omitempty"` // 生成的 kaede-toolchain.cmake 路径。Path to the generated kaede-toolchain.cmake file.
	Generator       string               `json:"generator,omitempty"`            // 外部 CMake 实际选用的生成器名称。Actual generator name selected for external CMake.
	BuildDir        string               `json:"build_dir,omitempty"`            // 外部 CMake 按生成器隔离的构建目录。Generator-isolated build directory for external CMake.
	CompileCommands string               `json:"compile_commands,omitempty"`     // 生成或存在的 compile_commands.json 路径。Path to the generated or existing compile_commands.json file.
}

// compilerCommand 解析 compiler 子命令。发现与绑定操作使用本机配置流程，
// 安装、校验、固定和工程配置共用工具链选择流程。
// compilerCommand dispatches compiler subcommands. Discovery and binding operations use the local configuration flow,
// while installation, verification, pinning, and project configuration share the toolchain selection pipeline.
func compilerCommand(ctx context.Context, cmd command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, cmd, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(cmd, args[0])
	if !ok {
		return withHint(usageError("unknown compiler subcommand %q", args[0]), suggestSubcommand("compiler", args[0], subcommandNames(cmd)))
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	o.color, o.structured = inv.Color, inv.JSON
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	// 列出/查询/绑定/解绑走本机配置路径；其余子命令统一进入工具链打开与自检流程。
	// list/info/bind/unbind follow the local configuration path; remaining subcommands share toolchain opening and probing.
	switch sub.name {
	case "configure", "check", "prepare", "repair", "pin", "unpin":
	default:
		return localCompilerCommand(ctx, sub.name, o, out, errOut)
	}
	if len(o.positional) != 0 {
		return usageError("Usage: kaede %s", sub.usage)
	}
	return configureCompiler(ctx, sub.name, o, inv.Executable, out, errOut)
}

// configureCompiler 根据工程入口和环境确定目标与配置，打开并校验对应工具链，
// 再按操作决定是否更新版本约束、IDE 数据或外部环境。
// configureCompiler resolves target and profile from the project entrypoint and environment, opens and verifies the toolchain,
// and updates version pins, IDE metadata, or external environments according to the requested operation.
func configureCompiler(ctx context.Context, operation string, o options, executable string, out, errOut io.Writer) (resultErr error) {
	// 先解析当前工程入口、环境选择及有效的构建配置（profile），并拒绝不适用选项。
	// First resolve the project entrypoint, environment selection, and effective build profile while rejecting inapplicable flags.
	entry, err := compilerProject(o)
	if err != nil {
		return err
	}
	mode, source, root := entry.mode, entry.source, entry.root
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	// 解除版本约束只需定位工程和目标，已卸载的工具链不会阻止用户移除旧约束。
	// Unpinning only needs the project and target so an uninstalled toolchain never blocks removing an old pin.
	if operation == "unpin" {
		return unpinCompiler(ctx, source, o, out)
	}
	// 提前校验现有工具链约束文件格式，避免打开或下载工具链后才暴露配置错误。
	// Validate the existing toolchain pin file up front so syntax errors surface before opening or downloading a toolchain.
	if _, err := model.ReadToolchainPins(source); err != nil {
		return err
	}
	if len(o.cmakeDefinitions) != 0 && mode != model.BuildSystemCMakeNative {
		return usageError("-D is only supported for native CMake project parsing")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	if !model.SupportedTarget(opt.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	if !canBuildHere(opt.Target) {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: this release only includes the %s toolchain", toolchain.HostTarget())
	}
	if !model.ValidName(opt.Profile) {
		return usageError("invalid build profile %q", opt.Profile)
	}
	opt.WorkspacePackage = cmp.Or(opt.WorkspacePackage, entry.member)
	profile, err := compilerProfile(entry.root, opt.Profile, opt.WorkspacePackage)
	if err != nil {
		return err
	}
	o.probeProfile = &profile
	o.repairSnapshot = operation == "repair"
	if (mode == "env" || mode == model.BuildSystemCMakeExternal) && root != "" {
		opt.WorkspacePackage, err = envMember(root, opt.WorkspacePackage)
		if err != nil {
			return err
		}
	}
	if opt.WorkspacePackage != "" && !model.ValidName(opt.WorkspacePackage) {
		return usageError("invalid workspace member %q", opt.WorkspacePackage)
	}
	var cmake cmakeConfig
	// 宿主上的 CMake 会执行工程脚本。
	// 只有本次命令显式指定外部模式且没有离线或冻结限制时才启动它，其余情况只准备工具链环境。
	// Host CMake executes project scripts; launch it only when cmake-external is explicitly requested without offline or frozen restrictions, otherwise prepare only the toolchain environment.
	runCMake := o.values["mode"] == model.BuildSystemCMakeExternal && !opt.Offline && !opt.Frozen
	if o.values["generator"] != "" && !runCMake {
		return usageError("--generator requires explicit --mode cmake-external and cannot be combined with --offline or --frozen")
	}
	if runCMake {
		cmake, err = findCMake(o.values["generator"])
		if err != nil {
			return err
		}
	}
	// 在共享缓存租约内选择本机编译器或打开/修复发行工具链；
	// 外部环境与 cmake-external 的 configure 模式固定使用默认工具链。
	// Select a local compiler or open/repair a release toolchain under a shared cache lease;
	// external environment and cmake-external configure modes always use the default toolchain.
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if mode == model.BuildSystemKaede || mode == model.BuildSystemCMakeNative || operation != "configure" {
		if err := o.selectLocalCompiler(ctx, source, &opt, errOut); err != nil {
			return err
		}
		if o.checkedCompiler != nil {
			defer releaseAfter(&resultErr, o.checkedCompiler.Close)
		}
	} else if s := o.values["compiler"]; s != "" && s != "default" && s != "bundled" {
		return usageError("local compilers work with kaede or cmake-native projects. External environments use the default toolchain")
	}
	if mode == model.BuildSystemCMakeNative && operation == "configure" {
		// 原生 CMake 独立工程可能没有 kaede 工作区根，此时以 CMakeLists.txt 所在目录作为后续 IDE 输出根。
		// Standalone native CMake projects may lack a kaede workspace root; use the directory containing CMakeLists.txt for IDE output.
		root = source
		o.cmakeGraphs, err = loadCMakeGraphs(ctx, source, o, opt)
		if err != nil {
			return err
		}
	}
	opt.Context, opt.Progress = ctx, o.downloadProgress(errOut)
	tools := o.checkedCompiler
	origin := toolchain.Source{Location: o.values["source"], Fetch: opt.Fetch && !opt.Offline && !opt.Frozen}
	if origin.Location != "" && (tools != nil || model.IsWASI(opt.Target) || opt.Target == model.MSVCTarget) {
		return usageError("--source applies only to native or cross toolchains provided by the release")
	}
	if tools == nil {
		// pin 可能需要替换已有约束，不能先用旧约束拒绝新工具链。
		// 其余操作在打开前后都要核对工程要求。
		// pin may replace an existing constraint, so it must not reject a new toolchain using the old pin;
		// all other operations verify project pins both before and after opening.
		if operation != "pin" {
			if err := toolchain.RequirePin(source, opt.CacheDir, opt.Target, nil); err != nil {
				return err
			}
		}
		progress := o.toolchainProgress(errOut)
		if operation == "repair" && opt.Target != model.MSVCTarget {
			if err := toolchain.Repair(ctx, opt.CacheDir, opt.Target, origin, progress); err != nil {
				return err
			}
		}
		// prepare、repair、pin 以及显式 --verify-toolchain 要求执行完整的工具链完整性核验。
		// prepare, repair, pin, and explicit --verify-toolchain require full toolchain integrity verification.
		full := o.values["verify-toolchain"] != "" || operation == "prepare" || operation == "repair" || operation == "pin"
		// MSVC 来自本机 Visual Studio，修复路径与发行版压缩包不同。
		// MSVC comes from the local Visual Studio installation, so its repair path differs from release archives.
		if operation == "repair" && opt.Target == model.MSVCTarget {
			tools, err = toolchain.RepairMSVC(ctx, opt.CacheDir)
		} else {
			tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, opt.Target, full, origin, progress)
		}
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return phase("ARTIFACT_UNTRUSTED", err)
			}
			return phase("TOOLCHAIN_MISSING", err)
		}
		defer releaseAfter(&resultErr, tools.Close)
	}
	if operation != "pin" {
		if err := toolchain.RequirePin(source, opt.CacheDir, opt.Target, tools); err != nil {
			return err
		}
	}
	cached := false
	// 已经试编译过的本机候选无需重复检查。主动自检、修复、固定和完整核验要求重新运行探测。
	// Already probed local candidates skip redundant checks; explicit check, repair, pin, and full verification rerun the probe.
	if !o.compilerProbed {
		force := operation == "check" || operation == "repair" || operation == "pin" || o.values["verify-toolchain"] != ""
		cached, err = o.checkCompiler(ctx, opt.CacheDir, tools, profile, force, errOut)
		if err != nil {
			return phase("COMPILER_CHECK_FAILED", err)
		}
	}
	if operation == "pin" {
		pin := tools.Pin()
		if err := writeCompilerPin(ctx, source, opt.Target, &pin); err != nil {
			return err
		}
	}
	delete(o.values, "verify-toolchain") // 此轮自检已经核验工具链，后续配置无需再做一次。Toolchain already verified in this pass; downstream configure skips repeating it.
	o.checkedCompiler = tools
	result := compilerResult{Compiler: tools.Local, Mode: mode, Project: source, Target: opt.Target, Profile: opt.Profile,
		Operation: operation, Version: tools.Version, CheckCached: cached, CRT: profile.CRT,
		Toolchain: tools.Flavor, ToolchainDigest: tools.ID, CC: tools.CC, CXX: tools.CXX}
	if opt.Target == model.MSVCTarget {
		// MSVC 目标未显式指定运行库时与默认静态运行库 MT 对齐。
		// Default MSVC runtime library to static MT when omitted from the profile.
		result.CRT = cmp.Or(profile.CRT, "MT")
	}
	if operation != "configure" {
		if o.values["json"] != "" {
			return writeJSON(out, result)
		}
		if o.values["quiet"] != "" {
			return nil
		}
		return printCompilerResult(out, result)
	}
	if mode == model.BuildSystemCMakeNative {
		result.Mode = "cmake" // 沿用已有输出格式中的模式名称。Preserve the established mode name in output.
	}
	if mode == model.BuildSystemKaede || mode == model.BuildSystemCMakeNative {
		// kaede 和原生 CMake 入口共用仅更新 IDE 数据的构建路径。复用本次打开的工具链，
		// 让自检和编译数据库使用同一组驱动。
		// kaede and native CMake entrypoints share the ide-only build path, reusing the opened toolchain
		// so probing and the compilation database use the exact same drivers.
		if err := buildCommand(ctx, "sync", "ide-only", root, executable, o, opt, nil, io.Discard, errOut); err != nil {
			return err
		}
		driver := tools.WithCompilerDefaults()
		result.CCArgs, result.CXXArgs = driver.CCArgs, driver.CXXArgs
		result.CompileCommands = filepath.Join(root, ".kaede", "ide", "compile_commands.json")
	} else if err := configureExternalCompiler(ctx, o, opt, source, root, executable, cmake, &result, errOut); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	return printCompilerResult(out, result)
}

// printCompilerResult 根据操作和实际配置结果输出自检状态及相关路径，
// 区分本轮执行检查与复用成功记录。
// printCompilerResult prints the self-check status and related paths based on the operation and configuration result,
// distinguishing fresh checks from reused cached passes.
func printCompilerResult(out io.Writer, r compilerResult) error {
	status := "C/C++ compilation and linking checks passed"
	if r.CheckCached {
		status = "Reusing successful C/C++ compilation and linking checks"
	}
	if r.Operation == "repair" && r.Compiler != nil {
		status += ", local installation left intact"
	}
	lines := []string{fmt.Sprintf("%s (%s / %s / %s)", status, r.Toolchain, r.Target, r.Profile)}
	if r.Operation == "pin" {
		lines = append(lines, "Pinned toolchain "+filepath.Join(r.Project, model.ToolchainFile), "Toolchain digest "+r.ToolchainDigest)
	}
	if r.Operation == "configure" {
		lines = append(lines, "Configuration mode "+r.Mode)
	}
	lines = append(lines, "C compiler "+r.CC, "C++ compiler "+r.CXX)
	for _, item := range []struct{ label, value string }{
		{"Toolchain version", r.Version}, {"Runtime", r.CRT},
		{"Environment", r.Environment}, {"CMake toolchain file", r.ToolchainFile}, {"CMake generator", r.Generator},
		{"CMake build directory", r.BuildDir}, {"Compilation database", r.CompileCommands},
	} {
		if item.value != "" {
			lines = append(lines, item.label+" "+item.value)
		}
	}
	_, err := fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}

// compilerProject 规范化构建系统别名并复用工程入口探测。自动模式找不到工程时，
// 以指定目录作为独立编译环境的根。
// compilerProject normalizes build system aliases and reuses project entrypoint detection.
// When auto mode finds no project, the given directory becomes the root of a standalone compiler environment.
func compilerProject(o options) (projectEntry, error) {
	mode := cmp.Or(o.values["mode"], "auto")
	switch mode {
	case "cmake":
		mode = model.BuildSystemCMakeNative
	case "auto", model.BuildSystemKaede, model.BuildSystemCMakeNative, model.BuildSystemCMakeExternal, "env":
	default:
		return projectEntry{}, usageError("invalid --mode %q, expected auto, kaede, cmake-native, cmake-external, or env", mode)
	}
	start := o.values["project"]
	entry, err := selectProjectEntry(start, mode)
	if err != nil && !(mode == "auto" && errors.Is(err, errNoProject)) {
		return projectEntry{}, err
	}
	if entry.source != "" {
		return entry, nil
	}
	dir, err := filepath.Abs(cmp.Or(start, "."))
	if err != nil {
		return projectEntry{}, err
	}
	if filepath.Base(start) == "CMakeLists.txt" {
		dir = filepath.Dir(dir)
	}
	return projectEntry{mode: "env", source: dir}, nil
}

// compilerWorkDir 按目标、配置和可选工作区成员隔离编译器配置目录，
// 避免不同组合共用 CMake 缓存。
// compilerWorkDir isolates compiler configuration directories by target, profile, and optional workspace member
// so distinct combinations never share CMake caches.
func compilerWorkDir(root, target, profile, member string) string {
	dir := filepath.Join(root, ".kaede", "compiler", target, profile)
	if member != "" {
		dir = filepath.Join(dir, "members", member)
	}
	return dir
}

// makeCompilerDirectory 先确认配置目录位于工程根内，再逐层创建并检查目录，
// 发现已移除或不符合要求的路径时终止配置。
// makeCompilerDirectory verifies the configuration directory stays within the project root, then creates and validates
// each directory segment in order, aborting if a path is removed or invalid.
func makeCompilerDirectory(root, directory string) error {
	// filepath.IsLocal 拦截 ".." 逃逸或跨盘符路径，确保只在工程目录树下创建子目录。
	// filepath.IsLocal blocks ".." escapes and cross-volume paths, ensuring subdirectories are only created under the project tree.
	rel, err := filepath.Rel(root, directory)
	if err != nil || !filepath.IsLocal(rel) {
		return usageError("compiler configuration directory %q must be inside the project", directory)
	}
	// 逐层创建并核对存在性，防止并发清理或外部替换在创建中途移除父目录。
	// Create and verify each segment to guard against concurrent cleanup or external replacement removing a parent directory mid-walk.
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		root = filepath.Join(root, part)
		if err := os.Mkdir(root, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if exists, err := platform.DirectoryExists(root); err != nil {
			return err
		} else if !exists {
			return fmt.Errorf("WORKSPACE_CHANGED: compiler configuration directory %s has been removed", root)
		}
	}
	return nil
}
