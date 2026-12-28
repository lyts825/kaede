// catalog.go 实现仓库目录查询、稀疏摘要校验、版本排序及离线镜像全量一致性核验。
// catalog.go implements registry catalog queries, sparse summary validation, version sorting, and full offline mirror verification.

package registry

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"kaede/internal/model"
	"github.com/Masterminds/semver/v3"
)

// Catalog 按仓库汇总查询结果，只有分页搜索时才附带页码、覆盖情况和空结果原因。
// Catalog groups query results by registry and attaches pagination metadata only for paged searches.
type Catalog struct {
	Registries []CatalogRegistry `json:"registries"`       // 匹配的仓库及其版本列表 / Matching registries and their version lists
	Search     *SearchPage       `json:"search,omitempty"` // 分页搜索时附加的分页与统计元信息 / Optional pagination and coverage metadata for paged searches
}

// CatalogRegistry 保留仓库名、当前快照摘要和版本记录。
// 离线核验还会列出已经检查的历史索引摘要。
// CatalogRegistry records a registry name, current snapshot digest, and version list.
// Offline verification also lists the historical index digests that were checked.
type CatalogRegistry struct {
	Name      string           `json:"name"`                // 仓库逻辑名 / Logical registry name
	SHA256    string           `json:"sha256"`              // 当前快照或稀疏配置摘要 / Active snapshot or sparse config digest
	Kind      string           `json:"kind,omitempty"`      // 仓库格式类型，传统完整索引为空 / Registry format kind (empty for legacy full indexes)
	Versions  []CatalogVersion `json:"versions"`            // 已按包名升序、版本降序排序的修订集合 / Revisions sorted by package name ascending and version descending
	Snapshots []string         `json:"snapshots,omitempty"` // 离线镜像核验时遍历过的历史快照摘要列表 / Historical snapshot digests inspected during offline mirror verification
}

// CatalogVersion 把索引中的版本身份和供人浏览的配方摘要关联在一起。
// CatalogVersion pairs a version identity from the index with a browsable recipe summary.
type CatalogVersion struct {
	Version
	CatalogSummary
}

// CatalogSummary 提供搜索和展示需要的描述、许可、特性、目标条件与预编译信息，
// 不能替代完整配方。
// CatalogSummary supplies description, license, features, support conditions, and prebuilt metadata for search and display without replacing the full recipe.
type CatalogSummary struct {
	Description string              `json:"description,omitempty"` // 配方简介文本 / Short recipe description text
	License     string              `json:"license,omitempty"`     // SPDX 许可表达式；缺失时以 "file: <路径>" 回退 / SPDX license expression, falling back to "file: <path>" when absent
	Features    []string            `json:"features"`              // 按名称排序的可选特性名列表 / Sorted list of optional feature names
	Supports    []map[string]string `json:"supports"`              // 声明的支持平台/工具链条件集合 / Declared supported platform/toolchain condition maps
	Artifacts   []CatalogArtifact   `json:"artifacts,omitempty"`   // 预编译变体的轻量兼容性摘要 / Lightweight compatibility summaries of prebuilt variants
}

// CatalogArtifact 记录预编译变体的适用条件、ABI 和回执标识，
// 用于在读取完整产物前展示兼容性信息。
// CatalogArtifact records a prebuilt variant's selection condition, ABI, and receipt digest for displaying compatibility before fetching full artifacts.
type CatalogArtifact struct {
	When          map[string]string `json:"when"`                  // 选择该预编译变体的匹配条件 / Conditions selecting this prebuilt variant
	ABI           string            `json:"abi"`                   // 目标 ABI 契约标识 / Target ABI contract identifier
	CXXRuntime    string            `json:"cxx-runtime,omitempty"` // 可选的 C++ 运行库约束 / Optional C++ runtime constraint
	ReceiptSHA256 string            `json:"receipt-sha256"`        // 对应的构建回执摘要 / Corresponding build receipt SHA-256 digest
}

