// env_command.go 实现 kaede env 子命令族以及 kaede shell / kaede exec 的环境启动逻辑。
// env_command.go implements the kaede env subcommand family and environment launch logic for kaede shell and kaede exec.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// envCommand 分派环境查询、选择、校验、修复和激活脚本生成。
// 列举与选择默认环境无需事先找到一个已安装的环境。
// envCommand dispatches environment inspection, selection, checking, repair, and activation script generation; list and use do not require an existing environment.
func envCommand(ctx context.Context, cmd command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, cmd, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(cmd, args[0])
	if !ok {
		return withHint(usageError("unknown env subcommand %q", args[0]), suggestSubcommand("env", args[0], subcommandNames(cmd)))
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
	// use 只需更新本机交互偏好，list 只需读取缓存登记表，均不要求先定位目标环境目录。
	// use updates only the local interactive preference and list reads the cache registry, so neither needs locateEnv.
	if sub.name == "use" {
		return useEnvironment(o, out)
	}
	if sub.name == "hook" && len(o.positional) != 1 || sub.name != "hook" && len(o.positional) != 0 {
		return usageError("Usage: kaede %s", sub.usage)
	}
	if sub.name == "list" {
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		entries, err := env.List(ctx, cache, false)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, entries)
		}
		for _, e := range entries {
			if _, err := fmt.Fprintf(out, "%s  %s / %s  %s\n", e.Kind, e.Target, e.Profile, e.Path); err != nil {
				return err
			}
		}
		return nil
	}
	dest, err := locateEnv(&o)
	if err != nil {
		return err
	}
	if sub.name == "check" {
		return checkEnvironment(ctx, dest, o, out)
	}
	if sub.name == "info" {
		// 在环境读取租约内获取同一代的配置和索引信息。过期环境仍可查看，并额外提示如何修复。
		// Hold the environment read lease so metadata and index belong to the same generation; stale environments remain inspectable with a repair warning.
		release, err := envshim.ReadLease(dest)
		if err != nil {
			return err
		}
		defer release()
		info, err := env.Inspect(dest, toolchain.BundleDigest())
		if err != nil {
			return err
		}
		if info.Stale && o.showProgress() {
			fmt.Fprintf(errOut, "warning[ENV_STALE]: %v. Run kaede env repair --verify\n", info.StaleReasons)
		}
		if o.values["json"] != "" {
			return writeJSON(out, info)
		}
		if info.Generation != "" {
			fmt.Fprintf(out, "Name %s\nGeneration %s\nIndex %s\n", info.Environment, info.Generation, info.IndexFile())
		}
		_, err = fmt.Fprintf(out, "Environment %s\nKind %s\nTarget %s\nProfile %s\nMember %s\nLayout %s / %s\nRuntime %s\nComponents %d\nToolchain %s\nProject %s\n",
			dest, info.Kind, info.Target, info.Profile, info.Member, info.Layout, info.Isolation, info.CXXRuntime, info.Components, info.ToolchainStatus, info.ProjectStatus)
		return err
	}
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		if sub.name == "repair" && o.selection != nil && o.values["env"] == "" && strings.HasPrefix(err.Error(), "ENV_NOT_FOUND:") {
			// 整个派生目录丢失时，可从工作区声明重新创建已选择的环境。任意 --env 路径没有这样的依据，
			// 不能据此猜测独立环境配置。
			// Recreate a missing workspace-selected environment from its declaration; arbitrary --env paths have no declaration to infer from.
			if o.values["verify"] != "" {
				o.values["verify-toolchain"] = "true"
			}
			return venvCommand(ctx, o, inv.Executable, out, errOut)
		}
		return err
	}
	if sub.name == "hook" {
		if err := envshim.RequireCurrent(dest, m); err != nil {
			return err
		}
		body, err := env.Activation(o.positional[0], dest, m)
		return writeResult(out, body, err)
	}
	// 默认沿用登记的工具链身份。当前发行文件带有不同的工具链时，要求显式选择升级后再重建环境。
	// Keep the recorded toolchain digest by default; require --upgrade-toolchain when the bundled toolchain differs.
	if old, bundled := m.Toolchain.Digest, toolchain.DigestForTarget(m.Target); bundled != "" && old != bundled && o.values["upgrade-toolchain"] == "" {
		return withHint(fmt.Errorf("ENV_TOOLCHAIN_MISSING: this release cannot verify the environment's toolchain %s", old),
			"repair with the original release or use --upgrade-toolchain to switch to the current toolchain")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	// 未显式指定 --cache-dir 时沿用环境登记的原缓存目录，保证与原构建产物来源一致。
	// Reuse the environment's recorded cache directory when --cache-dir is omitted to stay consistent with original artifacts.
	if o.values["cache-dir"] == "" {
		opt.CacheDir = m.CacheDir()
	}
	if o.values["verify"] != "" {
		o.values["verify-toolchain"] = "true"
	}
	// repair 允许以当前最新声明覆盖旧的目标/配置/成员记录。
	// Allow repair to overwrite recorded target, profile, or member settings with the current declaration.
	o.values["clear"] = "true"
	if err := refreshEnvironment(ctx, dest, m, opt, o, inv.Executable, errOut); err != nil {
		return err
	}
	return writeEnvResult(ctx, dest, o, out, errOut)
}

