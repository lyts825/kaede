//go:build !windows && (!linux || (!amd64 && !arm64))

// 本文件在不支持原生生成器沙箱的操作系统和架构上提供拒绝回退的占位实现。
// This file provides fail-closed stubs for hosts without native generator sandbox support.

package platform

import (
	"context"
	"fmt"
	"runtime"
)

// openGeneratorSandbox 报告缺少原生生成器隔离支持的操作系统和架构，禁止退回到直接执行。
// It reports that native generator isolation is unavailable on the current OS/architecture
// and refuses to fall back to unsandboxed direct execution.
func openGeneratorSandbox(context.Context) (*generatorSandbox, error) {
	return nil, fmt.Errorf("native generator isolation is unavailable on %s/%s", runtime.GOOS, runtime.GOARCH)
}

// generatorRuntimeEnvironment 在不支持沙箱的宿主上不提供额外运行库环境。
// It returns no extra runtime library environment variables on hosts without sandbox support.
func generatorRuntimeEnvironment(string) []string { return nil }
