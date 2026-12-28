// export_stage.go 提供带租约保护的导出句柄，允许调用方读取合并后的接口与构建证据，
// 并将已验证的导出视图暂存到外部空目录。
// export_stage.go provides a lease-guarded export handle that exposes merged interface metadata
// and build evidence and stages the verified export view into an external empty directory.

package build

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"

	"kaede/internal/model"
)

// ExportHandle 允许在构建视图的租约有效期内读取导出信息并将安装树写入外部暂存目录。
// view 是绑定了租约读写锁的底层导出视图。
// ExportHandle allows reading export metadata and staging the install tree into an external
// directory while the underlying build view lease remains active. view is the underlying export
// view guarded by its lease read-write lock.
type ExportHandle struct{ view *exportView }

// BuildExportLeasedContext 启用导出和 CMake 接口，返回句柄及对应的租约释放函数。
// 只导出依赖时允许没有可安装的库。
// BuildExportLeasedContext enables export and the CMake bridge, returning an ExportHandle and
// its lease release function. Empty exports are allowed when exporting dependencies only.
func BuildExportLeasedContext(ctx context.Context, graphs []model.Graph, opt Options) (ExportHandle, func() error, error) {
	opt.Export, opt.CMakeBridge, opt.ExportAllowEmpty = true, true, true
	if opt.ExportExcludeRoot {
		// 仅导出依赖时跳过根目标构建与 IDE 同步，避免为外部消费方以外的目标生成冗余配置。
		// When exporting dependencies only, skip root-target builds and IDE sync to avoid
		// generating unnecessary configuration for non-exported targets.
		opt.DependenciesOnly, opt.AutoIDE = true, false
	}
	products, release, err := BuildLeasedContext(ctx, graphs, opt)
	if err != nil {
		return ExportHandle{}, nil, err
	}
	return ExportHandle{products[0].install}, release, nil
}

// CRT 返回导出计划合并后的 MSVC 运行库选择，未指定时为空。
// CRT returns the merged MSVC C runtime selection across exported plans, or empty if unset.
func (h ExportHandle) CRT() string { return h.view.snapshot.crt }

// Interface 返回直接组件列表的副本和 C++ 运行库模式，避免调用方修改冻结的快照。
// Interface returns a copy of the direct component list and the resolved C++ runtime mode so
// callers cannot mutate the frozen snapshot.
func (h ExportHandle) Interface() (direct []string, runtime string) {
	return slices.Clone(h.view.snapshot.directComponents), h.view.snapshot.cxxRuntime
}

// Evidence 从构建结束时固定的证据生成按动作种类和键排序的副本。
// 本地动作键供调用方查证，不应写入可迁移的格式 1 SDK。
// Evidence returns a copy of the frozen component build evidence with actions sorted by kind
// and key. Local action keys are for caller verification and must not be written into a
// relocatable format-1 SDK.
func (h ExportHandle) Evidence() map[string]model.ComponentEvidence {
	result := map[string]model.ComponentEvidence{}
	for id, entry := range h.view.snapshot.trace.evidence {
		entry.Actions = slices.Clone(entry.Actions)
		slices.SortFunc(entry.Actions, func(a, b model.ActionEvidence) int {
			if a.Kind != b.Kind {
				return cmp.Compare(a.Kind, b.Kind)
			}
			return cmp.Compare(a.Key, b.Key)
		})
		result[id] = entry
	}
	return result
}

// Stage 在租约保护下将已验证的视图安装到现有空目录，写出后复核归属清单及文件树。
// Stage installs the verified build view into an existing empty directory while holding the
// lease read lock, then re-verifies the ownership manifest and file tree after writing.
func (h ExportHandle) Stage(ctx context.Context, dest string) error {
	view := h.view
	view.mu.RLock()
	defer view.mu.RUnlock()
	if view.closed {
		return fmt.Errorf("the export build view lease has been released")
	}
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("export staging directory must be empty")
	}
	if err := verifyProductTree(ctx, view.root, view.verified); err != nil {
		return err
	}
	if err := stageInstallation(ctx, dest, view); err != nil {
		return err
	}
	_, err = verifyInstallGeneration(ctx, dest)
	return err
}
