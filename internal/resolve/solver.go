// solver.go 驱动依赖图求解主循环，衔接 PubGrub 约束传播、候选加载、平台与目标校验、
// 注册表快照复用以及工作区覆盖规则。
// solver.go drives the main dependency-graph resolution loop, bridging PubGrub propagation,
// candidate loading, platform/target validation, registry snapshot reuse, and workspace overrides.

package resolve

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
	"github.com/Masterminds/semver/v3"
)

// packageKey 按用途和名称划分求解变量。主机工具与目标库即使同名，也能分别选择版本。
// packageKey partitions solver variables by purpose and name so host tools and target libraries
// sharing the same name can resolve to independent versions.
type packageKey struct {
	// context 取 "target" 或 "host"。
	// context is either "target" or "host".
	context string
	// name 通常为包名；仅含可执行程序的根包会改用 local.id，避免与同名外部库冲突。
	// name is normally the package name; executable-only roots use local.id to avoid colliding with external libraries.
	name string
}

// choice 表示一个候选。rank 是当前变量候选表中的编号（从 1 开始，0 保留给缺席状态），
// id 标识具体来源和版本。注册表候选可先只有索引记录，选中前再加载配方。
// choice represents a candidate version. rank is its 1-based index in the variable's catalog
// (0 is reserved for package absence), and id uniquely identifies source and version. Registry
// candidates may start with index metadata only and load their recipe lazily before selection.
type choice struct {
	// rank 是候选编号（从 1 开始），id 是规范化的来源与版本标识。
	// rank is the 1-based candidate index; id is the canonical source-and-version identifier.
	rank    int
	id      string
	source  string
	version string
	// 以下四类来源字段按候选种类互斥使用：本地包、直连归档、注册表快照和已安装 SDK 前缀。
	// The following source fields are mutually exclusive by candidate kind: local package, direct
	// archive, registry snapshot, and installed SDK prefix.
	local         *localPackage
	direct        *registry.DirectPackage
	snapshot      *registry.Snapshot
	versionRecord registry.Version
	recipe        *registry.Recipe
	prefix        *model.PrebuiltPackage
	manifest      *model.Manifest
}

// nodeID 为主机侧的节点增加前缀，防止转换为构建图时与同一来源的目标节点相互覆盖。
// nodeID prefixes host-context nodes with "host:" so converting to a build graph never collides
// with target-context nodes from the same source.
func (c *choice) nodeID(key packageKey) string {
	if key.context == "host" {
		return "host:" + c.id
	}
	return c.id
}

// requirement 记录从父包到子包的一次请求。original 用于解释原始约束，
// version 保存覆盖后实际参与筛选的约束。
// 依赖路径和特性来源还会用于构造冲突说明。
// requirement records a single dependency request from parent to child. original preserves the
// declared constraint for diagnostics, version holds the effective constraint after overrides,
// and path/feature fields support conflict explanations.
type requirement struct {
	parent packageKey
	child  packageKey
	// alias 是父清单声明该依赖时使用的名称。
	// alias is the dependency name declared in the parent manifest.
	alias      string
	source     string
	original   string
	version    string
	features   []string
	components []string
	public     bool
	dev        bool
	buildOnly  bool
	override   string
	path       string
	// featureDependent 为 true 表示回退可能仅因特性或组件变化隐藏该边，规则不能按静态父版本复用。
	// featureDependent is true when backtracking may hide this edge due to feature/component changes,
	// preventing the clause from being cached as a static parent-version rule.
	featureDependent bool
}

// pairing 关联同一父包启用的主机工具与目标库，使求解器能一起约束两端版本。
// pairing links a host tool and target library enabled by the same parent so the solver can
// constrain both sides together.
type pairing struct {
	parent       packageKey
	host, target packageKey
	path         string
}

