// cache_remove_windows.go 实现 Windows 上安全删除已封存缓存目录树的逻辑，防重解析点穿越并兼容只读与多硬链接文件。
// cache_remove_windows.go implements safe removal of sealed cache directory trees on Windows, preventing reparse-point traversal and handling read-only and multi-hard-link files.

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// cacheEntryShare 清理所用的短期句柄允许共享读、写和删除，
// 构建时用于保护源码的句柄则通过不同的共享模式单独打开。
// cacheEntryShare permits read, write, and delete sharing on short-lived cleanup handles;
// handles that protect source trees during builds are opened separately with stricter sharing modes.
const cacheEntryShare = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// removeCacheTree 从已确认归属的根条目开始清理。先用 Lstat 判断是否为链接，
// 递归时不进入重解析目标。
// removeCacheTree removes a cache tree starting from a verified root entry.
// It inspects the root with Lstat first and never traverses into reparse-point targets during recursion.
func removeCacheTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	removal := windowsCacheRemoval{root: path}
	return removal.remove(0, path, path, isCacheLink(info.Mode()))
}

// windowsCacheRemoval 为一轮删除保存隔离根和按需建立的硬链接计数表。
// 每成功移除一个已登记名称，剩余计数就相应减少。
// windowsCacheRemoval tracks the isolated removal root and a lazily built hard-link count map for one cleanup pass.
// Each successfully unlinked registered name decrements the remaining count.
type windowsCacheRemoval struct {
	root  string                        // 本轮允许清理的隔离子树根路径 / Root path of the isolated subtree allowed to be removed in this pass
	links map[windowsCacheFileID]uint32 // 惰性统计的子树内硬链接数量，仅处理多链接只读文件时构建 / Lazily populated in-subtree hard-link counts, built only for multi-link read-only files
}

// windowsCacheFileID 用卷序列号和文件索引标识同一文件，
// 便于把目录树内的多个硬链接名称归到一起。
// windowsCacheFileID identifies a file by volume serial number and file index so multiple hard-link names within the tree map to the same entry.
type windowsCacheFileID struct{ volume, high, low uint32 }

// cacheFileID 提取 Windows 文件身份的固定字段，文件属性和路径变化不参与此映射的键计算。
// cacheFileID extracts the immutable Windows file identity fields so attribute and path changes do not affect map keys.
func cacheFileID(info windows.ByHandleFileInformation) windowsCacheFileID {
	return windowsCacheFileID{info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow}
}

// openWindowsCacheEntry 按清理流程的共享模式打开条目，
// 访问权限由检查、枚举或删除等具体操作分别指定。
// openWindowsCacheEntry opens an entry with the cleanup sharing mode and caller-specified access rights for inspection, listing, or deletion.
func openWindowsCacheEntry(parent windows.Handle, name string, access uint32) (windows.Handle, error) {
	return openWindowsEntry(parent, name, access, cacheEntryShare)
}

// openWindowsEntry 顶层按扩展绝对路径打开，子项只接受单个名称并以已打开的父目录为根。
// 两条路径都要求打开重解析点本身。
// openWindowsEntry opens top-level paths using extended absolute syntax and children using a single name relative to an open parent directory handle.
// Both paths open reparse points themselves rather than following targets.
func openWindowsEntry(parent windows.Handle, name string, access, share uint32) (windows.Handle, error) {
	if parent == 0 {
		// 顶层路径通过扩展长度前缀（\\?\）打开，BACKUP_SEMANTICS 允许打开目录句柄，
		// OPEN_REPARSE_POINT 确保打开重解析点本身而不跟随目标。
		// Open top-level paths with the extended-length prefix (\\?\); BACKUP_SEMANTICS permits directory handles,
		// and OPEN_REPARSE_POINT opens the reparse point itself without following its target.
		path, err := sourceObjectPath(name)
		if err != nil {
			return 0, err
		}
		wide, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return 0, err
		}
		return windows.CreateFile(wide, access, share, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	// 子项仅允许单个文件名，拒绝路径分隔符和冒号（拦截备用数据流 ADS 与目录穿越）。
	// Child entries must be a single filename; reject path separators and colons to block alternate data streams (ADS) and traversal.
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `:\/`) {
		return 0, fmt.Errorf("invalid cache child name %q", name)
	}
	wide, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	var attributes windows.OBJECT_ATTRIBUTES
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	attributes.RootDirectory = parent
	attributes.ObjectName = wide
	attributes.Attributes = windows.OBJ_CASE_INSENSITIVE
	options := uint32(windows.FILE_OPEN_REPARSE_POINT)
	// 纯 DELETE 权限的句柄只用于标记解除链接，不附带同步 I/O 权限与选项以免多余的权限要求导致打开失败。
	// Pure DELETE handles are used only to mark unlinking; omit synchronous I/O flags so extra access requirements do not cause open failures.
	if access != windows.DELETE {
		access |= windows.SYNCHRONIZE
		options |= windows.FILE_SYNCHRONOUS_IO_NONALERT
	}
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, access, &attributes,
		&windows.IO_STATUS_BLOCK{}, nil, 0, share, windows.FILE_OPEN,
		options, 0, 0)
	return handle, windowsCacheError(err)
}

