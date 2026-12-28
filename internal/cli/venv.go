// venv.go 实现项目环境、独立环境与临时（exec --with）环境的定位、元数据构建、
// 事务化物化、依赖编辑、自动刷新及校验输出。
//
// venv.go implements locating, metadata construction, transactional
// materialization, dependency editing, auto-refresh, and inspection for
// project, standalone, and ephemeral (exec --with) environments.

package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/resolve"
	"kaede/internal/toolchain"
	"kaede/internal/version"
)

// openToolchainForEnv 统一环境创建时使用的工具链打开入口，
// 将校验策略和首次安装进度传给工具链层。
//
// openToolchainForEnv centralizes opening toolchains during environment creation,
// forwarding verification policy and first-install progress callbacks.
var openToolchainForEnv = toolchain.OpenContextWithProgress

// defaultEnv 返回项目默认环境目录，和命名环境的独立子目录分开管理。
//
// defaultEnv returns the project's default environment directory, kept separate
// from named environment subdirectories.
func defaultEnv(root string) string { return filepath.Join(root, ".kaede", "env") }

// locateEnv 按显式路径、当前工程选择、已激活环境的顺序定位环境。
// 只有未指定工程和环境名且未发现工程时才使用 KAEDE_ENV。
//
// locateEnv resolves an environment in order: explicit --env path, current
// project selection, and activated KAEDE_ENV (only when no project or env name
// was requested and no project was discovered).
func locateEnv(o *options) (string, error) {
	if name := o.values["env"]; name != "" {
		return filepath.Abs(name)
	}
	root, _, err := projectContext(o.values["project"])
	if err == nil {
		if err := o.selectEnvironment(root); err != nil {
			return "", err
		}
		return o.selectedEnv(root), nil
	}
	if o.values["project"] != "" || o.values["env-name"] != "" || !errors.Is(err, errNoProject) {
		return "", err
	}
	if active := os.Getenv("KAEDE_ENV"); active != "" {
		return filepath.Abs(active)
	}
	return "", fmt.Errorf("ENV_NOT_FOUND: no environment selected for the current directory")
}

// environmentOptions 在公共解析参数基础上补齐环境操作需要的默认值，
// 缺省使用当前宿主目标和 debug 配置。
//
// environmentOptions fills in environment defaults on top of shared resolution
// options, defaulting to the host target and debug profile.
func environmentOptions(ctx context.Context, o options) (resolve.Options, error) {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return resolve.Options{}, err
	}
	opt, err := o.resolveOptions(ctx, cache)
	if err != nil {
		return resolve.Options{}, err
	}
	opt.Target = cmp.Or(opt.Target, toolchain.HostTarget())
	opt.Profile = cmp.Or(opt.Profile, "debug")
	return opt, nil
}

// venvCommand 根据工程发现结果创建项目或独立环境。位置参数只指定存放目录，
// 在工程内指定其他目录仍保留项目关联。
//
// venvCommand creates a project or standalone environment based on project
// discovery. A positional path overrides only the destination directory; inside
// a project it still remains a project-linked environment.
func venvCommand(ctx context.Context, o options, executable string, out, errOut io.Writer) error {
	if len(o.positional) > 1 {
		return usageError("venv accepts only one environment directory")
	}
	root, member, err := projectContext(o.values["project"])
	// 在工程内运行 venv 时即使位置参数指向外部目录，环境种类仍保持 project 并保留成员关联。
	// Keep kind as "project" and retain the member link even when the positional
	// destination lies outside the project root.
	kind, destination := "project", ""
	switch {
	case err == nil:
		if o.selection == nil {
			if err := o.selectEnvironment(root); err != nil {
				return err
			}
		}
		member, err = envMember(root, cmp.Or(o.values["workspace-package"], member))
		if err != nil {
			return err
		}
		destination = o.selectedEnv(root)
	case o.values["project"] != "" || !errors.Is(err, errNoProject):
		return err
	case len(o.positional) == 0:
		return usageError("specify a directory when running venv outside a project")
	default:
		kind = "standalone"
	}
	if len(o.positional) != 0 {
		destination, err = filepath.Abs(o.positional[0])
		if err != nil {
			return err
		}
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	m, err := newEnvMetadata(kind, root, destination, member, opt, o)
	if err != nil {
		return err
	}
	if err := createEnvironment(ctx, destination, root, m, opt, o, executable, errOut, nil); err != nil {
		return err
	}
	return writeEnvResult(ctx, destination, o, out, errOut)
}

// envMember 优先使用选定成员，否则选择带包声明的工作区根或唯一成员。
// 多成员虚拟工作区无法推断时要求明确选择。
//
// envMember returns the selected workspace member, or falls back to a package-
// bearing workspace root or the sole member. Virtual workspaces with multiple
// members require an explicit selection.
func envMember(root, selected string) (string, error) {
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return "", phase("MANIFEST_INVALID", err)
	}
	if selected != "" || len(manifest.Workspace.Members) == 0 {
		return selected, nil
	}
	if manifest.Package.Name != "" {
		return manifest.Package.Name, nil
	}
	if len(manifest.Workspace.Members) == 1 {
		m, err := model.LoadManifest(filepath.Join(root, filepath.FromSlash(manifest.Workspace.Members[0])))
		if err != nil {
			return "", phase("MANIFEST_INVALID", err)
		}
		return m.Package.Name, nil
	}
	return "", usageError("run from a workspace member directory or select a member with --workspace-package")
}