// solutionState 是从当前候选组合推导出的图。requirements 按子包聚合请求以计算特性并集，
// edges 按父包记录出边，用于生成最终的依赖关系。
// solutionState is the dependency graph derived from the current selections. requirements groups
// incoming requests per child to union features, while edges records outgoing edges per parent.
type solutionState struct {
	root         packageKey
	requirements map[packageKey][]requirement
	edges        map[packageKey][]requirement
	// features 记录各节点展开后（已移除 default 入口）的启用特性列表。
	// features stores each node's expanded active features (with the "default" entry removed).
	features map[packageKey][]string
	// targets 记录各节点当前实际可达的包内目标名集合。
	// targets tracks the set of reachable target names inside each node.
	targets map[packageKey]map[string]bool
	// artifacts 在 validateGraph 阶段填入纯预编译包的唯一选中变体。
	// artifacts is populated during validateGraph with the unique selected variant of each prebuilt package.
	artifacts map[packageKey]*model.PrebuiltArtifact
	// prebuilt 在 preparePrebuilt 阶段填入已物化的 SDK 包对象。
	// prebuilt is populated during preparePrebuilt with materialized SDK package descriptors.
	prebuilt map[packageKey]*model.PrebuiltPackage
	// paths 保存从根到各节点的最短可读路径，用于诊断。
	// paths stores the shortest human-readable path from root to each node for diagnostics.
	paths map[packageKey]string
	pairs []pairing
}

// solver 负责一个求解任务。多个任务可共用已核验的来源数据，
// 但候选编号和推导规则属于本次求解。
// pinned 强制重放，preferred 只影响可行候选的选择顺序。
// solver executes a single resolution job. Multiple jobs may share verified source caches, while
// candidate ranks and learned rules belong to this run. pinned enforces exact replay, whereas
// preferred only biases candidate selection order.
type solver struct {
	workspace *workspace
	store     *registry.Store
	job       job
	// snapshots、recipes、directs 由同一轮 resolveJobs 跨任务共享。
	// snapshots, recipes, and directs are shared across jobs within the same resolveJobs pass.
	snapshots map[string]*registry.Snapshot
	recipes   map[string]*registry.Recipe
	directs   map[string]*registry.DirectPackage
	// directRequests、constraints、versions、catalogs、staticRules 仅属于当前 solve 调用。
	// directRequests, constraints, versions, catalogs, and staticRules are scoped to one solve call.
	directRequests map[string]registry.DirectRequest
	constraints    map[string]*semver.Constraints
	versions       map[string]*semver.Version
	// pinned 在锁定重放时非 nil，强制只接受锁内快照和候选；previous 同时用于普通刷新时的不可变性核验。
	// pinned is non-nil during locked replay to restrict snapshots/candidates to the lockfile;
	// previous is also used on normal refreshes to enforce immutability invariants.
	pinned          *lockFile
	previous        *lockFile
	preferred       map[packageKey]string
	upgradePackages map[string]bool
	catalogs        map[packageKey]*candidateCatalog
	staticRules     map[dependencyRule]bool
	defaultRegistry string
	metrics         solveMetrics
}

// unavailableMetadata 标记无法取得求解所需元数据的错误。
// 缺少可信输入时不能推断某个版本不可用后继续试选。
// unavailableMetadata marks errors where required resolution metadata cannot be obtained; the
// solver must abort instead of treating missing trusted input as an unusable version.
type unavailableMetadata struct{ error }

// Unwrap 使调用方仍能识别原始的注册表或锁文件错误。
// Unwrap exposes the underlying registry or lockfile error for errors.Is/errors.As checks.
func (e unavailableMetadata) Unwrap() error { return e.error }

// graphConflict 标记由当前候选组合引起的失败，保留出错的包，供冲突学习确定应排除的选择。
// graphConflict marks a failure caused by the current candidate combination and identifies the
// offending package so conflict learning can exclude the right choices.
type graphConflict struct {
	key packageKey
	err error
}

// Error 沿用引起冲突的原始诊断，避免重复添加包路径。
// Error returns the original conflict diagnostic directly to avoid duplicating package paths.
func (e graphConflict) Error() string { return e.err.Error() }