// openSameWindowsCacheEntry 需要额外权限时重新打开条目，并比对原先记录的文件身份和类型，
// 避免把操作施加到同名替换对象。
// openSameWindowsCacheEntry reopens an entry with additional access rights and checks its identity and type against previously recorded metadata
// to avoid acting on a swapped-in object at the same name.
func openSameWindowsCacheEntry(parent windows.Handle, name string, access uint32, info windows.ByHandleFileInformation) (windows.Handle, error) {
	handle, err := openWindowsCacheEntry(parent, name, access|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, err
	}
	var actual windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &actual)
	if err == nil && !sameWindowsFile(actual, info) {
		err = fmt.Errorf("cache entry changed: %q", name)
	}
	if err != nil {
		windows.CloseHandle(handle)
		return 0, err
	}
	return handle, nil
}

// sameWindowsFile 同时核对卷、文件索引和目录及重解析点标志。
// 允许清理过程中只读等其他属性发生预期变化。
// sameWindowsFile compares volume serial, file index, and the directory and reparse-point flags.
// Other attributes such as read-only are allowed to change as expected during cleanup.
func sameWindowsFile(a, b windows.ByHandleFileInformation) bool {
	const kind = windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_REPARSE_POINT
	return a.FileAttributes&kind == b.FileAttributes&kind && a.VolumeSerialNumber == b.VolumeSerialNumber &&
		a.FileIndexHigh == b.FileIndexHigh && a.FileIndexLow == b.FileIndexLow
}