// canBuildHere 判断当前发行和宿主可支持的构建目标类别，
// 具体工具链是否已安装由后续打开流程核验。
//
// canBuildHere reports whether this distribution and host can build the given
// target class; actual toolchain installation is verified when opening it.
func canBuildHere(target string) bool {
	host := toolchain.HostTarget()
	return target == host || model.IsWASI(target) || toolchain.SupportsCross(target) || (target == model.MSVCTarget && host == model.WindowsTarget)
}

// newEnvMetadata 检查目标和配置，记录环境与工程的相对关系、依赖选项和隔离布局。
// 提示符会进入激活脚本，需先排除不支持的字符。
//
// newEnvMetadata validates target and profile, records the environment's link
// to its project, dependency options, and isolation layout, and rejects prompt
// characters unsafe for shell activation scripts.
func newEnvMetadata(kind, root, destination, member string, opt resolve.Options, o options) (envshim.Metadata, error) {
	if !model.SupportedTarget(opt.Target) {
		return envshim.Metadata{}, fmt.Errorf("TARGET_UNSUPPORTED: %s", opt.Target)
	}
	if !canBuildHere(opt.Target) {
		return envshim.Metadata{}, fmt.Errorf("TARGET_RESOURCE_MISSING: this release only includes the %s toolchain", toolchain.HostTarget())
	}
	if !model.ValidName(opt.Profile) {
		return envshim.Metadata{}, usageError("invalid environment build profile %q", opt.Profile)
	}
	name := filepath.Base(destination)
	project := ""
	// 工程环境以相对路径保存工程根，使环境与工程整体搬移后仍能互相定位（要求同卷）。
	// Store the project root as a relative path so moving project and environment
	// together keeps them linked (requires the same filesystem volume).
	if kind == "project" {
		relative, err := filepath.Rel(destination, root)
		if err != nil {
			return envshim.Metadata{}, usageError("the project environment must be on the same volume as the project root")
		}
		project, name = filepath.ToSlash(relative), cmp.Or(member, filepath.Base(root))
	}
	// 排除换行、空字节和双引号，防止激活脚本被破坏或注入额外语句。
	// Reject newlines, NUL bytes, and double quotes to prevent breaking or injecting
	// into shell activation scripts.
	prompt := cmp.Or(o.values["prompt"], name+"/"+opt.Profile)
	if strings.ContainsAny(prompt, "\r\n\x00\"") {
		return envshim.Metadata{}, usageError("--prompt contains characters unsupported by activation scripts")
	}
	// FeaturesSelected 必须在 cloneFeatures 将 nil 转为非空切片之前采集。
	// Capture FeaturesSelected before cloneFeatures converts nil to an empty slice.
	m := envshim.Metadata{Format: 1, Kind: kind, Version: version.String(), ProjectRoot: project,
		AutoPrompt: o.values["prompt"] == "", FeaturesSelected: opt.Features != nil,
		Member: member, Target: opt.Target, Profile: opt.Profile, Prebuilt: opt.Prebuilt, Features: cloneFeatures(opt.Features),
		AllFeatures: opt.AllFeatures, NoDefaultFeatures: opt.NoDefaultFeatures, Conditions: opt.Conditions,
		Dev: o.values["no-dev"] == "", IncludeSelf: o.values["include-self"] != "",
		Isolation: cmp.Or(o.values["isolation"], "strict"), Layout: cmp.Or(o.values["layout"], "flat"),
		Prompt: prompt, RegistryDir: opt.RegistryDir}
	o.selection.record(&m)
	return m, nil
}