// summarizePort 从已加载配方整理目录摘要。特性按名称排序，
// 缺少许可证名称时保留许可证文件位置。
// summarizePort builds a catalog summary from a loaded recipe, sorting features by name and preserving license file location when no SPDX license name is set.
func summarizePort(port *model.Manifest) CatalogSummary {
	summary := CatalogSummary{
		Description: port.Port.Description,
		License:     port.Port.License,
		Features:    append([]string{}, slices.Sorted(maps.Keys(port.Features))...),
		Supports:    append([]map[string]string{}, port.Supports...),
	}
	if summary.License == "" && port.Port.LicenseFile != "" {
		summary.License = "file: " + port.Port.LicenseFile
	}
	for _, artifact := range port.Artifacts {
		summary.Artifacts = append(summary.Artifacts, CatalogArtifact{
			When: artifact.When, ABI: artifact.ABIContract.ABI, CXXRuntime: artifact.ABIContract.CXXRuntime,
			ReceiptSHA256: artifact.ReceiptSHA256,
		})
	}
	return summary
}

// summaryVersionKey 在单包索引内用版本号与修订号共同定位摘要，避免覆盖同一版本的不同配方。
// summaryVersionKey keys a summary within a single-package index by both version and revision so distinct revisions never collide.
func summaryVersionKey(version Version) string {
	return fmt.Sprintf("%s#%d", version.Version, version.Revision)
}

// validateCatalogSummaries 核实每份摘要指向已收录的版本，检查文本、特性和支持条件，
// 并复用预编译产物的 ABI 校验规则。
// validateCatalogSummaries verifies that every summary references a known version, checks text, features, and support conditions,
// and reuses prebuilt artifact ABI validation rules.
func validateCatalogSummaries(versions []Version, summaries map[string]CatalogSummary) error {
	if len(summaries) == 0 {
		return nil
	}
	known := make(map[string]bool, len(versions))
	for _, version := range versions {
		known[summaryVersionKey(version)] = true
	}
	for key, summary := range summaries {
		if !known[key] || strings.ContainsFunc(summary.Description, unicode.IsControl) ||
			strings.ContainsFunc(summary.License, unicode.IsControl) {
			return fmt.Errorf("invalid sparse catalog summary")
		}
		for _, feature := range summary.Features {
			if !model.ValidName(feature) {
				return fmt.Errorf("invalid feature in sparse catalog summary")
			}
		}
		for _, support := range summary.Supports {
			for name, value := range support {
				if !model.ValidName(name) || value == "" || strings.ContainsFunc(value, unicode.IsControl) {
					return fmt.Errorf("invalid support condition in sparse catalog summary")
				}
			}
		}
		for _, artifact := range summary.Artifacts {
			if err := model.ValidatePrebuiltArtifactDraft(&model.PrebuiltArtifact{
				When: artifact.When, ReceiptSHA256: artifact.ReceiptSHA256,
				ABIContract: model.PrebuiltABI{ABI: artifact.ABI, CXXRuntime: artifact.CXXRuntime},
			}); err != nil || !validDigest(artifact.ReceiptSHA256) {
				return fmt.Errorf("invalid artifact in sparse catalog summary")
			}
		}
	}
	return nil
}

// catalogSummary 在锁内取出指定修订的摘要，复制切片及其中的条件映射，
// 使结果可独立交给查询调用方。
// catalogSummary fetches the summary for a revision under lock and deep-clones slices and condition maps so callers may mutate results safely.
func (s *Snapshot) catalogSummary(version Version) CatalogSummary {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	summary := s.summaries[version.Name][summaryVersionKey(version)]
	summary.Features = slices.Clone(summary.Features)
	summary.Supports = slices.Clone(summary.Supports)
	for i, cond := range summary.Supports {
		summary.Supports[i] = maps.Clone(cond)
	}
	summary.Artifacts = slices.Clone(summary.Artifacts)
	for i := range summary.Artifacts {
		summary.Artifacts[i].When = maps.Clone(summary.Artifacts[i].When)
	}
	return summary
}

// VerifyMirror 在空白临时缓存中核实显式提供的镜像，
// 避免现有缓存补齐镜像缺失的对象或掩盖损坏。
// VerifyMirror validates an explicit mirror using a fresh temporary cache so existing cached objects cannot mask missing or corrupt mirror data.
func VerifyMirror(ctx context.Context, mirror string) (_ Catalog, err error) {
	return VerifyMirrorWithConfig(ctx, mirror, Config{})
}

