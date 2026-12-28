// shim.go 实现环境 bin 目录中各工具入口的租约获取、隔离、参数组装与转发。
// shim.go implements lease acquisition, environment isolation, argument assembly, and tool forwarding for shims in an environment bin directory.

package envshim

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"kaede/internal/platform"
)

// LeaseFile 是工具入口与环境更新事务共用的锁文件名，独立于记录解析结果的依赖锁。
// LeaseFile is the lock filename shared by tool shims and environment update transactions, distinct from the dependency lockfile.
const LeaseFile = ".kaede-env.lock"

// ReadLease 先持有共享文件租约再读元数据，避免跨代读取索引与文件。
// 发现待恢复日志时保留现场并拒绝启动。
//
// ReadLease acquires a shared file lease before metadata is read to avoid mixing indexes and files across generations.
// If a pending recovery journal is detected, it preserves state and refuses to start.
func ReadLease(root string) (func() error, error) {
	// 若租约文件与元数据同时缺失，快速判定环境不存在而无需尝试加锁。
	// If both the lease file and metadata file are absent, immediately report the environment missing without attempting to lock.
	if _, err := os.Lstat(filepath.Join(root, LeaseFile)); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(root, MetadataFile)); err != nil {
			return nil, fmt.Errorf("ENV_NOT_FOUND: %s", root)
		}
	}
	// Windows 删除环境时必须先解除文件锁。目录锁覆盖这段间隙，
	// 读者拿到共享文件锁即可释放目录锁；短时竞争最多重试 20 次（每次间隔 1ms）。
	// On Windows, deleting an environment requires releasing file locks first. The directory lease covers that gap;
	// once a reader acquires the shared file lease it releases the directory lease, retrying transient contention up to 20 times at 1 ms intervals.
	var admit func() error
	for attempt := 0; attempt < 20; attempt++ {
		unlock, ok, err := platform.TryDirectoryLease(root)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("ENV_NOT_FOUND: %s", root)
			}
			return nil, err
		}
		if ok {
			admit = unlock
			break
		}
		time.Sleep(time.Millisecond)
	}
	if admit == nil {
		return nil, fmt.Errorf("ENV_BUSY: %s", root)
	}
	defer admit()
	release, ok, err := platform.TryLeaseFile(filepath.Join(root, LeaseFile), platform.SharedLease)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("ENV_BUSY: %s", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		_ = release()
		return nil, err
	}
	// 发现带 journal.json 的 .backup-<digits> 目录时说明上次发布事务中断，拒绝带病执行。
	// A .backup-<digits> directory containing journal.json indicates an interrupted publish transaction; refuse to run until repaired.
	for _, entry := range entries {
		if suffix, found := strings.CutPrefix(entry.Name(), ".backup-"); found && entry.IsDir() && suffix != "" && strings.Trim(suffix, "0123456789") == "" {
			if _, err := os.Lstat(filepath.Join(root, entry.Name(), "journal.json")); !os.IsNotExist(err) {
				_ = release()
				return nil, fmt.Errorf("ENV_BUSY: unfinished environment transaction. Run kaede env repair --verify first")
			}
		}
	}
	return release, nil
}

// Roles 列出基础工具入口名，安装环境和判断当前程序角色使用同一份列表。
// Roles lists the base shim executable names shared by environment installation and invocation role detection.
var Roles = []string{"cc", "c++", "clang", "clang++", "ar", "ranlib", "ld.lld", "pkg-config", "kaede-cc", "kaede-c++"}

// MSVCRoles 列出只随 MSVC 环境安装的资源编译和清单工具入口。
// MSVCRoles lists the resource compiler and manifest tool shims installed only for MSVC environments.
var MSVCRoles = []string{"rc", "mt"}

// HostVariables 列出会向驱动注入宿主包含路径、库路径或额外选项的变量，严格模式下须移除。
// HostVariables lists environment variables that inject host include paths, library paths, or extra options into drivers and must be stripped in strict mode.
var HostVariables = []string{"CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "LIBRARY_PATH", "CCC_OVERRIDE_OPTIONS", "INCLUDE", "LIB"}

// roleOf 从启动文件名提取工具角色，统一大小写并忽略 Windows 的 .exe 后缀。
// roleOf extracts the normalized lowercase tool role from an invocation path, stripping the .exe suffix on Windows.
func roleOf(arg string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(arg)), ".exe")
}

