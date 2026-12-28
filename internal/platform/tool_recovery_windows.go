// tool_recovery_windows.go 实现 Windows 工具沙箱私有会话目录的创建、租约管理、归属校验与崩溃恢复清理。
// tool_recovery_windows.go implements private session directory creation,
// leasing, ownership/ACL verification, and crash-recovery cleanup for Windows
// tool sandboxes.

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 会话名、归属记录和暂存目录各有固定格式，供新进程在清理异常退出的会话前识别并验证。
// Session names, ownership receipts, and staging directories use fixed names
// and formats so new processes can recognize and verify crashed sessions before
// cleaning them up.
const (
	windowsToolPrefix  = "kaede-tool-"
	windowsToolReceipt = "owner"
	windowsToolStage   = "stage"
)

// getWindowsToolACE 逐条读取 Windows 访问控制列表中的权限项，
// 供恢复流程核验目录是否仍由预期用户控制。
// getWindowsToolACE reads individual ACE entries from a Windows DACL so
// recovery can verify the directory remains controlled by the expected user.
var getWindowsToolACE = windows.NewLazySystemDLL("advapi32.dll").NewProc("GetAce")

// openWindowsToolSession 在用户本地配置目录中建立私有会话区，尝试回收已失效的会话，
// 然后为本次命令创建新会话。
// openWindowsToolSession initializes the private session area under LocalAppData,
// attempts to reclaim stale sessions, and starts a new session for this run.
func openWindowsToolSession(ctx context.Context, name string, owner *windows.SID) (string, func() error, error) {
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", nil, err
	}
	local, err = CanonicalPath(local)
	if err != nil {
		return "", nil, err
	}
	// 拒绝 UNC 或未绑定本地盘符的漫游路径，确保后续映射工作盘和 ACL 校验都在本地卷上执行。
	// Reject UNC or drive-less roaming paths so work-drive mapping and ACL
	// checks always operate on a local volume.
	if volume := filepath.VolumeName(local); len(volume) != 2 || volume[1] != ':' {
		return "", nil, fmt.Errorf("Windows tool sessions require a local profile path: %s", local)
	}
	base := filepath.Join(local, "kaede-tool-sessions")
	if err := mkdirPrivateWindowsToolDir(base, owner); err != nil && !errors.Is(err, os.ErrExist) {
		return "", nil, err
	}
	// 固定目录句柄（不共享删除）直至遍历恢复结束，防止扫描期间被并发替换。
	// Pin the directory handle (no DELETE share) until recovery finishes so the
	// directory cannot be replaced concurrently during enumeration.
	pin, err := openOwnedWindowsToolDir(base, owner, true)
	if err != nil {
		return "", nil, err
	}
	defer windows.CloseHandle(pin)
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if entry.IsDir() && validWindowsToolSessionName(entry.Name()) {
			// 旧会话若仍被占用或无法验证归属，留待以后重试，不因此阻塞新命令。
			// Leave busy or unverifiable stale sessions for later retries rather
			// than blocking new commands.
			_ = recoverWindowsToolSession(filepath.Join(base, entry.Name()), owner)
		}
	}
	return beginWindowsToolSession(base, name, owner)
}

// beginWindowsToolSession 创建会话私有目录并持有目录租约，
// 在返回前写入绑定当前用户和随机会话名的所有权记录。
// beginWindowsToolSession creates a private session directory, acquires its
// lease, and writes the ownership receipt bound to owner and name before
// returning.
func beginWindowsToolSession(base, name string, owner *windows.SID) (string, func() error, error) {
	session := filepath.Join(base, name)
	if err := mkdirPrivateWindowsToolDir(session, owner); err != nil {
		return "", nil, err
	}
	release, acquired, err := TryDirectoryLease(session)
	if err != nil || !acquired {
		return "", nil, errors.Join(err, fmt.Errorf("cannot lease new tool session %s", session))
	}
	if err := WriteFile(filepath.Join(session, windowsToolReceipt), windowsToolReceiptBytes(name, owner), 0o600); err != nil {
		return "", nil, errors.Join(err, release())
	}
	return session, release, nil
}

