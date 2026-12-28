//go:build linux && (amd64 || arm64)

// tool_command_linux.go 实现 Linux (amd64/arm64) 平台上基于自执行与 seccomp 的离线工具隔离启动协议。
// tool_command_linux.go implements the self-re-exec and seccomp offline tool
// isolation protocol on Linux (amd64 and arm64).

package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"unsafe"

	"kaede/internal/timings"
	"golang.org/x/sys/unix"
)

// 内部启动协议使用自执行入口和独立的状态管道。
// ExtraFiles 中第一个文件在子进程中的描述符为 3。
// The internal launch protocol uses a self-re-exec entry point and a dedicated
// status pipe; the first entry in ExtraFiles becomes fd 3 in the child process.
const (
	offlineToolArgument = "--kaede-internal-offline-tool"
	offlineToolSelf     = "/proc/self/exe"
	offlineToolStatusFD = 3
	offlineToolErrorMax = 1024
)

// RunToolCommand 为工具及其后代启用网络隔离，
// 编译所需的文件和本地管道仍可用于输入、输出和诊断。
// RunToolCommand runs a tool with network isolation enabled for the process and
// its descendants while keeping files and local pipes usable for build I/O and
// diagnostics.
func RunToolCommand(ctx context.Context, cmd *exec.Cmd) error {
	return runLinuxToolCommand(ctx, cmd, nil)
}

// runLinuxToolCommand 重新执行当前程序，在子进程中安装限制后才替换为目标工具。
// 传入生成器目录时额外启用文件系统和进程限制。
// runLinuxToolCommand re-execs the current binary so isolation rules are
// installed in the child before exec'ing the target tool. Passing generator
// paths enables additional filesystem and process restrictions.
func runLinuxToolCommand(ctx context.Context, cmd *exec.Cmd, generatorPaths []string) error {
	staged := timings.Start(ctx, timings.Sandbox)
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd.Err != nil {
		return cmd.Err
	}
	if !filepath.IsAbs(cmd.Path) || len(cmd.ExtraFiles) != 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: tool requires an absolute path and cannot inherit extra descriptors")
	}
	// 标准流也可能绑定套接字。启动前检查显式传入的文件描述符，禁止通过标准流继承已有网络连接。
	// Standard streams may be backed by sockets; inspect explicit *os.File
	// descriptors before launch to forbid inheriting live network connections.
	for _, stream := range []any{cmd.Stdin, cmd.Stdout, cmd.Stderr} {
		if f, ok := stream.(*os.File); ok {
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if info.Mode()&os.ModeSocket != 0 {
				return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: a tool cannot inherit a network socket")
			}
		}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: open tool startup pipe: %w", err)
	}
	defer reader.Close()
	tool := cmd.Path
	argv := cmd.Args
	if len(argv) == 0 {
		argv = []string{tool}
	}
	// 自执行参数布局：
	//   普通工具：[self, offlineToolArgument, tool, argv...]
	//   生成器：  [self, offlineGeneratorArgument, tools, input, output, tool, argv...]
	// Self-re-exec argument layout:
	//   regular tool: [self, offlineToolArgument, tool, argv...]
	//   generator:    [self, offlineGeneratorArgument, tools, input, output, tool, argv...]
	cmd.Path = offlineToolSelf
	if len(generatorPaths) == 0 {
		cmd.Args = append([]string{offlineToolSelf, offlineToolArgument, tool}, argv...)
	} else {
		cmd.Args = append([]string{offlineToolSelf, offlineGeneratorArgument}, generatorPaths...)
		cmd.Args = append(append(cmd.Args, tool), argv...)
	}
	cmd.ExtraFiles = []*os.File{writer}
	staged()
	commandErr := RunCommand(ctx, cmd)
	_ = writer.Close()
	// 启动错误通过单独的有界管道返回，避免与编译器自身的标准错误和退出状态混淆。
	// 首字节 's' 表示隔离规则安装失败（映射为 OFFLINE_TOOL_UNSUPPORTED），'x' 表示 exec 失败。
	// Startup failures travel over a dedicated bounded pipe so they are never
	// confused with the tool's own stderr or exit status. Leading byte 's' marks
	// sandbox setup failure (mapped to OFFLINE_TOOL_UNSUPPORTED); 'x' marks exec failure.
	status, readErr := io.ReadAll(io.LimitReader(reader, offlineToolErrorMax))
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), commandErr)
	}
	if readErr != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: read tool startup status: %w", readErr)
	}
	if len(status) != 0 {
		if status[0] == 's' {
			return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: %s", status[1:])
		}
		return fmt.Errorf("start isolated tool %s: %s", tool, status[1:])
	}
	// Path 指向 offlineToolSelf 说明失败发生在启动自执行包装进程本身而非目标工具。
	// A Path matching offlineToolSelf means launching the self-re-exec wrapper
	// itself failed rather than the target tool.
	var pathErr *os.PathError
	if errors.As(commandErr, &pathErr) && pathErr.Path == offlineToolSelf {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: launch isolated tool process: %w", commandErr)
	}
	return commandErr
}

