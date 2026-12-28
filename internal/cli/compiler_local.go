// compiler_local.go 管理本机 C/C++ 编译器的发现、试编译探测、用户配置目录绑定以及构建前的编译器选择。
// compiler_local.go manages discovery, probe compilation, user-config binding, and pre-build selection of local C/C++ compilers.

package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/resolve"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
)

// compilerBinding 保存一个工程在本机选择的编译器组合及当时验证的工具链摘要。
// 后续按该摘要判断绑定是否仍然适用。
// compilerBinding stores a project's locally selected compiler suite and the toolchain digest verified when it was bound.
// Subsequent invocations compare against this digest to decide whether the binding remains valid.
type compilerBinding struct {
	Format   int                 `json:"format"`            // 绑定文件格式版本号，当前固定为 1。Binding file format version, currently fixed at 1.
	Project  string              `json:"project"`           // 规范化后的工程根路径（Windows 下统一为小写）。Canonical project root path (lowercased on Windows).
	Compiler toolchain.Candidate `json:"compiler"`          // 已选中的本机编译器组合路径及元数据。Paths and metadata of the selected local compiler suite.
	Digest   string              `json:"toolchain_digest"`  // 绑定时工具链快照的 64 位十六进制 SHA-256 摘要。64-hex-character SHA-256 digest of the toolchain snapshot at binding time.
	Version  string              `json:"version,omitempty"` // 探测得到的编译器版本（快照缺少版本时用作回退）。Detected compiler version used as fallback when the snapshot omits one.
}

// compilerBindingPath 以规范化工程根和宿主平台为键，把编译器选择保存在用户配置目录中，
// 避免检出的工程仅凭自带的 .kaede 文件指定要执行的本机程序。
// compilerBindingPath keys compiler selections by canonical project root and host platform inside the user config directory,
// preventing checked-out repositories from dictating arbitrary local executables via a bundled .kaede file.
func compilerBindingPath(root string) (string, string, error) {
	project, err := platform.CanonicalPath(root)
	if err != nil {
		return "", "", err
	}
	if runtime.GOOS == "windows" {
		// Windows 路径大小写不敏感，统一小写以避免同一工程生成多份绑定文件。
		// Windows paths are case-insensitive; lowercase to avoid creating duplicate binding files for the same project.
		project = strings.ToLower(project)
	}
	config, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(config) {
		return project, "", nil
	}
	// 用空字节分隔宿主平台与工程路径，消除拼接歧义。
	// Separate host target and project path with a NUL byte to prevent concatenation ambiguity.
	key := sha256.Sum256([]byte(toolchain.HostTarget() + "\x00" + project))
	return project, filepath.Join(config, "kaede", "compilers", fmt.Sprintf("%x.json", key)), nil
}

// readCompilerBinding 限量读取绑定记录并检查文件类型、格式与工程归属。缺失表示没有绑定，
// 已有但无效的记录必须显式报告过期。
// readCompilerBinding reads a binding file with a size limit and validates file type, format, and project ownership.
// Absence means unbound, whereas an existing invalid file is explicitly reported as stale.
func readCompilerBinding(project, file string) (*compilerBinding, error) {
	if file == "" {
		return nil, nil
	}
	// 使用 Lstat 拒绝符号链接等非普通文件，防止配置目录被篡改指向其他位置。
	// Use Lstat to reject symlinks and other non-regular files, preventing redirection from the config directory.
	info, err := os.Lstat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("COMPILER_BINDING_STALE: compiler binding must be a regular file: %q", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// 多读 1 字节以检测超出 64 KiB 上限的文件，避免无界读入异常配置。
	// Read 1 extra byte to detect files exceeding the 64 KiB limit without unbounded memory reads.
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return nil, err
	}
	var b compilerBinding
	if len(data) > 65536 || json.Unmarshal(data, &b) != nil || b.Format != 1 || b.Project != project || b.Compiler.ID == "" || len(b.Digest) != 64 {
		return nil, fmt.Errorf("COMPILER_BINDING_STALE: invalid local compiler binding record. Run kaede compiler bind or kaede compiler unbind")
	}
	return &b, nil
}

