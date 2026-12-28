// env_process_windows.go 提供 Windows 平台下启动环境子进程及安全转义批处理脚本的实现。
// env_process_windows.go implements environment subprocess creation and safe batch script invocation on Windows.

package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// newEnvProcess 普通程序直接接收参数数组，批处理文件则通过 cmd.exe 执行。
// 逐项加引号前先拒绝可能触发变量展开或破坏引号边界的字符。
// newEnvProcess passes argument slices directly to regular executables and invokes batch scripts through cmd.exe after rejecting characters that trigger expansion or break quoting.
func newEnvProcess(ctx context.Context, tool string, args []string) (*exec.Cmd, error) {
	ext := strings.ToLower(filepath.Ext(tool))
	if ext != ".bat" && ext != ".cmd" {
		return exec.CommandContext(ctx, tool, args...), nil
	}
	quoted := make([]string, 0, len(args)+1)
	for _, value := range append([]string{tool}, args...) {
		// 拒绝 %（环境变量展开）、引号（截断边界）以及换行（注入额外命令行）。
		// Reject % (variable expansion), double quotes (breaking quote boundaries), and CR/LF (command injection).
		if strings.ContainsAny(value, "%\"\r\n") {
			return nil, usageError("the batch file path or arguments contain characters that cmd cannot pass safely")
		}
		quoted = append(quoted, "\""+value+"\"")
	}
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		// COMSPEC 被清空时回退到系统默认 cmd.exe 位置。
		// Fall back to the default system cmd.exe path when COMSPEC is unset.
		comspec = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	c := exec.CommandContext(ctx, comspec)
	// 对批处理显式构造命令行：/d 禁用 AutoRun，/v:off 禁用延迟 !VAR! 展开，
	// /s 让 cmd 仅剥离最外层引号以保护内部成对引号的完整脚本调用。
	// Build CmdLine explicitly for batch files: /d disables AutoRun, /v:off disables delayed !VAR! expansion, and /s strips only the outer quotes so inner quoted arguments stay intact.
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: syscall.EscapeArg(comspec) + " /d /v:off /s /c \"" + strings.Join(quoted, " ") + "\""}
	return c, nil
}
