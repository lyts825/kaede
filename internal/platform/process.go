// 本文件提供可随上下文取消并尽量终止整棵子进程树的命令执行入口。
// This file provides context-aware command execution that terminates the entire process group on cancellation.

package platform

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// RunCommand 启动命令并在取消时尽可能终止整个进程组。调用方应使用同一上下文创建 cmd，
// 不可取消的上下文直接走标准执行路径。
// It runs cmd and terminates the entire process group on context cancellation; callers should create
// cmd with the same context, and non-cancelable contexts use cmd.Run directly.
func RunCommand(ctx context.Context, cmd *exec.Cmd) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// 上下文不可取消时无需创建进程组或注册取消回调，直接执行即可。
	// When ctx cannot be canceled, skip process-group wiring and invoke cmd.Run directly.
	if ctx.Done() == nil {
		return cmd.Run()
	}
	// 主进程可能已经退出，后代进程却仍持有标准流。禁用默认单进程 Cancel，由下方回调统一终止进程组，
	// 并限制等待继承管道关闭的时间。
	// Descendants may keep stdio pipes open after the leader exits. Disable default single-process Cancel
	// so the callback below kills the group, and bound the wait for inherited pipes to close.
	cmd.Cancel = nil
	cmd.WaitDelay = time.Second
	terminate, release, err := startCommand(cmd)
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	defer release()
	// 注册异步取消回调，在上下文结束时触发进程组终止并把结果传回 Wait 之后。
	// Register an async callback that terminates the process group on cancellation and reports its result.
	stopped := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { stopped <- terminate() })
	err = cmd.Wait()
	// stop() 返回 false 表示取消回调已开始执行，须等它收尾后再让 defer release() 释放进程组/作业句柄，
	// 并将终止错误一并返回。
	// If stop() returns false, the callback is already running; wait for it before defer release() frees
	// the process group/job handle, and join any termination error into the return value.
	if stop() {
		return err
	}
	return errors.Join(ctx.Err(), err, <-stopped)
}