// solve 以固定根包为起点初始化一次求解，缓存本次使用的版本、约束和候选编号。
// 发生错误时补充求解域和主机、目标信息。
// solve initializes a single solve run anchored at the root package with fresh per-run caches
// for versions, constraints, and candidate catalogs. Errors are annotated with domain, host, and target.
func (s *solver) solve() (map[packageKey]*choice, *solutionState, error) {
	root := packageKey{"target", s.job.root.manifest.Package.Name}
	// 仅提供可执行程序的工程无法充当库。给它独立的工作区标识，
	// 允许应用与外部依赖同名。能提供库的根包仍按名称和用途共享求解变量。
	// Executable-only projects cannot act as libraries, so they use local.id to allow sharing a
	// name with an external dependency; library-capable roots share variables by name and context.
	if !slices.ContainsFunc(s.job.root.manifest.Targets, func(t model.Target) bool {
		return model.LibraryTarget(t.Kind)
	}) {
		root.name = s.job.root.id
	}
	s.constraints = make(map[string]*semver.Constraints)
	s.versions = make(map[string]*semver.Version)
	s.catalogs = make(map[packageKey]*candidateCatalog)
	s.directRequests = make(map[string]registry.DirectRequest)
	s.staticRules = make(map[dependencyRule]bool)
	initial := &choice{id: s.job.root.id, source: s.job.root.dir, version: s.job.root.manifest.Package.Version,
		local: s.job.root, manifest: s.job.root.manifest}
	s.catalog(root).add(initial.source, []*choice{initial})
	p := newPubgrub()
	p.assign(versionTerm{root, exactVersion(initial.rank), true}, nil, initial)
	nodes, state, err := s.solveGraph(p, root)
	s.metrics = p.metrics
	if err != nil {
		return nil, nil, fmt.Errorf("%s (host=%s target=%s): %w", s.job.domain, s.job.row.Host, s.job.row.Target, err)
	}
	return nodes, state, nil
}

// solveGraph 在约束传播、依赖图推导和候选选择之间循环。冲突可通过学习新约束回退，
// 只有冲突无法消解或基础元数据出错时才结束求解并报错。
// solveGraph iterates between unit propagation, dependency derivation, and candidate selection.
// Conflicts trigger clause learning and backjumping until a valid graph is found, a conflict
// becomes unsatisfiable, or metadata loading fails.
func (s *solver) solveGraph(p *pubgrub, root packageKey) (map[packageKey]*choice, *solutionState, error) {
	for {
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}

		// 选择改变后重新推导可见依赖。即使特性检查失败，也先把已发现的依赖规则交给求解器，
		// 让失败仅排除真正触发它的候选组合。
		// Re-derive visible dependencies after selection changes. Even on a feature error, register
		// discovered dependency clauses first so the learned conflict excludes only the culprit set.
		state, err := s.derive(p.selected, root)
		var branch graphConflict
		if err != nil && !errors.As(err, &branch) {
			return nil, nil, err
		}
		if err := s.addRequirements(p, state); err != nil {
			return nil, nil, err
		}
		if branch.err != nil {
			p.add(&incompatibility{terms: introduction(state, p.selected, branch.key, true), err: branch.err})
			continue
		}
		// 新规则可能把候选集合缩到单个版本或空集，做下一次决策前必须再次传播。
		// Newly added clauses may narrow domains to singletons or empty sets; propagate before deciding.
		if contradiction := p.propagate(); contradiction != nil {
			if failure := p.resolve(contradiction); failure != nil {
				return nil, nil, failure.diagnostic()
			}
			continue
		}
		keys := orderedPackages(state.requirements)
		key, candidate := s.nextChoice(p, keys)
		if candidate == nil {
			// 局部条件都满足后再检查整张图。无法缩小到单一原因时，
			// 只排除当前完整组合，其他版本组合仍可继续尝试。
			// After local constraints hold, validate the entire graph. If no narrower cause applies,
			// exclude only this exact combination so alternatives can still be explored.
			if err := s.validateGraph(p.selected, state); err != nil {
				var all []versionTerm
				for _, key := range orderedPackages(p.selected) {
					all = append(all, versionTerm{key, exactVersion(p.selected[key].rank), true})
				}
				p.add(&incompatibility{terms: all, err: err})
				continue
			}
			return p.selected, state, nil
		}
		if err := s.loadCandidate(candidate, state.paths[key]); err != nil {
			// 配方加载失败属于元数据不可用，直接中止求解。
			// Recipe loading failure means metadata is unavailable; abort resolution immediately.
			return nil, nil, err
		}
		host, target := s.platform(key)
		if !supported(candidate.manifest, host, target, s.job.row.Conditions) {
			// 仅排除当前不支持目标平台的这一候选编号，允许继续尝试同包的其他版本。
			// Exclude only this unsupported candidate rank so other versions of the package remain eligible.
			err := fmt.Errorf("TARGET_UNSUPPORTED: %s: %s has no supported library or host tool for %s", state.paths[key], candidate.id, target)
			p.add(&incompatibility{terms: []versionTerm{{key, exactVersion(candidate.rank), true}}, err: err})
			continue
		}
		p.decide(key, candidate)
		// 定向升级时保持单步决策，避免批量选定本地包掩盖升级优先顺序。
		// Keep single-step decisions during targeted upgrades so batching locals does not mask priority.
		if candidate.local != nil && len(s.upgradePackages) == 0 {
			s.decideForcedLocals(p, keys)
		}
	}
}

