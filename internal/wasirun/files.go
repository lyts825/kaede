// files.go 实现受 os.Root 边界约束的 WASI 文件系统适配器，区分只读、可写与可管理挂载权限。
// files.go implements an os.Root-confined WASI filesystem adapter enforcing read-only, writable, and managed mount permissions.

package wasirun

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	sys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	wasi "github.com/tetratelabs/wazero/sys"
)

// rootFS 将应用文件操作限制在已打开的目录根下，分别控制内容写入和条目管理。
// 未实现的操作（包括创建链接）沿用 ENOSYS。
// rootFS confines application file operations within an opened directory root, separating content writes from entry management.
// Unimplemented operations (including link creation) keep returning ENOSYS.
type rootFS struct {
	sys.UnimplementedFS
	root     *os.Root // 已打开的受限目录根句柄，防止通过符号链接越出挂载边界。Opened confined directory root handle preventing symlink escapes beyond the mount boundary.
	writable bool     // 是否允许写入、创建、截断、追加和建立子目录。Whether writing, creating, truncating, appending, and creating subdirectories are allowed.
	managed  bool     // 是否允许改名、删除文件和目录以及修改时间戳（授权时已蕴含 writable）。Whether rename, unlink, rmdir, and utimens are allowed (implies writable at grant time).
}

// localPath 先拒绝父目录分量和宿主路径语法，
// 再清理 WASI 保留的尾斜杠及目录描述符拼出的 ./file，防止清理时抹去越界意图。
// localPath rejects parent-directory components and host path syntax first,
// then cleans WASI trailing slashes and ./file prefixes produced by dirfd resolution so cleaning cannot mask escape attempts.
func localPath(name string) (string, sys.Errno) {
	// 必须先拦截绝对路径、跨平台分隔符、冒号、NUL 以及任意 ".." 分量，
	// 避免后续 path.Clean 消解 "a/../b" 而掩盖越界意图。
	// Absolute paths, backslashes, colons, NULs, and any ".." element must be rejected up front
	// so path.Clean cannot fold "a/../b" and hide an escape attempt.
	if name == "" || name[0] == '/' || strings.ContainsAny(name, "\\:\x00") {
		return "", sys.EPERM
	}
	for elem := range strings.SplitSeq(name, "/") {
		if elem == ".." {
			return "", sys.EPERM
		}
	}
	clean := path.Clean(name)
	if !fs.ValidPath(clean) || !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", sys.EPERM
	}
	return filepath.FromSlash(clean), 0
}

// entry 同时携带经过验证的本地相对路径和可选的文件信息。不存在的创建目标仍可有合法路径。
// entry carries both a validated local relative path and optional file metadata; nonexistent creation targets still retain a valid path.
type entry struct {
	name string // 校验后的本地相对路径。Validated local relative path.
	fs.FileInfo
}

// lookup 先检查路径和文件类型，拒绝设备、命名管道等非常规对象。
// 目标不存在时保留校验过的名称，供 O_CREAT 或重命名使用。
// lookup validates the path and file type, rejecting non-regular entries such as devices and named pipes.
// When the target does not exist, it preserves the validated name for O_CREAT or rename operations.
func (r *rootFS) lookup(name string, follow bool) (entry, sys.Errno) {
	file, errno := localPath(name)
	if errno != 0 {
		return entry{}, errno
	}
	stat := r.root.Lstat
	if follow {
		stat = r.root.Stat
	}
	st, err := stat(file)
	if err != nil {
		return entry{name: file}, sys.UnwrapOSError(err)
	}
	if !st.Mode().IsRegular() && !st.IsDir() {
		return entry{}, sys.EPERM
	}
	if !st.IsDir() && strings.HasSuffix(name, "/") {
		return entry{}, sys.ENOTDIR
	}
	return entry{file, st}, 0
}

// stat 复用路径和类型检查，把宿主文件元数据转换为 WASI 的 Stat_t。
// stat reuses path and type checks and converts host file metadata into WASI Stat_t.
func (r *rootFS) stat(name string, follow bool) (wasi.Stat_t, sys.Errno) {
	st, errno := r.lookup(name, follow)
	if errno != 0 {
		return wasi.Stat_t{}, errno
	}
	return wasi.NewStat_t(st.FileInfo), 0
}

// Stat 在已打开的目录根内跟随链接，返回目标文件或目录的元数据。
// Stat follows symlinks within the opened directory root and returns metadata for the target file or directory.
func (r *rootFS) Stat(name string) (wasi.Stat_t, sys.Errno) { return r.stat(name, true) }

// Lstat 不跟随末级链接。链接本身不属于允许的常规文件或目录，检查时会被拒绝。
// Lstat does not follow the final symlink; symlinks themselves are not allowed regular files or directories and are rejected by lookup.
func (r *rootFS) Lstat(name string) (wasi.Stat_t, sys.Errno) { return r.stat(name, false) }

