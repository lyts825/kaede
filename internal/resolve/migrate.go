// migrate.go 定义注册表迁移计划、摘要审阅与差异比对逻辑，确保换源操作可复核且不隐式升级版本。
// migrate.go defines registry migration planning, digest review, and diff comparison so registry switches are auditable without implicit version upgrades.

package resolve

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"kaede/internal/model"
)

// RegistryMigration 描述一次可复核的注册表迁移。计划绑定原始与拟提交的文件字节，
// 成员清单中的注释或锁文件中的证明改变也会影响确认摘要。
// RegistryMigration describes an auditable registry migration whose confirmation digest binds raw before/after file bytes,
// so even manifest comment edits or lock proof changes invalidate the plan digest.
type RegistryMigration struct {
	// Format 迁移报告格式版本号。 / Format version of the migration report schema.
	Format int `json:"format"`
	// From 迁出的源注册表名称。 / Name of the source registry being migrated away from.
	From string `json:"from"`
	// To 迁入的目标注册表名称。 / Name of the destination registry being migrated to.
	To string `json:"to"`
	// Files 参与迁移的清单与锁文件前后摘要列表。 / Before/after SHA-256 digests of affected manifests and lockfile.
	Files []MigrationFile `json:"files"`
	// Removed 从旧注册表移除的包记录。 / Package records removed from the source registry.
	Removed []MigrationPackage `json:"removed"`
	// Added 在目标注册表新增的包记录。 / Package records added from the destination registry.
	Added []MigrationPackage `json:"added"`
	// RemovedEdges 迁移前存在但迁移后不再适用或已变化的依赖边。 / Dependency edges removed or scope-changed by the migration.
	RemovedEdges []MigrationEdge `json:"removed_edges"`
	// AddedEdges 迁移后新增或适用范围变化的依赖边。 / Dependency edges added or scope-changed by the migration.
	AddedEdges []MigrationEdge `json:"added_edges"`
	// PlanSHA256 整个规范化迁移计划的确认摘要。 / Confirmation SHA-256 over the canonicalized migration plan.
	PlanSHA256 string `json:"plan_sha256"`
	// Applied 仅在传入确认摘要且工作区提交成功后置为 true。
	// Applied is true only when a matching confirmation digest was supplied and the workspace commit succeeded.
	Applied bool `json:"applied"`
}

// MigrationFile 保存一个工作区文件在迁移前后的摘要，用于识别预览到应用之间的变化。
// MigrationFile stores the before and after SHA-256 digests of one workspace file to detect drift between preview and apply.
type MigrationFile struct {
	// Path 工作区内的相对文件路径。 / Workspace-relative file path.
	Path string `json:"path"`
	// Before 迁移前原始文件字节的 SHA-256。 / SHA-256 of the raw file bytes before migration.
	Before string `json:"before_sha256"`
	// After 迁移后拟提交文件字节的 SHA-256。 / SHA-256 of the proposed file bytes after migration.
	After string `json:"after_sha256"`
}

// MigrationPackage 将包名和版本与归档、有效源码树、配方及证明关联，
// 便于检查换源后的内容差异。
// MigrationPackage associates package identity with archive, effective source tree, recipe, and proof digests
// to make content differences across registries easy to audit.
type MigrationPackage struct {
	// PackageSummary 解析后的包名、来源、版本与类型摘要。 / Parsed package name, source, version, and kind summary.
	PackageSummary
	// Archive 上游归档摘要（如有）。 / Upstream archive SHA-256, if present.
	Archive string `json:"archive_sha256,omitempty"`
	// Tree 原始展开源码树摘要（如有）。 / Original unpacked source tree SHA-256, if present.
	Tree string `json:"source_tree_sha256,omitempty"`
	// EffectiveTree 应用补丁或覆盖后的有效源码树摘要（如有）。 / Effective source tree SHA-256 after patches or overlays, if present.
	EffectiveTree string `json:"effective_tree_sha256,omitempty"`
	// Recipe 配方目录树摘要。 / Port recipe tree SHA-256.
	Recipe string `json:"port_tree_sha256"`
	// IndexProof 注册表索引证明摘要（如有）。 / Registry index proof SHA-256, if present.
	IndexProof string `json:"index_proof_sha256,omitempty"`
	// RecipeProof 配方证明摘要（如有）。 / Port recipe proof SHA-256, if present.
	RecipeProof string `json:"port_proof_sha256,omitempty"`
}

