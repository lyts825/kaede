//go:build !windows

// sandbox_other.go 为非 Windows 平台提供 nativeToolSandbox 的空实现占位，
// 使共用执行器无需在各处分支处理平台差异即可继续常规工具调用。
// sandbox_other.go provides no-op nativeToolSandbox stubs on non-Windows platforms so the shared
// executor can proceed with standard tool invocations without platform branching.

package build

import (
	"context"
	"io"
)

// nativeToolSandbox 在非 Windows 构建中保留统一的暂存区结构，无需维护 Windows 工具会话。
// nativeToolSandbox keeps the shared staging layout on non-Windows builds without managing a Windows tool session.
type nativeToolSandbox struct{}

// close 使共用的暂存区清理流程能够在没有 Windows 会话时直接结束。
// close lets shared staging cleanup succeed immediately when no Windows tool session exists.
func (*nativeToolSandbox) close() error { return nil }

// sandboxCommand 返回未处理，让执行器继续走当前平台的常规工具启动流程。
// sandboxCommand reports unhandled so the executor falls back to the platform's regular tool launch path.
func (b executor) sandboxCommand(context.Context, string, string, []string, io.Writer, io.Writer) (bool, error) {
	return false, nil
}