// cloneFeatures 用独立切片保存列表并将空值编码成空数组。
// 是否显式指定特性由 FeaturesSelected 另行记录。
//
// cloneFeatures copies features into a fresh non-nil slice so nil encodes as [].
// Explicit selection is tracked separately by FeaturesSelected.
func cloneFeatures(features []string) []string { return append([]string{}, features...) }

// validateEnvDestination 排除文件系统根、可能覆盖工程或 Git 的目录及与共享缓存冲突的路径。
// 工程的 .kaede 内只允许使用约定的环境位置。
//
// validateEnvDestination rejects filesystem roots, paths overlapping the project
// or .git directory, and conflicts with the shared cache. Under a project's .kaede
// directory only canonical environment locations are permitted.
func validateEnvDestination(path, project, cache string, m envshim.Metadata) error {
	// 临时环境（ephemeral）位于共享缓存内部，故仅禁止非临时环境落入缓存；任何环境都不得包住缓存或与工程/.git 重叠。
	// Ephemeral environments live inside the shared cache, so only non-ephemeral
	// kinds are forbidden inside cache; no environment may wrap cache or overlap project/.git.
	if filepath.Dir(path) == path || m.Kind != "ephemeral" && inside(cache, path) ||
		inside(path, cache) || project != "" && (inside(path, project) || inside(filepath.Join(project, ".git"), path)) {
		return usageError("environment directory %q overlaps the project root, Git metadata, or the shared cache", path)
	}
	if m.Kind == "project" && inside(filepath.Join(project, ".kaede"), path) && path != projectEnv(project, m.Environment) &&
		path != filepath.Join(compilerWorkDir(project, m.Target, m.Profile, m.Member), "env") {
		return usageError("use the project's .kaede/env, venv --name, or an environment directory outside .kaede")
	}
	return nil
}

// inside 用本机路径规则判断 path 是否等于 base 或位于其下。该判断只比较路径字符串，
// 不解析符号链接。
//
// inside reports whether path equals base or lies beneath it using lexical OS
// path rules without resolving symlinks.
func inside(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && filepath.IsLocal(rel)
}

// envEdit 表示在环境事务准备好内部工作区后、投影安装内容前执行的一次依赖编辑。
//
// envEdit represents a dependency edit run inside the environment transaction's
// prepared workspace before projecting installed content.
type envEdit func(root string, opt resolve.Options) error

// createEnvironment 在缓存共享租约和环境事务内核对目标归属，准备内部状态并按需修改依赖，
// 再发布新的可用环境。
//
// createEnvironment checks ownership under a shared cache lease and environment
// transaction, prepares internal state, runs an optional dependency edit, and
// publishes the resulting environment.
func createEnvironment(ctx context.Context, dest, root string, m envshim.Metadata, opt resolve.Options, o options,
	executable string, errOut io.Writer, edit envEdit) (resultErr error) {
	if err := validateEnvDestination(dest, root, opt.CacheDir, m); err != nil {
		return err
	}
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	opt.Context, opt.Progress = ctx, o.downloadProgress(errOut)
	tx, err := env.Begin(dest)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, tx.Close)
	if err := tx.Check(m, o.values["clear"] != ""); err != nil {
		return err
	}
	// 独立和临时环境没有外部工程根，使用事务准备的私有工作区承载依赖清单及锁文件。
	// Standalone and ephemeral environments have no external project root and use
	// the transaction's private workspace for their manifest and lockfile.
	if m.Kind != "project" {
		pkg := "kaede-env"
		if m.Kind == "ephemeral" {
			pkg = "kaede-exec"
		}
		root, err = tx.PrepareState(m.Target, pkg)
		if err != nil {
			return err
		}
	}
	if edit != nil {
		if err := edit(root, opt); err != nil {
			return err
		}
		// 只读锁操作不写回状态。禁用自动同步时仅同步修改后的清单和锁，跳过后续构建与环境安装。
		// Read-only lock modes do not persist state; --no-sync-env persists manifest
		// and lock changes while skipping build and environment projection.
		if o.values["no-sync-env"] != "" || opt.Locked || opt.Frozen {
			if opt.Locked || opt.Frozen {
				return nil
			}
			return tx.SyncState(root)
		}
		// 清除编辑阶段的解析报告，避免物化阶段继续混用旧统计。
		// Reset the resolution report so materialization does not reuse edit-phase stats.
		opt.Report = nil
	}
	return materializeEnvFromWorkspace(ctx, tx, root, m, opt, o, executable, errOut)
}