// validWindowsToolSessionName 只识别固定前缀及 26 个小写 Base32 字符（对应 rand.Text() 输出）
// 组成的会话名，防止清理无关目录。
// validWindowsToolSessionName accepts only names formed from the fixed prefix
// and 26 lowercase Base32 characters (rand.Text() output) so unrelated
// directories are never touched.
func validWindowsToolSessionName(name string) bool {
	random, ok := strings.CutPrefix(name, windowsToolPrefix)
	return ok && len(random) == 26 && !strings.ContainsFunc(random, func(c rune) bool {
		return (c < 'a' || c > 'z') && (c < '2' || c > '7')
	})
}

// windowsToolReceiptBytes 按固定版本、用户 SID 和目录名编码所有权记录，恢复时逐字节比对。
// windowsToolReceiptBytes encodes the versioned ownership receipt containing
// the owner SID and session name for byte-exact verification during recovery.
func windowsToolReceiptBytes(name string, owner *windows.SID) []byte {
	return []byte("kaede-windows-tool-session-v1\n" + owner.String() + "\n" + name + "\n")
}

// recoverWindowsToolSession 先验证目录归属并固定其句柄，再尝试获取目录租约。
// 仍在使用的会话不会被清理。
// recoverWindowsToolSession verifies and pins the directory before attempting
// to lease it; sessions still in use are left intact.
func recoverWindowsToolSession(session string, owner *windows.SID) error {
	if !validWindowsToolSessionName(filepath.Base(session)) {
		return fmt.Errorf("unexpected Windows tool session name: %q", session)
	}
	pin, err := openOwnedWindowsToolDir(session, owner, true)
	if err != nil {
		return err
	}
	release, acquired, err := TryDirectoryLease(session)
	if err != nil || !acquired {
		return errors.Join(err, windows.CloseHandle(pin))
	}
	return errors.Join(removePinnedWindowsToolSession(session, owner, pin), release())
}

// removeWindowsToolSession 在调用方已持有会话租约时清理当前会话，
// 重新核对目录名、所有者和私有权限。
// removeWindowsToolSession cleans up the current session while the caller holds
// its lease, re-verifying the name, owner, and private DACL.
func removeWindowsToolSession(session string, owner *windows.SID) error {
	if !validWindowsToolSessionName(filepath.Base(session)) {
		return fmt.Errorf("unexpected Windows tool session name: %q", session)
	}
	pin, err := openOwnedWindowsToolDir(session, owner, true)
	if err != nil {
		return err
	}
	return removePinnedWindowsToolSession(session, owner, pin)
}

// removePinnedWindowsToolSession 保持目录句柄直到内部资源清理结束。
// 只有清理和关闭均成功后才删除空会话目录。
// removePinnedWindowsToolSession holds the pinned handle until internal
// resources are cleared, removing the empty directory only after both succeed.
func removePinnedWindowsToolSession(session string, owner *windows.SID, pin windows.Handle) error {
	err := clearWindowsToolSession(session, owner)
	if err = errors.Join(err, windows.CloseHandle(pin)); err != nil {
		return err
	}
	return Remove(session)
}

// clearWindowsToolSession 核对所有权记录后依次撤销盘符、回收容器配置并清理暂存目录，
// 最后删除所有权记录，方便中途失败后继续恢复。
// clearWindowsToolSession verifies the ownership receipt, then removes the work
// drive, AppContainer profile, and staging directory, deleting the receipt last
// so interrupted cleanups can be resumed later.
func clearWindowsToolSession(session string, owner *windows.SID) error {
	// 通过 os.OpenRoot 限定后续读取与删除都停留在会话目录内。
	// Scope all subsequent reads and removals inside the session directory via os.OpenRoot.
	root, err := os.OpenRoot(session)
	if err != nil {
		return err
	}
	defer root.Close()
	expected := string(windowsToolReceiptBytes(filepath.Base(session), owner))
	data, err := readWindowsToolReceipt(root, windowsToolReceipt, int64(len(expected)))
	if err != nil || data != expected {
		return fmt.Errorf("unverifiable Windows tool session receipt in %s", session)
	}
	if err := recoverWindowsToolDrive(root, session, owner); err != nil {
		return err
	}
	if err := recoverWindowsToolProfile(root, session); err != nil {
		return err
	}
	stage := filepath.Join(session, windowsToolStage)
	// stage 目录额外包含 AppContainer ACE 与低完整性标签，此处仅核验属主和非重解析点（private=false）。
	// RemoveAll 前须先关闭该句柄，因为 openOwnedWindowsToolDir 未共享 DELETE。
	// The stage directory carries an extra AppContainer ACE and low integrity
	// label, so verify only owner and non-reparse status (private=false). Close
	// the handle before RemoveAll because openOwnedWindowsToolDir omits DELETE share.
	stageHandle, err := openOwnedWindowsToolDir(stage, owner, false)
	if err == nil {
		if err := windows.CloseHandle(stageHandle); err != nil {
			return err
		}
		if err := retryFileOperation(func() error { return root.RemoveAll(windowsToolStage) }); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return root.Remove(windowsToolReceipt)
}

// readWindowsToolReceipt 从已打开的会话根读取固定长度的常规文件，
// 拒绝末级链接和长度异常的恢复记录。
// readWindowsToolReceipt reads a fixed-size regular file from the open session
// root, rejecting trailing links and receipts of unexpected length.
func readWindowsToolReceipt(root *os.Root, name string, size int64) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return "", fmt.Errorf("invalid Windows tool receipt %s", name)
	}
	data, err := root.ReadFile(name)
	return string(data), err
}

