// 本文件实现 Windows 平台基于受保护 DACL 与独占读取句柄的源码缓存封存、校验与树扫描。
// This file implements Windows source cache sealing, verification, and tree scanning using protected DACLs and pinned read handles.

package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// sourcePermissions 保存当前与旧版的封存权限，以及临时可写和可删除状态所用的安全描述符。
// 另存权限条目文本供读取时核对。
// sourcePermissions holds current and legacy sealed security descriptors alongside writable and removable ones,
// plus cached ACE text strings for comparison during verification.
type sourcePermissions struct {
	sealed, legacy, writable, removable *windows.SECURITY_DESCRIPTOR // 分别为当前封存、旧版封存、临时可写与可删除子项的安全描述符。Current sealed, legacy sealed, writable, and removable security descriptors.
	sealedACEs, legacyACEs              string                       // 预解析的封存 ACE SDDL 文本，用于跳过自动继承标志比对。Pre-parsed ACE SDDL substrings used to compare permissions while ignoring auto-inheritance flags.
}

// sourceACLs 根据当前用户 SID 生成并复用源码缓存权限模板，同时保留识别旧版缓存所需的模板。
// sourceACLs builds and caches Windows security descriptor templates for the current user SID, retaining legacy templates for backward compatibility.
var sourceACLs = sync.OnceValues(func() (sourcePermissions, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return sourcePermissions{}, err
	}
	sid := user.User.Sid.String()
	// 为缓存用户保留删除条目和写入属性的权限，方便资源管理器及 PowerShell 的 -Force 操作。
	// 目录仍禁止新建文件、新建子目录及通过父目录删除子项。
	// D:P 阻断从父目录继承；0x1200a9 为读+执行+读属性/控制+同步，0x1301a9 额外加入 DELETE 与 WRITE_ATTRIBUTES，
	// 0x1301e9 再追加 FILE_DELETE_CHILD（0x40），FA 为完全控制，SY 为 SYSTEM。
	// Keep DELETE and WRITE_ATTRIBUTES for the cache owner so Explorer and PowerShell -Force work,
	// while still blocking file/subdirectory creation and parent-driven child deletion.
	// D:P blocks inheritance; 0x1200a9 is read/execute/read-attr/control/sync, 0x1301a9 adds DELETE and WRITE_ATTRIBUTES,
	// 0x1301e9 further adds FILE_DELETE_CHILD (0x40), FA is full access, and SY is SYSTEM.
	sealed, err := windows.SecurityDescriptorFromString("D:P(A;;0x1301a9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	legacy, err := windows.SecurityDescriptorFromString("D:P(A;;0x1200a9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	writable, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + sid + ")(A;;FA;;;SY)")
	if err != nil {
		return sourcePermissions{}, err
	}
	removable, err := windows.SecurityDescriptorFromString("D:P(A;;0x1301e9;;;" + sid + ")(A;;0x1200a9;;;SY)")
	_, sealedACEs, _ := strings.Cut(sealed.String(), "(")
	_, legacyACEs, _ := strings.Cut(legacy.String(), "(")
	return sourcePermissions{
		sealed: sealed, legacy: legacy, writable: writable, removable: removable,
		sealedACEs: sealedACEs, legacyACEs: legacyACEs,
	}, err
})

