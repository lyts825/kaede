// Package build 将已经求解的依赖图转成编译、归档和链接任务。先在私有目录准备产物，
// 待输入复核通过后再发布可供运行、导出或 IDE 使用的视图。
// Package build lowers resolved dependency graphs into compile, archive, and link tasks.
// It stages artifacts in a private directory and publishes runtime, export, or IDE views only after input reverification succeeds.
package build

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/sbom"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// Options 描述整次构建的目标、工具链、并发度和输出用途。
// SyncOnly 只同步开发信息，DependenciesOnly 排除根目标的编译，
// 两者会影响需要准备的任务范围。
// PreparedWASI 供同一命令的运行或测试阶段复用已验证的模块。
// 留空时仍会生成模块描述文件，校验所用的运行时随即关闭。
// Options configures the target, toolchain, concurrency, and output modes for a build.
// SyncOnly updates IDE metadata only, while DependenciesOnly omits compiling root targets; both narrow the scheduled tasks.
// PreparedWASI lets run/test phases in the same command reuse validated modules; when nil, descriptors are still generated and the validation runtime closes immediately.
type Options struct {
	LockSHA256                          string           // 锁文件摘要，供 SBOM 或导出记录溯源 / Lockfile digest for SBOM and export provenance
	Root, Target, Profile, CacheDir     string           // 工作区根目录、目标三元组、构建配置名（空默认 debug）及动作缓存目录 / Workspace root, target triple, profile name (defaults to debug), and action cache dir
	Tools                               *toolchain.Tools // 必填，工具路径须为绝对路径且 Target 与之匹配 / Required native toolchain with absolute paths matching Target
	SyncOnly, DependenciesOnly          bool             // SyncOnly 仅同步 IDE；DependenciesOnly 仅构建依赖（AutoIDE 时仍为根目标生成编译数据库） / Sync IDE only; build deps only (root compile DB still emitted when AutoIDE is set)
	AutoIDE                             bool             // 构建后自动同步 IDE 编译数据库和辅助配置 / Automatically sync IDE compile DB and helper configs after build
	Export, SBOM, CMakeBridge           bool             // 分别启用安装视图导出、SBOM 清单生成与 CMake 桥接模式 / Enable install view export, SBOM generation, and CMake bridge mode
	ExportExcludeRoot, ExportAllowEmpty bool             // ExportExcludeRoot 允许仅导出依赖；ExportAllowEmpty 允许没有库目标的图完成空导出 / Allow deps-only export and empty export when no library targets exist
	Jobs                                int              // 并发度，0 表示使用默认值，负数非法 / Parallel job count (0 uses default; negative is invalid)
	Progress                            func(Event)      // 可选，每个动作完成后回调报告进度 / Optional callback invoked after each completed action
	AllowNativeTools                    bool             // 是否授权执行 kind=="tool" 的原生代码生成器 / Authorize executing native code generators with kind=="tool"
	PreparedWASI                        *wasirun.PreparedModules
	// KCC 只尝试编译工作区内的普通翻译单元。并发回调中 reason 为空表示使用 KCC。
	KCC        bool
	MemorySafe bool // Require KCC front-end checks even for native workspace objects.
	KCCReport  func(source, reason string)
	// 保存生成编译数据库的完整命令，便于 IDE 按原来的选择重新生成配置。
	// Full command line recorded so IDEs can regenerate configuration with the same flags.
	IDEReplay []string
	// 允许调用方先消费新产物，稍后再切换当前视图。激活时必须仍持有新一代视图的读锁。
	// Allows callers to consume new artifacts before flipping the current view; the new generation's read lock must still be held during activation.
	DeferView func(activate func() error)
}

// Event 在一个动作成功结束后报告进度。Hit 表示该动作复用了已验证的结果。
// Event reports completion of a single build action; Hit indicates a verified cache reuse.
type Event struct {
	Completed, Total int
	Kind, Name       string
	Hit              bool
}

