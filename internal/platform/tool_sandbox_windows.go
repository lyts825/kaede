// tool_sandbox_windows.go 定义 WindowsToolSandbox 及会话创建、暂存目录 ACL 设置与关闭回收逻辑。
// tool_sandbox_windows.go defines WindowsToolSandbox along with session setup,
// staging directory ACL creation, and teardown logic.

package platform

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// queryToolDevice 查询盘符对应的实际设备路径，
// 供工作盘分配和清理时判断映射是否已被占用或更换。
// queryToolDevice queries the backing device path for a DOS drive letter so
// allocation and cleanup can detect occupied or reassigned mappings.
var queryToolDevice = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryDosDeviceW")

// WindowsToolSandbox 管理一次本地 AppContainer 会话和临时工作盘。宿主通过 Root 暂存文件，
// 子进程通过映射后的 Drive 访问相同内容。
// WindowsToolSandbox manages a local AppContainer session and its temporary
// work drive. The host stages files under Root while child processes access the
// same directory through the mapped Drive.
type WindowsToolSandbox struct {
	Root, Drive string       // Root 为宿主暂存目录路径，Drive 为映射后的本地盘符（如 "Z:\"）。/ Host staging path and mapped local drive root (e.g. "Z:\").
	user, app   *windows.SID // user 为宿主用户 SID，app 为本次会话专用的 AppContainer SID。/ Host user SID and session-specific AppContainer SID.
	session     string       // 会话根路径（含所有权、配置与盘符恢复记录）。/ Session root holding ownership, profile, and drive receipts.
	lease       func() error // 释放会话目录租约的回调。/ Callback releasing the session directory lease.
	unmap       func() error // 释放盘符预留互斥句柄的回调（实际解除映射由会话清理完成）。/ Releases the drive mutex handle (unmapping runs during session cleanup).
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.RWMutex // 活动操作持有读锁，Close 取消后获取写锁以串行化清理。/ Held for read by active ops; Close cancels then locks for write.
	closed      bool
}

// OpenWindowsToolSandbox 为当前用户创建独立的暂存目录、不带额外能力的 AppContainer 和临时工作盘。
// 无需更改工程目录的 ACL 或防火墙，初始化中途失败会释放已经取得的资源。
// OpenWindowsToolSandbox provisions an isolated staging directory, a
// capability-less AppContainer profile, and a temporary work drive for the
// current user without modifying project ACLs or firewall rules. Partial
// initialization failures release already acquired resources.
func OpenWindowsToolSandbox(ctx context.Context) (_ *WindowsToolSandbox, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, toolSandboxUnavailable("identify Windows user", err)
	}
	// 工作盘映射依赖用户本地的设备命名空间，不能用 LocalSystem 身份建立会话。
	// Work-drive mapping requires a per-user local device namespace and cannot
	// run under LocalSystem.
	if user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return nil, toolSandboxUnavailable("identify Windows user", errors.New("tool staging requires a local user drive namespace"))
	}
	name := windowsToolPrefix + strings.ToLower(rand.Text())
	sy := &WindowsToolSandbox{user: user.User.Sid}
	sy.ctx, sy.cancel = context.WithCancel(ctx)
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, sy.Close())
		}
	}()
	sy.session, sy.lease, err = openWindowsToolSession(ctx, name, sy.user)
	if err != nil {
		return nil, toolSandboxUnavailable("reserve Windows tool staging", err)
	}
	sy.app, err = createWindowsToolProfile(sy.session, name)
	if err != nil {
		return nil, toolSandboxUnavailable("create Windows AppContainer", err)
	}
	root := filepath.Join(sy.session, windowsToolStage)
	if err := sy.mkdir(root, false); err != nil {
		return nil, toolSandboxUnavailable("create private Windows tool staging", err)
	}
	sy.Root = root
	if err := sy.mkdir(filepath.Join(root, "work"), true); err != nil {
		return nil, toolSandboxUnavailable("create writable Windows tool staging", err)
	}
	sy.Drive, sy.unmap, err = mapWindowsToolStage(ctx, sy.session, sy.user)
	if err != nil {
		return nil, toolSandboxUnavailable("assign private Windows work drive", err)
	}
	return sy, nil
}

// MkdirReadOnly 创建工具只能读取和执行的直接子目录，宿主用户仍能在其中填充暂存文件。
// MkdirReadOnly creates a direct child directory that the tool can only read
// and execute while the host user remains able to populate staged files.
func (s *WindowsToolSandbox) MkdirReadOnly(path string) error { return s.mkdirChild(path, false) }

