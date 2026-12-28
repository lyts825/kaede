//go:build linux

// 本文件在 Linux 上为非交互式命令建立独立进程组以支持整组终止，并保留前台交互命令的终端归属。
// This file puts non-interactive commands in a separate process group on Linux for group termination while keeping foreground interactive commands attached to the terminal.

package platform

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// startCommand 在 Linux 上为非交互式命令创建独立进程组，取消时通过负进程号终止整个组。
// 交互式命令只直接终止子进程。
// It places non-interactive commands in their own process group on Linux so cancellation kills
// the entire group via a negative PID; interactive commands kill only the direct child.
func startCommand(cmd *exec.Cmd) (terminate func() error, release func(), err error) {
	foreground := false
	// TIOCGPGRP 仅在标准输入关联控制终端时成功，据此识别前台交互命令。
	// TIOCGPGRP succeeds only when stdin is tied to a controlling terminal, identifying interactive foreground commands.
	if input, ok := cmd.Stdin.(*os.File); ok {
		_, ttyErr := unix.IoctlGetInt(int(input.Fd()), unix.TIOCGPGRP)
		foreground = ttyErr == nil
	}
	if !foreground {
		// 复制已有 SysProcAttr 以保留调用方设置，再启用独立进程组。
		// Copy any existing SysProcAttr to preserve caller options before enabling Setpgid.
		attrs := syscall.SysProcAttr{Setpgid: true}
		if cmd.SysProcAttr != nil {
			attrs = *cmd.SysProcAttr
			attrs.Setpgid = true
		}
		cmd.SysProcAttr = &attrs
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	if foreground {
		// 让交互式子进程留在前台组以便读取控制终端。键盘中断也会直接送达该组。
		// Keep interactive children in the foreground group so they can read the terminal and receive keyboard interrupts.
		return func() error {
			err := cmd.Process.Kill()
			if errors.Is(err, os.ErrProcessDone) {
				return nil
			}
			return err
		}, func() {}, nil
	}
	return func() error {
		// 负 PID 表示向整个进程组发送 SIGKILL；ESRCH 说明进程组已全部退出。
		// A negative PID sends SIGKILL to the entire process group; ESRCH means the group has already exited.
		err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		return err
	}, func() {}, nil
}
