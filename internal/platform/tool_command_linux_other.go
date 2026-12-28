//go:build linux && !amd64 && !arm64

// tool_command_linux_other.go 为不支持 seccomp 网络隔离规则的 Linux 架构提供降级拒绝实现。
// tool_command_linux_other.go provides a fallback stub that refuses to run
// isolated tools on Linux architectures without seccomp isolation rules.

package platform

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

// RunToolCommand 在未提供对应架构隔离规则的 Linux 宿主上拒绝启动工具，
// 已取消的请求优先报告上下文错误。
// RunToolCommand refuses to start tools on Linux hosts lacking isolation rules
// for the current architecture, returning the context error first if canceled.
func RunToolCommand(ctx context.Context, _ *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: Linux network isolation is unavailable on %s", runtime.GOARCH)
}