// mkdirPrivateWindowsToolDir 创建由指定用户拥有的目录，
// 只为该用户与系统授予可继承的完整权限，阻止从父目录继承额外授权。
// mkdirPrivateWindowsToolDir creates a directory owned by owner with a
// protected, inheritable DACL granting full control only to SYSTEM and owner.
func mkdirPrivateWindowsToolDir(path string, owner *windows.SID) error {
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)", owner, owner))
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

// openOwnedWindowsToolDir 打开目录本身并核实所有者及必要的私有权限，排除重解析点。
// 句柄不共享删除，调用方应在检查或清理完成后关闭。
// openOwnedWindowsToolDir opens the directory itself (rejecting reparse points)
// and verifies its owner and optional private DACL. The handle omits DELETE
// sharing; callers must close it after inspection or cleanup.
func openOwnedWindowsToolDir(path string, owner *windows.SID, private bool) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return 0, err
	}
	// 仅允许共享读和写（不含 FILE_SHARE_DELETE），在句柄存活期间固定目录防止被重命名或替换；
	// FILE_FLAG_OPEN_REPARSE_POINT 确保检查针对目录本身。
	// Share read and write only (no FILE_SHARE_DELETE) to pin the directory
	// against rename/replacement while open; FILE_FLAG_OPEN_REPARSE_POINT ensures
	// checks inspect the directory itself.
	h, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err == nil &&
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 &&
		windowsToolDirOwner(h, owner, private) {
		return h, nil
	}
	_ = windows.CloseHandle(h)
	return 0, fmt.Errorf("unverifiable Windows tool directory ownership: %s", path)
}

// windowsToolDirOwner 先核对所有者 SID。私有目录还要求 DACL 受保护、恰有两个允许条目，
// 且主体仅限当前用户或本地系统。
// windowsToolDirOwner verifies the owner SID; when private is true it also
// requires a protected DACL with exactly two allow ACEs restricted to owner and
// LocalSystem.
func windowsToolDirOwner(h windows.Handle, owner *windows.SID, private bool) bool {
	desc, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	actual, _, err := desc.Owner()
	if err != nil || !actual.Equals(owner) {
		return false
	}
	if !private {
		return true
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := desc.DACL()
	if err != nil || acl == nil || acl.AceCount != 2 || getWindowsToolACE.Find() != nil {
		return false
	}
	// 镜像 Win32 ACCESS_ALLOWED_ACE 头部；kind == 0 表示 ACCESS_ALLOWED_ACE_TYPE。
	// allowedACE mirrors the Win32 ACCESS_ALLOWED_ACE header; kind == 0 denotes
	// ACCESS_ALLOWED_ACE_TYPE.
	type allowedACE struct {
		kind, flags byte
		size        uint16
		mask, sid   uint32
	}
	for i := uint16(0); i < acl.AceCount; i++ {
		var ace *allowedACE
		ok, _, _ := getWindowsToolACE.Call(uintptr(unsafe.Pointer(acl)), uintptr(i), uintptr(unsafe.Pointer(&ace)))
		if ok == 0 || ace == nil || ace.kind != 0 {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.sid))
		if !sid.Equals(owner) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
			return false
		}
	}
	return true
}
