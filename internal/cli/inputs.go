// inputs.go 为 `kaede fetch` 与 `kaede env check` 提供共用的锁定输入核验流程，
// 负责验证锁文件覆盖范围、准备或检查工具链以及处理预编译不兼容时的源码回退。
//
// inputs.go provides the shared locked-input verification flow for `kaede fetch` and `kaede env check`,
// covering lock verification, toolchain preparation/checking, and source fallback on prebuilt mismatches.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/resolve"
	"kaede/internal/toolchain"
)

// inputReport 汇总锁文件摘要、所选解和去重后的依赖。
// 工具链按已验证与需在其他环境核实的组合分别记录。
// inputReport summarizes the lock digest, selected solutions, and deduplicated dependencies.
// Toolchains are tracked separately depending on whether they were verified locally or deferred to another host.
type inputReport struct {
	root        string            // 工程根路径（不参与 JSON 输出）。 / Project root path (excluded from JSON output).
	Command     string            `json:"command"`                       // 触发检查的命令标识（"fetch" 或 "env check"）。 / Command identifier ("fetch" or "env check").
	Lock        string            `json:"lock_sha256"`                   // 已核验锁文件的 SHA-256 摘要。 / SHA-256 digest of the verified lock file.
	Solutions   int               `json:"solutions"`                     // 覆盖的解析解（构建图）数量。 / Number of resolved graphs covered.
	Targets     []string          `json:"targets"`                       // 覆盖的 "host -> target" 组合列表（已去重排序）。 / Sorted, deduplicated "host -> target" pairs covered.
	Packages    []string          `json:"packages"`                      // 覆盖的依赖包节点 ID 列表（不含根节点，已去重排序）。 / Sorted, deduplicated dependency node IDs (excluding roots).
	Toolchain   string            `json:"toolchain,omitempty"`           // 当前目标实际选用的工具链摘要。 / Digest of the toolchain selected for the current target.
	Toolchains  map[string]string `json:"toolchains,omitempty"`          // 本机完成核验的各目标平台工具链摘要表。 / Map of target triples verified locally to toolchain digests.
	Deferred    []string          `json:"deferred_toolchains,omitempty"` // 留待对应宿主核验的 "host -> target" 组合。 / "host -> target" pairs deferred to their matching host.
	Environment string            `json:"environment,omitempty"`         // env check 所核验的已创建环境路径。 / Path to the materialized environment checked by env check.
	Fallbacks   []string          `json:"source_fallbacks,omitempty"`    // auto 策略下因预编译不兼容而改用锁定源码的组件 ID。 / Component IDs switched to locked source under auto prebuilt policy.
}

// checkEnvironment 对已创建的环境使用其登记配置离线核对输入。
// 工程尚未创建默认环境时也可在首次编译前直接检查工程。
// checkEnvironment verifies a materialized environment offline using its recorded settings.
// When no default environment exists yet, it can also check the project directly before the first build.
func checkEnvironment(ctx context.Context, dest string, o options, out io.Writer) (resultErr error) {
	root, member, projectErr := projectContext(o.values["project"])
	// env check 严格离线执行，避免触发网络下载。
	// env check runs strictly offline to avoid triggering network downloads.
	o.values["offline"] = "true"
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return err
	}
	opt.WorkspacePackage = member
	// 若目标目录已存在环境元数据，则按环境登记的配置复核；否则允许直接核验未创建环境的工程根。
	// If environment metadata exists at dest, verify using its recorded config; otherwise allow checking an unmaterialized project root.
	if _, err := os.Lstat(filepath.Join(dest, envshim.MetadataFile)); err == nil {
		read, err := envshim.ReadLease(dest)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, read)
		info, err := env.Inspect(dest, toolchain.BundleDigest())
		if err != nil {
			return err
		}
		if info.Stale {
			return fmt.Errorf("ENV_STALE: lockfile or environment configuration changed for %s. Run kaede env repair", dest)
		}
		if err := envshim.RequireCurrent(dest, info.Metadata); err != nil {
			return err
		}
		if info.ToolchainStatus == "missing" {
			return fmt.Errorf("ENV_TOOLCHAIN_MISSING: %s", info.Toolchain.Digest)
		}
		if err := env.Verify(ctx, dest, info.Metadata); err != nil {
			return err
		}
		// 项目环境需要核对所属工程。独立环境以内部状态目录为依据，逐一比对对外可见的状态文件。
		// Project environments verify ownership against the project root; standalone envs compare exposed state files against .kaede-state.
		if info.Kind == "project" {
			project := filepath.Clean(filepath.Join(dest, filepath.FromSlash(info.ProjectRoot)))
			current, currentErr := os.Stat(root)
			recorded, recordedErr := os.Stat(project)
			if o.values["env"] == "" && (projectErr != nil || currentErr != nil || recordedErr != nil || !os.SameFile(current, recorded)) {
				return fmt.Errorf("ENV_MISMATCH: %s does not belong to this project", dest)
			}
			root = project
		} else {
			root = filepath.Join(dest, ".kaede-state")
			state, err := env.StateFiles(root)
			if err != nil {
				return fmt.Errorf("ENV_CORRUPT: %w", err)
			}
			for name, expected := range state {
				data, err := os.ReadFile(filepath.Join(dest, name))
				if err != nil || !bytes.Equal(data, expected) {
					return fmt.Errorf("ENV_STALE: %s differs from %s", name, root)
				}
			}
		}
		// 恢复创建环境时的成员、特性和工具链选择。只有未指定缓存或仓库目录时才采用登记路径。
		// Restore the member, feature, and toolchain selection recorded at creation time; use recorded cache/registry only when not overridden.
		if o.values["cache-dir"] == "" {
			opt.CacheDir = info.CacheDir()
		}
		opt.RegistryDir = cmp.Or(opt.RegistryDir, info.RegistryDir)
		opt.Target, opt.Profile, opt.Prebuilt = info.Target, info.Profile, info.Prebuilt
		opt.WorkspacePackage = info.Member
		opt.AllFeatures, opt.NoDefaultFeatures, opt.Conditions = info.AllFeatures, info.NoDefaultFeatures, info.Conditions
		opt.Features = nil
		if len(info.Features) > 0 || info.FeaturesSelected {
			opt.Features = info.Features
		}
		// 仅在未选择开发依赖时排除 test 目标，与创建环境时的依赖集合保持一致。
		// Exclude test targets only when dev dependencies were not selected, matching the environment's dependency set.
		if !info.Dev {
			opt.SelectTarget = func(_, _, kind string) bool { return kind != "test" }
		}
		o.values["env"] = dest
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if o.values["env"] != "" || projectErr != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %s", dest)
	}

	// 在共享缓存租约下执行输入核验，避免与并发缓存回收冲突。
	// Lease the cache in shared mode so concurrent cache pruning cannot interfere with verification.
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return err
	}
	defer releaseAfter(&resultErr, release)
	opt.Context = ctx
	return checkInputs(ctx, root, "check", opt, o, out)
}