// localCompilerCommand 处理本机编译器的列举、查询、绑定与解绑。列举阶段只发现候选，
// 绑定时才打开快照并执行自检。
// localCompilerCommand handles listing, inspecting, binding, and unbinding local compilers.
// Listing only discovers candidates; binding opens the snapshot and runs self-checks.
func localCompilerCommand(ctx context.Context, name string, o options, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) > 1 || name != "bind" && len(o.positional) > 0 {
		return usageError("too many arguments for compiler %s", name)
	}
	entry, err := compilerProject(o)
	if err != nil {
		return err
	}
	root := entry.source
	project, path, err := compilerBindingPath(root)
	if err != nil {
		return err
	}
	target := o.values["target"]
	if name != "info" && target != "" && (!canBuildHere(target) || model.IsWASI(target) || toolchain.IsCross(target)) {
		return usageError("local compilers do not support target %q", target)
	}
	asJSON := o.values["json"] != ""
	if name == "list" {
		found, err := toolchain.Discover(ctx, root)
		if err != nil {
			return err
		}
		filtered := make([]toolchain.Candidate, 0, len(found))
		for _, c := range found {
			if target == "" || c.Target == target {
				filtered = append(filtered, c)
			}
		}
		if asJSON {
			return writeJSON(out, map[string]any{"compilers": filtered, "host": toolchain.HostTarget()})
		}
		if len(filtered) == 0 {
			_, err = fmt.Fprintln(out, "No complete local C/C++ compiler combination found. The default toolchain is available.")
			return err
		}
		for _, c := range filtered {
			if _, err = fmt.Fprintf(out, "%s  %s\n  C    %s\n  C++  %s\n  AR   %s\n  LD   %s\n", c.ID, c.Target, c.CC, c.CXX, c.AR, c.Linker); err != nil {
				return err
			}
		}
		return nil
	}
	var binding *compilerBinding
	switch name {
	case "info":
		binding, err = readCompilerBinding(project, path)
		if err != nil {
			return err
		}
		if err := o.selectEnvironment(entry.root); err != nil {
			return err
		}
		return compilerInfo(root, binding, o, out)
	case "unbind":
		if path != "" {
			if err = platform.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	case "bind":
		if path == "" {
			return fmt.Errorf("cannot locate the user configuration directory. Use --compiler to select a compiler for this build only")
		}
		if entry.mode == model.BuildSystemCMakeExternal {
			return usageError("external CMake environments use the default toolchain. Local compilers work with kaede or cmake-native projects")
		}
		if err := o.selectEnvironment(entry.root); err != nil {
			return err
		}
		cache, err := cacheDirectory(o.values["cache-dir"])
		if err != nil {
			return err
		}
		ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, release)
		selector := "auto"
		if len(o.positional) > 0 {
			selector = o.positional[0]
		}
		t, err := probeLocalCompiler(ctx, root, cache, selector, o.values["target"], o, errOut)
		if err != nil {
			return err
		}
		// 只有通过自检的候选才可持久化。先释放本轮打开的工具链，再将路径、版本和摘要写入用户配置。
		// Only candidates that pass probing may be persisted; close the opened toolchain before writing paths, version, and digest to user config.
		binding = &compilerBinding{Format: 1, Project: project, Compiler: *t.Local, Digest: t.ID, Version: t.Version}
		if err := t.Close(); err != nil {
			return err
		}
		data, err := json.MarshalIndent(binding, "", "  ")
		if err != nil {
			return err
		}
		if err := platform.WriteFile(path, append(data, '\n'), 0600); err != nil {
			return err
		}
	}
	if asJSON {
		return writeJSON(out, map[string]any{"project": root, "bound": binding != nil, "binding": binding})
	}
	if o.values["quiet"] != "" {
		return nil
	}
	if binding == nil {
		_, err = fmt.Fprintln(out, "The current project uses the default toolchain")
		return err
	}
	c := binding.Compiler
	_, err = fmt.Fprintf(out, "Current project bound to %s (%s)\nC compiler %s\nC++ compiler %s\nToolchain digest %s\n", c.ID, c.Target, c.CC, c.CXX, binding.Digest)
	return err
}