// Product 将根目标的最终路径与运行时文件、许可证、资源和可选的物料清单一起交给消费方。
// 导出时另外持有安装视图，使用期限受构建返回的释放函数约束。
// Product delivers a built root target path together with runtime files, licenses, assets, and optional SBOM.
// Export builds also retain the verified install view until the returned release function is called.
type Product struct {
	CRT                         string          // 最终选用的 C 运行库模式 / Selected C runtime mode
	Name, Kind, Path            string          // 目标名称、类型及在已发布视图中的绝对产物路径 / Target name, kind, and absolute path in the published view
	Package, Directory, Profile string          // 所属包名、包目录与构建配置名 / Package name, package directory, and profile name
	RuntimeFiles, LicenseFiles  []string        // 去重后的运行时依赖文件（已映射到视图路径）与许可证文件 / Deduplicated runtime files (mapped into the view) and license files
	Assets                      []BundleAsset   // 随产物打包的资源声明集合 / Asset declarations bundled with the product
	SBOM                        *sbom.Inventory // 非导出构建且开启 Options.SBOM 时填充 / Populated for non-export builds when Options.SBOM is true
	install                     *exportView     // 导出构建持有的已验证安装视图，随 release 失效 / Verified install view held by export builds until release
}

// BundleAsset 将资源声明与提供它的包目录绑定，打包时从各自的声明目录解释相对路径。
// BundleAsset pairs an asset declaration with its owning package directory so relative paths resolve against the declaring package.
type BundleAsset struct {
	Directory string
	model.Asset
}

// Build 用默认上下文完成一次构建。
// 需要在构建后继续持锁读取产物时应使用 BuildLeasedContext。
// Build executes a build using context.Background. Use BuildLeasedContext when callers need to hold locks while reading products.
func Build(graphs []model.Graph, opt Options) ([]Product, error) {
	return BuildContext(context.Background(), graphs, opt)
}

// BuildContext 接受取消信号并在返回前释放构建持有的视图和工作区锁，同时保留释放时的错误。
// BuildContext accepts cancellation and releases view and workspace locks before returning, joining any release error.
func BuildContext(ctx context.Context, graphs []model.Graph, opt Options) ([]Product, error) {
	products, release, err := BuildLeasedContext(ctx, graphs, opt)
	if release != nil {
		err = errors.Join(err, release())
	}
	return products, err
}

