// registry.go 分派 `kaede registry` 子命令以及顶层 `kaede search`、`kaede info` 查询命令，
// 负责合并工程与用户仓库配置、执行索引查询并渲染可读目录输出。
//
// registry.go dispatches `kaede registry` subcommands along with top-level `kaede search` and `kaede info`,
// merging project and user registry configs, querying indexes, and formatting catalog output.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
)

// registryCommand 分派仓库查询、校验、迁移、撤回和发布操作。
// 不同子命令对输入与目标目录的要求各不相同，在调用仓库层之前分别检查。
// registryCommand dispatches registry query, verify, migrate, yank, publish, and pack subcommands,
// validating each subcommand's specific input and directory requirements before calling internal/registry.
func registryCommand(ctx context.Context, parent command, args []string, inv Invocation, out, errOut io.Writer) error {
	// 未传参数或显式请求帮助时直接打印 registry 总览，无需检查子命令。
	// Print registry help directly when no subcommand or a help flag is passed.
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
			usageError("unknown registry subcommand %q", args[0]),
			suggestSubcommand(parent.name, args[0], subcommandNames(parent)),
		)
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	// 继承全局着色和结构化输出标志，确保 --json 等全局选项对子命令同样生效。
	// Propagate global color and JSON flags so they apply to subcommands as well.
	o.color = inv.Color
	o.structured = inv.JSON
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	// 命令行 --registry-dir 优先于环境变量 KAEDE_REGISTRY_DIR。
	// Explicit --registry-dir overrides the KAEDE_REGISTRY_DIR environment variable.
	mirror := o.values["registry-dir"]
	if mirror == "" {
		mirror = os.Getenv("KAEDE_REGISTRY_DIR")
	}
	switch sub.name {
	case "yank":
		// 撤回和恢复会改变索引，要求显式通过 --registry-dir 指定操作目录（不接受仅靠环境变量隐式指定）。
		// 没有 --apply 时仅输出计划及确认所需的摘要，plan.To 为 true 表示撤回、false 表示恢复。
		// Yanking mutates the index, so require an explicit --registry-dir flag (do not accept env fallback).
		// Without --apply this prints the preview plan and confirmation digest; plan.To=true means yank, false means undo.
		if len(o.positional) != 1 || o.values["registry-dir"] == "" {
			return usageError("Usage: kaede %s", sub.usage)
		}
		plan, err := registry.Yank(ctx, registry.YankOptions{
			RegistryDir: mirror, RegistryName: o.values["registry-name"], SignKey: o.values["sign-key"],
			Revision: o.positional[0], Undo: o.values["undo"] != "", Apply: o.values["apply"],
		})
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, plan)
		}
		if o.values["quiet"] != "" {
			return nil
		}
		verb := "yank"
		if !plan.To {
			verb = "restore"
		}
		if plan.Applied {
			_, err = fmt.Fprintf(out, "Applied %s for %s, index SHA-256 %s\n", verb, plan.ID, plan.Index)
		} else {
			_, err = fmt.Fprintf(out, "Preview %s %s, yanked flag %t -> %t\nIndex SHA-256 %s -> %s\nTo confirm, repeat the command with the same arguments and add --apply %s\n", verb, plan.ID, plan.From, plan.To, plan.Previous, plan.Index, plan.Plan)
		}
		return err
	case "migrate":
		return migrateRegistry(ctx, o, out, errOut)
	case "list":
		if len(o.positional) > 1 {
			return usageError("Usage: kaede %s", sub.usage)
		}
		if len(o.positional) == 1 && strings.TrimSpace(o.positional[0]) == "" {
			return usageError("registry list requires a non-empty package name")
		}
		// 目录查询没有可用于取回某一版本的锁定条目，因而不支持一边要求锁定一边请求联网补件。
		// Catalog listing has no lock entry to pin fetches, so reject combining --frozen/--locked with --fetch.
		if (o.values["frozen"] != "" || o.values["locked"] != "") && o.values["fetch"] != "" {
			return usageError("directory registry queries have no pinned lock entry. Do not combine --frozen/--locked with --fetch")
		}
		report, err := queryRegistry(ctx, sub.name, o, errOut)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, report)
		}
		return printRegistryCatalog(out, report, false)
	case "verify":
		if len(o.positional) != 0 {
			return usageError("Usage: kaede %s", sub.usage)
		}
		if mirror == "" {
			return usageError("registry verify requires --registry-dir or KAEDE_REGISTRY_DIR")
		}
		// 镜像校验不依赖当前工程清单，仅加载用户级仓库配置（如信任公钥）。
		// Mirror verification does not depend on a project manifest; load only user-level registry config (e.g., trusted keys).
		config, configErr := registry.LoadConfig(nil)
		if configErr != nil {
			return configErr
		}
		report, err := registry.VerifyMirrorWithConfig(ctx, mirror, config)
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, report)
		}
		return printRegistryCatalog(out, report, true)
	case "publish":
		if len(o.positional) != 1 || strings.TrimSpace(o.positional[0]) == "" {
			return usageError("Usage: kaede %s", sub.usage)
		}
		if o.values["recipe"] == "" || o.values["source"] == "" {
			return withHint(usageError("registry publish writes a legacy offline mirror and requires --recipe and --source"),
				"use `kaede registry pack` to build a static sparse registry that supports signing")
		}
		if mirror == "" {
			return usageError("registry publish requires --registry-dir or KAEDE_REGISTRY_DIR")
		}
		// 旧版离线镜像使用配方与源码两个独立输入，返回历史快照和各源码对象的身份，
		// 便于核对发布结果。
		// Legacy offline mirrors take separate --recipe and --source inputs and report snapshot plus source object digests.
		result, err := registry.Publish(ctx, mirror, o.positional[0], o.values["recipe"], o.values["source"])
		if err != nil {
			return err
		}
		if o.values["json"] != "" {
			return writeJSON(out, result)
		}
		_, err = fmt.Fprintf(out, "%s/%s@%s#%d\nsnapshot-sha256 %s\n",
			result.Registry, result.Name, result.Version.Version, result.Revision, result.SnapshotSHA256)
		// 归档来源输出归档摘要；目录或源码树来源没有压缩包，改输出 source-kind 标识。
		// Print archive-sha256 for archive sources, or source-kind for directory/tree sources without an archive.
		if err == nil {
			if result.ArchiveSHA256 != "" {
				_, err = fmt.Fprintf(out, "archive-sha256 %s\n", result.ArchiveSHA256)
			} else {
				_, err = fmt.Fprintf(out, "source-kind %s\n", result.SourceKind)
			}
		}
		if err == nil {
			_, err = fmt.Fprintf(out, "tree-sha256 %s\nport-tree-sha256 %s\n", result.SourceTreeSHA256, result.PortTreeSHA256)
		}
		if err == nil && result.PatchedTreeSHA256 != "" {
			_, err = fmt.Fprintf(out, "patched-tree-sha256 %s\n", result.PatchedTreeSHA256)
		}
		return err
	case "pack":
		if len(o.positional) != 1 || strings.TrimSpace(o.positional[0]) == "" {
			return usageError("Usage: kaede %s", sub.usage)
		}
		return packPortCommand(ctx, o.positional[0], o, out)
	default:
		return usageError("unknown registry subcommand %q", sub.name)
	}
}