// IsShimInvocation 识别多名称共用的工具入口，Windows 还识别 MSVC 的专用角色。
// IsShimInvocation reports whether arg invokes the multi-call shim executable, including MSVC-only roles on Windows.
func IsShimInvocation(arg string) bool {
	role := roleOf(arg)
	return role == "kaede-shim" || slices.Contains(Roles, role) || runtime.GOOS == "windows" && slices.Contains(MSVCRoles, role)
}

// Main 根据调用名定位环境与真实工具。先确认环境有效并取得缓存租约，
// 再合并默认参数、用户参数和依赖接口。
//
// Main locates the environment and underlying tool based on the invocation name,
// validates the environment while holding leases, and merges default arguments, user arguments, and dependency flags.
func Main(argv []string) int {
	// 允许通过 KAEDE_SHIM_TOOL / KAEDE_SHIM_ENV 显式覆盖角色与环境根目录，
	// 否则分别从 argv[0] 文件名和 <root>/bin/<exe> 向上两级推导。
	// Allow KAEDE_SHIM_TOOL and KAEDE_SHIM_ENV to explicitly override the role and environment root;
	// otherwise derive them from argv[0] and two levels above <root>/bin/<exe>.
	role := roleOf(argv[0])
	if override := os.Getenv("KAEDE_SHIM_TOOL"); override != "" {
		role = roleOf(override)
	}
	root := os.Getenv("KAEDE_SHIM_ENV")
	if root == "" {
		exe, err := os.Executable()
		if err != nil {
			return failure(os.Stderr, "ENV_NOT_FOUND", err)
		}
		root = filepath.Dir(filepath.Dir(exe))
	}
	// 按顺序取得环境读租约、校验元数据与当前性/撤销策略，再持有缓存共享租约防止工具链被清理。
	// Acquire the environment read lease, validate metadata and staleness/revocation policy, then hold a shared cache lease so the toolchain cannot be pruned.
	release, err := ReadLease(root)
	if err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	defer release()
	m, err := LoadMetadata(root)
	if err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	if err := RequireCurrent(root, m); err != nil {
		code, _, _ := strings.Cut(err.Error(), ": ")
		return failure(os.Stderr, code, err)
	}
	_, releaseCache, err := platform.LeaseCacheContext(context.Background(), m.CacheDir(), platform.SharedLease)
	if err != nil {
		return failure(os.Stderr, "ENV_BUSY", err)
	}
	defer releaseCache()
	// pkg-config 直接在当前进程内解析环境 .pc 文件，无需转发外部二进制。
	// Handle pkg-config in-process against the environment's .pc files without exec'ing an external binary.
	if role == "pkg-config" {
		return PkgConfig(root, m.Isolation, argv[1:], os.Stdout, os.Stderr)
	}
	tool := m.Toolchain.CC
	switch role {
	case "cc", "clang", "kaede-cc":
	case "c++", "clang++", "kaede-c++":
		tool = m.Toolchain.CXX
	case "ar", "ranlib":
		tool = m.Toolchain.AR
	case "ld.lld":
		tool = m.Toolchain.Linker
	case "rc", "mt":
		if m.Toolchain.Flavor != "msvc" {
			return failure(os.Stderr, "TARGET_UNSUPPORTED", fmt.Errorf("%s requires an MSVC environment", role))
		}
		tool = Tool{Path: "bin/" + role + ".exe"}
		// rc.exe 不会自动继承外部 INCLUDE，需显式注入 VC、UCRT 与 Windows SDK 头文件目录。
		// rc.exe does not automatically honor external INCLUDE paths, so explicitly pass VC, UCRT, and Windows SDK include directories.
		if role == "rc" {
			for _, sub := range []string{"vc/include", "sdk/include/ucrt", "sdk/include/shared", "sdk/include/um"} {
				tool.Args = append(tool.Args, "/I", filepath.Join(m.ToolRoot(), filepath.FromSlash(sub)))
			}
		}
	default:
		fmt.Fprintf(os.Stderr, "error[USAGE]: unknown tool %q\n", role)
		return 2
	}
	if m.Toolchain.Flavor == "msvc" && (tool.Path == m.Toolchain.CC.Path || tool.Path == m.Toolchain.CXX.Path) {
		if err := validateMSVCFlags(m.CRT, argv[1:]); err != nil {
			return failure(os.Stderr, "RUNTIME_ABI_CONFLICT", err)
		}
	}
	toolRoot := m.ToolRoot()
	file := filepath.Join(toolRoot, filepath.FromSlash(tool.Path))
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return failure(os.Stderr, "ENV_TOOLCHAIN_MISSING", fmt.Errorf("%s", file))
	}
	args := make([]string, 0, len(tool.Args)+len(argv))
	for _, arg := range tool.Args {
		args = append(args, strings.ReplaceAll(arg, "${TOOLCHAIN_ROOT}", toolRoot))
	}
	// 外部 CMake 与 kaede-c++ 链接的 WASI 模块也要遵守项目构建器和虚拟机约定的内存导入方式。
	// WASI modules linked via external CMake or kaede-c++ must follow the same memory-import conventions as the project builder and VM.
	if platform.IsWASI(m.Target) && (tool.Path == m.Toolchain.CC.Path || tool.Path == m.Toolchain.CXX.Path) && driverLinks(argv[1:]) {
		args = append(args, platform.WASILinkArgs(m.Target)...)
	}
	// 兼容 ranlib 调用：无参数时视为成功空操作；Zig 走 ranlib 子命令，llvm-ar 则用 `s` 选项生成符号索引。
	// Support ranlib invocations: no arguments is a successful no-op; Zig uses the ranlib subcommand while llvm-ar uses the `s` flag to write the symbol index.
	if role == "ranlib" {
		if len(argv) == 1 {
			return 0
		}
		if m.Toolchain.Flavor == "zig" {
			args = []string{"ranlib"}
		} else if argv[1] != "--version" {
			args = append(args, "s")
		}
	}
	// 只有 kaede 专用驱动自动注入组件参数。编译接口放在用户参数之前，库放在引用它们的输入之后。
	// Only kaede-specific drivers inject component flags automatically: compile flags precede user arguments and libraries follow them.
	if role == "kaede-cc" || role == "kaede-c++" {
		installation, err := LoadInstallation(root, m)
		if err != nil {
			return failure(os.Stderr, "ENV_CORRUPT", err)
		}
		compile, link, err := DependencyFlags(root, m, installation, role == "kaede-c++", argv[1:])
		if err != nil {
			return failure(os.Stderr, "ENV_CORRUPT", err)
		}
		args = append(args, compile...)
		args = append(args, argv[1:]...)
		args = append(args, link...)
	} else {
		args = append(args, argv[1:]...)
	}
	var remove []string
	if m.Isolation == "strict" {
		remove = HostVariables
	}
	env := os.Environ()
	values := map[string]string{"PATH": Prepend(filepath.Dir(file), Value(env, "PATH"))}
	// MSVC 链接器通过 LIB 环境变量定位标准库与 Windows SDK 库目录。
	// The MSVC linker locates standard and Windows SDK libraries via the LIB environment variable.
	if m.Toolchain.Flavor == "msvc" {
		var dirs []string
		for _, d := range []string{"vc/lib", "sdk/lib/ucrt", "sdk/lib/um"} {
			dirs = append(dirs, filepath.Join(toolRoot, filepath.FromSlash(d)))
		}
		values["LIB"] = strings.Join(dirs, string(os.PathListSeparator))
	}
	// 将 Zig 全局与局部缓存隔离在当前工具链摘要目录内，避免跨版本污染或写回宿主默认缓存。
	// Isolate Zig's global and local caches inside the toolchain digest directory to avoid cross-version pollution or writing to host defaults.
	if m.Toolchain.Flavor == "zig" {
		zig := filepath.Join(m.CacheDir(), "zig", m.Toolchain.Digest)
		values["ZIG_GLOBAL_CACHE_DIR"], values["ZIG_LOCAL_CACHE_DIR"] = filepath.Join(zig, "global"), filepath.Join(zig, "local")
	}
	if m.Generation != "" {
		// 某些平台替换进程时会关闭锁描述符。启动子进程并等待退出，
		// 使父进程在工具使用期间一直持有租约。
		// Some platforms close lock descriptors on exec replacement. Spawn a child and wait so the parent keeps holding the leases while the tool runs.
		return child(file, args, UpdateEnvironment(env, values, remove))
	}
	return invoke(file, args, UpdateEnvironment(env, values, remove))
}