// decideForcedLocals 批量选择传播后只剩一个候选的本地依赖，下一轮可一次推导它们的出边。
// 每次选择仍分别记入决策记录，便于回退。这里不提前下载配方，也不猜测其他来源。
// decideForcedLocals batch-selects local dependencies narrowed to a single candidate rank so
// their outgoing edges can be derived together on the next iteration. Each choice is still
// recorded individually for backjumping without fetching recipes or guessing other sources.
func (s *solver) decideForcedLocals(p *pubgrub, keys []packageKey) {
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		// 仅处理已收缩为单个非零编号的候选（排除编号 0 缺席状态）。
		// Handle only domains narrowed to a single non-zero rank (excluding absence rank 0).
		if len(domain) != 1 || domain[0].lo < 1 || domain[0].hi != domain[0].lo+1 {
			continue
		}
		choices := s.catalog(key).choices
		if domain[0].lo > len(choices) {
			continue
		}
		// 编号从 1 开始，回查候选切片需减 1。
		// Candidate ranks are 1-based, so subtract 1 to index into choices.
		candidate := choices[domain[0].lo-1]
		if candidate.local == nil || candidate.snapshot != nil || candidate.direct != nil || candidate.manifest == nil {
			continue
		}
		host, target := s.platform(key)
		if supported(candidate.manifest, host, target, s.job.row.Conditions) {
			p.decide(key, candidate)
		}
	}
}

// nextChoice 首先处理定向升级的包，其余优先选可行候选最少的包，让潜在冲突尽早暴露。
// 同一包内部的候选优先级由 betterChoice 决定。
// nextChoice prioritizes targeted upgrade packages first, then applies the minimum remaining
// values (MRV) heuristic to surface conflicts early. Candidate order within a package uses betterChoice.
func (s *solver) nextChoice(p *pubgrub, keys []packageKey) (packageKey, *choice) {
	var next packageKey
	var preferred *choice
	least := 0
	for _, key := range keys {
		if p.selected[key] != nil {
			continue
		}
		domain := p.remaining(key)
		var best *choice
		count := 0
		for _, candidate := range s.catalog(key).choices {
			if !domain.contains(candidate.rank) {
				continue
			}
			count++
			if best == nil || s.betterChoice(key, candidate, best) {
				best = candidate
			}
		}
		if best != nil && s.upgradePackages[key.name] {
			return key, best
		}
		// 其余包采用最少剩余候选（MRV）启发式，优先决定约束最紧的变量。
		// Choose the most tightly constrained remaining variable using the MRV heuristic.
		if best != nil && (preferred == nil || count < least) {
			next, preferred, least = key, best, count
		}
	}
	return next, preferred
}

