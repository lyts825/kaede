// 本文件实现仓库包目录的按包分页搜索与目标三元组覆盖过滤逻辑。
// This file implements package-level paginated catalog search and target-triple coverage filtering.

package registry

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// SearchPage 以包名为分页单位。同一仓库同一包下的所有匹配修订保留在同一页，
// Count 不按版本条数累加。
// SearchPage paginates by package name. All matching revisions of the same package
// in the same registry remain on the same page; Count does not accumulate per version.
type SearchPage struct {
	Page            int    `json:"page"`                       // 当前请求的页码（从 1 开始）。Requested page number (1-based).
	Limit           int    `json:"limit"`                      // 每页最多返回的包数量。Maximum number of packages returned per page.
	Target          string `json:"target,omitempty"`           // 可选的目标三元组过滤条件。Optional target-triple filter.
	Count           int    `json:"count"`                      // 当前页实际返回的包数（按包计数，不按修订累加）。Number of packages returned on the current page (counted by package, not revision).
	HasNext         bool   `json:"has_next"`                   // 是否还存在至少一个满足条件的后续包。Whether at least one more matching package exists after this page.
	Status          string `json:"status"`                     // 查询结果状态：ok、empty、no-match、page-empty、coverage-unknown 或 target-unsupported。Result status: ok, empty, no-match, page-empty, coverage-unknown, or target-unsupported.
	UnknownCoverage int    `json:"unknown_coverage,omitempty"` // 名称匹配但缺少目标覆盖声明、无法判定是否支持目标的包数。Number of name-matching packages lacking target coverage declarations so support cannot be determined.
}

// Search 只读取名称匹配的索引。未指定目标时可直接按已认证的名称列表跳过前页，
// 指定目标时须检查前页各包的摘要，但无需读取配方或源码。
// Search reads indices only for name-matching packages. When no target is specified,
// earlier pages can be skipped directly using the authenticated package name list;
// when a target is specified, summaries of packages on earlier pages must be inspected,
// without reading recipes or source archives.
func (s *Store) Search(ctx context.Context, source, query, target string, page, limit int) (Catalog, error) {
	if page < 1 || page > 1000000 || limit < 1 || limit > 1000 {
		return Catalog{}, fmt.Errorf("USAGE: --page must be 1..1000000 and --limit 1..1000")
	}
	if target != "" && !model.SupportedTarget(target) {
		return Catalog{}, fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	if source != "" && !isRegistryName(source) {
		return Catalog{}, fmt.Errorf("USAGE: invalid registry name %q", source)
	}
	names, err := s.catalogSources(source, true)
	if err != nil {
		return Catalog{}, err
	}
	state := &SearchPage{Page: page, Limit: limit, Target: target, Status: "ok"}
	result := Catalog{Registries: []CatalogRegistry{}, Search: state}
	skip := (page - 1) * limit
	query = strings.ToLower(query)
	matched, nonempty, skipped := false, false, false
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return Catalog{}, err
		}
		snap, err := s.Snapshot(name, "")
		if err != nil {
			return Catalog{}, err
		}
		var pkgs []string
		// 稀疏快照直接使用清单中的包名列表；传统快照仅在持锁时复制键集合，避免遍历期间长期占锁。
		// Sparse snapshots read the package list directly from the manifest; legacy snapshots copy
		// the map keys while holding the lock to avoid holding it during iteration.
		if snap.sparse != nil {
			pkgs = slices.Clone(snap.sparse.Packages)
			slices.Sort(pkgs)
		} else {
			snap.versionsMu.Lock()
			pkgs = slices.Sorted(maps.Keys(snap.versions))
			snap.versionsMu.Unlock()
		}
		nonempty = nonempty || len(pkgs) > 0
		group := CatalogRegistry{Name: name, SHA256: snap.SHA256, Kind: snap.Kind, Versions: []CatalogVersion{}}
		for _, pkg := range pkgs {
			if err := ctx.Err(); err != nil {
				return Catalog{}, err
			}
			if !strings.Contains(strings.ToLower(pkg), query) {
				continue
			}
			matched = true
			// 未按目标过滤时，包名本身即可决定分页，跳过前页时不必加载版本索引。
			// Without a target filter, package names alone determine pagination, so earlier pages skip loading version indices.
			if target == "" {
				if skip > 0 {
					skip--
					skipped = true
					continue
				}
				if state.Count == limit {
					state.HasNext = true
					break
				}
			}
			versions, err := snap.PackageVersions(pkg)
			if err != nil {
				return Catalog{}, err
			}
			slices.SortFunc(versions, compareVersions)
			var available []CatalogVersion
			unknown := false
			for _, v := range versions {
				summary := snap.catalogSummary(v)
				if target != "" {
					// 缺少覆盖信息与显式声明空条件的含义不同。前者记为未知，后者表示未限制目标。
					// Missing coverage differs from explicitly declaring empty constraints: the former is unknown, while the latter means unrestricted targets.
					if summary.Supports == nil {
						unknown = true
						continue
					}
					if !matchesCoverage(summary.Supports, target) {
						continue
					}
				}
				available = append(available, CatalogVersion{Version: v, CatalogSummary: summary})
			}
			if len(available) == 0 {
				// 仅当该包完全没有可用修订且存在未知覆盖记录时，才计入 UnknownCoverage。
				// Count UnknownCoverage only when the package has no usable revisions and at least one revision has unknown coverage.
				if unknown {
					state.UnknownCoverage++
				}
				continue
			}
			if skip > 0 {
				skip--
				skipped = true
				continue
			}
			if state.Count == limit {
				state.HasNext = true
				break
			}
			group.Versions = append(group.Versions, available...)
			state.Count++
		}
		if len(group.Versions) > 0 {
			result.Registries = append(result.Registries, group)
		}
		if state.HasNext {
			break
		}
	}
	// 查询无返回项时区分空仓库、名称未匹配、页码越界和目标覆盖情况，便于命令行给出针对性提示。
	// When no items are returned, distinguish empty registries, unmatched names, out-of-range pages,
	// and target coverage issues so the CLI can present targeted diagnostics.
	if state.Count == 0 {
		switch {
		case !nonempty:
			state.Status = "empty"
		case !matched:
			state.Status = "no-match"
		case skipped:
			state.Status = "page-empty"
		case state.UnknownCoverage > 0:
			state.Status = "coverage-unknown"
		case target != "":
			state.Status = "target-unsupported"
		default:
			state.Status = "no-match"
		}
	}
	return result, nil
}

// matchesCoverage 只按目标三元组、系统和架构判断覆盖范围。宿主与特性条件仍保留在结果中，
// 选择版本后由解析器完整求值。
// matchesCoverage checks coverage solely by target triple, OS, and architecture. Host and feature
// constraints remain in the returned summaries for full evaluation by the resolver after version selection.
func matchesCoverage(rules []map[string]string, target string) bool {
	for _, rule := range rules {
		if (rule["target"] == "" || rule["target"] == target) &&
			(rule["os"] == "" || rule["os"] == model.OSForTarget(target)) &&
			(rule["arch"] == "" || rule["arch"] == model.ArchForTarget(target)) {
			return true
		}
	}
	return len(rules) == 0
}