// materializeEnvFromWorkspace 按登记的环境配置解析并构建导出接口，暂存安装内容，
// 协调锁文件、构建视图和环境目录的切换。
//
// materializeEnvFromWorkspace resolves and builds exported interfaces per the
// recorded environment metadata, stages installed content, and coordinates
// atomic activation of the lockfile, build view, and environment directory.
func materializeEnvFromWorkspace(ctx context.Context, tx env.Transaction, root string, m envshim.Metadata,
	opt resolve.Options, o options, executable string, errOut io.Writer) (resultErr error) {
	opt.Target, opt.Profile, opt.WorkspacePackage = m.Target, m.Profile, m.Member
	m.Prebuilt = cmp.Or(opt.Prebuilt, m.Prebuilt)
	opt.Prebuilt = m.Prebuilt
	opt.Features, opt.AllFeatures, opt.NoDefaultFeatures, opt.Conditions = m.Features, m.AllFeatures, m.NoDefaultFeatures, m.Conditions
	// 元数据将未指定的特性保存为空数组。恢复成 nil 后，解析器才可沿用工作区唯一声明的组合，
	// 即使它额外启用了特性。
	// Metadata stores unspecified features as []. Restore nil so the resolver can
	// reuse the workspace's unique declared feature set even when non-empty.
	if len(opt.Features) == 0 && !m.FeaturesSelected {
		opt.Features = nil
	}
	if !m.Dev {
		opt.SelectTarget = func(_, _, kind string) bool { return kind != "test" }
	}
	var releaseSources []func() error
	opt.HoldSource = func(release func() error) { releaseSources = append(releaseSources, release) }
	defer func() {
		for _, release := range slices.Backward(releaseSources) {
			releaseAfter(&resultErr, release)
		}
	}()
	var commit resolve.BuildCommit
	var report resolve.ResolutionReport
	opt.Report = &report
	// 项目环境在解析前记录工作区声明摘要，切换前重新计算，
	// 避免把旧配置的构建结果装入已经改变的工程。
	// Snapshot the workspace digest before resolution and re-check before swapping
	// so stale build outputs are never installed into a modified project.
	opt.GuardActivation = m.Kind == "project"
	opt.DeferLockWrite = func(fn resolve.BuildCommit) { commit = fn }
	if m.Kind == "project" {
		digest, err := envshim.WorkspaceDigest(root, m.Profile)
		if err != nil {
			return phase("MANIFEST_INVALID", err)
		}
		m.WorkspaceSHA256 = digest
	}
	graphs, err := resolve.Project(root, opt)
	if err != nil {
		recordCompatibility(root, opt.Target, opt.Profile, "rejected", err)
		return err
	}
	tools := o.checkedCompiler
	if tools == nil || tools.Target != opt.Target {
		if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, nil); err != nil {
			return err
		}
		tools, err = openToolchainForEnv(ctx, opt.CacheDir, opt.Target, o.values["verify-toolchain"] != "", o.toolchainProgress(errOut))
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return phase("ARTIFACT_UNTRUSTED", err)
			}
			return phase("ENV_TOOLCHAIN_MISSING", err)
		}
		defer releaseAfter(&resultErr, tools.Close)
	}
	if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, tools); err != nil {
		return err
	}
	// 相同类型的工具链也可能已更换内容。除非明确升级，否则不能悄悄替换环境中登记的摘要。
	// Even toolchains of the same flavor may have changed contents; refuse to
	// silently replace the recorded digest unless --upgrade-toolchain is passed.
	if m.Toolchain.Flavor == tools.Flavor && m.Toolchain.Digest != "" && m.Toolchain.Digest != tools.ID && o.values["upgrade-toolchain"] == "" {
		return withHint(fmt.Errorf("ENV_TOOLCHAIN_MISSING: the recorded toolchain %s does not match the current toolchain %s", m.Toolchain.Digest, tools.ID),
			"restore the original toolchain or run kaede env repair --upgrade-toolchain")
	}
	m.RegistryDir = opt.RegistryDir
	var activate func() error
	progress, finishProgress := o.buildProgress(errOut, true)
	buildOpt := build.Options{
		Root: root, Target: opt.Target, Profile: opt.Profile, CacheDir: opt.CacheDir, Tools: tools,
		ExportExcludeRoot: !m.IncludeSelf, Jobs: o.jobs, Progress: progress,
		AllowNativeTools: o.values["allow-native-tools"] != "", DeferView: func(fn func() error) { activate = fn },
	}
	handle, closeBuild, err := buildWithSourceFallback(ctx, graphs, opt, buildOpt, o, errOut, build.BuildExportLeasedContext)
	if err != nil {
		return err
	}
	finishProgress()
	defer releaseAfter(&resultErr, closeBuild)
	// 将构建视图激活和环境切换组合为锁提交回调，使工作区复核发生在正式切换之前。
	// Wrap view activation and environment swap inside the lock commit callback so
	// workspace verification runs immediately before publishing.
	publish := func(swap func() error) error {
		apply := func() error {
			if m.Kind == "project" {
				digest, err := envshim.WorkspaceDigest(root, m.Profile)
				if err != nil || digest != m.WorkspaceSHA256 {
					return fmt.Errorf("WORKSPACE_CHANGED: project declarations changed. The environment switch was aborted")
				}
			}
			if activate != nil {
				if err := activate(); err != nil {
					return err
				}
			}
			return swap()
		}
		if commit != nil {
			return commit(apply)
		}
		return apply()
	}
	// 独立环境的工作区仅属于当前事务。先在内部完成锁提交，
	// 再读取新锁并与公开清单一起交给环境发布流程。
	// A standalone environment's workspace is private to this transaction. Commit
	// the lock first, then read the updated state files for publication.
	if m.Kind != "project" {
		if err := publish(func() error { return nil }); err != nil {
			return err
		}
		publish = nil
	}
	m.LockSHA256 = report.LockSHA256
	m.DirectComponents, m.CXXRuntime = handle.Interface()
	// MSVC 目标若未显式指定 CRT，默认采用静态运行时 MT。
	// Default MSVC CRT to static runtime MT when unspecified.
	m.CRT = handle.CRT()
	if m.Target == model.MSVCTarget && m.CRT == "" {
		m.CRT = "MT"
	}
	tools = tools.DriverDefaults(m.CRT)
	m.Toolchain = env.Toolchain(opt.CacheDir, tools)
	// 将 nil 条件 map 规范化为空 map，避免元数据 JSON 写入 null。
	// Normalize nil conditions to an empty map so metadata JSON writes {} instead of null.
	if m.Conditions == nil {
		m.Conditions = map[string]string{}
	}
	m.DirectComponents = cloneFeatures(m.DirectComponents)
	stage, err := tx.Stage()
	if err != nil {
		return err
	}
	defer tx.DiscardStage(stage)
	if err := handle.Stage(ctx, stage); err != nil {
		return err
	}
	var state map[string][]byte
	if m.Kind != "project" {
		state, err = env.StateFiles(root)
		if err != nil {
			return err
		}
	}
	return tx.Project(ctx, stage, m, tools, executable, state, handle.Evidence(), publish)
}

