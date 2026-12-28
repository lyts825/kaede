// report.go 汇总依赖求解前后的锁文件差异，生成供命令行和 JSON 输出使用的变更报告。
// report.go summarizes lockfile diffs before and after resolution into structured reports for
// CLI and JSON output.

package resolve

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// PackageSummary 为命令行提供一个已选依赖的标识、版本、修订及来源。
// PackageSummary exposes a resolved dependency's identifier, version, revision, and source for CLI output.
type PackageSummary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Version  string `json:"version"`
	Revision int    `json:"revision,omitempty"`
	Source   string `json:"source,omitempty"`
}

// PackageUpdate 保留同一依赖在更新前后的版本与配方修订，区分上游升级与配方变化。
// PackageUpdate captures a dependency's version and recipe revision before and after updating,
// distinguishing upstream upgrades from recipe-only revisions.
type PackageUpdate struct {
	Name        string `json:"name"`
	OldVersion  string `json:"old_version"`
	OldRevision int    `json:"old_revision,omitempty"`
	NewVersion  string `json:"new_version"`
	NewRevision int    `json:"new_revision,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ResolutionReport 汇总一次求解的包变化和锁状态。
// 耗时、取回权限及锁摘要由调用方按输出格式使用。
// ResolutionReport summarizes package changes and lock state for a single resolution run.
// Duration, fetch permission, and lock digest are consumed by callers according to output format.
type ResolutionReport struct {
	TotalPackages int              `json:"total_packages"`
	Added         []PackageSummary `json:"added,omitempty"`
	Removed       []PackageSummary `json:"removed,omitempty"`
	Updated       []PackageUpdate  `json:"updated,omitempty"`
	LockChanged   bool             `json:"lock_changed"`
	ReusedLock    bool             `json:"reused_lock"`
	// LockSHA256 表示成功提交后的锁摘要。没有持久锁的临时选择保留空值。
	// LockSHA256 holds the committed lockfile digest, remaining empty for temporary selections without a persisted lock.
	LockSHA256   string        `json:"-"`
	FetchAllowed bool          `json:"-"`
	Duration     time.Duration `json:"-"`
}

// buildResolutionReport 将新旧锁按依赖归类为新增、移除和更新，分别排序以稳定展示。
// 重放旧锁时只统计规模，不重复构造相同内容的差异。
// buildResolutionReport classifies differences between old and new lockfiles into added,
// removed, and updated lists sorted deterministically. When replaying an existing lock, it
// counts total packages without building redundant diffs.
func buildResolutionReport(oldLock, nextLock *lockFile, lockChanged, reusedLock bool, elapsed time.Duration) ResolutionReport {
	report := ResolutionReport{
		LockChanged: lockChanged,
		ReusedLock:  reusedLock,
		Duration:    elapsed,
	}
	if nextLock == nil {
		return report
	}
	report.TotalPackages = countResolvedPackages(nextLock)
	if reusedLock {
		return report
	}
	before := lockPackageMap(oldLock)
	after := lockPackageMap(nextLock)
	for key, nextPkg := range after {
		prevPkg, existed := before[key]
		if !existed {
			report.Added = append(report.Added, nextPkg)
			continue
		}
		if prevPkg.ID != nextPkg.ID || prevPkg.Version != nextPkg.Version || prevPkg.Revision != nextPkg.Revision {
			report.Updated = append(report.Updated, PackageUpdate{
				Name:        nextPkg.Name,
				OldVersion:  prevPkg.Version,
				OldRevision: prevPkg.Revision,
				NewVersion:  nextPkg.Version,
				NewRevision: nextPkg.Revision,
				Source:      nextPkg.Source,
			})
		}
	}
	// 报告只按新增/更新/删除分类并固定排序；重放旧锁时已在上方提前返回。
	// Classify entries into added/updated/removed with stable sorting; lock replay returns early above.
	for key, prevPkg := range before {
		if _, exists := after[key]; !exists {
			report.Removed = append(report.Removed, prevPkg)
		}
	}
	slices.SortFunc(report.Added, func(a, b PackageSummary) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(report.Removed, func(a, b PackageSummary) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(report.Updated, func(a, b PackageUpdate) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.NewVersion, b.NewVersion)
	})
	return report
}

// countResolvedPackages 对包记录、根包和依赖边的目标标识共同去重，
// 覆盖没有独立注册表记录的本地依赖。
// countResolvedPackages deduplicates locked package records, root packages, and edge targets
// so local dependencies without standalone registry records are counted accurately.
func countResolvedPackages(lock *lockFile) int {
	if lock == nil {
		return 0
	}
	seen := make(map[string]bool)
	for _, pkg := range lock.Packages {
		seen[pkg.ID] = true
	}
	for _, sol := range lock.Solutions {
		rootPkg, _, _ := strings.Cut(sol.Domain, "/")
		if rootPkg != "" {
			seen[rootPkg] = true
		}
		for _, edge := range sol.Edges {
			if edge.To != "" {
				seen[edge.To] = true
			}
		}
	}
	return len(seen)
}

// lockPackageMap 建立用于报告的名称索引。碰到同名异源包时加入来源前缀，
// 再从依赖边补充路径包和 SDK 前缀的显示信息。
// lockPackageMap builds a name index for reporting, prefixing source names when identically named
// packages originate from different sources, and supplementing path and SDK prefix entries from edges.
func lockPackageMap(lock *lockFile) map[string]PackageSummary {
	result := make(map[string]PackageSummary)
	if lock == nil {
		return result
	}
	for _, pkg := range lock.Packages {
		summary := parseLockedPackageID(pkg.ID, pkg.Kind)
		key := summary.Name
		// 遇到同名不同来源的包时，为后出现的条目加上来源前缀以区分。
		// Disambiguate same-name packages from different sources by prefixing the source name.
		if existing, ok := result[key]; ok && existing.Source != summary.Source {
			key = summary.Source + "/" + summary.Name
		}
		result[key] = summary
	}
	for _, sol := range lock.Solutions {
		for _, edge := range sol.Edges {
			switch {
			case strings.HasPrefix(edge.To, "path:"):
				name := edge.Name
				if name == "" {
					name = strings.TrimPrefix(edge.To, "path:")
				}
				if _, exists := result[name]; !exists {
					result[name] = PackageSummary{
						ID:      edge.To,
						Name:    name,
						Version: "path",
						Source:  "path",
					}
				}
			case strings.HasPrefix(edge.To, "prefix:"):
				name := edge.Name
				if name == "" {
					name = strings.TrimPrefix(edge.To, "prefix:")
				}
				if _, exists := result[name]; !exists {
					result[name] = PackageSummary{
						ID:      edge.To,
						Name:    name,
						Version: "sdk",
						Source:  "prefix",
					}
				}
			}
		}
	}
	return result
}

// parseLockedPackageID 将直连包或注册表包的锁定标识拆成展示字段。允许部分信息缺失，
// 完整性校验由锁文件读取流程负责。
// parseLockedPackageID splits a direct or registry package lock ID into display fields. Missing
// components are tolerated here because integrity validation is handled during lockfile loading.
func parseLockedPackageID(id, kind string) PackageSummary {
	if kind == directKind || strings.HasPrefix(id, "direct:") {
		rest := strings.TrimPrefix(id, "direct:")
		name, ver, ok := strings.Cut(rest, "@")
		if !ok {
			return PackageSummary{ID: id, Name: rest, Version: "url", Source: "url"}
		}
		if short, _, hasHash := strings.Cut(ver, "#"); hasHash {
			ver = short
		}
		return PackageSummary{ID: id, Name: name, Version: ver, Source: "url"}
	}
	source, rest, hasSource := strings.Cut(id, "/")
	if !hasSource {
		rest = id
		source = ""
	}
	name, verRev, hasVer := strings.Cut(rest, "@")
	if !hasVer {
		return PackageSummary{ID: id, Name: rest, Source: source}
	}
	ver, revText, hasRev := strings.Cut(verRev, "#")
	rev := 0
	if hasRev {
		rev, _ = strconv.Atoi(revText)
	}
	return PackageSummary{
		ID:       id,
		Name:     name,
		Version:  ver,
		Revision: rev,
		Source:   source,
	}
}