// MigrationEdge 汇总一条依赖边出现的求解域及平台组合，迁移时可据此追踪受影响的目标。
// MigrationEdge aggregates all solver domains and platform rows where a dependency edge appears so affected targets can be traced.
type MigrationEdge struct {
	// From 依赖方节点标识。 / Source node identifier of the edge.
	From string `json:"from"`
	// To 被依赖方节点标识。 / Target node identifier of the edge.
	To string `json:"to"`
	// Context 依赖上下文（例如 target 或 host）。 / Dependency context such as target or host.
	Context string `json:"context"`
	// Name 声明的依赖别名或包名。 / Declared dependency alias or package name.
	Name string `json:"name"`
	// Request 原始版本或来源请求表达式。 / Original version or source request expression.
	Request string `json:"request"`
	// Domains 该边命中的求解域与平台矩阵行描述列表。 / List of domain and host-to-target selector strings containing this edge.
	Domains []string `json:"domains"`
}

// migrationRequest 保存本次换源的两端和可选的确认摘要，预览与应用共用同一套计划计算逻辑。
// migrationRequest holds the source/destination registry names and optional confirmation digest shared by preview and apply paths.
type migrationRequest struct {
	from, to, apply string
	plan            RegistryMigration
}

// MigrateRegistry 预览或应用注册表迁移。apply 为空时只生成计划，
// 非空时须匹配本次重新计算的摘要，
// 换源过程不同时执行版本升级或锁重放。
// MigrateRegistry previews or applies a registry migration. When apply is empty it only computes the plan;
// when non-empty it must match the recomputed digest. Migration cannot be combined with upgrades or lock replay.
func MigrateRegistry(root string, opt Options, from, to, apply string) (RegistryMigration, error) {
	m := &migrationRequest{from: from, to: to, apply: apply}
	if !model.ValidName(from) || !model.ValidName(to) || from == to {
		return m.plan, fmt.Errorf("USAGE: choose two different registry names")
	}
	if apply != "" && !digestValid(apply) {
		return m.plan, fmt.Errorf("USAGE: --apply requires the SHA-256 from the migration preview")
	}
	if opt.Locked || opt.Frozen || opt.Upgrade || len(upgradeTargets(opt)) > 0 {
		return m.plan, fmt.Errorf("USAGE: registry migration must be separate from lock replay and upgrades")
	}
	_, err := run(root, opt, refreshProject, dependencyMutation{migration: m})
	m.plan.Applied = err == nil && apply != ""
	return m.plan, err
}

