// selection.go 负责求解矩阵行（平台、特性、条件）的校验、筛选与临时行构造。
// selection.go validates, selects, and synthesizes temporary resolution matrix rows
// based on host, target, features, and custom conditions.

package resolve

import (
	"fmt"
	"maps"
	"slices"

	"kaede/internal/model"
)

// hasRowSelection 区分没有提供选择条件和显式要求空特性列表。后者也需要参与矩阵匹配。
// hasRowSelection distinguishes omitted selection options from an explicitly empty feature list,
// which must still participate in matrix row matching.
func (opt Options) hasRowSelection() bool {
	return opt.Features != nil || opt.AllFeatures || opt.NoDefaultFeatures || len(opt.Conditions) != 0
}

// checkEnvironmentRows 写锁前检查所有声明的环境，包括其他主机对应的行。
// 没有固定目标的原生环境跟随各自主机选择。
// checkEnvironmentRows validates every declared environment before writing the lockfile, including
// rows for other hosts. Native environments without a fixed target follow each host's own target.
func (w *workspace) checkEnvironmentRows() error {
	for _, name := range sortedKeys(w.manifest.Environments) {
		e, _, err := w.manifest.Environment(name)
		if err != nil {
			return err
		}
		target := e.Target
		if target == "" {
			target = w.manifest.Workspace.DefaultTarget
		}
		opt := Options{Features: e.Features, Conditions: e.Conditions, NoDefaultFeatures: e.NoDefaultFeatures != nil && *e.NoDefaultFeatures}
		// 同一主机只需校验一次；未指定目标且无工作区默认目标时，只匹配 host == target 的原生行。
		// Validate each host once; without an explicit or default target, match only native (host == target) rows.
		checked := map[string]bool{}
		for _, r := range w.rows {
			if checked[r.Host] || target != "" && r.Target != target || target == "" && r.Host != r.Target {
				continue
			}
			checked[r.Host] = true
			if _, err := w.selectRow(r.Host, r.Target, opt); err != nil {
				return fmt.Errorf("environments.%s: %w", name, err)
			}
		}
		if len(checked) == 0 {
			return fmt.Errorf("LOCK_SOLUTION_MISSING: environments.%s: no matching workspace.resolve-targets row for %q", name, target)
		}
	}
	return nil
}

// validateRowSelection 在查询矩阵前检查成员名、特性和自定义条件，
// 拒绝同时选中和禁用默认特性。
// validateRowSelection validates package name, feature names, and custom matrix conditions before
// querying the matrix, rejecting conflicting selection and disabling of default features.
func (opt Options) validateRowSelection() error {
	if opt.WorkspacePackage != "" && !model.ValidName(opt.WorkspacePackage) {
		return fmt.Errorf("USAGE: invalid workspace package name %q", opt.WorkspacePackage)
	}
	for _, feature := range opt.Features {
		if !model.ValidName(feature) {
			return fmt.Errorf("USAGE: invalid feature name %q", feature)
		}
		if opt.NoDefaultFeatures && feature == "default" {
			return fmt.Errorf("USAGE: feature %q conflicts with --no-default-features", feature)
		}
	}
	if err := model.ValidateMatrixConditions(opt.Conditions); err != nil {
		return fmt.Errorf("USAGE: %w", err)
	}
	return nil
}

// rowFeatures 单独返回默认特性开关。缺省列表启用默认特性，显式空列表关闭默认特性。
// rowFeatures separates the default-feature flag from explicit non-default features. A nil list
// enables defaults, whereas an explicitly empty list disables them.
func rowFeatures(row model.ResolveTarget) (defaults bool, names []string) {
	defaults = row.RootFeatures == nil || slices.Contains(row.RootFeatures, "default")
	for _, name := range row.RootFeatures {
		if name != "default" {
			names = append(names, name)
		}
	}
	return defaults, names
}

// rootFeatures 将整行请求限制到当前根包实际声明的特性，允许多个成员共用一行选择。
// rootFeatures restricts a row's requested features to those declared by the given root manifest,
// allowing multiple workspace members to share a single matrix row.
func rootFeatures(m *model.Manifest, row model.ResolveTarget) (defaults bool, enabled []string) {
	defaults, requested := rowFeatures(row)
	for _, name := range requested {
		if _, declared := m.Features[name]; declared {
			enabled = append(enabled, name)
		}
	}
	return defaults, enabled
}

// selectedFeatureNames 计算需要匹配的非默认特性。选择全部特性时，
// 只从当前平台适用且在选择范围内的成员收集。
// selectedFeatureNames computes the non-default feature names to match. With AllFeatures enabled,
// features are collected only from applicable workspace members within the selected scope.
func (w *workspace) selectedFeatureNames(row model.ResolveTarget, opt Options) []string {
	names := slices.Clone(opt.Features)
	if opt.AllFeatures {
		for _, member := range w.members {
			manifest := member.manifest
			if (opt.WorkspacePackage == "" || manifest.Package.Name == opt.WorkspacePackage) && appliesToRoot(manifest, row) {
				for name := range manifest.Features {
					names = append(names, name)
				}
			}
		}
	}
	return nonDefaultFeatures(names)
}

// nonDefaultFeatures 在排序去重后移除 default 标记，默认开关由调用方独立比较。
// nonDefaultFeatures sorts, deduplicates, and strips the "default" marker so callers compare the
// default-feature flag independently.
func nonDefaultFeatures(names []string) []string {
	return slices.DeleteFunc(unique(names), func(name string) bool { return name == "default" })
}

