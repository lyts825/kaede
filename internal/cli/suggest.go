// 本文件实现诊断修复建议包装、已废弃命令/选项的迁移提示，以及基于编辑距离的拼写推荐。
// This file implements actionable error hints, migration hints for retired commands/flags, and edit-distance typo suggestions.

package cli

import (
	"errors"
	"fmt"
	"strings"
)

// HintedError 将修复建议与原始错误并列保存。调用方可以分别渲染正文和提示，
// 错误分类仍依据原始原因。
// HintedError pairs an underlying error with an actionable hint so callers can render them separately
// while classifying the error strictly by its original cause.
type HintedError struct {
	Err  error  // 原始错误。Underlying error.
	Hint string // 面向用户的修复建议。User-facing remediation hint.
}

// Error 只返回原诊断文本，避免提示内容被重复输出或参与诊断码识别。
// Error returns only the original error text so the hint is neither duplicated nor parsed as a diagnostic code.
func (e *HintedError) Error() string { return e.Err.Error() }

// Unwrap 保留底层错误链，使附加建议后仍可通过 errors.Is 和 errors.As 判断原因。
// Unwrap preserves the wrapped error chain so errors.Is and errors.As still inspect the root cause.
func (e *HintedError) Unwrap() error { return e.Err }

// withHint 在错误和提示都存在时才添加包装，允许调用方直接传入可能为空的建议。
// withHint wraps err only when both err and hint are non-empty, allowing callers to pass optional hints directly.
func withHint(err error, hint string) error {
	if err == nil || hint == "" {
		return err
	}
	return &HintedError{Err: err, Hint: hint}
}

// ExtractHint 优先提取错误链上针对具体操作给出的建议，
// 缺少显式建议时再按诊断码和错误上下文提供处理办法。
// ExtractHint returns an explicit HintedError hint from the error chain first,
// falling back to a default suggestion derived from the diagnostic code and error message context.
func ExtractHint(err error, code string) string {
	var hinted *HintedError
	if errors.As(err, &hinted) && hinted.Hint != "" {
		return hinted.Hint
	}
	// 缺省建议按诊断码归类，部分代码进一步结合错误正文给出更贴切的操作指引。
	// Default hints are grouped by diagnostic code; some codes further inspect the error message for tailored guidance.
	switch code {
	case "PREBUILT_INCOMPATIBLE", "PREBUILT_VARIANT_MISSING":
		return "select a target and profile that match the SDK, or use --prebuilt=never for a recipe with pinned sources"
	case "ENV_NOT_FOUND":
		return "run `kaede venv` to create an environment, or use --env <DIR> to select an existing one"
	case "ENV_TOOLCHAIN_MISSING", "ENV_CORRUPT":
		return "run `kaede env repair --verify` to verify the toolchain and rebuild the environment"
	case "ENV_BUSY":
		return "close processes using the environment's compilers or DLLs, then retry"
	case "ENV_UNOWNED":
		return "back up and move untracked files out of the environment before refreshing or cleaning it"
	case "ENV_MISMATCH":
		return "use --clear to change the binding, or select a new environment directory"
	case "ENV_HEADER_CONFLICT":
		return "use `kaede venv --layout isolated` to keep a separate header directory for each package"
	case "LOCK_STALE":
		return "run `kaede lock` to update the lockfile, or use `--frozen` to skip refresh checks"
	case "LOCK_SOLUTION_MISSING":
		if strings.Contains(err.Error(), "environments.") {
			return "add the required host, target, features, and conditions to workspace.resolve-targets, then run `kaede lock`"
		}
		return "run `kaede lock` to create or update the lockfile for the current platform"
	case "OFFLINE_OBJECT_MISSING":
		return "run `kaede sync --fetch` to fetch missing objects online, or provide `--registry-dir <PATH>` offline"
	case "WORKSPACE_BUSY":
		return "wait for other Kaede processes using the same workspace or cache to finish, then retry"
	case "WORKSPACE_TRANSACTION_PENDING":
		return "run `kaede lock` to recover the interrupted dependency transaction"
	case "TOOLCHAIN_MISSING":
		if err != nil && strings.Contains(err.Error(), "KAEDE_WASI_SDK") {
			return "place the WASI SDK archive for this host next to Kaede, or point KAEDE_WASI_SDK to the archive"
		}
		return "use the Kaede release executable for your operating system and architecture"
	}
	return ""
}

