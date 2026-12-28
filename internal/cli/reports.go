// 本文件定义构建、依赖、锁文件等命令共用的结构化 JSON 报告结构体及终端输出辅助函数。
// This file defines shared structured JSON report structs and terminal output helpers for build, dependency, and lock commands.

package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"kaede/internal/build"
	"kaede/internal/resolve"
	"kaede/internal/toolchain"
)

// writeJSON 以带结尾换行的一条 JSON 值输出命令结果，并将编码或写入失败返回给命令入口。
// writeJSON encodes value as a single newline-terminated JSON record and returns any encoding or write error to the caller.
func writeJSON(out io.Writer, value any) error {
	return json.NewEncoder(out).Encode(value)
}

// buildResult 为构建、同步、导出和缓存解释共用的结果结构，
// 按命令补充产物、工具链、兼容性判断或耗时分解。
// buildResult is the shared result payload for build, sync, export, and cache-explain commands,
// populated per command with products, toolchain info, compatibility decisions, or timing breakdowns.
type buildResult struct {
	Timings         map[string]float64    `json:"timings_ms,omitempty"`       // 各阶段耗时（毫秒），仅 --timings 时填充。Per-phase timings in ms, populated only with --timings.
	Compiler        *toolchain.Candidate  `json:"compiler,omitempty"`         // 本次选用的本机编译器信息（仅本机工具链模式存在）。Selected local compiler info (local toolchain mode only).
	ToolchainDigest string                `json:"toolchain_digest,omitempty"` // 工具链整体摘要，用于核对构建环境一致性。Overall toolchain digest for verifying build environment consistency.
	Compatibility   []compatibilityRecord `json:"compatibility,omitempty"`    // 预编译兼容性决策记录（explain 等命令填充）。Prebuilt compatibility decision records (populated by explain, etc.).
	Command         string                `json:"command"`                    // 顶层命令名。Top-level command name.
	Mode            string                `json:"mode"`                       // 子模式，未指定时默认与 Command 相同。Sub-mode; defaults to Command when unspecified.
	Target          string                `json:"target,omitempty"`           // 编译目标三元组。Compilation target triple.
	Profile         string                `json:"profile,omitempty"`          // 构建配置名（如 debug、release）。Build profile name (e.g., debug, release).
	Path            string                `json:"path,omitempty"`             // 命令主输出路径（如 SDK 前缀、离线镜像或编译数据库）。Primary output path (e.g., SDK prefix, offline mirror, or compile database).
	Message         string                `json:"message,omitempty"`          // explain 等命令的说明正文。Explanation text body for commands such as explain.
	DurationMs      int64                 `json:"duration_ms,omitempty"`      // 命令总耗时（毫秒）。Total command duration in milliseconds.
	Products        []buildProductResult  `json:"products"`                   // 产物列表，始终序列化为 JSON 数组而非 null。Product list; always marshaled as a JSON array instead of null.
}

// buildProductResult 通过包名和目标名区分同一工作区的产物，路径指向本次实际交付的位置。
// buildProductResult identifies a workspace artifact by package and target name, with Path pointing to its delivered location.
type buildProductResult struct {
	Package string `json:"package"`        // 所属工作区包名。Owning workspace package name.
	Name    string `json:"name"`           // 构建目标名。Build target name.
	Kind    string `json:"kind"`           // 目标类型（如 bin、lib、test）。Target kind (e.g., bin, lib, test).
	Path    string `json:"path,omitempty"` // 最终交付路径（打包模式指向分发目录中的产物）。Final delivery path (points into the dist bundle directory in bundle mode).
}

