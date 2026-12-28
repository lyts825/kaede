// daemon.go 实现 kaede daemon 子命令（start/stop/status/serve）及 --daemon 构建转发入口。
// daemon.go implements the kaede daemon subcommands (start/stop/status/serve) and the --daemon build forwarding entry point.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"kaede/internal/platform"
	"kaede/internal/version"
)

// daemonCommand 按缓存目录选取本机服务端点。serve 在当前进程监听，
// 其余操作作为客户端启动、查询或停止服务，并统一输出状态。
// daemonCommand selects the local endpoint from the cache directory; serve listens in the current process while other subcommands act as clients to start, inspect, or stop the daemon and report status.
func daemonCommand(ctx context.Context, parent command, args []string, inv Invocation, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		commandHelp(out, parent, inv.Color, len(args) == 1 && args[0] == "--help")
		return nil
	}
	sub, ok := lookupSubcommand(parent, args[0])
	if !ok {
		return withHint(usageError("unknown daemon subcommand %q", args[0]), suggestSubcommand("daemon", args[0], subcommandNames(parent)))
	}
	o, err := parse(sub, args[1:])
	if err != nil {
		return err
	}
	if o.help {
		commandHelp(out, sub, inv.Color, o.helpLong)
		return nil
	}
	if len(o.positional) > 0 {
		return usageError("Usage: kaede %s", sub.usage)
	}
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	e, err := localEndpoint(cache)
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	// 优先使用入口记录的可执行路径，缺失时向操作系统查询当前进程路径以供子进程或身份摘要使用。
	// Prefer the executable path recorded on inv; fall back to os.Executable for child spawning and identity digests.
	exe := inv.Executable
	if exe == "" {
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	// serve 在当前进程内阻塞监听并运行常驻构建服务。
	// serve runs the daemon listener in the current process.
	if sub.name == "serve" {
		return phase("DAEMON_UNAVAILABLE", e.serve(ctx, exe))
	}
	var status daemonStatus
	switch sub.name {
	case "start":
		status, err = e.start(ctx, exe)
	case "status", "stop":
		status, err = e.status(ctx, sub.name)
	}
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	if o.values["json"] != "" {
		return writeJSON(out, status)
	}
	if !status.Running {
		_, err = fmt.Fprintln(out, "The local build daemon is stopped")
		return err
	}
	_, err = fmt.Fprintf(out, "Local build daemon is running (%s %s, PID %d)\nCache directory %s\nBuilds processed: %d, in progress: %d, cached preprocessing results: %d, reused: %d\n",
		status.Edition, status.Version, status.PID, status.Cache, status.Builds, status.Active, status.Headers, status.Reused)
	return err
}

// status 查询或请求停止服务。服务不存在视为已停止，
// 收到停止响应后还要等到生命周期租约释放，确保可安全重启。
// status queries or requests shutdown of the daemon. A missing service is treated as stopped, and stop waits until the lifecycle lease is released so a restart is safe.
func (e daemonEndpoint) status(ctx context.Context, operation string) (daemonStatus, error) {
	r, err := e.call(ctx, daemonRequest{Operation: operation}, io.Discard, io.Discard)
	if errors.Is(err, errDaemonStopped) {
		return daemonStatus{Cache: e.cache, Edition: version.Edition, Version: version.String()}, nil
	}
	if err != nil {
		return daemonStatus{}, err
	}
	if r.Status == nil {
		return daemonStatus{}, errors.New("missing daemon status response")
	}
	if operation == "stop" {
		// stop 响应发出时服务端可能仍在清理密钥与监听器，获取并释放独占租约可等待其完全退出。
		// The server may still be cleaning up its key and listener after replying to stop; acquiring and releasing the exclusive lease waits for full exit.
		release, err := platform.LeaseFile(ctx, e.lease, platform.ExclusiveLease)
		if err != nil {
			return daemonStatus{}, err
		}
		if err := release(); err != nil {
			return daemonStatus{}, err
		}
	}
	return *r.Status, nil
}

// start 先尝试复用已有实例，再启动独立子进程。通过状态请求确认就绪，
// 直到服务可用、进程退出、超时或调用方取消。
// start tries to reuse an existing daemon before spawning a detached child process, then polls status until it is ready, exits, times out, or ctx is canceled.
func (e daemonEndpoint) start(ctx context.Context, exe string) (daemonStatus, error) {
	status, err := e.status(ctx, "status")
	if err != nil || status.Running {
		return status, err
	}
	cmd := exec.Command(exe, "daemon", "serve", "--cache-dir", e.cache)
	cmd.Dir = e.dir
	platform.Detach(cmd)
	// 子进程不继承控制终端、输入流或调用方管道。取得生命周期租约并能通过端点认证后，
	// 才算启动成功。
	// The child does not inherit the controlling terminal, stdin, or caller pipes; startup succeeds only after it acquires the lease and passes endpoint authentication.
	if err := cmd.Start(); err != nil {
		return status, err
	}
	// 以 35ms 间隔轮询状态直到服务就绪，最多等待 10s；超时或调用方取消时强杀子进程。
	// Poll status every 35ms for up to 10s until ready; kill the child on timeout or caller cancellation.
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	ticker := time.NewTicker(35 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			status, err = e.status(ctx, "status")
			if err == nil && status.Running {
				return status, nil
			}
		case reason := <-finished:
			// 同时启动的另一个客户端可能已抢先建立服务。即使本次子进程退出，
			// 也先检查能否使用已运行的实例。
			// A concurrent client may have won the race to start the daemon; check for an active instance even if our child exited.
			if active, err := e.status(ctx, "status"); err == nil && active.Running {
				return active, nil
			}
			return status, fmt.Errorf("daemon failed to start (%v). Run kaede daemon serve to see the error", reason)
		case <-timer.C:
			_ = cmd.Process.Kill()
			return status, fmt.Errorf("daemon startup timed out. Run kaede daemon serve to see the error")
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return status, ctx.Err()
		}
	}
}

// daemonBuildCommand 将构建参数、工作目录和环境身份发送给本机服务。
// 服务端返回的构建错误保留自身诊断码，连接故障另归为服务不可用。
// daemonBuildCommand forwards build arguments, working directory, and environment identity to the local daemon, preserving server build diagnostic codes while mapping transport errors to DAEMON_UNAVAILABLE.
func daemonBuildCommand(ctx context.Context, inv Invocation, o options, out, errOut io.Writer) error {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	e, err := localEndpoint(cache)
	if err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	identity, err := daemonIdentity(inv.Executable)
	if err != nil {
		return err
	}
	// inv.Args[0] 是 "build"，仅转发其后的子命令参数；环境与可执行文件只传递摘要而非原文。
	// inv.Args[0] is "build", so forward only trailing arguments; transmit digests instead of raw environment values or binaries.
	req := daemonRequest{Operation: "build", Args: inv.Args[1:], Dir: dir, Environment: daemonEnvironment(), Identity: identity, Color: inv.Color, DiagnosticJSON: inv.JSON, ResultJSON: inv.ResultJSON}
	r, err := e.call(ctx, req, out, errOut)
	if errors.Is(err, errDaemonStopped) {
		return withHint(phase("DAEMON_UNAVAILABLE", err), "run kaede daemon start with the same cache directory, or omit --daemon to build directly")
	}
	// r.Code 为空但 err 非空说明故障发生在传输/协议层而非服务端返回的构建错误。
	// An empty r.Code with a non-nil err indicates a transport or protocol failure rather than a build error returned by the server.
	if r.Code == "" && err != nil {
		return phase("DAEMON_UNAVAILABLE", err)
	}
	return err
}
