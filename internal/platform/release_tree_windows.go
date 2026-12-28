// release_tree_windows.go 实现 Windows 平台上带受保护 AppContainer 读取权限的发布目录创建与链接校验。
// release_tree_windows.go implements creation and verified linking of release
// directories on Windows with protected AppContainer read/execute ACLs.

package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CreateReleaseDirectory 仅为已验证的公开发布文件创建新目录，
// 并在创建时授予 AppContainer 读取和执行权限。
// 保留默认中等完整性级别，保护 DACL 免受父目录变更影响。
// 此授权不能应用到用户现有安装、缓存父目录或项目。
// CreateReleaseDirectory creates a new directory strictly for verified public
// release files and grants AppContainer read-and-execute access at creation
// time. It preserves the default medium integrity level and protects the DACL
// from parent directory changes. This grant must not be applied to existing
// user installations, cache parent directories, or project directories.
func CreateReleaseDirectory(path string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	// SDDL 说明：O:%s 指定属主为当前用户；D:P 保护 DACL 阻止父目录继承；
	// OICI 使权限同时继承给子对象与子容器；SY/当前用户获得完全控制(GA)，
	// AC(所有应用包/AppContainer)仅获得读取与执行(GRGX)。
	// SDDL breakdown: O:%s sets the current user as owner; D:P protects the DACL
	// from parent inheritance; OICI propagates ACEs to child objects and
	// containers; SYSTEM (SY) and the current user receive full control (GA),
	// while ALL APPLICATION PACKAGES (AC) receive read and execute (GRGX) only.
	desc, err := windows.SecurityDescriptorFromString(fmt.Sprintf(
		"O:%sD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;%s)(A;OICI;GRGX;;;AC)", sid, sid))
	if err != nil {
		return err
	}
	name, err := windowsPath(path)
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: desc}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	if err := windows.CreateDirectory(name, &attrs); err != nil {
		// 文件系统不支持 ACL 时仍可创建目录，后续由各会话分别暂存工具。
		// On filesystems without ACL support, fall back to a plain directory;
		// each sandbox session will stage its own tool copy instead.
		if err == windows.ERROR_NOT_SUPPORTED || err == windows.ERROR_INVALID_FUNCTION {
			return os.Mkdir(path, 0o700)
		}
		return err
	}
	return nil
}

// LinkReleaseTree 将调用方已验证并持有租约的工具链映射到当前会话。
// 旧版安装或权限布局不符合预期时返回 false，由调用方改用隔离副本。
// LinkReleaseTree links a caller-verified, leased toolchain directory into the
// current sandbox session. It returns false for legacy layouts or unexpected
// ACLs so the caller can fall back to staging an isolated copy.
func (s *WindowsToolSandbox) LinkReleaseTree(target string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// 拒绝相对路径和 UNC 路径，并在会话读锁下核验目录，防止关闭与链接操作并发。
	// Reject relative and UNC paths, and validate under the session read lock
	// so Close cannot race with directory aliasing.
	if s.ctx.Err() != nil || !filepath.IsAbs(target) || strings.HasPrefix(target, "\\\\") {
		return false
	}
	// private 传 false：发布树 DACL 允许包含第 3 个应用包 ACE，具体布局在下方逐项校验。
	// Pass private=false because release trees carry a third AppContainer ACE
	// whose exact layout is verified below.
	h, err := openOwnedWindowsToolDir(target, s.user, false)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	desc, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	control, _, err := desc.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	acl, _, err := desc.DACL()
	if err != nil || acl == nil || acl.AceCount != 3 {
		return false
	}
	// 逐项检查恰好三个可继承的允许条目（无额外 ACE），并要求系统、当前用户及所有应用包各至少匹配一次，
	// 确保不会因重复主体挤掉必需项；其中应用包的权限掩码必须恰为读取和执行。
	// Verify there are exactly three inheritable allow ACEs (no extras) covering
	// SYSTEM, the current user, and ALL APPLICATION PACKAGES at least once each,
	// preventing duplicate principals from displacing a required entry. The
	// AppContainer mask must be strictly generic read and execute.
	var packages, system, owner bool
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil || ace == nil ||
			ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE ||
			ace.Header.AceFlags != windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		switch {
		case sid.IsWellKnown(windows.WinBuiltinAnyPackageSid):
			packages = ace.Mask == windows.FILE_GENERIC_READ|windows.FILE_GENERIC_EXECUTE
		case sid.IsWellKnown(windows.WinLocalSystemSid):
			system = true
		case sid.Equals(s.user):
			owner = true
		}
	}
	return packages && system && owner && createDirectoryAlias(filepath.Join(s.Root, "tool"), target) == nil
}