// realWindowsDirectory 只允许进入带目录属性且没有重解析标志的条目。
// realWindowsDirectory returns true only for entries marked as directories without the reparse-point flag.
func realWindowsDirectory(attributes uint32) bool {
	return attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

// isCacheLink 识别 Go 标记为符号链接或非常规的条目，清理时只删除其名称。
// isCacheLink reports whether Go classifies an entry as a symlink or irregular entry so cleanup unlinks only its name.
func isCacheLink(mode fs.FileMode) bool {
	return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// windowsCacheError 将底层 NT 状态转换成上层可通过 errors.Is 识别的 Windows 系统错误。
// windowsCacheError converts a raw NTStatus value into a Windows syscall errno recognizable by errors.Is.
func windowsCacheError(err error) error {
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// grantWindowsCacheDirectoryRemoval 只为已核实的真实目录赋予移除子项所需的权限，
// 拒绝对链接或普通文件调用此操作。
// grantWindowsCacheDirectoryRemoval grants child-removal permissions only to a verified real directory,
// refusing links and regular files.
func grantWindowsCacheDirectoryRemoval(handle windows.Handle) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if !realWindowsDirectory(info.FileAttributes) {
		return windows.ERROR_ACCESS_DENIED
	}
	acl, err := sourceACLs()
	if err != nil {
		return err
	}
	// 只更新当前打开目录的安全描述符，不把 ACL 传播到子项，以免影响可能拥有其他硬链接的文件。
	// Update only this open directory's security descriptor without propagating ACLs to children that may have external hard links.
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, acl.removable)
}

// remove 根据条目类型决定直接解除链接或先递归清理子项。常规删除失败后，
// 仅对只读且非重解析点的对象尝试兼容路径。
// remove unlinks links directly or recursively empties real directories first.
// When regular deletion fails, it tries fallback paths only for read-only non-reparse entries.
func (r *windowsCacheRemoval) remove(parent windows.Handle, name, path string, link bool) error {
	if link {
		// 不读取或打开重解析目标。即使条目属性不可读，父目录权限仍可能允许直接删除链接本身。
		// Never read or open the reparse target; parent directory rights may still allow unlinking the link entry itself even when its attributes are unreadable.
		handle, err := openWindowsCacheEntry(parent, name, windows.DELETE)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return &os.PathError{Op: "open cache link for deletion", Path: path, Err: err}
		}
		defer windows.CloseHandle(handle)
		deleteEntry := byte(1)
		if err := windowsCacheError(windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, &deleteEntry, 1, windows.FileDispositionInformation)); err != nil {
			return &os.PathError{Op: "unlink cache link", Path: path, Err: err}
		}
		return nil
	}
	const unlink = windows.DELETE | windows.FILE_READ_ATTRIBUTES
	handle, err := openWindowsCacheEntry(parent, name, unlink)
	// 若因目录被封存而缺乏 DELETE 权限，先尝试以 WRITE_DAC 打开并补授当前目录的移除权限后重试。
	// If DELETE access is denied because the directory is sealed, try opening with WRITE_DAC, grant removal permission on this directory, and retry.
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		editable, openErr := openWindowsCacheEntry(parent, name, windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
		if openErr == nil {
			fixErr := grantWindowsCacheDirectoryRemoval(editable)
			windows.CloseHandle(editable)
			if fixErr == nil {
				handle, err = openWindowsCacheEntry(parent, name, unlink)
			} else if !errors.Is(fixErr, windows.ERROR_ACCESS_DENIED) {
				err = fixErr
			}
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "open cache entry for deletion", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return &os.PathError{Op: "inspect cache entry", Path: path, Err: err}
	}
	// 后序递归：只有确认为真实目录（非重解析点）才进入清空子项，随后解除当前条目。
	// Post-order recursion: enter only verified real directories (non-reparse) to clear children before unlinking the directory itself.
	if realWindowsDirectory(info.FileAttributes) {
		if err := r.removeChildren(parent, name, path, info); err != nil {
			return err
		}
	}
	err = unlinkWindowsCacheEntry(handle, info.FileAttributes)
	if err != nil && info.FileAttributes&windows.FILE_ATTRIBUTE_READONLY != 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		err = r.removeReadonly(parent, name, info)
	}
	if err != nil {
		return &os.PathError{Op: "unlink cache entry", Path: path, Err: err}
	}
	// 同步扣减已登记的硬链接计数，使同轮后续遇到同一文件的其余链接时不会误判为子树外链接。
	// Decrement the tracked hard-link count so remaining links to the same file encountered later in this pass are not misclassified as external.
	if count := r.links[cacheFileID(info)]; count > 0 {
		r.links[cacheFileID(info)] = count - 1
	}
	return nil
}