// validateGraph 在特性集合稳定后逐条核验请求的组件，为纯预编译包固定唯一变体，
// 最后检查依赖环。
// validateGraph verifies requested components once features stabilize, pins a unique artifact
// variant for prebuilt packages, and finally checks for dependency cycles.
func (s *solver) validateGraph(selected map[packageKey]*choice, state *solutionState) error {
	for _, key := range orderedPackages(state.requirements) {
		if key == state.root {
			continue
		}
		chosen := selected[key]
		if chosen == nil {
			return conflict(key, state.requirements[key])
		}
		host, target := s.platform(key)
		if err := checkDependencyTargets(chosen, state.requirements[key], key.context, target, func(t model.Target) bool {
			return model.MatchesFeatureConditions(t.When, host, target, s.job.row.Conditions, state.features[key])
		}); err != nil {
			return err
		}
		if chosen.manifest.Build.Driver == "prebuilt" {
			artifact, err := chosen.manifest.SelectPrebuiltArtifact(host, target, s.job.row.Conditions, state.features[key])
			if err != nil {
				return fmt.Errorf("%s: %w", state.paths[key], err)
			}
			if state.artifacts == nil {
				state.artifacts = make(map[packageKey]*model.PrebuiltArtifact)
			}
			state.artifacts[key] = artifact
		}
	}
	return checkCycles(state)
}

// platform 将主机工具的产物平台也设为主机，
// 避免交叉编译时按目标平台筛掉需要在本机运行的工具。
// platform sets the target platform equal to host for host-context tools so cross-compilation
// never filters out tools that execute on the build host.
func (s *solver) platform(key packageKey) (host, target string) {
	if key.context == "host" {
		return s.job.row.Host, s.job.row.Host
	}
	return s.job.row.Host, s.job.row.Target
}

// snapshot 在同一轮求解中复用注册表快照。锁定的稀疏来源按锁内版本及证明重建，
// 其他锁定来源按摘要打开，普通刷新才读取当前快照。
// snapshot caches and reuses registry snapshots within a resolution pass. Locked sparse sources
// are rebuilt from pinned versions and proofs, other locked sources open by digest, and normal
// refreshes read the current snapshot.
func (s *solver) snapshot(name string) (*registry.Snapshot, error) {
	if snapshot := s.snapshots[name]; snapshot != nil {
		return snapshot, nil
	}
	var snapshot *registry.Snapshot
	var err error
	if s.pinned != nil {
		pin := s.pinned.snapshot(name)
		if pin == nil {
			return nil, fmt.Errorf("LOCK_INVALID: missing registry snapshot for %q", name)
		}
		if pin.Kind == registry.SparseKind {
			// 稀疏快照不包含完整索引，仅收集锁中属于该注册表的包及其证明来重建视图。
			// Sparse snapshots omit the full index; reconstruct the view from locked records and proofs.
			var versions []registry.Version
			for _, record := range s.pinned.Packages {
				if !strings.HasPrefix(record.ID, name+"/") {
					continue
				}
				version, err := record.version(name)
				if err != nil {
					return nil, err
				}
				versions = append(versions, version)
			}
			snapshot, err = s.store.LockedSparseSnapshotWithProofs(*pin, versions)
		} else {
			snapshot, err = s.store.Snapshot(name, pin.SHA256)
		}
	} else {
		snapshot, err = s.store.Snapshot(name, "")
	}
	if err != nil {
		return nil, err
	}
	// 旧锁记录了签名来源时，刷新也不能悄悄退回未签名的元数据。
	// Prevent refreshes from silently downgrading a previously signed registry to unsigned metadata.
	if s.previous != nil {
		if prior := s.previous.snapshot(name); prior != nil && prior.Signed && !snapshot.Signed {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %q previously used signed metadata and now presents an unsigned snapshot", name)
		}
	}
	s.snapshots[name] = snapshot
	return snapshot, nil
}

