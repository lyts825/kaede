// cache.go 实现 kaede cache 子命令，支持查询缓存目录、列出并核验组件变体、按保留时长回收缓存以及整库清空。
// cache.go implements the kaede cache subcommand for querying the cache directory, listing and verifying component variants,
// pruning expired entries, and purging the entire cache.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"kaede/internal/actioncache"
	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/platform"
	"kaede/internal/registry"
	"kaede/internal/toolchain"
)

// cacheCommand 解析全局缓存子命令，区分路径查询、变体核验、按时间回收与整库清空，
// 按各自的输出约定返回结果。
// cacheCommand dispatches global cache subcommands for directory lookup, variant verification,
// age-based pruning, and full purge, formatting output according to each subcommand's contract.
func cacheCommand(ctx context.Context, parent command, args []string, inv Invocation, out, errOut io.Writer) error {
	if len(args) == 0 {
		commandHelp(out, parent, inv.Color, false)
		return nil
	}
	if args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, parent, inv.Color, args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(parent, args[0])
	if !ok {
		return withHint(
			usageError("unknown cache subcommand %q", args[0]),
			suggestSubcommand(parent.name, args[0], subcommandNames(parent)),
		)
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	o.color = inv.Color
	o.structured = inv.JSON
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	// cache 的各子命令均不接受位置参数，统一在此拒绝多余参数。
	// None of the cache subcommands accept positional arguments; reject extra tokens uniformly here.
	if len(o.positional) != 0 {
		return usageError("Usage: kaede %s", sub.usage)
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	switch sub.name {
	case "dir":
		_, err := fmt.Fprintln(out, cache)
		return err
	case "variants":
		items, err := actioncache.Variants(ctx, cache, o.values["verify"] != "")
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["json"] != "" {
			return writeJSON(out, items)
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(out, "%s  %s  %s  %s  %d B\n", item.BuildID, item.Component, item.Origin, item.Target, item.Bytes); err != nil {
				return err
			}
		}
		return nil
	case "prune":
		age, err := maxAge(o.values["max-age"])
		if err != nil {
			return err
		}
		return pruneCache(ctx, cache, o, age, out)
	case "clean":
		return purgeCache(ctx, cache, o, out)
	default:
		return usageError("unknown cache subcommand %q", sub.name)
	}
}

// purgeCache 请求平台层清空缓存根目录内的条目。预览只报告数量，
// 缓存正被使用时以工作区忙退出。
// purgeCache asks the platform layer to remove entries under the cache root. Dry runs only report the count;
// if the cache is currently in use, it exits with WORKSPACE_BUSY.
func purgeCache(ctx context.Context, cache string, o options, out io.Writer) error {
	dry := o.values["dry-run"] != ""
	count, busy, err := platform.PurgeCache(ctx, cache, dry, registry.RemoveCacheTree)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if busy {
		return fmt.Errorf("WORKSPACE_BUSY: cache %s is in use. Wait for active commands to finish before retrying", cache)
	}
	if o.values["quiet"] != "" {
		return nil
	}
	action := "Removed"
	if dry {
		action = "Would remove"
	}
	_, err = fmt.Fprintf(out, "%s from %s: %d top-level cache entries.\n", action, cache, count)
	return err
}

// pruneCache 尝试取得独占回收租约，按引用和保留时长清理各类缓存对象。
// 存在活动使用方时跳过本轮，不打断正在运行的构建。
// pruneCache attempts to acquire an exclusive collection lease and prunes cache objects by reference status and retention age.
// If active users hold the cache, the pass is skipped without interrupting running builds.
func pruneCache(ctx context.Context, cache string, o options, age time.Duration, out io.Writer) (resultErr error) {
	dry := o.values["dry-run"] != ""
	start := o.values["project"]
	root, err := projectRoot(start)
	// 未明确指定工程时允许在工程外清理全局缓存，显式给出的无效路径则须先报告错误。
	// Allow pruning the global cache outside a project when --project is omitted; report explicit invalid paths first.
	if err != nil && (start != "" || !errors.Is(err, errNoProject)) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return phase("CACHE_FAILED", err)
	}
	// 非阻塞获取独占回收租约；有其他 kaede 命令持有共享租约时跳过本次回收而非等待。
	// Acquire the exclusive GC lease without blocking; skip collection instead of waiting when other kaede commands hold shared leases.
	ctx, release, acquired, err := platform.TryCollectCacheContext(ctx, cache)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if !acquired {
		if o.values["quiet"] == "" {
			_, err := fmt.Fprintln(out, "Cache is in use. Pruning was skipped.")
			return err
		}
		return nil
	}
	defer releaseAfter(&resultErr, release)
	// 所有回收阶段共用同一时间阈值，避免前后阶段因耗时差异使用不一致的过期边界。
	// Share a single cutoff timestamp across all pruning stages so elapsed time cannot cause inconsistent expiration boundaries.
	cutoff := time.Now().Add(-age)
	environments, err := env.List(ctx, cache, dry)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	// 先汇总已登记环境正在引用的组件变体，再回收动作缓存，防止仍在使用的旧变体因超龄而被删除。
	// Collect component variants referenced by registered environments before running action-cache GC so live older variants are not deleted.
	pinned := map[string]bool{}
	for _, entry := range environments {
		for _, id := range entry.Variants {
			pinned[id] = true
		}
	}
	report, err := actioncache.GCWithVariants(ctx, cache, root, dry, age, pinned)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if o.values["quiet"] == "" {
		if err := writeResult(out, report, nil); err != nil {
			return err
		}
	}
	// 同一批环境还会固定工具链。仓库对象与工具链各自解释引用关系，
	// 共用本轮的时间界限和预览标志。
	// The same registered environments also pin toolchains. Registry objects and toolchains track references independently
	// while sharing this round's cutoff timestamp and dry-run flag.
	protected := make(map[string]bool, len(environments))
	for _, entry := range environments {
		protected[entry.Toolchain] = true
	}
	pruneTools := func(cache string, cutoff time.Time, dry bool) (string, error) {
		return toolchain.PruneWithProtected(cache, cutoff, dry, protected)
	}
	// 按顺序回收注册表对象与历史工具链，每次回收前检查取消状态以尽早响应中断。
	// Prune registry objects and historical toolchains sequentially, checking context cancellation before each step.
	for _, prune := range []func(string, time.Time, bool) (string, error){registry.Prune, pruneTools} {
		if err := ctx.Err(); err != nil {
			return phase("CACHE_FAILED", err)
		}
		report, err := prune(cache, cutoff, dry)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["quiet"] == "" {
			if err := writeResult(out, report, nil); err != nil {
				return err
			}
		}
	}
	// 临时环境（如脚本运行或 exec --with 产生的目录）不受常驻引用保护，直接按统一 cutoff 清理。
	// Ephemeral environments (created by script runs or exec --with) are unprotected by persistent references and pruned directly against cutoff.
	temporary, err := env.PruneEphemeral(cache, cutoff, dry)
	if err != nil {
		return phase("CACHE_FAILED", err)
	}
	if o.values["quiet"] == "" && (len(protected) != 0 || temporary != 0) {
		if _, err := fmt.Fprintf(out, "Virtual environments reference %d toolchains, and %d temporary environments are eligible for pruning.\n", len(protected), temporary); err != nil {
			return err
		}
	}
	// 历史构建视图属于具体工程，只有定位到工作区后才能执行这部分清理。
	// Historical build views belong to a specific project, so prune them only when a workspace root was located.
	if root != "" {
		count, err := build.PruneViews(ctx, root, dry)
		if err != nil {
			return phase("CACHE_FAILED", err)
		}
		if o.values["quiet"] == "" {
			verb := "Reclaimed"
			if dry {
				verb = "Can reclaim"
			}
			_, err = fmt.Fprintf(out, "%s %d old build views.\n", verb, count)
			return err
		}
	}
	return nil
}