// Readlink 保留 libc 所需的导入接口，但不泄露宿主链接目标。
// 通过检查的常规文件和目录按非链接返回 EINVAL。
// Readlink preserves the import expected by libc without leaking host symlink targets.
// Validated regular files and directories return EINVAL as non-links.
func (r *rootFS) Readlink(name string) (string, sys.Errno) {
	if _, errno := r.lookup(name, false); errno != 0 {
		return "", errno
	}
	return "", sys.EINVAL
}

// opener 把受目录根限制的打开操作适配为 fs.FS，供 WASI 的通用文件包装器使用。
// opener adapts a root-confined open closure to fs.FS for use with WASI's generic file adapter.
type opener func(string) (fs.File, error)

// Open 将适配器的打开请求交给闭包，路径和标志的实际校验由闭包完成。
// Open forwards the adapter's open request to the closure, which performs path and flag validation.
func (f opener) Open(name string) (fs.File, error) { return f(name) }

// OpenFile 将 WASI 打开标志转换为宿主标志。创建、截断和追加也会改变内容，均要求可写挂载。
// 新建文件向宿主请求 0600 权限。
// OpenFile translates WASI open flags to host flags. Creation, truncation, and append all mutate content and therefore require a writable mount.
// Newly created files request mode 0600 from the host.
func (r *rootFS) OpenFile(name string, flag sys.Oflag, perm fs.FileMode) (sys.File, sys.Errno) {
	write := flag&(sys.O_TRUNC|sys.O_CREAT|sys.O_WRONLY|sys.O_RDWR|sys.O_APPEND) != 0
	if write && !r.writable {
		return nil, sys.EROFS
	}
	flags := os.O_RDONLY
	if flag&sys.O_RDWR != 0 {
		flags = os.O_RDWR
	} else if flag&sys.O_WRONLY != 0 {
		flags = os.O_WRONLY
	}
	if flag&sys.O_TRUNC != 0 {
		flags |= os.O_TRUNC
	}
	if flag&sys.O_CREAT != 0 {
		flags |= os.O_CREATE
	}
	if flag&sys.O_EXCL != 0 {
		flags |= os.O_EXCL
	}
	if flag&sys.O_APPEND != 0 {
		flags |= os.O_APPEND
	}
	if flag&(sys.O_SYNC|sys.O_DSYNC) != 0 {
		flags |= os.O_SYNC
	}
	directory := flag&sys.O_DIRECTORY != 0 || strings.HasSuffix(name, "/")
	// 保存首次打开得到的底层 *os.File，供 writableFile 直接执行 Truncate/Sync，避免按路径重开。
	// Retain the underlying *os.File from the initial open so writableFile can call Truncate/Sync directly without reopening by path.
	var opened *os.File
	// AdaptFS 首次打开和重置目录读取位置时会调用 Open。每次都校验应用传入的原始名称，
	// 避免适配器的路径清理掩盖非法分量。
	// AdaptFS calls Open both on initial open and when rewinding directories. Always validate the raw application name
	// so adapter path cleaning cannot mask illegal components.
	adapter := sysfs.AdaptFS{FS: opener(func(string) (fs.File, error) {
		st, errno := r.lookup(name, flag&sys.O_NOFOLLOW == 0)
		// 仅允许在显式 O_CREAT 且非目录请求时忽略目标不存在错误，其余错误原样中止。
		// Ignore ENOENT only for explicit O_CREAT non-directory opens; propagate all other errors as-is.
		if errno != 0 && !(errno == sys.ENOENT && flags&os.O_CREATE != 0 && !directory) {
			return nil, errno
		}
		if st.FileInfo != nil {
			if directory && !st.IsDir() {
				return nil, sys.ENOTDIR
			}
			if write && st.IsDir() {
				return nil, sys.EISDIR
			}
		}
		f, err := r.root.OpenFile(st.name, flags, 0600)
		if opened == nil {
			opened = f
		}
		return f, err
	})}
	f, errno := adapter.OpenFile(name, flag, perm)
	if errno != 0 {
		return nil, errno
	}
	if write {
		return &writableFile{File: f, handle: opened, appendMode: flags&os.O_APPEND != 0}, 0
	}
	return f, 0
}

// writableFile 保留通用适配器的读写和定位行为，通过同一个已打开的句柄补齐截断和同步操作，
// 避免按路径重新打开时指向其他对象。
// writableFile preserves the generic adapter's read/write/seek behavior and adds truncate/sync via the same open handle,
// avoiding reopening a different object by path.
type writableFile struct {
	sys.File            // 适配器返回的通用文件包装（负责读写、定位与关闭）。Generic file wrapper from the adapter (handles read, write, seek, and close).
	handle     *os.File // 同一次打开获得的宿主文件句柄，用于直接执行 Truncate/Sync。Host file handle from the same open, used directly for Truncate/Sync.
	appendMode bool     // 打开时是否启用了追加模式。Whether append mode was requested at open time.
}