// indexRegistryCommand 处理 search 和 info 的不同查询要求。
// search 允许省略关键词，info 必须指定单个非空包名并在能定位当前工程时补充本地预编译兼容性记录。
// indexRegistryCommand handles search and info: search allows omitting the query, while info requires
// a single non-empty package name and attaches local prebuilt compatibility records when a project is found.
func indexRegistryCommand(ctx context.Context, cmd command, o options, out, errOut io.Writer) error {
	count := len(o.positional)
	if count > 1 || cmd.name == "info" && count != 1 || count == 1 && strings.TrimSpace(o.positional[0]) == "" {
		return usageError("Usage: kaede %s", cmd.usage)
	}
	report, err := queryRegistry(ctx, cmd.name, o, errOut)
	if err != nil {
		return err
	}
	var compatibility []compatibilityRecord
	if cmd.name == "info" {
		// 兼容性记录仅作辅助诊断，工程不存在或无法定位时静默跳过，不影响包信息查询。
		// Compatibility records are supplemental diagnostics; silently skip if no project can be located.
		if root, err := projectRoot(o.values["project"]); err == nil {
			compatibility = readCompatibility(root, o.positional[0], "", "")
		}
	}
	if o.values["json"] != "" {
		return writeJSON(out, struct {
			registry.Catalog
			Compatibility []compatibilityRecord `json:"compatibility,omitempty"`
		}{report, compatibility})
	}
	if err := printRegistryCatalog(out, report, false); err != nil {
		return err
	}
	return printCompatibility(out, compatibility)
}