// retiredCommandHint 为已移除的命令与旧缩写指明当前用法，
// 避免把版本迁移问题误判为拼写错误。
// retiredCommandHint maps removed commands and legacy aliases to their current equivalents
// so version migration issues are not misreported as typos.
func retiredCommandHint(name string) string {
	switch name {
	case "new":
		return "in v2, use `kaede init [DIR]` to create or initialize a project"
	case "why":
		return "use `kaede tree <PACKAGE>` or `kaede tree --invert` to show dependency paths"
	case "resolve":
		return "use `kaede lock` to generate or update the lockfile"
	case "install":
		return "use `kaede sync` to sync dependencies and the compilation database"
	case "gc":
		return "use `kaede cache prune` to reclaim expired entries or `kaede cache clean` to empty the cache"
	case "abi-explain":
		return "use `kaede explain <PACKAGE_OR_TARGET>` to see cache hits and reasons for recompilation"
	case "licenses":
		return "use `kaede --licenses` to see third-party licenses for bundled components"
	case "b":
		return "use `kaede build`"
	case "r":
		return "use `kaede run`"
	case "t":
		return "use `kaede test`"
	case "rm":
		return "use `kaede remove`"
	default:
		return ""
	}
}

// retiredFlagHint 结合所属命令解释已迁移的选项，使旧用法能指向对应的新命令或参数。
// retiredFlagHint maps migrated flags (scoped by command name) to their replacement commands or options.
func retiredFlagHint(cmdName, flag string) string {
	switch {
	case cmdName == "build" && flag == "lock-only":
		return "in v2, use `kaede lock` to manage the lockfile"
	case cmdName == "build" && flag == "upgrade":
		return "in v2, use `kaede lock --upgrade` to update all dependencies"
	case cmdName == "build" && flag == "deps-only":
		return "in v2, use `kaede sync` to sync dependencies and the compilation database"
	case cmdName == "build" && flag == "compile-commands":
		return "in v2, use `kaede sync --ide-only`. Both `kaede sync` and `kaede build` update the compilation database by default"
	case cmdName == "build" && flag == "export":
		return "in v2, use `kaede export [TARGET] -o <DIR>` to export the library and installation manifest"
	case cmdName == "build" && flag == "export-offline":
		return "in v2, use `kaede export --offline-mirror <DIR_OR_ZIP>` to export an offline mirror"
	case cmdName == "build" && flag == "explain":
		return "in v2, use `kaede explain <PACKAGE_OR_TARGET>` to see why the cache was used"
	case cmdName == "build" && flag == "pack-port":
		return "in v2, use `kaede registry pack <RECIPE_DIR>` to create a static sparse registry"
	case cmdName == "tree" && flag == "registry":
		return "in v2, use `kaede registry list [PACKAGE]` to query a registry"
	case cmdName == "tree" && flag == "verify":
		return "in v2, use `kaede registry verify --registry-dir <PATH>` to verify a mirror"
	case cmdName == "tree" && flag == "publish":
		return "use `kaede registry publish` for legacy offline mirrors and `kaede registry pack` for static sparse registries"
	case cmdName == "clean" && flag == "cache":
		return "in v2, use `kaede cache prune` to reclaim expired cache entries"
	case cmdName == "clean" && flag == "purge-cache":
		return "in v2, use `kaede cache clean` to empty the local cache"
	case cmdName == "add" && flag == "update":
		return "in v2, `kaede add` is idempotent by default. Run `kaede add <PACKAGE>` to update an existing dependency"
	case (cmdName == "lock" || cmdName == "build") && flag == "upgrade-pkg":
		return "use `-P` or `--upgrade-package <PACKAGE>` to select a package to upgrade"
	case flag == "name" && (cmdName == "build" || cmdName == "run" || cmdName == "test"):
		return "pass the target name as a positional argument, for example `kaede  " + cmdName + " <TARGET>`"
	default:
		return ""
	}
}

