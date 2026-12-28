// migrate.go 实现 `kaede registry migrate` 子命令，用于生成注册表命名迁移预览或
// 在摘要确认后原子更新工程清单与锁文件。
//
// migrate.go implements the `kaede registry migrate` subcommand, producing a preview of a
// logical registry migration plan or applying manifest and lock updates when confirmed by digest.

package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/resolve"
)

// migrateRegistry 在共享缓存租约内生成或应用仓库迁移计划。默认从 curated 迁往 kaede，
// 只有提供匹配的计划摘要时才提交清单与锁的变更。
// migrateRegistry builds or applies a registry migration plan under a shared cache lease.
// It defaults to migrating from curated to kaede and only rewrites the manifest and lock when --apply matches the plan digest.
func migrateRegistry(ctx context.Context, o options, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) > 0 {
		return usageError("Usage: kaede registry migrate [OPTIONS]")
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	// 持有共享缓存租约直至迁移检查或写入完成，防止并发缓存清理干扰。
	// Hold a shared cache lease until planning or applying completes to avoid racing with cache pruning.
	ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	opt, err := o.resolveOptions(ctx, cache)
	if err != nil {
		return err
	}
	opt.Progress = o.downloadProgress(errOut)
	// 未提供 --apply 时仅生成预览并返回 PlanSHA256；提供时由底层核对摘要一致后才改写清单与锁。
	// Without --apply this only builds a preview and returns PlanSHA256; with --apply the resolver verifies the digest before editing files.
	from, to := cmp.Or(o.values["from"], "curated"), cmp.Or(o.values["to"], "kaede")
	report, err := resolve.MigrateRegistry(root, opt, from, to, o.values["apply"])
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, report)
	}
	var b strings.Builder
	state := "Migration preview"
	if report.Applied {
		state = "Migration complete"
	}
	fmt.Fprintf(&b, "%s  %s -> %s\n", state, from, to)
	for _, file := range report.Files {
		fmt.Fprintf(&b, "  %s  %s -> %s\n", file.Path, file.Before, file.After)
	}
	// 分别展示变更的包身份和依赖边。存在补丁或覆盖层时显示实际生效的源码树，
	// 便于核对迁移后的构建输入。
	// Display changed package identities and dependency edges separately; when patches or overlays apply,
	// show the effective source tree digest so users can verify the migrated build inputs.
	packages := func(mark string, items []resolve.MigrationPackage) {
		for _, p := range items {
			fmt.Fprintf(&b, "%s %s\n  Recipe %s\n  Archive %s\n  Source %s\n", mark, p.ID, p.Recipe, p.Archive, cmp.Or(p.EffectiveTree, p.Tree))
		}
	}
	packages("-", report.Removed)
	packages("+", report.Added)
	edges := func(mark string, items []resolve.MigrationEdge) {
		for _, e := range items {
			fmt.Fprintf(&b, "%s %s -> %s  %s (%d solutions)\n", mark, e.From, e.To, e.Request, len(e.Domains))
		}
	}
	edges("-", report.RemovedEdges)
	edges("+", report.AddedEdges)
	// 根据是否已提交变更输出后续修复提示或 --apply 确认指令。
	// Print either post-apply repair guidance or the exact --apply confirmation command.
	if report.Applied {
		b.WriteString("Updated manifests and lockfile. Run kaede env repair --verify to rebuild affected environments.\n")
	} else {
		fmt.Fprintf(&b, "To confirm, rerun with the same options and add --apply %s\n", report.PlanSHA256)
	}
	_, err = io.WriteString(out, b.String())
	return err
}