// queryRegistry 合并工程清单与用户仓库配置，检查分页范围，
// 并在共享缓存租约内执行搜索、详情或目录查询。
// queryRegistry merges project and user registry configs, validates pagination bounds,
// and executes search, info, or catalog listing under a shared cache lease.
func queryRegistry(ctx context.Context, name string, o options, errOut io.Writer) (_ registry.Catalog, resultErr error) {
	// 分页参数从 1 开始计数，默认第 1 页每页 20 条，并限制上限防止误传超大值。
	// Pagination is 1-based (default page 1, limit 20) with upper bounds to reject accidental huge values.
	page, limit := 1, 20
	for _, v := range []struct {
		name string
		dest *int
		max  int
	}{{"page", &page, 1000000}, {"limit", &limit, 1000}} {
		if raw := o.values[v.name]; raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > v.max {
				return registry.Catalog{}, usageError("--%s requires an integer from 1 to %d", v.name, v.max)
			}
			*v.dest = n
		}
	}
	// 工程清单可选；若处于工程内，则合并其中的自定义注册表和镜像配置。
	// The project manifest is optional; when present, merge its custom registry and mirror settings.
	project, err := registryQueryManifest(o.values["project"])
	if err != nil {
		return registry.Catalog{}, err
	}
	config, err := registry.LoadConfig(project)
	if err != nil {
		return registry.Catalog{}, err
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return registry.Catalog{}, err
	}
	// 持有共享缓存租约直至查询返回，避免与缓存清理等独占操作并发冲突。
	// Hold a shared cache lease until the query finishes so exclusive pruning cannot race with it.
	ctx, release, err := platform.LeaseCacheContext(ctx, cache, platform.SharedLease)
	if err != nil {
		return registry.Catalog{}, phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	// 查询默认允许刷新和补齐索引，冻结、锁定或离线选项中的任意一项都会将访问限制在本地。
	// Queries refresh and fetch indexes by default; --frozen, --locked, or --offline restricts access to local state.
	online := o.values["frozen"] == "" && o.values["locked"] == "" && o.values["offline"] == ""
	store, err := registry.OpenWithConfig(ctx, cache, config.RegistryDir(o.values["registry-dir"]), config,
		registry.FetchPolicy{Refresh: online, Fetch: online}, o.downloadProgress(errOut))
	if err != nil {
		return registry.Catalog{}, err
	}
	selector := ""
	if len(o.positional) != 0 {
		selector = o.positional[0]
	}
	switch name {
	case "search":
		return store.Search(ctx, o.values["registry-name"], selector, o.values["target"], page, limit)
	case "info":
		return store.IndexCatalog(ctx, selector, "")
	}
	return store.Catalog(ctx, selector)
}

// registryQueryManifest 尝试读取工程级仓库声明。没有显式指定工程时允许在工程外查询，
// 工程已存在但读取失败时仍报告原错误。
// registryQueryManifest loads project-level registry declarations when inside a workspace.
// Queries outside a project are allowed when --project is omitted, while load errors are still surfaced.
func registryQueryManifest(requested string) (*model.Manifest, error) {
	root, err := projectRoot(requested)
	if requested == "" && errors.Is(err, errNoProject) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return model.LoadManifest(root)
}