// validateMSVCFlags 只检查显式指定的运行库和目标。
// Clang 的 GNU 驱动把 -MD 与 -MT 用于生成依赖文件，不能当作 CRT 选择。
//
// validateMSVCFlags validates only explicitly specified runtime library and target flags.
// Clang's GNU driver uses -MD and -MT for dependency generation, so they must not be treated as CRT selectors.
func validateMSVCFlags(crt string, args []string) error {
	expected := map[string]string{"MT": "static", "MD": "dll", "MDd": "dll_dbg"}[crt]
	for i, arg := range args {
		// 遇到参数结束分隔符 -- 后停止解析编译选项，避免误判位置参数。
		// Stop inspecting flags after the end-of-options marker -- so positional arguments are not misclassified.
		if arg == "--" {
			break
		}
		if value, found := strings.CutPrefix(arg, "-fms-runtime-lib="); found && value != expected {
			return fmt.Errorf("CRT %s requires -fms-runtime-lib=%s, got %s", crt, expected, arg)
		}
		target, selected := strings.CutPrefix(arg, "--target=")
		if (arg == "-target" || arg == "--target") && i+1 < len(args) {
			target, selected = args[i+1], true
		}
		if selected && target != platform.MSVCTarget {
			return fmt.Errorf("the current MSVC environment targets %s, got %s", platform.MSVCTarget, target)
		}
	}
	return nil
}

