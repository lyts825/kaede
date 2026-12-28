// Command kaede 管理工程依赖、构建和运行。入口统一处理信号、诊断格式和进程退出码。
// Command kaede manages project dependencies, builds, and execution.
// The entrypoint uniformly handles OS signals, diagnostic formatting, and process exit codes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"kaede/internal/builtinjit"
	"kaede/internal/cli"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/wasirun"
)

// main 先根据启动文件名识别环境代理。代理需要完整的 argv，
// 若先解析 kaede 选项，就会误读本应传给编译器或其他工具的参数。
//
// main detects virtual-environment shim invocations from argv[0] first.
// Shims require the unmodified argv; parsing kaede flags beforehand would
// misinterpret arguments intended for the wrapped compiler or tool.
func main() {
	if envshim.IsShimInvocation(os.Args[0]) {
		os.Exit(envshim.Main(os.Args))
	}
	inv, err := cli.ParseInvocation(os.Args[1:])
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if err == nil {
		inv.Executable, _ = os.Executable()
		err = inv.RunContext(ctx, os.Stdout, os.Stderr)
	}
	// 下面的错误路径会直接调用 os.Exit，必须在退出前解除信号监听。
	// The error path below calls os.Exit directly, so signal notification must be stopped first.
	stop()
	if err != nil {
		code, status := cli.Classify(err)
		// 全局 JSON 诊断适用于所有错误。仅要求结果为 JSON 时，
		// 预编译包不兼容仍需输出机器可读的差异，其他错误沿用文本格式。
		// Global JSON diagnostics apply to all errors. When only result JSON is requested,
		// prebuilt incompatibilities still emit machine-readable mismatches while other errors stay text.
		if inv.JSON || inv.ResultJSON && code == "PREBUILT_INCOMPATIBLE" {
			failure := diagnostic{
				Code:   code,
				Host:   model.HostTarget(),
				Detail: err.Error(),
				Hint:   cli.ExtractHint(err, code),
			}
			if len(inv.Args) != 0 {
				failure.Command = inv.Args[0]
			}
			var target *cli.TargetError
			if errors.As(err, &target) {
				failure.Target = target.Triple
				failure.Subject = target.Subject
			}
			var mismatch *model.PrebuiltMismatch
			if errors.As(err, &mismatch) {
				failure.Compatibility = mismatch
			}
			// 保留子程序自己的退出信息。原生进程因信号终止时没有普通退出码，
			// 额外记录系统状态，便于调用方区分程序失败和外部终止。
			// Preserve the child program's exit details. Native processes killed by a signal
			// lack a normal exit code, so record the OS status to distinguish failure from termination.
			var child *exec.ExitError
			var jit *builtinjit.ExitError
			if errors.As(err, &jit) {
				exit := int(jit.Code)
				failure.ChildExit = &exit
			}
			var guest *wasirun.ExitError
			if errors.As(err, &guest) {
				exit := int(guest.Code)
				failure.ChildExit = &exit
			}
			if errors.As(err, &child) {
				exit := child.ExitCode()
				failure.ChildExit = &exit
				if exit < 0 {
					failure.ChildStatus = child.ProcessState.String()
				}
			}
			_ = json.NewEncoder(os.Stderr).Encode(failure)
		} else {
			cli.FormatDiagnostic(os.Stderr, err, inv.Color)
		}
		os.Exit(status)
	}
}

// diagnostic 是写入标准错误的结构化诊断。
// Code 为稳定错误码，Host 表示运行 kaede 的主机，Target 和 Subject 分别标识目标平台与构建对象，
// ChildExit 为空表示未取得子程序退出码，ChildStatus 记录信号终止等非普通退出状态。
//
// diagnostic is the structured JSON error payload written to stderr.
// Code is the stable error code, Host is the machine running kaede, Target and Subject
// identify the target triple and build subject, ChildExit is nil when no child exit code
// was obtained, and ChildStatus records non-normal exits such as signal termination.
type diagnostic struct {
	Compatibility *model.PrebuiltMismatch `json:"compatibility,omitempty"` // 预编译包不兼容时的机器可读差异详情 / Machine-readable mismatch details for incompatible prebuilt packages.
	Code          string                  `json:"code"`                    // 稳定错误码 / Stable error code.
	Command       string                  `json:"command,omitempty"`       // 触发错误的子命令名 / Invoked subcommand name.
	Host          string                  `json:"host,omitempty"`          // 运行 kaede 的宿主平台三元组 / Host platform triple running kaede.
	Target        string                  `json:"target,omitempty"`        // 相关目标平台三元组 / Related target platform triple.
	Subject       string                  `json:"subject,omitempty"`       // 出错的构建对象或包标识 / Build subject or package identifier.
	Detail        string                  `json:"detail"`                  // 面向人类的错误详情文本 / Human-readable error detail message.
	Hint          string                  `json:"hint,omitempty"`          // 可选的修复建议提示 / Optional remediation hint.
	ChildExit     *int                    `json:"child_exit,omitempty"`    // 子程序或 WASI 客体退出码 / Child process or WASI guest exit code.
	ChildStatus   string                  `json:"child_status,omitempty"`  // 非普通退出的系统状态（如信号终止）/ OS status for non-normal exits such as signal termination.
}