// BuildLeasedContext 在校验工具链后生成计划、准备输入、执行任务并发布产物。
// 成功时由调用方在用完产物后调用 release，失败时本函数负责清理已取得的资源。
// BuildLeasedContext validates the toolchain, plans graphs, prepares inputs, runs tasks, and publishes outputs.
// On success the caller must invoke release after consuming products; on failure this function cleans up acquired resources.
func BuildLeasedContext(ctx context.Context, graphs []model.Graph, opt Options) (products []Product, release func() error, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if opt.Jobs < 0 {
		return nil, nil, fmt.Errorf("jobs cannot be negative")
	}
	if opt.Tools == nil {
		return nil, nil, fmt.Errorf("missing native toolchain")
	}
	opt.Tools = opt.Tools.WithCompilerDefaults()
	if opt.Export && (opt.SyncOnly || opt.DependenciesOnly && !opt.ExportExcludeRoot || len(graphs) == 0 && !opt.ExportAllowEmpty) {
		return nil, nil, fmt.Errorf("export requires a build graph with a library")
	}
	if opt.SBOM && (opt.SyncOnly || opt.DependenciesOnly || len(graphs) == 0) {
		return nil, nil, fmt.Errorf("SBOM requires a build graph with a distribution target")
	}
	if opt.Target == "" {
		opt.Target = opt.Tools.Target
	}
	if opt.Target != opt.Tools.Target || model.OSForTarget(opt.Target) == "" {
		return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: native toolchain %q does not cover %s", opt.Tools.ID, opt.Target)
	}
	for _, tool := range []string{opt.Tools.CC, opt.Tools.CXX, opt.Tools.AR} {
		if !filepath.IsAbs(tool) {
			return nil, nil, fmt.Errorf("native toolchain path is not absolute: %q", tool)
		}
	}
	var err error
	opt.Root, err = filepath.Abs(opt.Root)
	if err != nil {
		return nil, nil, err
	}
	if opt.CacheDir == "" {
		opt.CacheDir = filepath.Join(opt.Root, ".kaede", "cache")
	}
	opt.CacheDir, err = filepath.Abs(opt.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	if opt.Profile == "" {
		opt.Profile = "debug"
	}
	// Profile 用作视图子目录名，必须是没有路径分隔符和上级引用的单段名称。
	// Profile is used as a view subdirectory name and must be a single path segment without separators or traversal.
	if filepath.Base(opt.Profile) != opt.Profile || !packageRelative(opt.Profile) || opt.Profile == "." {
		return nil, nil, fmt.Errorf("invalid profile %q", opt.Profile)
	}
	if len(graphs) == 0 && !opt.SyncOnly && !opt.ExportAllowEmpty {
		return nil, nil, nil
	}
	if err := os.MkdirAll(opt.Root, 0o755); err != nil {
		return nil, nil, err
	}
	// 先锁缓存再锁工作区。缓存只保护构建过程，工作区和选中视图的读锁需要延续到消费结束。
	// Lock the cache before the workspace; the cache lease covers only the build while workspace and view leases last until consumption ends.
	ctx, cacheRelease, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return nil, nil, err
	}
	workspaceRelease, err := workspaceLease(ctx, opt.Root, platform.SharedLease)
	if err != nil {
		return nil, nil, errors.Join(err, cacheRelease())
	}
	var viewRelease func() error
	var install *exportView
	var generated *generatedInputs
	closeBuild := func() error {
		if install != nil {
			install.close()
		}
		var err error
		if viewRelease != nil {
			err = viewRelease()
		}
		return errors.Join(err, generated.close(), workspaceRelease())
	}
	// 缓存释放失败也会使构建失败。统一在返回前处理，避免让调用方接手状态不完整的视图。
	// Treat cache release errors as build failures and clean up centrally so callers never receive an incomplete view.
	defer func() {
		resultErr = errors.Join(resultErr, cacheRelease())
		if resultErr != nil {
			resultErr = errors.Join(resultErr, closeBuild())
			release = nil
		}
	}()
	ctx, closeNativeTools := ownNativeGeneratorTools(ctx)
	defer func() { resultErr = errors.Join(resultErr, closeNativeTools()) }()
	state := filepath.Join(opt.Root, ".kaede")
	work := filepath.Join(state, "work")
	if len(graphs) == 0 && opt.SyncOnly {
		return nil, closeBuild, syncIDE(ctx, opt, work, nil, nil)
	}
	plans, err := preparePlans(ctx, graphs, opt)
	if err != nil {
		return nil, nil, err
	}
	var installation *exportSnapshot
	var trace *exportTrace
	// 导出需要在生成和编译开始前记录输入，结束后才能用实际动作证据生成安装清单。
	// Exports must snapshot inputs before generation and compilation so the final install manifest reflects actual action evidence.
	if opt.Export {
		installation, err = prepareExport(ctx, plans, opt)
		if err != nil {
			return nil, nil, err
		}
		trace = &installation.trace
	}
	generated, err = prepareGeneratedInputs(ctx, opt, work, plans, trace)
	if err != nil {
		return nil, nil, err
	}
	// 命名模块的 IDE 条目依赖扫描和模块产物。普通同步可以提前返回，含模块时要先准备模块图。
	// MSVC 与宿主 GNU 工具链不走此处的模块预准备流程。
	// IDE entries for named modules depend on scan and module artifacts; module builds must prepare the module graph before syncing.
	// MSVC and host GNU toolchains skip this module pre-preparation path.
	moduleBuild := moduleBuildCandidate(plans)
	if opt.Tools.CL() || opt.Tools.HostGNU() {
		moduleBuild = false
	}
	if opt.SyncOnly && !moduleBuild {
		return nil, closeBuild, syncIDE(ctx, opt, work, plans, generated)
	}
	scratch := newNativeStage(work)
	defer func() { resultErr = errors.Join(resultErr, scratch.close()) }()
	stagedProducts := filepath.Join(scratch.path, "p")
	cache, err := actioncache.OpenSession(ctx, opt.CacheDir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	env, err := cleanEnvironment(opt)
	if err != nil {
		return nil, nil, err
	}
	b := executor{opt: opt, stage: scratch.path, env: env, snapshot: actioncache.SearchSnapshotFor(ctx),
		scratch: scratch, cache: cache, outputs: new(sync.Map)}
	if installation != nil {
		b.export = &installation.trace
	}
	moduleHits := true
	if moduleBuild {
		moduleHits, err = b.prepareModules(ctx, plans)
		if err != nil {
			return nil, nil, err
		}
		b.modulesPrepared = true
	}
	if opt.SyncOnly {
		if err := verifyModuleInputs(plans); err != nil {
			return nil, nil, err
		}
		return nil, closeBuild, syncIDE(ctx, opt, work, plans, generated)
	}
	buildPlans := plans
	if opt.DependenciesOnly && opt.AutoIDE {
		// IDE 仍需要根目标的命令。只复制执行用的单元列表并去掉根目标，保持原计划完整。
		// IDEs still need root compile commands; clone only the execution unit list without the root so the original plan stays intact.
		buildPlans = make([]*plan, len(plans))
		for i, p := range plans {
			dependencies := *p
			dependencies.units = slices.DeleteFunc(slices.Clone(p.units), func(u *unit) bool {
				return u == p.root
			})
			buildPlans[i] = &dependencies
		}
	}
	outputs, allHits, err := b.executePlans(ctx, buildPlans, stagedProducts)
	if err != nil {
		return nil, nil, err
	}
	allHits = allHits && moduleHits
	// 下游运行期间模块、预编译头目录或生成文件可能变化，发布视图前统一复查这些输入。
	// Reverify module inputs, prebuilt include dirs, and generated files before publishing in case they changed during execution.
	if err := verifyModuleInputs(plans); err != nil {
		return nil, nil, err
	}
	for _, plan := range plans {
		for _, unit := range plan.units {
			if unit.prebuilt != nil {
				if err := unit.prebuilt.verifyIncludes(ctx); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	if err := generated.verify(ctx); err != nil {
		return nil, nil, err
	}
	if installation != nil {
		outputs, err = installation.finish(ctx, stagedProducts, plans, outputs)
		if err != nil {
			return nil, nil, err
		}
		if opt.SBOM {
			installation.inventory = inventoryForBuild(opt, graphs, plans)
		}
	}
	// 导出模式下由安装视图统一持有 SBOM 清单，避免在单个 Product 上重复构建。
	// In export mode the install view owns the SBOM inventory to avoid duplicating it on individual Products.
	for i, p := range plans {
		if !opt.DependenciesOnly {
			product := Product{CRT: p.profile.CRT, Name: p.root.name, Kind: p.root.kind, Path: p.root.output, LicenseFiles: p.licenseFiles,
				Package: p.root.pkg, Directory: p.root.dir, Profile: opt.Profile}
			if opt.SBOM && !opt.Export {
				product.SBOM = inventoryForBuild(opt, graphs[i:i+1], plans[i:i+1])
			}
			if p.runtimeFile != "" {
				product.RuntimeFiles = append(product.RuntimeFiles, p.runtimeFile)
			}
			for _, u := range p.units {
				for _, asset := range u.assets {
					product.Assets = append(product.Assets, BundleAsset{Directory: u.dir, Asset: asset})
				}
				if u != p.root && u.kind == "sharedlib" {
					product.RuntimeFiles = append(product.RuntimeFiles, u.output)
				}
				product.RuntimeFiles = append(product.RuntimeFiles, u.runtimeFiles...)
			}
			product.RuntimeFiles = unique(product.RuntimeFiles)
			products = append(products, product)
		}
	}
	var view string
	// WASI 非导出完整构建会在产物暂存区补充应用描述与预验证元数据。
	// Non-export full WASI builds stage application descriptors and prevalidation metadata alongside outputs.
	if model.IsWASI(opt.Target) && !opt.DependenciesOnly && !opt.Export {
		outputs, err = stageApplications(ctx, stagedProducts, outputs, plans, opt)
		if err != nil {
			return nil, nil, err
		}
	}
	var activateView func() error
	files := make([]productFile, len(outputs))
	for i, output := range outputs {
		files[i] = output.productFile
	}
	// 完整命中动作缓存只说明产物可复用。当前视图还要匹配本次文件清单，才能跳过重新安装。
	// Full cache hits alone only prove artifacts are reusable; the current view must also match this file manifest to skip republishing.
	generation := viewDigest(files)
	if allHits {
		view, viewRelease, err = reuseCurrentView(ctx, state, opt.Target, opt.Profile, generation, files)
		if err != nil {
			return nil, nil, err
		}
	}
	if view == "" {
		if err := scratch.prepare(); err != nil {
			return nil, nil, err
		}
		if err := stageProducts(ctx, stagedProducts, outputs); err != nil {
			return nil, nil, err
		}
		// 在切换可见视图之前再次确认生成输入，并结束临时输出的生命周期。
		// IDE 同步或外层事务需要协调切换时，只保存激活函数。
		// Reverify generated inputs and close scratch state before switching the visible view; save the activate callback when IDE sync or outer transactions coordinate publication.
		finishStage := func() error { return errors.Join(generated.verify(ctx), scratch.close()) }
		var deferView func(func() error)
		if opt.DeferView != nil || opt.AutoIDE {
			deferView = func(activate func() error) { activateView = activate }
		}
		view, viewRelease, err = publish(ctx, stagedProducts, state, opt.Target, opt.Profile, generation, files, finishStage, deferView)
		if err != nil {
			return nil, nil, err
		}
	}
	if opt.AutoIDE && !opt.SyncOnly {
		if err := syncIDEAnd(ctx, opt, work, plans, generated, activateView); err != nil {
			return nil, nil, err
		}
	} else if opt.DeferView != nil && activateView != nil {
		opt.DeferView(activateView)
	}
	if installation != nil {
		install = &exportView{root: view, snapshot: installation, verified: files}
		// 仅导出依赖（ExportExcludeRoot 或空库导出）时仍返回一个占位 Product，使调用方能取得 install 视图。
		// Return a placeholder Product for deps-only or empty library exports so callers can still access the install view.
		if len(products) == 0 {
			products = append(products, Product{})
		}
	}
	// 执行计划中的路径仍指向暂存区。交付前要将主产物和运行时文件一起映射到选定的视图。
	// Plan paths still point at the staging dir; rewrite product and runtime file paths into the selected view before returning.
	for i := range products {
		p := &products[i]
		p.install = install
		if p.Path != "" {
			p.Path = filepath.Join(view, strings.TrimPrefix(p.Path, stagedProducts+string(filepath.Separator)))
		}
		for j, file := range p.RuntimeFiles {
			p.RuntimeFiles[j] = filepath.Join(view, strings.TrimPrefix(file, stagedProducts+string(filepath.Separator)))
		}
	}
	return products, closeBuild, nil
}

// CheckInputs 在调用生成器、编译器或链接器前检查构建图、二进制要求、系统库与原生工具授权。
// 此入口不发布构建视图。
// CheckInputs validates build graphs, binary requirements, system libraries, and native tool authorization before running generators, compilers, or linkers.
// It does not publish a build view.
func CheckInputs(ctx context.Context, graphs []model.Graph, opt Options) error {
	if opt.Tools == nil || opt.Target != opt.Tools.Target {
		return fmt.Errorf("TARGET_RESOURCE_MISSING: no toolchain for %s", opt.Target)
	}
	opt.Tools = opt.Tools.WithCompilerDefaults()
	plans, err := preparePlans(ctx, graphs, opt)
	if err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range p.units {
			if _, _, err := systemLibraries(opt.Tools, u.systemLibraries); err != nil {
				return err
			}
			for _, gen := range u.generators {
				if gen.Kind == "tool" && !opt.AllowNativeTools {
					return fmt.Errorf("CONFIG_INVALID: %s requires --allow-native-tools", u.key)
				}
			}
		}
	}
	return nil
}

// preparePlans 为每个根目标选择生效配置和运行库，随后核对已安装 SDK 的兼容要求，
// 防止执行阶段才发现工具链、平台或运行库不匹配。
// preparePlans resolves effective profiles and runtimes for each root target, then validates prebuilt SDK compatibility
// before execution begins.
func preparePlans(ctx context.Context, graphs []model.Graph, opt Options) ([]*plan, error) {
	var workspaceProfiles map[string]model.Profile
	// 工作区清单不存在时沿用各包自身的配置声明，其他读取错误必须立即失败。
	// When no workspace manifest exists, fall back to per-package profiles; fail immediately on any other load error.
	workspace, err := model.LoadManifest(opt.Root)
	if err == nil {
		workspaceProfiles = workspace.Profiles
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	plans := make([]*plan, 0, len(graphs))
	for _, graph := range graphs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if graph.Target != "" && graph.Target != opt.Target {
			return nil, fmt.Errorf("build graph for %s cannot be built with %s", graph.Target, opt.Target)
		}
		root := graph.Nodes[graph.Root]
		if root == nil || root.Manifest == nil {
			return nil, fmt.Errorf("missing build root %q", graph.Root)
		}
		if graph.Host == "" {
			graph.Host = toolchain.HostTarget()
		}
		profile, err := model.EffectiveWorkspaceProfile(opt.Profile, workspaceProfiles, root.Manifest.Profiles)
		if err != nil {
			return nil, err
		}
		dependenciesOnly := opt.DependenciesOnly && !opt.AutoIDE
		if opt.ExportAllowEmpty && !dependenciesOnly {
			// 环境允许导出工程自己的库目标。根程序和测试仍由外部构建负责，只准备它们依赖的库。
			// Allow exporting the project's own library targets; executables and tests remain built externally, so prepare only their library dependencies.
			dependenciesOnly = !slices.ContainsFunc(root.Manifest.Targets, func(target model.Target) bool {
				return target.Name == graph.TargetName && library(target.Kind)
			})
		}
		p, err := planGraph(graph, opt.Target, profile, dependenciesOnly)
		if err != nil {
			return nil, err
		}
		if err := selectRuntime(opt.Tools, p); err != nil {
			return nil, err
		}
		if err := validatePrebuiltPlan(ctx, opt.Tools, p); err != nil {
			return nil, err
		}
		plans = append(plans, p)
	}
	return plans, nil
}

// stem 将目标名与单元键摘要组合成可辨识的文件名前缀，区分不同包中的同名目标。
// stem combines the target name with a unit key digest prefix to disambiguate same-named targets across packages.
func stem(u *unit) string {
	return u.name + "-" + digest(u.key)[:12]
}

// storageStem 使用固定长度的摘要作为工作目录名，控制深层依赖路径的长度。
// storageStem returns a fixed-length digest used as a working directory name to bound deep dependency path lengths.
func storageStem(u *unit) string {
	return digest(u.key)[:16]
}

// digest 计算完整小写 SHA-256 文本。需要短目录名的调用方自行截取前缀。
// digest computes the full lowercase hex SHA-256 string; callers wanting short names slice a prefix.
func digest(input string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}
