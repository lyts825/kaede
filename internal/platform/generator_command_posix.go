//go:build linux && (amd64 || arm64)

// 本文件在 Linux (amd64/arm64) 上创建基于独立临时目录的原生生成器沙箱布局。
// This file sets up the native generator sandbox directory layout on Linux (amd64/arm64).

package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// openGeneratorSandbox 在解析过的临时根目录下分开创建工具、输入和输出目录。
// 初始化失败立即清理，成功后由调用方在运行结束时关闭。
// It creates separate tool, input, and output directories under a symlink-resolved temporary root.
// Initialization failures clean up immediately; on success, the caller closes the sandbox when done.
func openGeneratorSandbox(ctx context.Context) (_ *generatorSandbox, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp("", "kaede-native-generator-")
	if err != nil {
		return nil, err
	}
	// 失败路径通过 errors.Join 合并清理临时根目录时可能产生的错误。
	// On any initialization error, join cleanup errors from removing the temporary root.
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, RemoveAll(temp))
		}
	}()
	// 规范化临时根目录中的符号链接（如 /tmp 别名），确保后续 Landlock 规则绑定到真实路径。
	// Resolve symlinks in the temporary root (such as /tmp aliases) so Landlock rules bind to the real path.
	root, err := filepath.EvalSymlinks(temp)
	if err != nil {
		return nil, err
	}
	// 组装沙箱目录与路径映射；Linux 上直接使用真实路径，关闭时删除整个根目录。
	// Populate sandbox paths and hooks; Linux passes real paths directly and removes root on close.
	sandbox := &generatorSandbox{tools: filepath.Join(root, "tool"), input: filepath.Join(root, "input"), output: filepath.Join(root, "output"),
		argument: func(path string) string { return path }, close: func() error { return RemoveAll(root) }}
	// 以仅属主可访问的 0700 权限创建隔离的 tool、input 和 output 子目录。
	// Create isolated tool, input, and output subdirectories restricted to the current owner (0700).
	for _, dir := range []string{sandbox.tools, sandbox.input, sandbox.output} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, err
		}
	}
	// 通过受限运行器启动生成器，只向其开放上述三个目录对应的最小权限。
	// Execute the generator via the confined runner scoped to the three sandbox directories.
	sandbox.run = func(ctx context.Context, cmd *exec.Cmd) error {
		return runConfinedGenerator(ctx, cmd, sandbox.tools, sandbox.input, sandbox.output)
	}
	return sandbox, nil
}