// init 只处理内部工具启动参数。核实状态管道后将当前协程固定到系统线程，
// 在同一线程应用隔离规则并执行目标程序。
// init intercepts only internal tool-launch invocations. After verifying the
// status pipe, it pins the goroutine to an OS thread so isolation rules and
// exec run on the exact same thread.
func init() {
	if len(os.Args) < 4 || os.Args[1] != offlineToolArgument && os.Args[1] != offlineGeneratorArgument {
		return
	}
	// 校验 fd 3 确实是管道，防止外部误传内部启动参数时向无关描述符写入状态。
	// Confirm fd 3 is actually a FIFO pipe so an accidental external invocation
	// with the internal flag cannot write status bytes to an unrelated descriptor.
	var status unix.Stat_t
	if err := unix.Fstat(offlineToolStatusFD, &status); err != nil || status.Mode&unix.S_IFMT != unix.S_IFIFO {
		fmt.Fprintln(os.Stderr, "OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: missing internal tool startup pipe")
		os.Exit(125)
	}
	// 编译器继承 seccomp 过滤规则，但不能继承内部启动管道。exec 成功后写端自动关闭。
	// The tool inherits seccomp filters, not the internal status pipe; closing it
	// on exec signals clean startup to the parent.
	unix.CloseOnExec(offlineToolStatusFD)
	// 锁定当前 OS 线程，保证 no_new_privs、capset、Landlock 与 seccomp 都应用在执行 Exec 的同一线程上。
	// Pin the OS thread so no_new_privs, capset, Landlock, and seccomp apply to
	// the same thread that calls Exec.
	runtime.LockOSThread()
	args := os.Args[2:]
	generator := os.Args[1] == offlineGeneratorArgument
	if generator {
		// 生成器模式前 3 项为 tools/input/output，之后依次为 tool 与 argv。
		// In generator mode, the first 3 args are tools/input/output followed by tool and argv.
		if len(args) < 5 {
			offlineToolStartupFailed('s', errors.New("invalid native generator sandbox arguments"))
		}
		if err := confineLinuxGenerator(args[3], args[0], args[1], args[2]); err != nil {
			offlineToolStartupFailed('s', err)
		}
		args = args[3:]
	}
	if err := installLinuxToolFilter(generator); err != nil {
		offlineToolStartupFailed('s', err)
	}
	if err := unix.Exec(args[0], args[1:], os.Environ()); err != nil {
		offlineToolStartupFailed('x', err)
	}
}

// offlineToolStartupFailed 把阶段标识和截断后的错误写入启动管道，以固定状态退出。
// 调用方据首字节区分隔离配置失败和工具启动失败。
// offlineToolStartupFailed writes the stage tag and truncated error text to the
// startup pipe and exits with code 125 so the parent distinguishes sandbox setup
// errors from exec failures.
func offlineToolStartupFailed(kind byte, err error) {
	status := append([]byte{kind}, err.Error()...)
	_, _ = unix.Write(offlineToolStatusFD, status[:min(len(status), offlineToolErrorMax)])
	os.Exit(125)
}

// installOfflineToolFilter 安装适用于普通工具的离线规则，
// 不附加生成器特有的进程和文件元数据限制。
// installOfflineToolFilter installs the offline seccomp rules for regular tools
// without the extra process and metadata restrictions used for generators.
func installOfflineToolFilter() error {
	return installLinuxToolFilter(false)
}