// removeChildren 在核实过的目录句柄上枚举并逐个移除子项。
// 首次遭遇拒绝访问时可调整一次父目录权限并重试该项。
// removeChildren enumerates and removes children via a verified directory handle.
// On the first access-denied error it relaxes the parent directory DACL once and retries that child.
func (r *windowsCacheRemoval) removeChildren(parent windows.Handle, name, path string, info windows.ByHandleFileInformation) error {
	listing, err := openSameWindowsCacheEntry(parent, name, windows.FILE_LIST_DIRECTORY, info)
	if err != nil {
		return &os.PathError{Op: "open cache directory", Path: path, Err: err}
	}
	dir := os.NewFile(uintptr(listing), path)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	// 首次子项删除遭拒绝访问时，放宽一次当前父目录 DACL（赋予子项删除权）并重试该子项。
	// On the first child access denial, relax the parent directory DACL once (granting child-delete rights) and retry that child.
	adjusted := false
	for _, entry := range entries {
		childName := entry.Name()
		child := filepath.Join(path, childName)
		link := isCacheLink(entry.Type())
		err := r.remove(listing, childName, child, link)
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !adjusted {
			editable, openErr := openSameWindowsCacheEntry(parent, name, windows.WRITE_DAC, info)
			if openErr != nil {
				return errors.Join(err, openErr)
			}
			fixErr := grantWindowsCacheDirectoryRemoval(editable)
			windows.CloseHandle(editable)
			if fixErr != nil {
				return errors.Join(err, fixErr)
			}
			adjusted = true
			err = r.remove(listing, childName, child, link)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// removeReadonly 优先使用无需更改只读位的删除方式。若必须调整权限或属性，
// 先确认所有硬链接都属于当前隔离子树，再次核对句柄身份和链接数。
// removeReadonly prefers unlinking without clearing the read-only attribute.
// When permissions or attributes must be adjusted, it first verifies that all hard links reside inside the isolated subtree and rechecks identity and link count.
func (r *windowsCacheRemoval) removeReadonly(parent windows.Handle, name string, info windows.ByHandleFileInformation) error {
	// 第一阶段：先尝试携带写属性权限直接用支持忽略只读的 POSIX 语义删除，避免修改文件属性或 ACL。
	// Phase 1: attempt POSIX-semantics deletion ignoring the read-only flag with write-attributes access before altering attributes or ACLs.
	const unlinkWithAttrs = windows.DELETE | windows.FILE_WRITE_ATTRIBUTES
	writable, err := openSameWindowsCacheEntry(parent, name, unlinkWithAttrs, info)
	if err == nil {
		if unlinkErr := unlinkWindowsCacheEntry(writable, info.FileAttributes); unlinkErr == nil {
			return windows.CloseHandle(writable)
		}
		windows.CloseHandle(writable)
	}
	// 部分旧版 NTFS 即使忽略只读属性也要求写属性权限。只要文件还有隔离范围外的名称，
	// 就不能放宽其权限或清除只读位。
	// Older NTFS implementations require write-attributes access even when ignoring read-only.
	// Never loosen ACLs or clear the read-only bit if any hard link exists outside the isolated subtree.
	if !realWindowsDirectory(info.FileAttributes) && info.NumberOfLinks > 1 {
		if r.links == nil {
			r.links = make(map[windowsCacheFileID]uint32)
			if err := r.inventoryLinks(0, r.root); err != nil {
				return err
			}
		}
		if r.links[cacheFileID(info)] != info.NumberOfLinks {
			return fmt.Errorf("read-only cache file has hard links outside the isolated subtree")
		}
	}
	// 第二阶段：若最初打开被拒绝访问，为已核实归属的对象调整 DACL 后重新打开并复核链接数。
	// Phase 2: if the initial open failed with access denied, adjust the DACL on the verified entry, reopen, and recheck link count.
	if err != nil {
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		editable, err := openSameWindowsCacheEntry(parent, name, windows.WRITE_DAC, info)
		if err != nil {
			return err
		}
		fixErr := grantWindowsReadonlyRemoval(editable, info)
		windows.CloseHandle(editable)
		if fixErr != nil {
			return fixErr
		}
	}
	writable, err = openSameWindowsCacheEntry(parent, name, unlinkWithAttrs, info)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(writable)
	var current windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(writable, &current); err != nil {
		return err
	}
	if current.NumberOfLinks != info.NumberOfLinks {
		return fmt.Errorf("cache file links changed during removal")
	}
	if err := unlinkWindowsCacheEntry(writable, current.FileAttributes); err == nil {
		return nil
	}
	// 第三阶段：兼容缺少忽略只读标志的系统。前面已确认对象及其所有链接归属，时间字段保留零值，
	// 只改属性而不改时间戳；清掉只读位后若属性值为 0，必须设为 FILE_ATTRIBUTE_NORMAL。
	// Phase 3: fallback for systems lacking ignore-read-only disposition. Ownership of all links was already verified;
	// leave timestamp fields zero to update attributes only, and set FILE_ATTRIBUTE_NORMAL if clearing read-only leaves 0.
	var basic struct {
		creation, accessed, written, changed int64
		attributes, padding                  uint32
	}
	basic.attributes = current.FileAttributes &^ windows.FILE_ATTRIBUTE_READONLY
	if basic.attributes == 0 {
		basic.attributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	if err := windows.SetFileInformationByHandle(writable, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return err
	}
	return unlinkWindowsCacheEntry(writable, basic.attributes)
}

// grantWindowsReadonlyRemoval 为旧版只读条目补足清理权限。
// 普通文件须再次核对身份、链接数量及重解析标志，目录使用专用的删除权限模板。
// grantWindowsReadonlyRemoval grants cleanup permissions on legacy read-only entries.
// Regular files must pass identity, link-count, and reparse rechecks; directories use the dedicated removable ACL template.
func grantWindowsReadonlyRemoval(handle windows.Handle, info windows.ByHandleFileInformation) error {
	if realWindowsDirectory(info.FileAttributes) {
		return grantWindowsCacheDirectoryRemoval(handle)
	}
	var actual windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &actual); err != nil {
		return err
	}
	if !sameWindowsFile(info, actual) || actual.NumberOfLinks != info.NumberOfLinks || actual.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("cache file changed during removal")
	}
	acl, err := sourceACLs()
	if err != nil {
		return err
	}
	return windows.SetKernelObjectSecurity(handle, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, acl.sealed)
}

// inventoryLinks 按文件身份统计隔离子树中实际可见的硬链接名称，不跟随重解析点。
// 只有处理多链接只读对象时才需要这次额外遍历。
// inventoryLinks counts hard-link names visible inside the isolated subtree by file identity without following reparse points.
// This extra walk runs only when removing a multi-link read-only file.
func (r *windowsCacheRemoval) inventoryLinks(parent windows.Handle, name string) error {
	handle, err := openWindowsCacheEntry(parent, name, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(handle, &info)
	windows.CloseHandle(handle)
	if err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return err
	}
	if !realWindowsDirectory(info.FileAttributes) {
		if info.NumberOfLinks > 1 {
			r.links[cacheFileID(info)]++
		}
		return nil
	}
	listing, err := openSameWindowsCacheEntry(parent, name, windows.FILE_LIST_DIRECTORY, info)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(listing), name)
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := r.inventoryLinks(listing, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// unlinkWindowsCacheEntry 优先请求支持忽略只读属性的扩展删除操作。系统不支持时，
// 普通条目可用旧接口，仍为只读的条目交回上层核实后处理。
// unlinkWindowsCacheEntry prefers extended disposition with ignore-read-only semantics.
// When unsupported by the OS or filesystem, non-read-only entries fall back to the legacy API while read-only ones return for verified handling.
func unlinkWindowsCacheEntry(handle windows.Handle, attributes uint32) error {
	// 组合 POSIX 语义（立即可从命名空间解除）和忽略只读属性标志，减少并发冲突和属性修改。
	// Combine POSIX semantics (immediate namespace unlink) with ignore-read-only to reduce sharing conflicts and attribute mutation.
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	err := windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, (*byte)(unsafe.Pointer(&flags)),
		uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	// 这些 NT 状态表示底层文件系统或旧版内核不支持 FileDispositionInformationEx。
	// These NTStatus codes indicate the underlying filesystem or older kernel does not support FileDispositionInformationEx.
	switch err {
	case windows.STATUS_INVALID_INFO_CLASS, windows.STATUS_INVALID_PARAMETER, windows.STATUS_NOT_SUPPORTED:
		if attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
			return fmt.Errorf("filesystem cannot unlink a read-only cache entry without changing its attributes: %w", windowsCacheError(err))
		}
		deleteEntry := byte(1)
		err = windows.NtSetInformationFile(handle, &windows.IO_STATUS_BLOCK{}, &deleteEntry, 1, windows.FileDispositionInformation)
	}
	return windowsCacheError(err)
}