// parsedVersion 缓存严格语义版本的解析结果，包括无法解析时的 nil，避免重复检查同一候选。
// parsedVersion caches strict SemVer parsing results—including nil for invalid strings—to avoid
// reparsing the same candidate version.
func (s *solver) parsedVersion(version string) *semver.Version {
	v, found := s.versions[version]
	if !found {
		v, _ = semver.StrictNewVersion(version)
		s.versions[version] = v
	}
	return v
}

// versionAllowed 只在候选版本和请求约束都能解析且满足约束时接受该版本。
// versionAllowed accepts a candidate only when both the version and constraint parse cleanly and match.
func (s *solver) versionAllowed(version, req string) bool {
	v := s.parsedVersion(version)
	constraints, err := s.constraint(req)
	return v != nil && err == nil && constraints.Check(v)
}

// constraint 把缺省版本条件归一为通配约束，复用已解析的约束对象。
// constraint normalizes an empty version requirement to "*" and caches the parsed constraint object.
func (s *solver) constraint(req string) (*semver.Constraints, error) {
	if req == "" {
		req = "*"
	}
	if constraints := s.constraints[req]; constraints != nil {
		return constraints, nil
	}
	constraints, err := semver.NewConstraint(req)
	if err == nil {
		s.constraints[req] = constraints
	}
	return constraints, err
}

// requirement 从声明生成求解器使用的依赖边。先继承工作区声明，再应用根级覆盖，
// 路径始终相对于提供该来源的目录解释，并保留原请求用于诊断。
// requirement builds a solver dependency edge from a manifest declaration, applying workspace
// inheritance and root overrides while resolving relative paths against the declaring directory
// and retaining the original request for diagnostics.
func (s *solver) requirement(key packageKey, current *choice, alias string, dep model.Dependency, context string, features []string, path string) (requirement, error) {
	dir := current.dependencyDirectory()
	archiveRoot, archiveOwner := current.archiveProject()
	if archiveRoot != "" && dep.Workspace {
		return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: an authenticated archive dependency cannot inherit the consumer workspace configuration", path)
	}
	dep, dir = s.workspace.inherit(alias, dep, dir)
	input, dir, overridden := s.workspace.override(alias, dep, dir)
	source := input.Registry
	// 来源按互斥优先级解析：SDK 前缀 -> 直连归档 -> 本地路径 -> 锁定/默认注册表。
	// Resolve source in mutually exclusive priority order: SDK prefix -> direct archive -> local path -> locked/default registry.
	if input.Prefix != "" {
		if archiveRoot != "" || current.local == nil || dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: SDK prefixes must be declared by the consumer workspace", path)
		}
		location, err := cleanPath(dir, input.Prefix)
		if err != nil {
			return requirement{}, err
		}
		source = prefixSource + location
	} else if input.URL != "" {
		source = s.directSource(alias, input, dir)
	} else if input.Path != "" {
		if dir == "" {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: published recipe has workspace-relative path %q", path, input.Path)
		}
		var err error
		// 归档内部的路径依赖限制在所属源码树中。只有消费方显式覆盖了路径，
		// 才改用工作区的路径解析规则。
		// Path dependencies inside an archive stay confined to that source tree unless overridden by the consumer.
		if archiveRoot != "" && s.workspace.manifest.Overrides[alias].Path == "" {
			source, err = s.archivedPath(archiveRoot, archiveOwner, dir, input.Path)
		} else {
			source, err = cleanPath(dir, input.Path)
			if err == nil && s.workspace.locals[source] == nil {
				s.workspace.loadPath(dir, input.Path)
			}
		}
		if err != nil {
			return requirement{}, err
		}
	}
	if source == "" {
		var err error
		// 重放锁时从已选包标识还原注册表，不能让本机默认源改变旧锁的来源。
		// During locked replay, derive the registry from the locked package ID instead of the local default.
		if s.pinned != nil {
			id := s.preferred[packageKey{context, alias}]
			var found bool
			source, _, found = strings.Cut(id, "/")
			if !found || !model.ValidName(source) {
				return requirement{}, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no locked registry source for %q", path, alias)}
			}
		} else {
			if s.defaultRegistry == "" {
				s.defaultRegistry, err = s.store.DefaultSource()
			}
			source = s.defaultRegistry
		}
		if err != nil {
			return requirement{}, unavailableMetadata{fmt.Errorf("%s: %w", path, err)}
		}
	}
	if input.Version != "" {
		if _, err := s.constraint(input.Version); err != nil {
			return requirement{}, fmt.Errorf("MANIFEST_INVALID: %s: invalid version constraint %q: %w", path, input.Version, err)
		}
	}
	// 诊断中的直连来源用摘要代替地址，本地绝对路径尽量转换为工作区相对路径。
	// Use digests instead of URLs for direct sources and shorten local paths relative to workspace root in diagnostics.
	override := ""
	if overridden {
		location := source
		if input.URL != "" {
			location = directPrefix + input.SHA256
		} else if filepath.IsAbs(location) {
			location = relative(s.workspace.root, location)
		}
		override = "workspace.overrides." + alias + " -> " + location + "@" + versionDisplay(input.Version)
	}
	return requirement{
		parent: key, child: packageKey{context, alias}, alias: alias,
		source: source, original: versionDisplay(dep.Version), version: input.Version, public: dep.Public,
		features: unique(append(slices.Clone(dep.Features), features...)), components: dep.Components,
		override: override, path: path,
	}, nil
}

