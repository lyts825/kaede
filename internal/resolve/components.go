// components.go 校验依赖入边的组件请求、合并默认与显式组件根，并判断依赖可见性是否依赖组件选择。
// components.go validates component requests across incoming dependency edges, merges default and explicit component roots, and detects component-dependent visibility.

package resolve

import (
	"fmt"
	"slices"

	"kaede/internal/model"
)

// checkDependencyTargets 按每条入边的组件要求核对候选，
// 确保一个使用方选中的组件不会掩盖另一个使用方的缺项。
// 相同的默认导出检查只需执行一次。
// checkDependencyTargets checks a candidate against each incoming edge's component requirement so one consumer's
// selection cannot mask another's missing component. Identical default-export checks run only once.
func checkDependencyTargets(c *choice, requirements []requirement, context, target string, matches func(model.Target) bool) error {
	checkedDefault := false
	for _, req := range requirements {
		if len(req.components) == 0 {
			if checkedDefault {
				continue
			}
			checkedDefault = true
		}
		selected, missing := model.SelectDependencyTargets(c.manifest.Targets, req.components, context == "host", matches)
		if len(selected) == 0 || len(missing) > 0 {
			return fmt.Errorf("TARGET_UNSUPPORTED: %s: %s %s for %s", req.path, c.id,
				model.ComponentSelectionError(req.components, missing), target)
		}
	}
	return nil
}

// dependencyRoots 合并各使用方显式请求的组件。只要有一方使用默认导出，
// 就保留默认目标并追加显式选择，由后续图遍历按目标名去重。
// dependencyRoots merges explicitly requested components from all consumers. If any consumer uses default exports,
// default targets are retained alongside explicit selections and deduplicated during graph traversal.
func dependencyRoots(m *model.Manifest, requirements []requirement, context string, matches func(model.Target) bool) []model.Target {
	var requested []string
	defaults := false
	for _, req := range requirements {
		if len(req.components) == 0 {
			defaults = true
		} else {
			requested = append(requested, req.components...)
		}
	}
	var selected []model.Target
	if defaults {
		selected, _ = model.SelectDependencyTargets(m.Targets, nil, context == "host", matches)
	}
	if len(requested) != 0 {
		slices.Sort(requested)
		explicit, _ := model.SelectDependencyTargets(m.Targets, slices.Compact(requested), context == "host", matches)
		selected = append(selected, explicit...)
	}
	return selected
}

// componentDependentVisibility 包提供多个可选目标时，回退可能只改变入边选中的组件。
// 即使包版本不变，也不能假定它的外部依赖保持不变。
// componentDependentVisibility reports whether a package exposes multiple selectable targets for the given context.
// When true, backtracking may change only the selected components, so external dependencies cannot be assumed unchanged for the same version.
func componentDependentVisibility(m *model.Manifest, context string) bool {
	count := 0
	for _, target := range m.Targets {
		if nativeDependencyTarget(target, context) {
			count++
			if count > 1 {
				return true
			}
		}
	}
	return false
}
