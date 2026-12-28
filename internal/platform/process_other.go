//go:build !windows && !linux

// 本文件在非 Windows、非 Linux 宿主上提供离线工具隔离拒绝与基础子进程启动实现。
// This file provides offline-tool refusal and basic single-process startup on non-Windows, non-Linux hosts.

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

// RunToolCommand 在无法隔离网络访问的宿主上拒绝执行要求离线运行的工具。
// It refuses to run tools requiring offline execution on hosts that cannot isolate network access.
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	return errors.New("OFFLINE_TOOL_UNSUPPORTED: this host cannot isolate toolchain subprocesses from the network")
}

// startCommand 在没有进程组实现的平台上只终止直接子进程。子进程已退出视为取消完成。
// It kills only the direct child process on platforms without process-group support,
// treating os.ErrProcessDone as a completed cancellation.
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return func() error {
		err := cmd.Process.Kill()
		if errors.Is(err, os.ErrProcessDone) {
			return nil
		}
		return err
	}, func() {}, nil
}