// probeLocalCompiler 按绝对路径、候选编号、编译器系列或自动规则筛选本机组合。
// 依次限时试编译，返回首个成功实例，由调用方负责关闭。
// probeLocalCompiler filters local candidates by absolute path, candidate ID, compiler family, or auto rule.
// It probes each candidate with a timeout and returns the first working instance, which the caller must close.
func probeLocalCompiler(ctx context.Context, root, cache, selector, target string, o options, errOut io.Writer) (*toolchain.Tools, error) {
	if selector == "" {
		return nil, usageError("compiler selection cannot be empty")
	}
	profile, err := o.localProfile(root)
	if err != nil {
		return nil, err
	}
	var candidates []toolchain.Candidate
	if filepath.IsAbs(selector) {
		candidates, err = toolchain.DiscoverAt(ctx, root, filepath.Clean(selector))
	} else {
		candidates, err = toolchain.Discover(ctx, root)
		// 选择 clang 系列时同时纳入 clang-msvc 组合，方便在 Windows 上直接按简称选取。
		// Include clang-msvc when selecting the clang family so Windows users can pick it by the short name.
		candidates = slices.DeleteFunc(candidates, func(c toolchain.Candidate) bool {
			return selector != "auto" && selector != c.ID && selector != c.Family && !(selector == "clang" && c.Family == "clang-msvc")
		})
	}
	if err != nil {
		return nil, err
	}
	var failures []error
	for _, c := range candidates {
		if target != "" && c.Target != target {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if o.showProgress() {
			fmt.Fprintf(errOut, "Checking local %s (%s)\n", c.Family, c.CC)
		}
		// 每个候选单独限时，单个驱动无响应时仍可尝试后续候选。调用方取消或工具链不可信则停止尝试。
		// Apply a per-candidate timeout so a hung driver does not block trying subsequent candidates; stop on caller cancellation or untrusted toolchain errors.
		trial, cancel := context.WithTimeout(ctx, 2*time.Minute)
		t, err := toolchain.OpenLocalSnapshot(trial, cache, root, c, o.repairSnapshot)
		if err == nil {
			_, err = o.checkCompiler(trial, cache, t, profile, true, errOut)
		}
		cancel()
		if err == nil {
			return t, nil
		}
		if t != nil {
			err = errors.Join(err, t.Close())
		}
		failures = append(failures, fmt.Errorf("%s (%s): %w", c.ID, c.CC, err))
		if errors.Is(err, toolchain.ErrUntrusted) || ctx.Err() != nil {
			return nil, err
		}
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("COMPILER_CHECK_FAILED: no local toolchain passed compilation and linking checks\n%w", errors.Join(failures...))
	}
	return nil, withHint(fmt.Errorf("TOOLCHAIN_MISSING: local compiler %q not found (%s)", selector, cmp.Or(target, "current host")), "run kaede compiler list to see candidates, or use --compiler default to restore default selection")
}

// selectLocalCompiler 在目标解析前应用本次选择或本机工程绑定。
// 显式目标和命名环境确定的 ABI 不会被不相关的本机绑定改写。
// selectLocalCompiler applies an explicit compiler selection or local project binding before target resolution.
// ABIs fixed by explicit targets or named environments are never overridden by unrelated local bindings.
func (o *options) selectLocalCompiler(ctx context.Context, root string, opt *resolve.Options, errOut io.Writer) error {
	defer timings.Start(ctx, timings.Toolchain)()
	if o.checkedCompiler != nil {
		return nil
	}
	root = cmp.Or(o.compilerRoot, root)
	selector, target := o.values["compiler"], o.values["target"]
	// 显式要求默认工具链时忽略持久化绑定。交叉目标与 WASI 也走各自的工具链选择流程。
	// Ignore persisted bindings when the default toolchain is explicitly requested; cross and WASI targets also use their own selection paths.
	if selector == "default" || selector == "bundled" {
		return nil
	}
	if toolchain.IsCross(target) {
		if selector != "" {
			return usageError("use the target toolchain for cross-compilation. A local compiler cannot be selected")
		}
		return nil
	}
	if model.IsWASI(target) {
		if selector != "" {
			return usageError("WASI targets use the WASI SDK. A local compiler cannot be selected")
		}
		return nil
	}
	// 显式选择与持久化绑定互斥：前者临时试编译，后者只复核既有摘要（除非请求 --verify-toolchain）。
	// Explicit selection and persisted bindings are mutually exclusive: the former probes transiently, while the latter verifies its saved digest unless --verify-toolchain is set.
	var t *toolchain.Tools
	var err error
	if selector != "" {
		t, err = probeLocalCompiler(ctx, root, opt.CacheDir, selector, target, *o, errOut)
		if err != nil {
			return err
		}
	} else {
		project, file, err := compilerBindingPath(root)
		if err != nil {
			return err
		}
		binding, err := readCompilerBinding(project, file)
		if err != nil {
			return err
		}
		if binding == nil || target != "" && binding.Compiler.Target != target {
			return nil
		}
		// 从绑定的候选重新打开工具链快照，核对当前摘要。发生变动时要求重新绑定，
		// 避免悄悄切换编译器。
		// Reopen the toolchain snapshot for the bound candidate and verify its digest; require rebinding on drift rather than silently switching compilers.
		t, err = toolchain.OpenLocalSnapshot(ctx, opt.CacheDir, root, binding.Compiler, o.repairSnapshot)
		if err == nil && t.ID != binding.Digest {
			err = errors.Join(errors.New("the toolchain digest has changed"), t.Close())
		}
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) || ctx.Err() != nil {
				return err
			}
			return withHint(fmt.Errorf("COMPILER_BINDING_STALE: %s: %w", binding.Compiler.CC, err), "run kaede compiler bind to check and bind again, or kaede compiler unbind to remove the binding")
		}
		if t.Version == "" {
			t.Version = binding.Version
		}
		if o.values["verify-toolchain"] != "" {
			profile, err := o.localProfile(root)
			if err != nil {
				return errors.Join(err, t.Close())
			}
			if _, err := o.checkCompiler(ctx, opt.CacheDir, t, profile, true, errOut); err != nil {
				return phase("COMPILER_CHECK_FAILED", errors.Join(err, t.Close()))
			}
		}
	}
	// 将工具链实际支持的目标传给解析器，同时记录本次是否已经试编译，
	// 供配置流程判断是否仍需自检。
	// Propagate the toolchain's actual target to the resolver and record whether probing already ran so configure knows whether to re-check.
	opt.Target = t.Target
	opt.LocalMSVC = t.Target == model.MSVCTarget
	o.checkedCompiler = t
	o.compilerProbed = selector != "" || o.values["verify-toolchain"] != ""
	if o.values["verbose"] != "" && o.showProgress() {
		fmt.Fprintf(errOut, "Local compiler %s  %s\n", t.Local.ID, t.Local.CXX)
	}
	return nil
}