// matchesRootFeatures 普通请求要求集合相等。对单个成员启用全部特性时，
// 允许矩阵行额外包含其他成员的特性。
// matchesRootFeatures requires exact set equality for normal requests, but allows a matrix row to
// include extra features from other members when AllFeatures targets a single WorkspacePackage.
func (opt Options) matchesRootFeatures(declared, requested []string) bool {
	if !opt.AllFeatures || opt.WorkspacePackage == "" {
		return slices.Equal(declared, requested)
	}
	// declared 已按名称排序，可逐项检查是否覆盖所选成员的全部特性。
	// declared is sorted, so binary search checks whether it covers every feature of the selected member.
	for _, name := range requested {
		if _, present := slices.BinarySearch(declared, name); !present {
			return false
		}
	}
	return true
}

// activeRow 优先复用显式声明的矩阵行。只有本次操作允许临时求解且平台组合已存在时，
// 才尝试用请求的条件构造临时行。
// activeRow prefers an explicitly declared matrix row. It synthesizes a temporary row from the
// requested options only when allowed and the host/target pair already exists in the matrix.
func (w *workspace) activeRow(host, target string, opt Options, allowTemporary bool) (model.ResolveTarget, bool, error) {
	row, err := w.selectRow(host, target, opt)
	if err == nil || !allowTemporary || !opt.hasRowSelection() {
		return row, false, err
	}
	// profile 只能选择已经声明的旧版条件行。普通构建配置不能新增求解条件。
	// profile may only select already-declared legacy rows; normal build profiles cannot introduce new conditions.
	if _, hasProfile := opt.Conditions["profile"]; hasProfile {
		return row, false, err
	}
	if !slices.ContainsFunc(w.rows, func(row model.ResolveTarget) bool { return row.Host == host && row.Target == target }) {
		return row, false, err
	}

	row = model.ResolveTarget{Host: host, Target: target, Conditions: maps.Clone(opt.Conditions)}
	if len(row.Conditions) == 0 {
		row.Conditions = nil
	}
	features := w.selectedFeatureNames(row, opt)
	if opt.NoDefaultFeatures {
		row.RootFeatures = features
	} else if len(features) != 0 {
		row.RootFeatures = unique(append(features, "default"))
	}
	// 合成行若与已声明行的规范化结果完全一致，则视为命中既有声明行而非临时行。
	// Treat a synthesized row matching a declared row's canonical form as a declared hit, not temporary.
	if slices.ContainsFunc(w.rows, func(declared model.ResolveTarget) bool { return canonical(declared) == canonical(row) }) {
		return row, false, nil
	}
	return row, true, nil
}

// selectRow 匹配主机、目标、特性及请求的条件。未显式选择时优先取无附加条件的默认行，
// 显式选择仍有多种解释时报告歧义，避免由遍历顺序决定结果。
// selectRow matches host, target, features, and conditions. Without explicit selection it prefers
// the default row with no extra conditions, and reports ambiguity rather than depending on order.
func (w *workspace) selectRow(host, target string, opt Options) (model.ResolveTarget, error) {
	explicit := nonDefaultFeatures(opt.Features)
	var rows []model.ResolveTarget
	for _, row := range w.rows {
		if row.Host != host || row.Target != target {
			continue
		}
		if opt.Features != nil || opt.AllFeatures || opt.NoDefaultFeatures {
			defaults, features := rowFeatures(row)
			wanted := explicit
			if opt.AllFeatures {
				wanted = w.selectedFeatureNames(row, opt)
			}
			if defaults == opt.NoDefaultFeatures || !opt.matchesRootFeatures(features, wanted) {
				continue
			}
		}
		// 条件按子集匹配：请求中指定的每一项都必须等于矩阵行对应值。
		// Conditions match as a subset: every requested entry must equal the row's value.
		matches := true
		for name, value := range opt.Conditions {
			if row.Conditions[name] != value {
				matches = false
				break
			}
		}
		if matches {
			rows = append(rows, row)
		}
	}
	if len(rows) == 1 {
		return rows[0], nil
	}
	if !opt.hasRowSelection() {
		if len(rows) == 0 {
			return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: host=%s target=%s is outside workspace.resolve-targets", host, target)
		}
		for _, row := range rows {
			// 未指定任何选择条件时，仅接受既无显式特性列表也无附加条件的默认行。
			// When no selection options are provided, accept only a row with nil RootFeatures and no conditions.
			if row.RootFeatures == nil && len(row.Conditions) == 0 {
				return row, nil
			}
		}
		return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: host=%s target=%s has multiple rows without a unique default feature and condition row", host, target)
	}
	if len(rows) == 0 {
		return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: no declared row matches host=%s target=%s features=%v all-features=%t no-default-features=%t conditions=%v", host, target, explicit, opt.AllFeatures, opt.NoDefaultFeatures, opt.Conditions)
	}

	// 缺省特性和仅列出 default 可能表示同一选择。优先缺省写法，使旧锁继续匹配原来的行。
	// Omitted RootFeatures and ["default"] can represent the same selection; prefer nil to preserve lock compatibility.
	selected := rows[0]
	defaults, names := rowFeatures(selected)
	scopedAll := opt.AllFeatures && opt.WorkspacePackage != ""
	for _, row := range rows[1:] {
		useDefaults, features := rowFeatures(row)
		if useDefaults != defaults || !maps.Equal(row.Conditions, selected.Conditions) || (!scopedAll && !slices.Equal(names, features)) {
			return model.ResolveTarget{}, fmt.Errorf("LOCK_SOLUTION_MISSING: ambiguous declared rows for host=%s target=%s features=%v all-features=%t conditions=%v; specify the remaining features or conditions", host, target, explicit, opt.AllFeatures, opt.Conditions)
		}
		if row.RootFeatures == nil {
			selected = row
		}
	}
	return selected, nil
}