// dependencyResult 描述一次依赖或锁文件操作的包级差异。
// 预览时 DryRun 标明这些变更尚未落盘。
// dependencyResult describes package-level diffs from a dependency or lockfile operation.
// When previewing, DryRun indicates that these changes have not been written to disk.
type dependencyResult struct {
	Command       string                   `json:"command"`                  // 触发变更的命令名（add、remove、lock）。Command triggering the change (add, remove, lock).
	Path          string                   `json:"path"`                     // 对应的锁文件、脚本或清单路径。Path to the lockfile, script, or manifest.
	TotalPackages int                      `json:"total_packages,omitempty"` // 解析后的包总数。Total number of resolved packages.
	Added         []resolve.PackageSummary `json:"added,omitempty"`          // 本次新增的包。Packages added in this operation.
	Removed       []resolve.PackageSummary `json:"removed,omitempty"`        // 本次移除的包。Packages removed in this operation.
	Updated       []resolve.PackageUpdate  `json:"updated,omitempty"`        // 版本或修订发生变化的包。Packages whose version or revision changed.
	LockChanged   bool                     `json:"lock_changed,omitempty"`   // 锁文件内容是否发生变化（或预演检测到变化）。Whether the lockfile content changed (or would change in dry-run).
	DryRun        bool                     `json:"dry_run,omitempty"`        // 为 true 时表示仅预演，未写入锁文件。True for preview mode without writing the lockfile.
	DurationMs    int64                    `json:"duration_ms,omitempty"`    // 解析耗时（毫秒）。Resolution duration in milliseconds.
}

// writeDependencyResult 在依赖编辑成功后输出结构化差异或终端摘要。
// 操作已经失败时直接保留原始错误。
// writeDependencyResult outputs structured JSON diffs or a terminal summary after a successful dependency edit,
// returning the original error unchanged if the operation already failed.
func writeDependencyResult(out, errOut io.Writer, o options, command, path string, report resolve.ResolutionReport, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       command,
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, false)
	}
	return nil
}

// writeLockResult 输出锁检查、更新或预览结果。预览时额外区分检测到变更与实际写入，
// 避免用户误以为锁文件已更新。
// writeLockResult prints lock check, update, or dry-run results, explicitly distinguishing detected changes from actual writes
// so users do not mistakenly assume kaede.lock was modified.
func writeLockResult(out, errOut io.Writer, o options, path string, report resolve.ResolutionReport, checkOnly bool, err error) error {
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, dependencyResult{
			Command:       "lock",
			DryRun:        o.values["dry-run"] != "",
			Path:          path,
			TotalPackages: report.TotalPackages,
			Added:         report.Added,
			Removed:       report.Removed,
			Updated:       report.Updated,
			LockChanged:   report.LockChanged,
			DurationMs:    report.Duration.Milliseconds(),
		})
	}
	if o.showProgress() {
		writeResolutionSummary(errOut, o.color, report, checkOnly)
		// 预演模式下不会落盘，单独向终端说明检测结果，避免与实际更新混淆。
		// Dry-run never writes to disk; print a dedicated terminal notice to avoid confusion with an actual update.
		if o.values["dry-run"] != "" {
			if report.LockChanged {
				fmt.Fprintln(errOut, "Dry run found lockfile changes. kaede.lock was left intact")
			} else {
				fmt.Fprintln(errOut, "Dry run found no lockfile changes")
			}
		}
	}
	return nil
}

// newCommandResult 未指定子模式时采用命令名，显式初始化空产物数组，
// 让无产物的 JSON 结果保持相同字段类型。
// newCommandResult defaults mode to command when empty and initializes an empty Products slice
// so JSON outputs without artifacts keep a consistent array type.
func newCommandResult(command, mode, target, profile string) buildResult {
	if mode == "" {
		mode = command
	}
	return buildResult{Command: command, Mode: mode, Target: target, Profile: profile, Products: []buildProductResult{}}
}

// productResult 从构建产物提取稳定身份，允许调用方用最终分发路径替换原始构建路径。
// productResult extracts the stable identity from a build product while letting callers substitute the final delivery path.
func productResult(p build.Product, path string) buildProductResult {
	return buildProductResult{Package: p.Package, Name: p.Name, Kind: p.Kind, Path: path}
}
