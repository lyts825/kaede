// JIT 复用目标规划结果，只向 Clang 暴露适用的头文件和宏。
// Reuse the build plan to expose only applicable headers and definitions to Clang.
package build

import (
	"fmt"

	"kaede/internal/model"
)

// JITFlags 沿用原生构建的可见性、组件选择和最低语言标准，不执行任何构建动作。
// JITFlags follows native visibility, component selection and minimum language standards without running build actions.
func JITFlags(graph model.Graph, edition string) ([]string, error) {
	profile, err := model.EffectiveProfile("debug", nil)
	if err != nil {
		return nil, err
	}
	plan, err := planGraph(graph, graph.Target, profile, true)
	if err != nil {
		return nil, err
	}
	for _, u := range plan.units {
		if u.kind != "header-only" || u.prebuilt != nil || len(u.systemLibraries) != 0 ||
			len(u.generators) != 0 || len(u.configure) != 0 || len(u.headerMap) != 0 || len(u.synthesis) != 0 {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: JIT supports header-only libraries that need no generation or linking. %s/%s requires a native build", u.pkg, u.name)
		}
	}
	for _, dep := range plan.root.dependencies {
		required := dep.unit.publicStandard
		if model.CXXLevel(required) > model.CXXLevel(edition) {
			return nil, fmt.Errorf("TARGET_UNSUPPORTED: %s requires at least %s, current standard is %s", dep.unit.pkg, required, edition)
		}
	}
	inputs := plan.root.compilerInterface()
	args := inputs.includeFlags([]string{"-std=" + edition})
	for _, define := range inputs.defines {
		args = append(args, "-D"+define)
	}
	return args, nil
}
