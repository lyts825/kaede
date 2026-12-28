// 本文件在 Windows 平台上实现私有目录创建与核验，以及无窗口后台子进程分离。
// This file implements private directory creation/verification and detached hidden launches on Windows.

package platform

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// PrivateDirectory 为当前用户创建私有目录。已有目录只验证所有者和访问控制表，
// 保留原有权限。父目录应由用户控制或为系统临时目录。
// It creates a private directory owned by the current user; if it already exists, it verifies
// the owner and DACL while preserving existing permissions. The parent should be user-controlled or temp.
func PrivateDirectory(path string) error {
	// 获取当前进程令牌的用户 SID，用于创建和校验目录所有权。
	// Retrieve the current process token user SID to create and verify directory ownership.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	// 若目录已存在，仍通过 openOwnedWindowsToolDir 核验所有者、非重解析点及受保护的私有 DACL。
	// If the directory already exists, openOwnedWindowsToolDir still validates owner, non-reparse, and protected DACL.
	if err := mkdirPrivateWindowsToolDir(path, sid); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	dir, err := openOwnedWindowsToolDir(path, sid, true)
	if err != nil {
		return err
	}
	return windows.CloseHandle(dir)
}

// Detach 以隐藏窗口、无控制台和独立进程组的方式启动后台子进程，
// 避免弹出控制台窗口或收到父进程组的控制台中断信号。
// It launches a background child process with a hidden window, no console, and a new process group
// to prevent console popups and parent console control signals.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
}