// checkInputs 为 fetch 与 env check 复用锁定输入检查。前者准备所需对象和工具链，
// 后者再核对已安装环境、工具链身份及构建输入。
// checkInputs shares locked-input verification between fetch and env check: fetch prepares objects and toolchains,
// while check additionally validates the installed environment, toolchain identity, and build inputs.
func checkInputs(ctx context.Context, root, mode string, opt resolve.Options, o options, out io.Writer) (resultErr error) {
	var report resolve.ResolutionReport
	opt.Report = &report
	// 按后进先出顺序释放解析阶段持有的所有离线源或锁句柄。
	// Release all offline source or lock handles acquired during resolution in LIFO order.
	var sources []func() error
	opt.HoldSource = func(f func() error) { sources = append(sources, f) }
	defer func() {
		for _, release := range slices.Backward(sources) {
			releaseAfter(&resultErr, release)
		}
	}()
	check := mode == "check"
	all := o.values["all-targets"] != ""
	inputs := inputReport{root: root, Command: "fetch"}
	var tools *toolchain.Tools
	var graphs []model.Graph
	for {
		var err error
		graphs, err = resolve.Fetch(root, opt, all)
		if err != nil {
			return withHint(err, "check the lockfile and offline source, or run kaede fetch --locked with network access")
		}
		if !check {
			if err = inputs.prepareTools(ctx, opt, graphs, all); err != nil {
				return err
			}
			break
		}
		// 只有首次进入检查流程时才打开工具链。即使预编译变体需要回退到源码，
		// 也沿用这份已经核验的实例。
		// Open the toolchain only on the first pass; reuse the verified instance even if prebuilt variants fall back to source.
		if tools == nil {
			if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, nil); err != nil {
				return err
			}
			tools, err = toolchain.OpenContext(ctx, opt.CacheDir, opt.Target, true)
			if err != nil {
				return inputToolError(err)
			}
			defer releaseAfter(&resultErr, tools.Close)
			if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, tools); err != nil {
				return err
			}
			inputs.Command, inputs.Toolchain, inputs.Environment = "env check", tools.ID, o.values["env"]
			if inputs.Environment != "" {
				m, err := envshim.LoadMetadata(inputs.Environment)
				if err != nil {
					return err
				}
				if m.Toolchain.Digest != tools.ID || m.LockSHA256 != report.LockSHA256 {
					return fmt.Errorf("ENV_STALE: %s does not match the selected compiler or lock", inputs.Environment)
				}
			}
		}
		cfg := build.Options{Root: root, Tools: tools, CacheDir: opt.CacheDir, Target: opt.Target, Profile: opt.Profile, AllowNativeTools: o.values["allow-native-tools"] != ""}
		err = build.CheckInputs(ctx, graphs, cfg)
		if err == nil {
			break
		}
		// 自动模式下允许唯一可定位的预编译组件改用锁定源码。记录已回退的包，
		// 避免同一失败反复触发解析。
		// Under auto policy, switch uniquely identified incompatible prebuilt components to locked source,
		// recording each fallback so the same failure cannot loop forever.
		var mismatch *model.PrebuiltMismatch
		if cmp.Or(opt.Prebuilt, "auto") != "auto" || !errors.As(err, &mismatch) {
			return err
		}
		id := sourceFallbackNode(graphs, mismatch.Component)
		if id == "" || opt.SourceFallbacks[id] {
			return err
		}
		if opt.SourceFallbacks == nil {
			opt.SourceFallbacks = make(map[string]bool)
		}
		opt.SourceFallbacks[id] = true
		inputs.Fallbacks = append(inputs.Fallbacks, id)
	}
	// 按宿主和目标组合统计覆盖范围，依赖数按节点身份去重，排除每张图自身的根节点。
	// Count host->target coverage and deduplicated dependency node IDs, excluding each graph's own root node.
	targets, packages := map[string]bool{}, map[string]bool{}
	for _, graph := range graphs {
		targets[graph.Host+" -> "+graph.Target] = true
		for id := range graph.Nodes {
			if id != graph.Root {
				packages[id] = true
			}
		}
	}
	inputs.Lock, inputs.Solutions = report.LockSHA256, len(graphs)
	inputs.Targets, inputs.Packages = slices.Sorted(maps.Keys(targets)), slices.Sorted(maps.Keys(packages))
	// 确保 JSON 输出始终包含空数组 [] 而非 null。
	// Ensure JSON output always emits [] instead of null for Packages.
	if inputs.Packages == nil {
		inputs.Packages = []string{}
	}
	if o.values["json"] != "" {
		return writeJSON(out, inputs)
	}
	if o.values["quiet"] == "" {
		for _, row := range inputs.Deferred {
			if _, err := fmt.Fprintf(out, "Toolchain verification pending on the corresponding host  %s\n", row); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(out, "Verified %s: %d solutions and %d dependencies. The lockfile was left intact\n", inputs.Command, len(graphs), len(packages))
		return err
	}
	return nil
}