// migrationDigest 对文件原始字节或规范化的迁移计划计算可直接比较的 SHA-256。
// migrationDigest computes a hex-encoded SHA-256 over raw file bytes or canonicalized migration plan data.
func migrationDigest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// review 对比新旧锁的包和依赖边。拒绝修改无关对象、保留旧来源或同时更换上游版本，
// 最后把文件摘要及差异一同纳入用户确认的迁移计划。
// review compares packages and dependency edges between old and new locks, rejecting unrelated changes,
// leftover source-registry packages, or upstream version changes, then records file digests and diffs in the plan.
func (m *migrationRequest) review(edit *manifestEdit, before, after []byte, old, next *lockFile) error {
	plan := RegistryMigration{Format: 1, From: m.from, To: m.to}
	for _, change := range edit.all() {
		plan.Files = append(plan.Files, MigrationFile{change.path, migrationDigest(change.before), migrationDigest(change.after)})
	}
	plan.Files = append(plan.Files, MigrationFile{"kaede.lock", migrationDigest(before), migrationDigest(after)})
	remaining := map[string]packageLock{}
	for _, pkg := range next.Packages {
		// 新锁中不得残留任何来自旧注册表的包（例如本地包或目标配方仍反向依赖旧源）。
		// No package from the source registry may remain in the new lock (e.g. via a local package or destination recipe).
		if strings.HasPrefix(pkg.ID, m.from+"/") {
			return fmt.Errorf("SOURCE_CONFLICT: %s still required by a local package or destination recipe", pkg.ID)
		}
		remaining[pkg.ID] = pkg
	}
	// 逐包比对旧锁：未变 ID 的记录必须字节级等价；被移除包必须属于旧源，并记录须保留的上游版本集合。
	// Compare old lock packages one by one: unchanged IDs must remain canonically identical, while removed packages must belong to the source registry and record versions to preserve.
	versions := map[string]map[string]bool{}
	for _, pkg := range old.Packages {
		if same, ok := remaining[pkg.ID]; ok {
			if canonical(same) != canonical(pkg) {
				return fmt.Errorf("SOURCE_CONFLICT: migration would change unrelated object %s", pkg.ID)
			}
			delete(remaining, pkg.ID)
			continue
		}
		report := migrationPackage(pkg)
		if report.Source != m.from {
			return fmt.Errorf("SOURCE_CONFLICT: migration would also remove %s", pkg.ID)
		}
		if versions[report.Name] == nil {
			versions[report.Name] = map[string]bool{}
		}
		versions[report.Name][report.Version] = true
		plan.Removed = append(plan.Removed, report)
	}
	for _, id := range sortedKeys(remaining) {
		report := migrationPackage(remaining[id])
		if report.Source != m.to {
			return fmt.Errorf("SOURCE_CONFLICT: unrequested registry package %s", id)
		}
		if required := versions[report.Name]; required != nil && !required[report.Version] {
			return fmt.Errorf("VERSION_CONFLICT: %s would also change upstream version; upgrade separately", id)
		}
		plan.Added = append(plan.Added, report)
	}
	// 目标来源可能已被其他成员使用。要检查整个新锁，不能只在新增包中查找原版本。
	// The destination registry may already be used by other members, so check the entire new lock instead of only newly added packages.
	for _, pkg := range next.Packages {
		p := parseLockedPackageID(pkg.ID, pkg.Kind)
		if p.Source == m.to {
			delete(versions[p.Name], p.Version)
		}
	}
	for _, name := range sortedKeys(versions) {
		if len(versions[name]) != 0 {
			return fmt.Errorf("VERSION_CONFLICT: destination does not preserve %s %v", name, sortedKeys(versions[name]))
		}
	}
	left, right := migrationEdges(old), migrationEdges(next)
	plan.RemovedEdges = migrationDifference(left, right)
	plan.AddedEdges = migrationDifference(right, left)
	// 计算 PlanSHA256 时 PlanSHA256 为空且 Applied 为 false，确保预览与应用算出的摘要一致。
	// Compute PlanSHA256 while PlanSHA256 is empty and Applied is false so preview and apply produce identical digests.
	plan.PlanSHA256 = migrationDigest([]byte(canonical(plan)))
	if m.apply != "" && m.apply != plan.PlanSHA256 {
		return fmt.Errorf("WORKSPACE_CHANGED: migration plan no longer matches the reviewed digest; run kaede registry migrate again")
	}
	m.plan = plan
	return nil
}

// migrationPackage 为迁移审阅提取包身份和用于验证内容的摘要，不携带本机下载位置。
// migrationPackage extracts package identity and content verification digests for migration review without local filesystem paths.
func migrationPackage(p packageLock) MigrationPackage {
	return MigrationPackage{PackageSummary: parseLockedPackageID(p.ID, p.Kind), Archive: p.ArchiveSHA256, Tree: p.SourceTreeSHA256, EffectiveTree: p.EffectiveSourceTreeSHA256, Recipe: p.PortTreeSHA256, IndexProof: p.IndexProofSHA256, RecipeProof: p.PortProofSHA256}
}

// migrationEdges 按完整的锁定边归并各个求解域，保留主机、目标和选择摘要用于区分矩阵行。
// migrationEdges groups locked edges across solver domains, keeping host, target, and selector strings to distinguish matrix rows.
func migrationEdges(lock *lockFile) map[string]MigrationEdge {
	out := map[string]MigrationEdge{}
	for _, sol := range lock.Solutions {
		for _, e := range sol.Edges {
			k := canonical(e)
			value := out[k]
			if value.From == "" {
				value = MigrationEdge{From: e.From, To: e.To, Context: e.Context, Name: e.Name, Request: e.Request}
			}
			value.Domains = append(value.Domains, sol.Domain+" "+sol.Host+" -> "+sol.Target+" "+sol.Selector)
			out[k] = value
		}
	}
	return out
}

// migrationDifference 按稳定顺序找出仅在第一组中存在或适用范围已变的边，
// 交换参数可计算反向差异。
// migrationDifference returns, in stable key order, edges present only in the first map or whose domain scope changed;
// swapping arguments yields the reverse diff.
func migrationDifference(a, b map[string]MigrationEdge) []MigrationEdge {
	var changes []MigrationEdge
	for _, k := range sortedKeys(a) {
		if canonical(a[k]) != canonical(b[k]) {
			changes = append(changes, a[k])
		}
	}
	return changes
}