// writeEnvResult 在读租约下重新检查已发布环境，可选执行完整核验，
// 成功后才输出环境详情或路径。
//
// writeEnvResult re-inspects the published environment under a read lease,
// optionally runs full verification, and prints details or path only on success.
func writeEnvResult(ctx context.Context, path string, o options, out, errOut io.Writer) error {
	release, err := envshim.ReadLease(path)
	if err != nil {
		return err
	}
	defer release()
	info, err := env.Inspect(path, toolchain.BundleDigest())
	if err != nil {
		return err
	}
	if o.values["verify"] != "" {
		if err := envshim.RequireCurrent(path, info.Metadata); err != nil {
			return err
		}
		if err := env.Verify(ctx, path, info.Metadata); err != nil {
			return err
		}
	}
	if o.values["json"] != "" {
		return writeJSON(out, info)
	}
	if o.showProgress() {
		fmt.Fprintf(errOut, "Synced %d library components (%s / %s). Use kaede shell or kaede exec -- <COMMAND>\n",
			info.Components, info.Target, info.Profile)
	}
	_, err = fmt.Fprintln(out, path)
	return err
}

// refreshEnvironment 从已有环境恢复原工作区和选项，检查声明变化。清除依赖升级请求，
// 防止环境刷新再次触发选版。
//
// refreshEnvironment restores the original workspace and options from an existing
// environment, checks declaration changes, and clears upgrade flags so refresh
// never re-triggers version selection.
func refreshEnvironment(ctx context.Context, dest string, m envshim.Metadata, opt resolve.Options,
	o options, executable string, errOut io.Writer) error {
	m.Version = version.String()
	root := ""
	if m.Kind == "project" {
		root = filepath.Join(dest, filepath.FromSlash(m.ProjectRoot))
		if _, err := os.Stat(filepath.Join(root, "kaede.toml")); err != nil {
			return fmt.Errorf("ENV_NOT_FOUND: the original project moved or no longer exists: %s", root)
		}
		if err := refreshDeclaration(root, &m); err != nil {
			return err
		}
	}
	opt.RegistryDir = cmp.Or(opt.RegistryDir, m.RegistryDir)
	opt.Upgrade, opt.UpgradePackage, opt.UpgradePackages = false, "", nil
	opt.Report = nil
	return createEnvironment(ctx, dest, root, m, opt, o, executable, errOut, nil)
}