// inputToolError 将不可信的工具链与缺失的工具链分开报告，使完整性失败获得独立的退出状态。
// inputToolError distinguishes untrusted toolchains from missing ones so integrity failures map to a dedicated exit status.
func inputToolError(err error) error {
	if errors.Is(err, toolchain.ErrUntrusted) {
		return phase("ARTIFACT_UNTRUSTED", err)
	}
	return phase("TOOLCHAIN_MISSING", err)
}

// prepareTools 跨宿主获取时仍准备所选行的依赖对象。能在本机核验的工具链按目标去重，
// 其他宿主或全矩阵中的 MSVC 组合列入待核验清单。
// prepareTools prepares/verifies toolchains required by locally buildable graphs during fetch.
// Toolchains for other hosts or MSVC rows in --all-targets mode are recorded as deferred.
func (r *inputReport) prepareTools(ctx context.Context, opt resolve.Options, graphs []model.Graph, all bool) error {
	local, deferred := map[string]bool{}, map[string]bool{}
	host := model.HostTarget()
	for _, graph := range graphs {
		// 非当前宿主、本机无法构建的目标，或全矩阵 fetch 中的 MSVC 组合，统一推迟到对应宿主核验。
		// Defer rows for other hosts, unbuildable targets, or MSVC targets when fetching the full matrix.
		if graph.Host != host || !canBuildHere(graph.Target) || graph.Target == model.MSVCTarget && all {
			deferred[graph.Host+" -> "+graph.Target] = true
			continue
		}
		local[graph.Target] = true
		// 目标图若还包含宿主工具，构建这些工具也需要当前宿主的编译器。
		// If the graph includes host tools, building them also requires the current host toolchain.
		for id := range graph.Nodes {
			if strings.HasPrefix(id, "host:") {
				local[host] = true
				break
			}
		}
	}
	r.Toolchains = make(map[string]string)
	for _, target := range slices.Sorted(maps.Keys(local)) {
		if target == host && toolchain.BundleDigest() == "" {
			// 仅由源码构建且未附带发行 SDK 的命令行工具仍可准备镜像，
			// 宿主工具链留待具备发行包的环境核验。
			// A CLI built from source without a bundled SDK can still prepare mirrors; defer host toolchain verification.
			deferred[host+" -> "+target] = true
			continue
		}
		var tools *toolchain.Tools
		var err error
		if err := toolchain.RequirePin(r.root, opt.CacheDir, target, nil); err != nil {
			return err
		}
		download := opt.Report != nil && opt.Report.FetchAllowed && !opt.Offline && !opt.Frozen
		tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, target, true, toolchain.Source{Fetch: download}, nil)
		if err != nil {
			return inputToolError(err)
		}
		r.Toolchains[target] = tools.ID
		if err = errors.Join(toolchain.RequirePin(r.root, opt.CacheDir, target, tools), tools.Close()); err != nil {
			return err
		}
	}
	r.Toolchain = r.Toolchains[opt.Target]
	r.Deferred = slices.Sorted(maps.Keys(deferred))
	return nil
}
