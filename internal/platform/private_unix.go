//go:build unix

// 本文件在 Unix 平台上实现私有目录校验与子进程独立会话分离。
// This file implements private directory verification and session detachment on Unix platforms.

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// PrivateDirectory 创建或核实仅当前有效用户可用的目录。
// 既有条目必须是本人所有、权限恰为 0700 的真实目录。
// It creates or verifies a directory accessible only to the current effective user;
// an existing entry must be a real directory owned by the caller with mode 0700.
func PrivateDirectory(path string) error {
	// 允许目录已存在，随后统一通过 Lstat 校验实际属性。
	// Allow the directory to already exist and verify its actual metadata via Lstat below.
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	// 使用 Lstat 拒绝末级符号链接，并严格要求权限位恰为 0700 且属主为当前有效用户。
	// Use Lstat to reject a trailing symlink and strictly require mode 0700 owned by the effective UID.
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0700 || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("expected a private, user-owned directory %s", path)
	}
	return nil
}

// Detach 让子进程建立独立会话，脱离调用方的控制终端。
// It starts the child process in its own session, detached from the caller's controlling terminal.
func Detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