// installLinuxToolFilter 按当前架构构造 seccomp 过滤程序，先核对系统调用架构，
// 再拒绝网络相关调用。生成器还要限制子进程、跨进程访问和文件元数据操作。
// installLinuxToolFilter builds a seccomp-BPF program for the current
// architecture, verifies seccomp_data.arch, and denies network syscalls. For
// generators it also restricts subprocesses, cross-process access, and file
// metadata operations.
func installLinuxToolFilter(generator bool) error {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	arch := uint32(unix.AUDIT_ARCH_AARCH64)
	if runtime.GOARCH == "amd64" {
		arch = unix.AUDIT_ARCH_X86_64
	}
	const load = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	const equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	const ret = unix.BPF_RET | unix.BPF_K
	deny := unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)}
	filter := []unix.SockFilter{
		// seccomp_data.arch（偏移 4）不匹配预期架构时直接终止整个进程，防止通过异构 ABI 绕过调用号过滤。
		// Kill the process immediately if seccomp_data.arch (offset 4) does not match
		// the expected ABI, preventing syscall-number bypass via alternate ABIs.
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: equal, K: arch, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0}, // seccomp_data.nr
	}
	if runtime.GOARCH == "amd64" {
		// x32 与 x86-64 共用审计架构标识，但调用号带第 30 位标记（1<<30）。
		// 5.4 以前的内核也接受未带标记的 512 至 547 号调用，此处一并拒绝。
		// x32 shares AUDIT_ARCH_X86_64 with x86-64 but sets bit 30 (1<<30) on
		// syscall numbers. Pre-5.4 kernels also accepted unflagged numbers 512–547,
		// so block both ranges.
		const atLeast = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		filter = append(filter,
			unix.SockFilter{Code: atLeast, K: 1 << 30, Jf: 1}, deny,
			unix.SockFilter{Code: atLeast, K: 512, Jf: 2},
			unix.SockFilter{Code: atLeast, K: 548, Jt: 1}, deny,
		)
	}
	blocked := []uint32{
		unix.SYS_SOCKET, unix.SYS_SOCKETPAIR, unix.SYS_CONNECT, unix.SYS_ACCEPT, unix.SYS_ACCEPT4,
		unix.SYS_BIND, unix.SYS_LISTEN, unix.SYS_SENDTO, unix.SYS_RECVFROM, unix.SYS_SENDMSG, unix.SYS_RECVMSG,
		unix.SYS_SENDMMSG, unix.SYS_RECVMMSG, unix.SYS_SHUTDOWN, unix.SYS_GETSOCKNAME, unix.SYS_GETPEERNAME,
		unix.SYS_GETSOCKOPT, unix.SYS_SETSOCKOPT,
		// io_uring 能在没有直接调用 socket 的情况下操作套接字，
		// pidfd_getfd 能复制其他进程的文件描述符，因此一并限制。
		// io_uring can operate on sockets without calling socket directly, and
		// pidfd_getfd can duplicate descriptors from other processes; block both.
		unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER, unix.SYS_PIDFD_GETFD,
	}
	if generator {
		blocked = append(blocked, unix.SYS_SETSID, unix.SYS_SETPGID, unix.SYS_UNSHARE, unix.SYS_SETNS,
			unix.SYS_PTRACE, unix.SYS_PROCESS_VM_READV, unix.SYS_PROCESS_VM_WRITEV,
			unix.SYS_OPEN_BY_HANDLE_AT, unix.SYS_KILL, unix.SYS_TKILL, unix.SYS_PIDFD_SEND_SIGNAL,
			unix.SYS_RT_SIGQUEUEINFO, unix.SYS_RT_TGSIGQUEUEINFO)
		blocked = append(blocked, linuxGeneratorMetadataSyscalls()...)
		if runtime.GOARCH == "amd64" {
			const nativeFork, nativeVfork = 57, 58
			blocked = append(blocked, nativeFork, nativeVfork)
		}
		// clone3 的标志位通过指针传入，seccomp 无法直接判断；
		// 返回 ENOSYS 让 libc 改用可检查 flags 参数（args[0] 低 32 位，小端偏移 16）的 clone 创建线程。
		// 随后两条分支分别约束 clone（仅允许带 CLONE_THREAD 的线程创建）和 tgkill（仅允许向当前进程自身 tgid==Getpid() 发送），
		// 并在分支末尾重新装载 nr（偏移 0）供后续通用拦截规则使用。
		// clone3 passes flags via a pointer that seccomp cannot inspect; return
		// ENOSYS so libc falls back to clone, whose flags (low 32 bits of args[0]
		// at little-endian offset 16) can be checked. The following branches allow
		// clone only with CLONE_THREAD and tgkill only targeting this process
		// (tgid == Getpid()), then reload nr (offset 0) for the generic deny loop.
		const argsLow = 16
		const bitsSet = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		filter = append(filter,
			unix.SockFilter{Code: equal, K: unix.SYS_CLONE3, Jf: 1},
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
			unix.SockFilter{Code: equal, K: unix.SYS_CLONE, Jf: 4},
			unix.SockFilter{Code: load, K: argsLow},
			unix.SockFilter{Code: bitsSet, K: unix.CLONE_THREAD, Jt: 1},
			deny,
			unix.SockFilter{Code: load, K: 0},
			unix.SockFilter{Code: equal, K: unix.SYS_TGKILL, Jf: 4},
			unix.SockFilter{Code: load, K: argsLow},
			unix.SockFilter{Code: equal, K: uint32(unix.Getpid()), Jt: 1},
			deny,
			unix.SockFilter{Code: load, K: 0},
		)
	}
	for _, nr := range blocked {
		filter = append(filter, unix.SockFilter{Code: equal, K: nr, Jf: 1}, deny)
	}
	filter = append(filter, unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
	program := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// 要求线程组同步安装过滤规则。即使 errno 为零，非零线程号也表示某个线程未能同步，
	// 不能继续启动。
	// Synchronize the filter across the thread group (TSYNC). Even with errno 0,
	// a non-zero return identifies a thread that failed to synchronize.
	thread, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&program)))
	runtime.KeepAlive(filter)
	if errno != 0 {
		return fmt.Errorf("install seccomp network filter: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("could not synchronize seccomp network filter with thread %d", thread)
	}
	return nil
}
