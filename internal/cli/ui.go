// ui.go 封装终端能力探测、ANSI 着色与动态状态行输出、耗时/字节/版本格式化，
// 以及依赖解析摘要与错误诊断的终端渲染。
//
// ui.go provides terminal capability detection, ANSI styling and dynamic status
// lines, duration/byte/version formatting, and terminal rendering for resolution
// summaries and error diagnostics.

package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"kaede/internal/resolve"
)

// ANSI 样式可以组合使用，输出每个字段后由 style 统一复位，避免影响终端后续显示。
//
// ANSI style sequences may be combined; style appends ansiReset after each
// styled span to avoid leaking attributes into subsequent terminal output.
const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

// terminalUI 记录目标输出流是否连接终端以及是否启用颜色。两者分开判断，
// 强制着色不会把管道变成能刷新的终端。
//
// terminalUI tracks whether the target writer is a TTY and whether ANSI color
// is enabled separately, so forced color never turns a pipe into a refreshable TTY.
type terminalUI struct {
	w     io.Writer // 目标输出流，可能为 nil（此时状态行方法静默跳过）。Target output writer; may be nil (status-line methods no-op).
	color bool      // 是否包裹 ANSI 颜色与样式转义序列。Whether to wrap text in ANSI color and style escape sequences.
	tty   bool      // 是否为真实交互终端，控制是否允许原地覆盖状态行。Whether the writer is an interactive TTY allowing in-place status overwrites.
}

// newTerminalUI 针对实际写入的流探测终端能力，
// 允许普通结果与错误输出分别采用合适的显示方式。
//
// newTerminalUI probes terminal capabilities for the specific writer so stdout
// and stderr can independently pick appropriate formatting.
func newTerminalUI(w io.Writer, colorMode string) terminalUI {
	tty := isTerminalWriter(w)
	color := shouldUseColor(colorMode, tty, w)
	return terminalUI{w: w, color: color, tty: tty}
}

// isTerminalWriter 仅对实际文件句柄调用平台探测，
// 内存缓冲区等普通 Writer 不使用原地刷新的终端控制序列。
//
// isTerminalWriter invokes the platform console probe only for *os.File handles
// so in-memory buffers never receive in-place terminal control sequences.
func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isConsole(f)
}

// shouldUseColor 显式颜色选项优先。
// 自动模式依次考虑禁用颜色的环境设置、强制着色请求和当前终端的控制序列支持。
//
// shouldUseColor honors explicit color flags first. Auto mode checks NO_COLOR/TERM,
// CLICOLOR_FORCE, TTY status, and virtual terminal escape support in that order.
func shouldUseColor(mode string, tty bool, w io.Writer) bool {
	switch mode {
	case "always":
		// 显式强制着色时尽力开启虚拟终端模式，即使初始化失败仍保留着色意图。
		// Best-effort VT setup when color is forced; preserve color intent even on failure.
		if f, ok := w.(*os.File); ok && tty {
			_ = enableVirtualTerminal(f)
		}
		return true
	case "never":
		return false
	default:
		// 尊重 NO_COLOR 约定与哑终端标识，优先级高于 CLICOLOR_FORCE。
		// Respect NO_COLOR and TERM=dumb with higher priority than CLICOLOR_FORCE.
		if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
			return false
		}
		if force := os.Getenv("CLICOLOR_FORCE"); force != "" && force != "0" {
			if f, ok := w.(*os.File); ok && tty {
				_ = enableVirtualTerminal(f)
			}
			return true
		}
		if !tty {
			return false
		}
		// 自动模式下若平台虚拟终端初始化失败（如旧版 Windows 控制台），退回无色输出。
		// In auto mode, fall back to plain text if VT setup fails (e.g. legacy Windows consoles).
		if f, ok := w.(*os.File); ok {
			return enableVirtualTerminal(f)
		}
		return true
	}
}

// style 只为非空文本包裹样式并在末尾恢复默认属性，防止相邻字段继承前一段颜色。
//
// style wraps non-empty text in code and resets attributes afterward so adjacent
// fields do not inherit the previous color.
func (u terminalUI) style(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return code + s + ansiReset
}

// bold 突出帮助标题和包名，纯文本模式下保留原文。
// bold emphasizes help headings and package names; returns s unchanged without color.
func (u terminalUI) bold(s string) string { return u.style(ansiBold, s) }

// dim 弱化耗时、版本和进度编号等辅助信息。
// dim de-emphasizes secondary metadata such as durations, versions, and counters.
func (u terminalUI) dim(s string) string { return u.style(ansiDim, s) }

// green 为依赖变更中的新增标记着色。
// green colors addition markers in dependency diffs.
func (u terminalUI) green(s string) string { return u.style(ansiGreen, s) }

// red 标记移除项等需要提醒读者的内容。
// red highlights removals and other items requiring attention.
func (u terminalUI) red(s string) string { return u.style(ansiRed, s) }

// yellow 为版本变更标记提供与新增和移除不同的颜色。
// yellow distinguishes version updates from additions and removals.
func (u terminalUI) yellow(s string) string { return u.style(ansiYellow, s) }

// cyan 在帮助列表中突出可输入的命令名称。
// cyan highlights command names in help listings.
func (u terminalUI) cyan(s string) string { return u.style(ansiCyan, s) }

// boldRed 强调错误标签，将正文保留为常规样式。
// boldRed emphasizes error labels while keeping message bodies unstyled.
func (u terminalUI) boldRed(s string) string {
	return u.style(ansiBold+ansiRed, s)
}