// VerifyMirrorWithConfig 使用配置的信任根验证本地镜像，清除网络路由并保持离线。
// 核验结束后统一清理临时缓存。
// VerifyMirrorWithConfig verifies a local mirror against configured trust roots with network routes stripped to stay strictly offline.
// The temporary cache is cleaned up before returning.
func VerifyMirrorWithConfig(ctx context.Context, mirror string, config Config) (_ Catalog, err error) {
	stage, err := os.MkdirTemp("", "kaede-registry-verify-")
	if err != nil {
		return Catalog{}, err
	}
	defer func() { err = errors.Join(err, removeCacheTree(stage)) }()
	config.Registries = nil
	store, err := OpenWithConfig(ctx, stage, mirror, config, FetchPolicy{}, nil)
	if err != nil {
		return Catalog{}, err
	}
	result, err := store.catalog(ctx, "", "", true, false)
	if err == nil && len(result.Registries) == 0 {
		err = fmt.Errorf("OFFLINE_OBJECT_MISSING: no registry indexes in %s", mirror)
	}
	return result, err
}

// Catalog 加载当前索引及对应的已验证配方，按选择器筛选仓库或包名。
// Catalog loads active indexes and their verified recipes, filtering by optional registry or package selector.
func (s *Store) Catalog(ctx context.Context, selector string) (Catalog, error) {
	return s.catalog(ctx, selector, "", false, false)
}

// IndexCatalog 只从索引读取版本与可用摘要，以不区分大小写的包名片段筛选，无需获取配方。
// IndexCatalog reads only versions and available summaries from indexes, filtering by a case-insensitive package substring without fetching recipes.
func (s *Store) IndexCatalog(ctx context.Context, selector, query string) (Catalog, error) {
	return s.catalog(ctx, selector, strings.ToLower(query), false, true)
}

// catalogSources 根据查询范围选择来源。索引查询优先使用首选仓库，
// 全量查看显式镜像时只枚举本地实际提供的仓库。
// catalogSources selects registries to inspect: index-only queries favor the preferred registry,
// while full mirror listings enumerate only registries actually present locally.
func (s *Store) catalogSources(registryName string, indexOnly bool) ([]string, error) {
	var err error
	if indexOnly && registryName == "" {
		registryName, err = s.PreferredRegistry()
		if err != nil {
			return nil, err
		}
	}
	var names []string
	if indexOnly && registryName != "" {
		names = []string{registryName}
	} else if !indexOnly && registryName == "" && s.local != "" {
		local, err := s.localRegistryNames()
		if err != nil {
			return nil, err
		}
		names = slices.Sorted(maps.Keys(local))
	} else if names, err = s.Names(); err != nil {
		return nil, err
	}
	if indexOnly && len(names) == 0 {
		return nil, fmt.Errorf("REGISTRY_UNCONFIGURED: no registry available, set --registry-dir or configure a default registry")
	}
	return names, nil
}

// catalog 解析可带仓库限定的包名，逐仓库收集版本和摘要。
// 核验模式额外遍历历史记录并验证镜像内的源码及预编译对象。
// catalog parses an optionally registry-qualified package selector and collects versions and summaries per registry.
// Verification mode also traverses history snapshots and validates mirror source and prebuilt objects.
func (s *Store) catalog(ctx context.Context, selector, query string, verify, indexOnly bool) (Catalog, error) {
	// 解析可选的 "仓库/包" 限定符；不含斜杠时将整个选择器视作包名。
	// Parse an optional "registry/package" qualifier; without a slash treat the entire selector as a package name.
	registryName, packageName := "", selector
	if named, pkg, qualified := strings.Cut(selector, "/"); qualified {
		registryName, packageName = named, pkg
		if !isRegistryName(registryName) || !isRegistryName(packageName) {
			return Catalog{}, fmt.Errorf("USAGE: invalid registry package %q", selector)
		}
	} else if selector != "" && !isRegistryName(selector) {
		return Catalog{}, fmt.Errorf("USAGE: invalid registry package %q", selector)
	}
	names, err := s.catalogSources(registryName, indexOnly)
	if err != nil {
		return Catalog{}, err
	}
	report := Catalog{Registries: []CatalogRegistry{}}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		if registryName != "" && registryName != name {
			continue
		}
		snapshot, err := s.Snapshot(name, "")
		if err != nil {
			return Catalog{}, err
		}
		versions, err := snapshot.catalogVersions(ctx, packageName, query)
		if err != nil {
			return Catalog{}, err
		}
		result := CatalogRegistry{Name: name, SHA256: snapshot.SHA256, Kind: snapshot.Kind, Versions: []CatalogVersion{}}
		for _, version := range versions {
			if err := ctx.Err(); err != nil {
				return Catalog{}, err
			}
			var summary CatalogSummary
			if indexOnly {
				summary = snapshot.catalogSummary(version)
			} else {
				recipe, err := snapshot.Recipe(version)
				if err != nil {
					return Catalog{}, err
				}
				summary = summarizePort(recipe.Port)
			}
			result.Versions = append(result.Versions, CatalogVersion{Version: version, CatalogSummary: summary})
		}
		if verify {
			if result.Snapshots, err = s.verifyCatalogSnapshots(ctx, snapshot); err != nil {
				return Catalog{}, err
			}
		}
		// 全量列出时保留空仓库以暴露镜像结构；带筛选条件时仅返回有命中结果的仓库。
		// Keep empty registries on unfiltered listings to reveal mirror layout; omit them when filtering returns no hits.
		if selector == "" && query == "" || len(result.Versions) > 0 {
			report.Registries = append(report.Registries, result)
		}
	}
	return report, nil
}