// printRegistryCatalog 输出包版本、修订、目标覆盖和预编译接口信息。
// verified 为 true 时附加镜像快照校验计数；没有结果时根据索引状态区分空目录、空页、目标不受支持或缺少覆盖信息。
// printRegistryCatalog formats package versions, revisions, target coverage, and prebuilt interfaces.
// When verified is true it appends snapshot verification counts; when empty it explains why via Search.Status.
func printRegistryCatalog(out io.Writer, report registry.Catalog, verified bool) error {
	if len(report.Registries) == 0 {
		message := "No matching registry packages."
		if p := report.Search; p != nil {
			switch p.Status {
			case "empty":
				message = "The registry is empty."
			case "page-empty":
				message = fmt.Sprintf("No more results on page %d.", p.Page)
			case "target-unsupported":
				message = fmt.Sprintf("Matching packages were found, but no indexed versions support %s.", p.Target)
			case "coverage-unknown":
				message = fmt.Sprintf("Matching packages lack target information for %s. Use kaede info to check the recipes.", p.Target)
			}
		}
		_, err := fmt.Fprintln(out, message)
		return err
	}
	// 先在内存中拼装完整目录再一次性写出，减少多次小写入。
	// Buffer the entire catalog output in memory before writing to minimize small writes.
	var result strings.Builder
	for _, available := range report.Registries {
		fmt.Fprint(&result, available.Name)
		if available.Kind != "" {
			fmt.Fprintf(&result, "  %s", available.Kind)
		}
		if available.SHA256 != "" {
			fmt.Fprintf(&result, "  SHA-256 %s", available.SHA256)
		}
		fmt.Fprintln(&result)
		for _, port := range available.Versions {
			status := ""
			if port.Yanked {
				status = "  yanked"
			}
			fmt.Fprintf(&result, "  %s@%s#%d%s\n", port.Name, port.Version.Version, port.Revision, status)
			if port.Description != "" {
				fmt.Fprintf(&result, "    %s\n", port.Description)
			}
			if port.License != "" {
				fmt.Fprintf(&result, "    License %s\n", port.License)
			}
			if len(port.Features) > 0 {
				fmt.Fprintf(&result, "    Features %s\n", strings.Join(port.Features, ", "))
			}
			// 未提供支持条件与明确没有限制含义不同。前者不输出这一行，后者显示“未限定”。
			// Nil Supports means omitted coverage (skip line); empty non-nil Supports means explicitly unrestricted.
			if port.Supports != nil {
				supports := []string{"unrestricted"}
				if len(port.Supports) != 0 {
					supports = make([]string, len(port.Supports))
					for i, rule := range port.Supports {
						supports[i] = catalogConditions(rule)
					}
				}
				fmt.Fprintf(&result, "    Supported targets %s\n", strings.Join(supports, ", "))
			}
			for _, artifact := range port.Artifacts {
				fmt.Fprintf(&result, "    Prebuilt %s  ABI %s", catalogConditions(artifact.When), artifact.ABI)
				if artifact.CXXRuntime != "" {
					fmt.Fprintf(&result, "  C++ runtime %s", artifact.CXXRuntime)
				}
				fmt.Fprintf(&result, "  Receipt %s\n", artifact.ReceiptSHA256)
			}
		}
		if verified {
			fmt.Fprintf(&result, "  Verified the current snapshot and %d historical snapshots\n", len(available.Snapshots))
		}
	}
	// 搜索结果末尾附带被跳过的未声明目标计数和下一页翻页参数提示。
	// Append skipped unknown-coverage count and pagination guidance at the end of search output.
	if p := report.Search; p != nil {
		if p.UnknownCoverage > 0 {
			fmt.Fprintf(&result, "Skipped %d packages that do not declare target information.\n", p.UnknownCoverage)
		}
		if p.HasNext {
			fmt.Fprintf(&result, "Use --page %d --limit %d to continue\n", p.Page+1, p.Limit)
		}
	}
	_, err := io.WriteString(out, result.String())
	return err
}

// catalogConditions 将目标条件按键名排序后输出，保证相同的条件集合具有稳定的可读表示。
// catalogConditions formats a condition map sorted by key so equal condition sets render deterministically.
func catalogConditions(rule map[string]string) string {
	parts := make([]string, 0, len(rule))
	for _, key := range slices.Sorted(maps.Keys(rule)) {
		parts = append(parts, key+"="+rule[key])
	}
	return strings.Join(parts, " ")
}
