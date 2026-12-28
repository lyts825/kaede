// wasi.go 提供 WASI 专属命令行选项判定以及直接运行已有 WASM 文件的辅助函数。
//
// wasi.go provides WASI-specific option predicates and the helper for running
// an existing WASM artifact directly.

package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/wasirun"
)

// vmOptions 检查是否设置运行时限制或 WASI 专属选项，
// 用于排除与仅构建、脚本执行等模式冲突的参数。
//
// vmOptions reports whether any runtime limit or WASI-only flag is set, used
// to reject flags incompatible with build-only or script modes.
func (o options) vmOptions() bool {
	return o.timeout > 0 || o.wasiOnlyOptions()
}

// wasiOnlyOptions 识别只有 WASI 引擎才能处理的参数。超时另行判断，
// 因为本机测试同样支持限时。
//
// wasiOnlyOptions identifies flags handled exclusively by the WASI engine.
// Timeout is checked separately because native tests also support timeouts.
func (o options) wasiOnlyOptions() bool {
	return o.values["engine"] != "" || o.values["wasm-cache"] != "" || o.maxThreads > 0 || o.hasGrants()
}

// hasGrants 汇总环境变量和各级目录授权，任意一类非空就需要按显式权限请求处理。
//
// hasGrants reports whether any environment variable or filesystem directory
// grant (read, write, or manage) was explicitly requested.
func (o options) hasGrants() bool {
	return len(o.grants.Env)+len(o.grants.Read)+len(o.grants.Write)+len(o.grants.Manage) > 0
}

// runWASI 直接运行已有 WASM 文件并透传程序参数、授权和策略文件，
// 失败时附上运行器识别的目标及文件名。
//
// runWASI executes an existing WASM file directly, forwarding arguments, grants,
// and the optional KAEDE_WASI_POLICY file. Errors are wrapped with the detected
// target triple and basename.
func runWASI(ctx context.Context, file string, o options, out, errOut io.Writer) error {
	target, err := wasirun.RunTarget(ctx, file, wasirun.Options{
		Engine: wasirun.Engine(o.values["engine"]), PersistentCache: o.values["wasm-cache"] != "",
		Args: o.forward, Stdin: os.Stdin, Stdout: out, Stderr: errOut, Timeout: o.timeout, MaxThreads: o.maxThreads, Grants: o.grants, PolicyFile: os.Getenv("KAEDE_WASI_POLICY"),
	})
	if err != nil {
		return &TargetError{Triple: target, Subject: filepath.Base(file), cause: err}
	}
	return nil
}