// envExecute 为 shell 和 exec 选择执行环境。带 --with 时先准备临时环境，
// 并在子进程退出前持续保护其共享缓存。
// envExecute selects the environment for shell and exec; when --with is passed it prepares an ephemeral environment while holding a shared cache lease until the child exits.
func envExecute(ctx context.Context, name string, o options, executable string, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) != 0 || name == "exec" && len(o.forward) == 0 {
		cmd, _ := lookup(name)
		return usageError("Usage: kaede %s", cmd.usage)
	}
	var dest string
	var err error
	if len(o.with) != 0 {
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, release)
		dest, err = ephemeralEnvironment(ctx, o, executable, errOut)
		if err != nil {
			return err
		}
		return launchEnv(ctx, name, dest, o.forward, out, errOut)
	}
	dest, err = locateEnv(&o)
	if err != nil {
		return err
	}
	return launchEnv(ctx, name, dest, o.forward, out, errOut)
}

// launchEnv 持有环境与缓存的读取租约，核对当前代次和安装清单，
// 再以该环境的变量和调用方的标准流启动子进程。
// launchEnv holds environment and cache read leases, verifies the active generation and installation manifest, and spawns the child process with the environment's variables and caller streams.
func launchEnv(ctx context.Context, name, dest string, forwarded []string, out, errOut io.Writer) (resultErr error) {
	// 锁顺序：先持有环境读租约，再持有其所属缓存的共享租约，避免并发 repair 或 GC 移走运行依赖。
	// Lock order: acquire the environment read lease before the shared cache lease so concurrent repair or GC cannot remove runtime dependencies.
	read, err := envshim.ReadLease(dest)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, read)
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, m.CacheDir(), platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	if err := envshim.RequireCurrent(dest, m); err != nil {
		return err
	}
	if _, err := envshim.LoadInstallation(dest, m); err != nil {
		return err
	}
	var cmd *exec.Cmd
	if name == "shell" {
		tool, args, err := environmentShell(m)
		if err != nil {
			return err
		}
		cmd = exec.CommandContext(ctx, tool, args...)
	} else {
		tool, err := environmentProgram(dest, forwarded[0])
		if err != nil {
			return phase("RUN_FAILED", err)
		}
		cmd, err = newEnvProcess(ctx, tool, forwarded[1:])
		if err != nil {
			return err
		}
	}
	cmd.Env = env.BuildChildEnv(dest, m, os.Environ(), name == "exec")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, errOut
	if err := platform.RunCommand(ctx, cmd); err != nil {
		return phase("RUN_FAILED", err)
	}
	return nil
}

// environmentProgram 对未指定目录的程序名优先搜索环境 bin，
// Windows 还会尝试可执行文件和批处理后缀。显式路径或未命中时交给系统查找。
// environmentProgram searches the environment's bin directory first for bare program names (trying Windows executable/batch extensions), falling back to exec.LookPath for explicit paths or misses.
func environmentProgram(root, name string) (string, error) {
	// 带路径分隔符或盘符时视为显式路径，跳过环境 bin 查找直接交给 exec.LookPath。
	// Treat names containing path separators or a drive colon as explicit paths and delegate directly to exec.LookPath.
	if !strings.ContainsAny(name, "/\\:") {
		candidates := []string{name}
		// Windows 上无常见可执行扩展名时依次尝试 .exe、.cmd 和 .bat。
		// On Windows, try .exe, .cmd, and .bat when no standard executable extension is present.
		if ext := strings.ToLower(filepath.Ext(name)); runtime.GOOS == "windows" && ext != ".exe" && ext != ".cmd" && ext != ".bat" {
			candidates = []string{name + ".exe", name + ".cmd", name + ".bat"}
		}
		for _, leaf := range candidates {
			file := filepath.Join(root, "bin", leaf)
			if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() {
				return file, nil
			}
		}
	}
	return exec.LookPath(name)
}

// environmentShell 优先采用 KAEDE_SHELL，未指定时逐个尝试平台默认程序。
// 为 PowerShell 构造提示符时转义环境名称中的单引号。
// environmentShell prefers KAEDE_SHELL and falls back to platform default shells, escaping single quotes in the environment name when customizing the PowerShell prompt.
func environmentShell(m envshim.Metadata) (string, []string, error) {
	var candidates []string
	if shell := os.Getenv("KAEDE_SHELL"); shell != "" {
		candidates = []string{shell}
	} else if runtime.GOOS == "windows" {
		candidates = []string{"pwsh", "powershell", os.Getenv("COMSPEC"), "cmd.exe"}
	} else {
		candidates = []string{os.Getenv("SHELL"), "/bin/sh"}
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		tool, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(strings.ToLower(filepath.Base(tool)), ".exe") {
		case "powershell", "pwsh":
			// PowerShell 单引号字符串内双写单引号完成转义，避免环境提示符名触发脚本注入。
			// Double single quotes inside a PowerShell single-quoted literal to prevent script injection via the prompt name.
			prefix := strings.ReplaceAll("(kaede:"+m.Prompt+") ", "'", "''")
			return tool, []string{"-NoLogo", "-NoExit", "-Command", "if (-not $env:KAEDE_ENV_DISABLE_PROMPT) { $global:_KAEDE_ORIGINAL_PROMPT = (Get-Item Function:prompt).ScriptBlock; function global:prompt { '" + prefix + "' + (& $global:_KAEDE_ORIGINAL_PROMPT) } }"}, nil
		case "cmd":
			// /D 禁用注册表 AutoRun 命令，保证子 Shell 行为只受当前环境控制。
			// Pass /D to disable registry AutoRun commands so the subshell reflects only the active environment.
			return tool, []string{"/D"}, nil
		}
		return tool, nil, nil
	}
	return "", nil, phase("RUN_FAILED", errors.New("no shell found to launch"))
}