// boldCyan 强调可执行的操作提示，便于与前面的诊断正文区分。
// boldCyan emphasizes actionable hint labels to separate them from diagnostic text.
func (u terminalUI) boldCyan(s string) string {
	return u.style(ansiBold+ansiCyan, s)
}

// boldGreen 为成功状态提供加粗的绿色标签。
// boldGreen formats success status badges in bold green.
func (u terminalUI) boldGreen(s string) string {
	return u.style(ansiBold+ansiGreen, s)
}

// statusLine 在交互终端覆盖当前行。输出被重定向时按行追加，以便保留完整的日志记录。
//
// statusLine overwrites the current line on interactive TTYs, or appends full
// lines when redirected so log output remains intact.
func (u terminalUI) statusLine(text string) {
	if u.w == nil {
		return
	}
	// 交互终端使用回车加整行清除序列（\r\x1b[2K）原地刷新状态行。
	// On TTYs, carriage return plus erase-line (\r\x1b[2K) updates the line in place.
	if u.tty {
		fmt.Fprintf(u.w, "\r\x1b[2K%s", text)
		return
	}
	fmt.Fprintln(u.w, text)
}

// clearStatusLine 仅在交互终端清除动态状态行，避免在日志文件中留下光标控制字符。
//
// clearStatusLine erases the dynamic status line only on TTYs so log files do
// not accumulate cursor control sequences.
func (u terminalUI) clearStatusLine() {
	if u.w == nil || !u.tty {
		return
	}
	fmt.Fprint(u.w, "\r\x1b[2K")
}

// formatDuration 将耗时按毫秒或秒显示，不足一毫秒时保留量级提示，避免显示成零。
//
// formatDuration formats elapsed time in ms or seconds, rendering sub-millisecond
// durations as "<1ms" instead of zero.
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Millisecond {
		return "<1ms"
	}
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}

// formatBytes 将字节数按二进制单位缩放，负值按零显示，未知总量由调用方决定是否省略。
//
// formatBytes scales byte counts using binary units (GiB/MiB/KiB/B), clamping
// negative inputs to zero.
func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/gib)
	case n >= mib:
		return fmt.Sprintf("%.1f MiB", float64(n)/mib)
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// formatPackageVersion 仅在修订号大于一时加上 #修订号，保持首次发布的版本显示简洁。
//
// formatPackageVersion appends "#revision" only when revision > 1 so initial
// releases remain concise.
func formatPackageVersion(version string, revision int) string {
	if revision > 1 {
		return fmt.Sprintf("%s#%d", version, revision)
	}
	return version
}

// writeResolutionSummary 根据检查模式和锁复用情况输出解析摘要，
// 随后按新增、更新和移除分组展示包版本差异。
//
// writeResolutionSummary prints a resolution summary based on check mode and lock
// reuse, followed by added, updated, and removed package changes.
func writeResolutionSummary(w io.Writer, colorMode string, report resolve.ResolutionReport, checkOnly bool) {
	if w == nil {
		return
	}
	ui := newTerminalUI(w, colorMode)
	elapsed := ui.dim(formatDuration(report.Duration))
	switch {
	case checkOnly:
		fmt.Fprintf(w, "Lockfile is up to date (%d packages), took %s\n", report.TotalPackages, elapsed)
	case report.ReusedLock && len(report.Added) == 0 && len(report.Removed) == 0 && len(report.Updated) == 0:
		fmt.Fprintf(w, "Lockfile is up to date (%d packages), took %s\n", report.TotalPackages, elapsed)
	default:
		fmt.Fprintf(w, "Resolved %d packages in %s\n", report.TotalPackages, elapsed)
	}
	for _, pkg := range report.Added {
		fmt.Fprintf(w, " %s %s %s\n", ui.green("+"), ui.bold(pkg.Name), ui.dim(formatPackageVersion(pkg.Version, pkg.Revision)))
	}
	for _, pkg := range report.Updated {
		oldVer := formatPackageVersion(pkg.OldVersion, pkg.OldRevision)
		newVer := formatPackageVersion(pkg.NewVersion, pkg.NewRevision)
		fmt.Fprintf(w, " %s %s %s\n", ui.yellow("~"), ui.bold(pkg.Name), ui.dim(oldVer+" -> "+newVer))
	}
	for _, pkg := range report.Removed {
		fmt.Fprintf(w, " %s %s %s\n", ui.red("-"), ui.bold(pkg.Name), ui.dim(formatPackageVersion(pkg.Version, pkg.Revision)))
	}
}

// FormatDiagnostic 将错误渲染为带诊断码的终端消息。去掉正文已有的同名代码前缀，
// 没有细节时使用分类摘要，最后单独展示修复建议。
//
// FormatDiagnostic renders err as a terminal diagnostic with its code. It strips
// any duplicate code prefix from the message, falls back to the diagnostic
// summary when empty, and prints remediation hints on a separate line.
func FormatDiagnostic(w io.Writer, err error, colorMode string) {
	if err == nil || w == nil {
		return
	}
	code, _ := Classify(err)
	ui := newTerminalUI(w, colorMode)
	detail := strings.TrimSpace(strings.TrimPrefix(err.Error(), code+": "))
	summary := DiagnosticSummary(code)
	label := ui.boldRed("error") + ui.dim("["+code+"]") + ui.boldRed(":")
	if detail == "" {
		fmt.Fprintf(w, "%s %s\n", label, summary)
	} else {
		fmt.Fprintf(w, "%s %s\n", label, detail)
	}
	if hint := ExtractHint(err, code); hint != "" {
		fmt.Fprintf(w, "  %s %s\n", ui.boldCyan("hint:"), hint)
	}
}
