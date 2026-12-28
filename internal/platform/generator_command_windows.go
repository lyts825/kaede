// 本文件在 Windows 上复用应用容器工具沙箱构建原生生成器隔离环境。
// This file reuses the Windows AppContainer tool sandbox to isolate native generators.

package platform

import (
	"context"
	"errors"
	"path/filepath"
)

// openGeneratorSandbox 复用 Windows 工具沙箱，工具和输入目录对应用容器只读，
// 工作目录用于写入输出。传给子进程的路径换成会话映射的盘符。
// It reuses the Windows tool sandbox with read-only tool and input directories for the AppContainer
// and a writable work directory for output, translating child process paths onto the session drive.
func openGeneratorSandbox(ctx context.Context) (_ *generatorSandbox, resultErr error) {
	session, err := OpenWindowsToolSandbox(ctx)
	if err != nil {
		return nil, err
	}
	// 初始化失败时关闭沙箱会话并保留关闭错误。
	// Close the sandbox session on error and preserve any close failure.
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, session.Close())
		}
	}()
	// output 复用会话预建的可写 work 目录；tools 和 input 在下方单独设为只读。
	// output reuses the session's pre-created writable work directory; tools and input are made read-only below.
	sandbox := &generatorSandbox{tools: filepath.Join(session.Root, "tool"), input: filepath.Join(session.Root, "input"), output: filepath.Join(session.Root, "work"),
		argument: func(path string) string {
			// 把宿主暂存路径翻译为子进程可见的映射盘符路径。
			// Translate host staging paths into the mapped drive paths visible inside the child process.
			relative, _ := filepath.Rel(session.Root, path)
			return filepath.Join(session.Drive, relative)
		}, close: session.Close, run: session.runGenerator}
	// 以只读 ACL 创建 tools 与 input 目录，防止生成器篡改自身工具或输入。
	// Create tools and input as read-only directories so the generator cannot modify its tools or inputs.
	for _, dir := range []string{sandbox.tools, sandbox.input} {
		if err := session.MkdirReadOnly(dir); err != nil {
			return nil, err
		}
	}
	return sandbox, nil
}

// generatorRuntimeEnvironment 这里不额外设置运行库搜索变量，
// 可执行文件与运行库已暂存到同一目录。
// It returns no extra runtime library search variables because executables and DLLs are staged together.
func generatorRuntimeEnvironment(string) []string { return nil }