// sourceObjectPath 将绝对路径转换为 Windows 扩展长度路径，区分本地路径和 UNC 路径，
// 并保留已有的扩展前缀。
// sourceObjectPath converts an absolute path into a Windows extended-length path, handling local and UNC paths
// while preserving any existing extended-length prefix.
func sourceObjectPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil || strings.HasPrefix(path, `\\?\`) {
		return path, err
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:], nil
	}
	return `\\?\` + path, nil
}

// setSourceProtection 在打开的非重解析点句柄上切换受保护的 DACL。
// 解除封存时还要恢复所有者写入属性。
// setSourceProtection swaps the protected DACL on an opened non-reparse handle;
// unsealing also restores owner write attributes.
func setSourceProtection(path string, mode fs.FileMode, seal bool) error {
	permissions, err := sourceACLs()
	if err != nil {
		return err
	}
	handle, err := openWindowsCacheEntry(0, path, windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	// 拒绝重解析点，避免把 DACL 修改误施加到符号链接或目录联接指向的外部对象。
	// Reject reparse points so DACL updates are never applied to external targets via symlinks or junctions.
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("unexpected reparse point at %q", path)
	}
	descriptor := permissions.writable
	if seal {
		// 通过 DACL 限制写入。额外设置 DOS 只读位会妨碍资源管理器删除本来允许删除的文件。
		// Enforce write restrictions through the DACL; adding the DOS read-only bit hinders Explorer from deleting otherwise removable files.
		descriptor = permissions.sealed
	}
	if err := windows.SetKernelObjectSecurity(handle,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, descriptor); err != nil {
		return err
	}
	if !seal {
		return os.Chmod(path, protectedSourceMode(mode)|0o200)
	}
	return nil
}

// verifySourceProtection 检查条目是否符合支持的任一代只读保护规则，
// 不要求调用方区分规则版本。
// verifySourceProtection checks that an entry matches any supported read-only protection layout
// without requiring callers to know the layout version.
func verifySourceProtection(path string, mode fs.FileMode) error {
	_, err := sourceProtectionVersion(path, mode)
	return err
}

// sourceProtectionVersion 读取路径对应的安全描述符，与 DOS 只读状态一起判定封存版本。
// sourceProtectionVersion fetches the path's security descriptor and pairs it with the DOS read-only flag to identify the sealing version.
func sourceProtectionVersion(path string, mode fs.FileMode) (legacy bool, err error) {
	name, err := sourceObjectPath(path)
	if err != nil {
		return false, err
	}
	actual, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	return sourceProtectionDescriptor(path, actual, mode.Perm()&0o222 == 0)
}

// sourceProtectionDescriptor 同时比对 DACL 保护位、访问控制条目与只读属性，
// 只有三者组合符合对应版本才接受。
// sourceProtectionDescriptor checks the DACL protected flag, ACE list, and read-only attribute together;
// only combinations matching a known version are accepted.
func sourceProtectionDescriptor(path string, actual *windows.SECURITY_DESCRIPTOR, readOnly bool) (legacy bool, err error) {
	permissions, err := sourceACLs()
	if err != nil {
		return false, err
	}
	control, _, err := actual.Control()
	if err != nil {
		return false, err
	}
	// Windows 应用 DACL 时可能附加自动继承的记录标志。只比较保护位和实际权限条目，
	// 忽略这类记账差异。
	// 拒绝将带 DOS 只读位的新版 DACL 或不带只读位的旧版 DACL 视为合法封存状态。
	// Windows may attach auto-inherited bookkeeping flags when applying a DACL; compare only the protected bit
	// and ACE text. Reject mismatches pairing the current DACL with DOS read-only or the legacy DACL without it.
	_, actualACEs, haveACEs := strings.Cut(actual.String(), "(")
	if haveACEs && control&windows.SE_DACL_PROTECTED != 0 {
		if !readOnly && actualACEs == permissions.sealedACEs {
			return false, nil
		}
		if readOnly && actualACEs == permissions.legacyACEs {
			return true, nil
		}
	}
	return false, fmt.Errorf("source protection changed at %q", path)
}

// verifySourceEnvelope 先从 tree 目录识别保护版本。新布局还需检查对象根和 tree.json，
// 避免新旧权限混用。
// verifySourceEnvelope detects the protection layout from the tree directory; the current layout also
// checks the outer object directory and tree.json to prevent mixing old and new permissions.
func verifySourceEnvelope(dir string) error {
	tree := filepath.Join(dir, "tree")
	info, err := os.Lstat(tree)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid source tree directory %q", tree)
	}
	legacy, err := sourceProtectionVersion(tree, info.Mode())
	if err != nil || legacy {
		return err
	}
	// 新版同时保护外层目录和清单，防止通过普通重命名替换其中的 tree 或 tree.json。
	// Current layouts also protect the outer directory and manifest to prevent swapping tree or tree.json via plain renames.
	for _, name := range []string{dir, filepath.Join(dir, "tree.json")} {
		info, err := os.Lstat(name)
		if err != nil {
			return err
		}
		if name == dir && !info.IsDir() || name != dir && !info.Mode().IsRegular() {
			return fmt.Errorf("invalid source cache entry %q", name)
		}
		legacy, err := sourceProtectionVersion(name, info.Mode())
		if err != nil {
			return err
		}
		if legacy {
			return fmt.Errorf("source protection changed at %q", name)
		}
	}
	return nil
}

// openEntry 相对父句柄打开并保留指定类型的文件或目录，先检查属性并拒绝重解析点和设备，
// 再加入待释放集合。
// openEntry opens and pins a file or directory of the expected type relative to parent,
// rejects reparse points and device nodes, and records it for later release.
func (p *sourcePins) openEntry(parent windows.Handle, name string, directory bool) (*os.File, uint32, error) {
	// 允许编译器读文件，但禁止并发删除和替换。若已有可删除句柄处于打开状态，
	// 则本次保护申请会失败。
	// Allow compilers to read while denying concurrent delete/replace; fails if a delete-capable handle is already open.
	const access = windows.FILE_READ_DATA | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL
	handle, err := openWindowsEntry(parent, name, access, windows.FILE_SHARE_READ)
	if err != nil {
		return nil, 0, fmt.Errorf("hold verified source entry %q: %w", name, err)
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	attributes := info.FileAttributes
	if err == nil && (attributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		(attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory) {
		err = fmt.Errorf("unexpected source entry type at %q", name)
	}
	if err != nil {
		windows.CloseHandle(handle)
		return nil, 0, err
	}
	file := os.NewFile(uintptr(handle), name)
	p.files = append(p.files, file)
	return file, attributes, nil
}

// verifyPinnedEntry 直接读取已固定对象的 DACL，避免按名称重新查找时验证到另一个条目。
// verifyPinnedEntry reads the DACL directly from a pinned handle so verification cannot be redirected to a different entry by name.
func verifyPinnedEntry(file *os.File, attributes uint32) (legacy bool, err error) {
	actual, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	return sourceProtectionDescriptor(file.Name(), actual, attributes&windows.FILE_ATTRIBUTE_READONLY != 0)
}

// openTree 依次固定对象根、源码目录和清单，再按布局版本验证保护属性。
// 返回清单字节及可继续遍历的源码目录句柄。
// openTree pins the object root, source tree directory, and manifest in sequence, validates protection
// per layout version, and returns the manifest bytes along with the pinned tree directory handle.
func (p *sourcePins) openTree(dir string) ([]byte, *os.File, error) {
	// 先固定外层对象根，再相对于父句柄逐级打开 tree 与 tree.json，防止路径重解析竞态。
	// Pin the outer object root first, then open tree and tree.json relative to the parent handle to prevent path-reparse races.
	object, objectAttributes, err := p.openEntry(0, dir, true)
	if err != nil {
		return nil, nil, err
	}
	root, rootAttributes, err := p.openEntry(windows.Handle(object.Fd()), "tree", true)
	if err != nil {
		return nil, nil, err
	}
	legacy, err := verifyPinnedEntry(root, rootAttributes)
	if err != nil {
		return nil, nil, err
	}
	manifest, manifestAttributes, err := p.openEntry(windows.Handle(object.Fd()), "tree.json", false)
	if err != nil {
		return nil, nil, err
	}
	if !legacy {
		for _, entry := range []struct {
			file       *os.File
			attributes uint32
		}{{object, objectAttributes}, {manifest, manifestAttributes}} {
			old, err := verifyPinnedEntry(entry.file, entry.attributes)
			if err != nil {
				return nil, nil, err
			}
			if old {
				return nil, nil, fmt.Errorf("source protection changed at %q", entry.file.Name())
			}
		}
	}
	data, err := io.ReadAll(manifest)
	return data, root, err
}

// scanTree 从已固定的父目录句柄递归打开子项，逐一校验权限和文件内容。扫描结束后保留句柄，
// 直至构建方统一释放。
// scanTree recursively opens children relative to pinned parent handles, validating protection and hashing contents.
// Handles remain pinned until the builder closes them.
func (p *sourcePins) scanTree(root *os.File) (tree, error) {
	actual := make(tree)
	names := make(map[string]string)
	hash := sha256.New()
	buffer := make([]byte, 32<<10)
	var visit func(*os.File, string) error
	// 每次遍历相对已固定的 parent 句柄打开子项并校验 DACL，避免期间目录项被替换。
	// Open each child relative to the pinned parent handle and verify its DACL to prevent entry replacement during traversal.
	visit = func(parent *os.File, prefix string) error {
		entries, err := parent.ReadDir(-1)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := path.Join(prefix, entry.Name())
			if err := checkPath(names, name); err != nil {
				return err
			}
			if !entry.IsDir() && !entry.Type().IsRegular() {
				return fmt.Errorf("unsupported tree entry: %s", name)
			}
			file, attributes, err := p.openEntry(windows.Handle(parent.Fd()), entry.Name(), entry.IsDir())
			if err != nil {
				return err
			}
			if _, err := verifyPinnedEntry(file, attributes); err != nil {
				return err
			}
			if entry.IsDir() {
				actual[name] = treeEntry{Kind: directoryEntry}
				if err := visit(file, name); err != nil {
					return err
				}
				continue
			}
			// 只暴露 Read 接口以复用整次扫描的缓冲区，
			// 避免 io.CopyBuffer 为每个文件改走 os.File.WriteTo 路径。
			// Expose only io.Reader to reuse the single scan buffer instead of letting io.CopyBuffer fall back to os.File.WriteTo per file.
			if _, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
				return err
			}
			actual[name] = treeEntry{Kind: fileEntry, SHA256: hex.EncodeToString(hash.Sum(nil))}
			hash.Reset()
		}
		return nil
	}
	return actual, visit(root, "")
}