// maybeAutoRefreshProjectEnv 在依赖或同步操作成功后更新已有项目环境。
// 未创建环境时直接返回，若登记的工程不同则拒绝覆盖。
//
// maybeAutoRefreshProjectEnv updates an existing project environment after a
// successful dependency or sync operation. No-ops if absent; refuses to
// overwrite environments linked to a different project.
func maybeAutoRefreshProjectEnv(ctx context.Context, root string, opt resolve.Options, o options, executable string, errOut io.Writer, err error) error {
	if err != nil || o.values["no-sync-env"] != "" {
		return err
	}
	dest := o.selectedEnv(root)
	m, err := envshim.LoadMetadata(dest)
	if strings.HasPrefix(fmt.Sprint(err), "ENV_NOT_FOUND:") {
		return nil
	}
	if err != nil {
		return err
	}
	if m.Kind != "project" || filepath.Clean(filepath.Join(dest, filepath.FromSlash(m.ProjectRoot))) != root {
		return fmt.Errorf("ENV_MISMATCH: %s is not a project environment", dest)
	}
	return refreshEnvironment(ctx, dest, m, opt, o, executable, errOut)
}

// standaloneEnvDependencyCommand 在独立环境的私有工作区中编辑依赖或刷新锁，
// 再通过环境事务同步对外文件和安装内容。
//
// standaloneEnvDependencyCommand edits dependencies or refreshes the lock inside
// a standalone environment's private workspace, then syncs published artifacts
// through the environment transaction.
func standaloneEnvDependencyCommand(ctx context.Context, dest, name string, o options, executable string, out, errOut io.Writer) error {
	if o.values["dry-run"] != "" {
		return usageError("lock --dry-run supports only workspaces")
	}
	dest, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	m, err := envshim.LoadMetadata(dest)
	if err != nil {
		return err
	}
	if m.Kind != "standalone" {
		return usageError("dependencies can be modified through --env or KAEDE_ENV only in standalone environments")
	}
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	opt.Target, opt.Profile, opt.RegistryDir = m.Target, m.Profile, cmp.Or(opt.RegistryDir, m.RegistryDir)
	var report resolve.ResolutionReport
	opt.Report = &report
	edit := func(root string, opt resolve.Options) error {
		edit := resolve.DependencyOptions{Package: o.values["package"], Public: o.values["public"] != "",
			Optional: o.values["optional"] != "", Features: o.features, Dev: o.values["dev"] != "", When: o.when}
		if supplied := o.values["path"]; supplied != "" {
			// 先从调用目录解析本地依赖路径，再转为相对内部工作区的路径，
			// 保证后续从环境目录读取时仍能定位同一来源。
			// Resolve the local dependency path relative to the caller directory first,
			// then rewrite it relative to the private workspace for stable later reads.
			path, err := filepath.Abs(supplied)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return usageError("local dependencies must be on the same volume as the environment")
			}
			edit.Path = filepath.ToSlash(relative)
		}
		switch name {
		case "add":
			return resolve.AddDependencies(root, o.positional, opt, edit)
		case "remove":
			return resolve.RemoveDependenciesWithOptions(root, o.positional, opt, edit)
		default:
			return resolve.Refresh(root, opt)
		}
	}
	err = createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, edit)
	lock := filepath.Join(dest, "kaede-env.lock")
	if name == "lock" {
		return writeLockResult(out, errOut, o, lock, report, opt.Locked || opt.Frozen, err)
	}
	return writeDependencyResult(out, errOut, o, name, lock, report, err)
}