// catalogVersions 指定包名时只查该包。枚举稀疏仓库时先按名称过滤再读取对应索引，
// 完整快照则直接过滤已有版本。
// catalogVersions queries only the named package when specified. For sparse registries it filters package names before fetching per-package indexes;
// full snapshots filter already-loaded versions directly.
func (s *Snapshot) catalogVersions(ctx context.Context, name, query string) ([]Version, error) {
	if name != "" {
		versions, err := s.PackageVersions(name)
		slices.SortFunc(versions, compareVersions)
		return versions, err
	}
	if s.sparse != nil {
		var versions []Version
		// 稀疏仓库先在包名列表上做子串过滤，避免拉取与查询无关的单包索引文件。
		// Filter sparse package names by substring before fetching individual package index files unrelated to the query.
		for _, pkg := range s.sparse.Packages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !strings.Contains(strings.ToLower(pkg), query) {
				continue
			}
			loaded, err := s.PackageVersions(pkg)
			if err != nil {
				return nil, err
			}
			versions = append(versions, loaded...)
		}
		slices.SortFunc(versions, compareVersions)
		return versions, nil
	}
	versions := s.allVersions()
	return slices.DeleteFunc(versions, func(version Version) bool {
		return !strings.Contains(strings.ToLower(version.Name), query)
	}), nil
}

// allVersions 在版本锁内汇总已加载记录并稳定排序，不隐式请求尚未加载的稀疏包。
// allVersions collects and stably sorts already-loaded version records under lock without fetching unloaded sparse packages.
func (s *Snapshot) allVersions() []Version {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	var result []Version
	for _, versions := range s.versions {
		result = append(result, versions...)
	}
	slices.SortFunc(result, compareVersions)
	return result
}

// compareVersions 先按包名升序，再按语义版本降序。版本优先级相同时比较原始字符串，
// 完全相同则优先列出更新的修订。
// compareVersions sorts by package name ascending, then semver descending, breaking precedence ties by raw version string and higher revision first.
func compareVersions(a, b Version) int {
	if order := cmp.Compare(a.Name, b.Name); order != 0 {
		return order
	}
	// 两个版本号在索引或配方校验阶段都已通过严格语义版本检查。
	// Both version strings have already passed strict semantic-version validation during index or recipe checks.
	left, _ := semver.StrictNewVersion(a.Version)
	right, _ := semver.StrictNewVersion(b.Version)
	if order := right.Compare(left); order != 0 {
		return order
	}
	if order := cmp.Compare(a.Version, b.Version); order != 0 {
		return order
	}
	return cmp.Compare(b.Revision, a.Revision)
}

