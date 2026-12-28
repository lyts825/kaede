//go:build !windows && !unix

// 本文件在既非 Windows 也非 Unix 的宿主上提供私有目录与进程分离的占位实现。
// This file provides stub implementations of private directory checks and process detachment on other hosts.

package platform

import (
	"errors"
	"os/exec"
)

// PrivateDirectory 在无法确认目录私有性的宿主上返回不支持，避免调用方依赖未经验证的权限。
// It returns errors.ErrUnsupported on hosts where directory privacy cannot be verified.
func PrivateDirectory(path string) error { return errors.ErrUnsupported }

// Detach 在缺少独立会话支持的宿主上保留默认启动属性。
// It is a no-op that preserves default launch attributes when session detachment is unavailable.
func Detach(cmd *exec.Cmd) {}