// failure 统一打印独立工具入口的错误和可用的恢复提示，并映射到对应的进程退出码：
// 配置/过期/ABI 不兼容返回 2，环境缺失或工具链缺失等默认返回 3，
// 损坏或不可信产物返回 4，环境繁忙返回 5。
//
// failure formats shim errors with actionable recovery hints and maps them to process exit codes:
// 2 for config/stale/ABI conflicts, 3 by default for missing environment or toolchain,
// 4 for corrupt or untrusted artifacts, and 5 when the environment is busy.
func failure(w io.Writer, code string, err error) int {
	detail := strings.TrimPrefix(err.Error(), code+": ")
	fmt.Fprintf(w, "error[%s]: %s\n", code, detail)
	switch code {
	case "ARTIFACT_UNTRUSTED":
		return 4
	case "CONFIG_INVALID":
		return 2
	case "ENV_BUSY":
		fmt.Fprintln(w, "  hint: wait for the current environment operation to finish, then retry")
		return 5
	case "TARGET_UNSUPPORTED", "RUNTIME_ABI_CONFLICT":
		fmt.Fprintln(w, "  hint: use the target and runtime that match the current environment, or select a matching environment")
		return 2
	}
	fmt.Fprintln(w, "  hint: run `kaede env repair --verify` to repair the environment")
	if code == "ENV_STALE" {
		return 2
	}
	if code == "ENV_CORRUPT" {
		return 4
	}
	return 3
}

// sameKey 按宿主环境变量的大小写规则匹配键名，Windows 上同名变量忽略大小写。
// sameKey compares environment variable names using host case-sensitivity rules (case-insensitive on Windows).
func sameKey(a, b string) bool { return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b) }

// Value 从环境快照中取第一个匹配值，只在首个等号处分隔，保留值中其余等号。
// Value returns the first matching value from an environment snapshot, splitting only on the first '=' so later '=' characters remain intact.
func Value(env []string, name string) string {
	for _, item := range env {
		key, value, _ := strings.Cut(item, "=")
		if sameKey(key, name) {
			return value
		}
	}
	return ""
}

// Prepend 将目录放到路径列表首位。原列表为空时不额外附加可能表示当前目录的空项。
// Prepend places first at the front of a path list without appending a trailing separator that could imply the current directory when rest is empty.
func Prepend(first, rest string) string {
	if rest == "" {
		return first
	}
	return first + string(os.PathListSeparator) + rest
}

// UpdateEnvironment 创建环境副本，先剔除需删除和即将被覆盖的旧键，再添加新值，
// 避免同一变量出现多份定义。
//
// UpdateEnvironment returns a copy of env with removed and overridden keys dropped before appending new values,
// ensuring each variable appears at most once.
func UpdateEnvironment(env []string, values map[string]string, remove []string) []string {
	next := make([]string, 0, len(env)+len(values))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		drop := slices.ContainsFunc(remove, func(name string) bool { return sameKey(key, name) })
		for name := range values {
			drop = drop || sameKey(key, name)
		}
		if !drop {
			next = append(next, item)
		}
	}
	for key, value := range values {
		next = append(next, key+"="+value)
	}
	return next
}

// child 在当前标准流上运行真实工具并传递它的退出码，
// 启动失败或无法取得正常退出码时报告执行错误。
//
// child runs the underlying tool attached to the current standard streams and propagates its exit code,
// reporting an error and returning 5 if launching fails or no exit code is available.
func child(file string, args, env []string) int {
	cmd := exec.Command(file, args...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() >= 0 {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 5
	}
	return 0
}