// verifyCatalogSnapshots 依次验证当前与历史快照。相同修订的撤回状态可以变化，
// 其他身份字段必须一致，同一内容只需核验一次。
// verifyCatalogSnapshots verifies the active snapshot and all historical snapshots.
// Only the yanked flag may change for the same revision across snapshots; all other identity fields must remain identical, and each revision is verified once.
func (s *Store) verifyCatalogSnapshots(ctx context.Context, current *Snapshot) ([]string, error) {
	known := make(map[string]Version)
	check := func(snapshot *Snapshot) error {
		for _, version := range snapshot.allVersions() {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := version.id(snapshot.Name)
			// 跨快照比较前清零 Yanked：只有撤回状态允许在历史与当前快照间变化，其余身份摘要必须不可变。
			// Clear Yanked before cross-snapshot comparison: only yank status may change across snapshots; all other identity digests are immutable.
			identity := version
			identity.Yanked = false
			if prior, exists := known[id]; exists {
				if prior != identity {
					return fmt.Errorf("ARTIFACT_UNTRUSTED: %s changes between registry snapshots", id)
				}
				continue
			}
			recipe, err := snapshot.Recipe(version)
			if err != nil {
				return err
			}
			if err := snapshot.verifyMirrorSource(ctx, recipe); err != nil {
				return err
			}
			if err := snapshot.verifyMirrorPrebuilt(ctx, recipe); err != nil {
				return err
			}
			known[id] = identity
		}
		return nil
	}
	if err := check(current); err != nil {
		return nil, err
	}
	histories, err := historyNames(s.local, current.Name)
	if err != nil {
		return nil, err
	}
	for _, digest := range histories {
		file := filepath.Join("registries", current.Name, "snapshots", digest+".json")
		data, err := readRegular(s.local, file)
		if err != nil {
			return nil, err
		}
		snapshot, err := s.parseSnapshot(current.Name, digest, data)
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: historical snapshot %s: %w", digest, err)
		}
		if err := check(snapshot); err != nil {
			return nil, err
		}
	}
	return histories, nil
}

// historyNames 逐级核实历史目录，缺失时视为空历史。
// 目录内只允许以有效摘要命名的常规 JSON 文件。
// historyNames verifies each directory level of the history folder, treating absence as empty history.
// Only regular JSON files named by valid digests are permitted inside.
func historyNames(local, name string) ([]string, error) {
	root, err := os.OpenRoot(local)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir := filepath.Join("registries", name, "snapshots")
	// 逐级 Lstat 确认路径上的每一段都是真实目录，防止通过符号链接枚举镜像外部文件。
	// Lstat each path segment to confirm it is a real directory so symlinks cannot enumerate files outside the mirror.
	for _, part := range []string{"registries", filepath.Join("registries", name), dir} {
		info, err := root.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid registry history directory %s", part)
		}
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(dir))
	if err != nil {
		return nil, err
	}
	var digests []string
	for _, entry := range entries {
		digest, valid := strings.CutSuffix(entry.Name(), ".json")
		if !valid || !validDigest(digest) || !entry.Type().IsRegular() {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid historical snapshot %q", entry.Name())
		}
		digests = append(digests, digest)
	}
	return digests, nil
}

// verifyMirrorSource 在临时目录重新展开镜像源码并核对基础树，
// 再用配方补丁和覆盖层重算结果摘要。纯预编译包没有此步骤。
// verifyMirrorSource re-materializes mirror source in a temporary directory, checks the base tree digest,
// and recomputes the patched tree digest with recipe patches and overlays. Pure prebuilt packages skip this step.
func (s *Snapshot) verifyMirrorSource(ctx context.Context, recipe *Recipe) (err error) {
	if recipe.Version.SourceKind == PrebuiltSourceKind {
		return nil
	}
	id := recipe.Version.id(s.Name)
	inputs, err := s.sourceInputs(recipe)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(s.store.cache, "verify-source-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, removeCacheTree(work)) }()
	if err := inputs.materialize(ctx, work, recipe.strip, recipe.includeFiles, recipe.Version.ArchiveSHA256, recipe.Version.SourceTreeSHA256); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	logical, err := loadSourceTreeRecord(work)
	if err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	patches, err := s.readPatches(recipe, "", nil)
	if err != nil {
		return err
	}
	recipeDir := filepath.Join(s.store.cache, "ports", recipe.Version.PortTreeSHA256)
	patched, err := computePatchedTree(filepath.Join(work, "tree"), logical, recipeDir, recipe.overlay, patches)
	if err != nil {
		return err
	}
	if patched != recipe.patchedTree {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s recipe patched tree SHA-256 mismatch: expected %s, got %s", id, recipe.patchedTree, patched)
	}
	return nil
}
