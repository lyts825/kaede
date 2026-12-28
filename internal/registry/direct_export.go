// direct_export.go 实现将已认证直接依赖（原始归档与可选外置配方）导出至离线镜像布局。
// direct_export.go implements exporting authenticated direct dependencies (raw archive and optional external port) into an offline mirror layout.

package registry

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// ExportOffline 按普通仓库依赖的布局导出原始归档和可选工作区配方。相同摘要只复制一次，
// 复制时再次核实源文件摘要。
// ExportOffline exports the raw archive and optional workspace port using the standard registry offline layout, deduplicating by digest and re-verifying bytes during copy.
func (pkg *DirectPackage) ExportOffline(ctx context.Context, stage string, objects map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pkg.store == nil || !validDigest(pkg.pin.ArchiveSHA256) {
		return fmt.Errorf("LOCK_INVALID: missing authenticated direct dependency for offline export")
	}
	if pkg.recipe != nil {
		return pkg.store.stageOfflineRecipe(ctx, stage, pkg.recipe, objects)
	}
	name := filepath.Join("archives", pkg.pin.ArchiveSHA256)
	if objects[name] {
		return nil
	}
	destination := filepath.Join(stage, name)
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	if err := copyOfflineSource(ctx, pkg.archive, destination, pkg.pin.ArchiveSHA256, false); err != nil {
		return err
	}
	objects[name] = true
	return nil
}