// versionDisplay 将省略的版本显示为通配符，使诊断文本与求解时的约束一致。
// versionDisplay renders an empty version constraint as "*" to match solver semantics in diagnostics.
func versionDisplay(version string) string {
	if version == "" {
		return "*"
	}
	return version
}

// packageID 把注册表、包名、上游版本和配方修订组合成可精确重放的包标识。
// packageID formats registry, name, version, and recipe revision into a replayable package ID.
func packageID(source string, version registry.Version) string {
	return fmt.Sprintf("%s/%s@%s#%d", source, version.Name, version.Version, version.Revision)
}

// conflict 按路径长度和字典序列出共同导致冲突的请求，保留特性要求及工作区覆盖记录。
// conflict formats conflicting requirements sorted by path depth and name, including requested
// features and workspace overrides.
func conflict(key packageKey, reqs []requirement) error {
	ordered := slices.Clone(reqs)
	slices.SortFunc(ordered, func(a, b requirement) int {
		if order := strings.Count(a.path, " -> ") - strings.Count(b.path, " -> "); order != 0 {
			return order
		}
		return strings.Compare(a.path, b.path)
	})
	var details []string
	for _, req := range ordered {
		item := fmt.Sprintf("%s requires %s", req.path, versionDisplay(req.version))
		if len(req.features) > 0 {
			item += " with features " + strings.Join(req.features, ", ")
		}
		if req.override != "" {
			item += " (" + req.override + ")"
		}
		details = append(details, item)
	}
	return fmt.Errorf("VERSION_CONFLICT: %s (%s): %s", key.name, key.context, strings.Join(details, "; "))
}

// orderedPackages 按上下文和名称固定遍历顺序，使相同输入的决策次序与诊断可复现。
// orderedPackages sorts map keys by context and name so decision order and diagnostics are deterministic.
func orderedPackages[V any](entries map[packageKey]V) []packageKey {
	keys := make([]packageKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b packageKey) int {
		if order := strings.Compare(a.context, b.context); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	return keys
}