// ephemeralEnvironment 为 exec --with 构造可复用的临时环境。
// 将依赖声明排序后与目标、配置、工具链和仓库信息共同确定缓存位置。
//
// ephemeralEnvironment builds a reusable ephemeral environment for exec --with,
// deriving its cache key from sorted dependency specs plus target, profile,
// toolchain digest, and registry directory.
func ephemeralEnvironment(ctx context.Context, o options, executable string, errOut io.Writer) (string, error) {
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return "", err
	}
	// 规范化临时环境缓存键：非 auto 的 --prebuilt 策略和排序后的 --with 依赖共同决定目录摘要。
	// Canonicalize the ephemeral cache key with sorted --with specs and any non-auto --prebuilt policy.
	specs := slices.Clone(o.with)
	slices.Sort(specs)
	parts := []string{opt.Target, opt.Profile, toolchain.BundleDigest(), opt.RegistryDir}
	if policy := cmp.Or(opt.Prebuilt, "auto"); policy != "auto" {
		parts = append(parts, "--prebuilt="+policy)
	}
	key, _ := json.Marshal(append(parts, specs...))
	dest := filepath.Join(opt.CacheDir, "envs", "ephemeral-"+envshim.Digest(key)[:16])
	m, err := newEnvMetadata("ephemeral", "", dest, "", opt, o)
	if err != nil {
		return "", err
	}
	// 目录键只用于定位候选。复用前还要检查工具链、布局、依赖策略和特性选择，
	// 命中后刷新最近使用时间供缓存回收参考。
	// The directory key only locates a candidate. Verify toolchain, layout,
	// dependency policy, and features before reuse, touching mtime on cache hit.
	old, inspectErr := env.Inspect(dest, toolchain.BundleDigest())
	if inspectErr == nil && !old.Stale && old.ToolchainStatus == "present" && o.values["verify-toolchain"] == "" &&
		old.Kind == m.Kind && old.Target == m.Target && old.Profile == m.Profile &&
		old.Layout == m.Layout && old.Isolation == m.Isolation && old.Dev == m.Dev &&
		cmp.Or(old.Prebuilt, "auto") == cmp.Or(m.Prebuilt, "auto") &&
		old.AllFeatures == m.AllFeatures && old.NoDefaultFeatures == m.NoDefaultFeatures &&
		slices.Equal(old.Features, m.Features) && maps.Equal(old.Conditions, m.Conditions) {
		now := time.Now()
		return dest, os.Chtimes(filepath.Join(dest, envshim.MetadataFile), now, now)
	}
	if opt.Locked || opt.Frozen {
		if inspectErr != nil {
			if strings.HasPrefix(inspectErr.Error(), "ENV_NOT_FOUND:") {
				return "", fmt.Errorf("LOCK_INVALID: exec --with has no matching cached environment. Create it without --locked or --frozen first")
			}
			return "", inspectErr
		}
		// 依赖列表已纳入缓存键。锁定或冻结模式只用现有状态重新生成环境，不调用会编辑锁文件的 add。
		// Specs are already encoded in the cache key; locked/frozen modes rebuild
		// from existing state without calling add (which would modify the lockfile).
		return dest, createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, nil)
	}
	edit := func(root string, opt resolve.Options) error {
		return resolve.AddDependencies(root, specs, opt, resolve.DependencyOptions{})
	}
	return dest, createEnvironment(ctx, dest, "", m, opt, o, executable, errOut, edit)
}