// MkdirWritable 为编译器生成的状态创建一个可由工具写入的直接子目录。
// MkdirWritable creates a direct child directory writable by the tool for
// compiler-generated state and outputs.
func (s *WindowsToolSandbox) MkdirWritable(path string) error { return s.mkdirChild(path, true) }

// mkdirChild 只允许在活动会话根下创建直接子目录，防止把沙箱专用权限施加到外部路径。
// mkdirChild permits creating only direct children of the active session root
// so sandbox ACLs can never be applied to external paths.
func (s *WindowsToolSandbox) mkdirChild(path string, writable bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Dir(filepath.Clean(path)), s.Root) {
		return fmt.Errorf("Windows tool directory %q must be a direct child of the session root", path)
	}
	return s.mkdir(path, writable)
}

// mkdir 在创建目录时设置受保护且可继承的访问控制表与低完整性标签，
// 按用途为本会话的容器授予读取执行权或完全访问权。
// mkdir creates path with a protected, inheritable DACL and low integrity label,
// granting the session's AppContainer either read/execute or full control.
func (s *WindowsToolSandbox) mkdir(path string, writable bool) error {
	rights := "GRGX"
	if writable {
		rights = "GA"
	}
	// SDDL 含义：D:P 保护 DACL 仅授予 SYSTEM(GA)、当前用户(GA) 和会话 AppContainer(GRGX 或 GA)；
	// SACL 中的 (ML;OICI;NW;;;LW) 为可继承的低完整性标签（Low + NO_WRITE_UP），
	// 允许低完整性 AppContainer 按 DACL 正常读写该目录（默认中等完整性目录会拒绝低完整性写入），
	// 并阻止更低完整性级别的写入。
	// SDDL breakdown: D:P protects the DACL granting SYSTEM(GA), owner(GA), and
	// the session AppContainer (GRGX or GA). SACL (ML;OICI;NW;;;LW) attaches an
	// inheritable low integrity label (Low + NO_WRITE_UP) so the low-integrity
	// AppContainer can write according to the DACL (medium-integrity directories
	// deny low-integrity writes) while blocking writes to higher levels.
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)(A;OICI;%s;;;%s)S:(ML;OICI;NW;;;LW)",
		s.user, s.user, rights, s.app))
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: desc}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	name, err := windowsPath(path)
	if err != nil {
		return err
	}
	return windows.CreateDirectory(name, &attrs)
}

// Close 先取消运行中的工具，再回收盘符、容器配置与暂存目录，重复关闭不会再次释放资源。
// Close cancels running tools, then tears down the work drive, AppContainer
// profile, and staging directory. Subsequent calls are no-ops.
func (s *WindowsToolSandbox) Close() error {
	// 运行中的命令持有读锁。先发出取消信号再等待写锁，避免清理和等待命令结束相互阻塞。
	// Active commands hold the read lock; cancel before waiting for the write
	// lock to avoid deadlocking cleanup against running tools.
	s.cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var result error
	if s.unmap != nil {
		// 先释放盘符预留句柄，随后会话清理才能重新取得互斥对象并核对实际映射。
		// Release the drive mutex handle first so session cleanup can re-acquire
		// it and verify the live mapping before removal.
		result = s.unmap()
	}
	if s.session != "" {
		result = errors.Join(result, removeWindowsToolSession(s.session, s.user), s.lease())
	}
	if s.app != nil {
		result = errors.Join(result, windows.FreeSid(s.app))
	}
	return result
}

// appContainerResult 将 Windows 配置接口返回值按 32 位 HRESULT 显示，零值表示调用成功。
// appContainerResult formats a Windows AppContainer API return value as a
// 32-bit HRESULT, returning nil on zero.
func appContainerResult(status uintptr) error {
	if uint32(status) == 0 {
		return nil
	}
	return fmt.Errorf("HRESULT 0x%08x", uint32(status))
}

// toolSandboxUnavailable 保留失败操作和底层原因，统一向上层报告离线执行环境不可用。
// toolSandboxUnavailable wraps an operation and cause in the standard
// OFFLINE_TOOL_UNSUPPORTED error prefix.
func toolSandboxUnavailable(operation string, err error) error {
	return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: network isolation unavailable: %s: %w", operation, err)
}
