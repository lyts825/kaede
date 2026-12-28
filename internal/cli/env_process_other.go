//go:build !windows

// env_process_other.go 提供非 Windows 平台下直接启动环境子进程的实现。
// env_process_other.go provides direct environment subprocess creation on non-Windows platforms.

package cli

import (
	"context"
	"os/exec"
)

// newEnvProcess 在非 Windows 平台直接以参数数组启动环境程序，保留各个参数的边界，
// 无需经过 Shell 解释。
// newEnvProcess launches the environment program directly with an argument slice on non-Windows platforms, preserving argument boundaries without shell interpretation.
func newEnvProcess(ctx context.Context, tool string, args []string) (*exec.Cmd, error) {
	return exec.CommandContext(ctx, tool, args...), nil
}