// Truncate 拒绝负长度，其余请求交由原始句柄执行，并转换为 WASI 错误码。
// Truncate rejects negative sizes, delegates valid requests to the original handle, and maps errors to WASI errnos.
func (f *writableFile) Truncate(size int64) sys.Errno {
	if size < 0 {
		return sys.EINVAL
	}
	return sys.UnwrapOSError(f.handle.Truncate(size))
}

// IsAppend 返回打开时记录的追加模式，供 WASI 判断写入位置。
// IsAppend reports the append mode recorded at open time so WASI can determine write positioning.
func (f *writableFile) IsAppend() bool { return f.appendMode }

// Sync 将文件数据和元数据一并同步到宿主存储。
// Sync flushes both file data and metadata to host storage.
func (f *writableFile) Sync() sys.Errno { return sys.UnwrapOSError(f.handle.Sync()) }

// Datasync 使用完整同步实现数据同步请求，沿用相同的错误转换。
// Datasync implements data sync using a full Sync with the same errno conversion.
func (f *writableFile) Datasync() sys.Errno { return f.Sync() }

// Mkdir 允许可写挂载创建子目录，校验相对路径后以 0700 申请权限。
// Mkdir allows writable mounts to create subdirectories, validating the relative path and requesting mode 0700.
func (r *rootFS) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if !r.writable {
		return sys.EROFS
	}
	file, errno := localPath(name)
	if errno != 0 {
		return errno
	}
	return sys.UnwrapOSError(r.root.Mkdir(file, 0700))
}

// managedEntry 要求管理权限并禁止操作挂载根本身。末级路径不跟随链接，
// 供改名、删除和时间戳更新共用。
// managedEntry requires manage permission and forbids operating on the mount root itself. The final path element is not followed;
// shared by rename, unlink, rmdir, and utimens.
func (r *rootFS) managedEntry(name string) (entry, sys.Errno) {
	if !r.managed {
		return entry{}, sys.EROFS
	}
	st, errno := r.lookup(name, false)
	if st.name == "." {
		return entry{}, sys.EPERM
	}
	return st, errno
}

// Rename 分别验证源和目标。目标允许尚不存在，已有目标必须与源同为目录或同为文件。
// Rename validates source and destination separately. The destination may not exist yet; an existing destination must match the source's file/directory kind.
func (r *rootFS) Rename(from, to string) sys.Errno {
	src, errno := r.managedEntry(from)
	if errno != 0 {
		return errno
	}
	// 目标仅允许尚不存在（ENOENT）；已存在时必须与源节点同为目录或同为常规文件。
	// The destination may be absent (ENOENT); if present, it must be both a directory or both a regular file with the source.
	dst, errno := r.managedEntry(to)
	if errno != 0 && errno != sys.ENOENT {
		return errno
	}
	if !src.IsDir() && strings.HasSuffix(to, "/") {
		return sys.ENOTDIR
	}
	if errno == 0 && dst.IsDir() != src.IsDir() {
		if dst.IsDir() {
			return sys.EISDIR
		}
		return sys.ENOTDIR
	}
	return sys.UnwrapOSError(r.root.Rename(src.name, dst.name))
}

// Unlink 仅移除受管理的非目录条目，目录必须经 Rmdir 删除。
// Unlink removes only managed non-directory entries; directories must be removed via Rmdir.
func (r *rootFS) Unlink(name string) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	if st.IsDir() {
		return sys.EISDIR
	}
	return sys.UnwrapOSError(r.root.Remove(st.name))
}

// Rmdir 校验目录类型后交给宿主删除，不递归清空目录内容。
// Rmdir verifies the target is a directory before delegating removal to the host without recursive clearing.
func (r *rootFS) Rmdir(name string) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	if !st.IsDir() {
		return sys.ENOTDIR
	}
	return sys.UnwrapOSError(r.root.Remove(st.name))
}

// Utimens 把纳秒时间转换为宿主时间。UTIME_OMIT 映射为零值，使 Chtimes 保留对应的原时间戳。
// Utimens converts nanosecond timestamps to host times. UTIME_OMIT maps to the zero time so Chtimes preserves the corresponding existing timestamp.
func (r *rootFS) Utimens(name string, atime, mtime int64) sys.Errno {
	st, errno := r.managedEntry(name)
	if errno != 0 {
		return errno
	}
	instant := func(ns int64) time.Time {
		if ns == sys.UTIME_OMIT {
			return time.Time{}
		}
		return time.Unix(0, ns)
	}
	return sys.UnwrapOSError(r.root.Chtimes(st.name, instant(atime), instant(mtime)))
}
