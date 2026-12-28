//go:build !unix

// invoke_other.go 提供非 Unix 平台的工具进程调用实现。
// invoke_other.go provides the tool process invocation implementation for non-Unix platforms.

package envshim

// invoke 在非 Unix 平台以子进程运行选定工具，等待结束后返回其退出状态。
//
// invoke runs the selected tool as a child process on non-Unix platforms and returns its exit status after it terminates.
func invoke(file string, args, env []string) int { return child(file, args, env) }
