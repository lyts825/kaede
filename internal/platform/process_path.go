// 本文件在启动子进程前统一调整工作目录与可执行文件路径，并在失败或结束时汇总别名清理。
// This file prepares child process working directory and executable paths and aggregates alias cleanup.

package platform

import (
	"errors"
	"os/exec"
	"path/filepath"
)

// PrepareProcessPaths 调整启动时使用的工作目录和可执行文件路径，
// 保留编译输入输出参数的绝对路径。调用方应在进程结束后调用非空清理函数。
// It adjusts cmd.Dir and cmd.Path for process launch while preserving absolute paths in compiler arguments.
// Callers must invoke the returned non-nil cleanup function after the process exits.
func PrepareProcessPaths(cmd *exec.Cmd, toolRoot string) (func() error, error) {
	dir, closeDir, err := ShortProcessPath(cmd.Dir, filepath.Dir(cmd.Dir))
	if err != nil {
		return nil, err
	}
	// 可执行文件路径失败时先回收已创建的工作目录别名，避免临时目录泄漏。
	// If shortening the executable path fails, clean up the working-directory alias first.
	path, closePath, err := executableProcessPath(cmd.Path, toolRoot)
	if err != nil {
		if closeDir != nil {
			err = errors.Join(err, closeDir())
		}
		return nil, err
	}
	// 仅在调用方沿用可执行文件路径作为 argv[0] 时同步替换，保留显式指定的程序名。
	// Only update argv[0] when it matches cmd.Path so explicitly customized program names are preserved.
	if len(cmd.Args) != 0 && cmd.Args[0] == cmd.Path {
		cmd.Args[0] = path
	}
	cmd.Dir, cmd.Path = dir, path
	if closeDir == nil {
		return closePath, nil
	}
	if closePath == nil {
		return closeDir, nil
	}
	// 合并两处别名清理并保留双方错误，避免先出错跳过另一个临时目录。
	// Combine both cleanup callbacks and preserve errors from both so neither temporary directory is skipped.
	return func() error { return errors.Join(closePath(), closeDir()) }, nil
}