// suggestCommand 优先给出明确的命令迁移提示，再从顶层命令中查找拼写相近的候选。
// suggestCommand returns a retired-command migration hint first, then searches top-level commands for the closest spelling.
func suggestCommand(input string) string {
	if hint := retiredCommandHint(input); hint != "" {
		return hint
	}
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.name)
	}
	if match := closestMatch(input, names, 3); match != "" {
		return fmt.Sprintf("did you mean `kaede %s`? Run `kaede --help` to see all commands", match)
	}
	return "run `kaede --help` to see available commands"
}

// suggestSubcommand 只在当前父命令范围内推荐子命令。没有足够接近的候选时列出全部有效名称。
// suggestSubcommand suggests a subcommand within the given parent command, or lists all valid names if none is close enough.
func suggestSubcommand(parent, input string, subcommands []string) string {
	if match := closestMatch(input, subcommands, 3); match != "" {
		return fmt.Sprintf("did you mean `kaede %s %s`?", parent, match)
	}
	return fmt.Sprintf("Available subcommands: %s. Run `kaede %s --help` for usage", strings.Join(subcommands, ", "), parent)
}

// suggestFlag 对旧参数给出迁移方式，否则在本命令允许的选项里查找近似拼写。
// suggestFlag returns a migration hint for retired flags, or looks for a close spelling among the command's allowed flags.
func suggestFlag(cmdName, flag string, allowed []string) string {
	if hint := retiredFlagHint(cmdName, flag); hint != "" {
		return hint
	}
	if match := closestMatch(flag, allowed, 3); match != "" {
		return fmt.Sprintf("did you mean `--%s`?", match)
	}
	return fmt.Sprintf("run `kaede %s --help` to see available options", cmdName)
}

// closestMatch 忽略大小写比较编辑距离。短候选使用更严格的阈值，
// 距离相同时保留声明顺序靠前的项。
// closestMatch compares edit distance case-insensitively with stricter limits for short candidates,
// breaking ties in favor of the earlier candidate in declaration order.
func closestMatch(input string, candidates []string, maxDist int) string {
	lower := strings.ToLower(strings.TrimSpace(input))
	if lower == "" {
		return ""
	}
	best := ""
	bestDist := maxDist + 1
	for _, candidate := range candidates {
		d := levenshtein(lower, strings.ToLower(candidate))
		// 对较短的候选名称收紧容错距离，避免误推荐与输入无关的短命令或选项。
		// Tighten the distance threshold for short candidates to avoid recommending unrelated short commands or flags.
		limit := maxDist
		if len(candidate) <= 3 {
			limit = min(limit, 1)
		} else if len(candidate) <= 5 {
			limit = min(limit, 2)
		}
		if d <= limit && d < bestDist {
			bestDist = d
			best = candidate
		}
	}
	return best
}

// levenshtein 按 Unicode 码点计算插入、删除和替换所需的最少次数。
// 每轮只使用上一行和当前行，空间随第二个参数长度增长。
// levenshtein computes the minimum rune-level edit distance (insertions, deletions, substitutions)
// using a rolling two-row DP buffer sized to the second string.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	// 仅保留相邻两行动态规划状态，每行结束后交换切片以复用内存。
	// Keep only two adjacent DP rows and swap slices after each iteration to reuse memory.
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, ins, sub)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
