//go:build unix

// invoke_posix.go 提供 Unix 平台的工具进程替换调用实现。
// invoke_posix.go provides the tool process exec-replacement implementation for Unix platforms.

package envshim

import (
	"fmt"
	"os"
	"syscall"
)

// invoke 在 Unix 上用真实工具替换当前进程。成功后不再返回，只有替换失败时才打印诊断。
//
// invoke replaces the current process with the real tool on Unix via syscall.Exec. It does not return on success and prints a diagnostic only if exec fails.
func invoke(file string, args, env []string) int {
	err := syscall.Exec(file, append([]string{file}, args...), env)
	fmt.Fprintln(os.Stderr, err)
	return 5
}
