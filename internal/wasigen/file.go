// file.go 实现沙箱内已打开虚拟文件及目录的句柄语义，负责偏移管理、配额计量与边界检查。
// file.go implements open virtual file and directory handle semantics inside the sandbox, handling offsets, quota metering, and bounds checks.

package wasigen

import (
	"io"
	"path"

	"github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// guestFile 表示一次打开的虚拟文件。多个句柄共享条目内容，
// 各自维护字节偏移、目录游标和访问模式。
// guestFile represents an open virtual file handle. Multiple handles share the entry content
// while maintaining independent byte offsets, directory cursors, and access modes.
type guestFile struct {
	sys.UnimplementedFile

	fs         *generatorFS // 所属的虚拟输入树或输出树，提供设备号、配额与元数据构建 / Owning virtual input or output tree providing device ID, quota, and stat construction.
	entry      *fileEntry   // 指向共享节点，多个句柄同时读写同一底层内容 / Shared node pointer; multiple handles read and write the same underlying content.
	offset     int64        // 顺序读写的当前字节偏移；目录句柄不使用该字段 / Current byte offset for sequential I/O; unused by directory handles.
	dirOffset  int          // 目录枚举游标，对应 entry.children 的下一项下标 / Directory enumeration cursor pointing to the next index in entry.children.
	readable   bool         // 打开时授予的读权限 / Read permission granted at open time.
	writable   bool         // 打开时授予的写权限 / Write permission granted at open time.
	appendMode bool         // 追加模式标记；启用后顺序写入始终定位到共享文件末尾 / Append mode flag; when enabled, sequential writes always seek to the end of the shared file.
	closed     bool         // 句柄是否已关闭，用于保证 Close 幂等及拒绝后续操作 / Whether the handle is closed, ensuring Close is idempotent and subsequent operations are rejected.
}

// seekOffset 对应 wazero 文件接口中的偏移量类型。这里的 Seek 返回 WASI 错误码，
// 区别于 io.Seeker 的 error。
// seekOffset aliases the offset type used by the wazero file interface; Seek here returns a WASI errno
// rather than an io.Seeker error.
type seekOffset = int64

// Dev 返回所属输入树或输出树的设备号，并报告句柄是否仍然有效。
// Dev returns the device ID of the owning input or output tree and reports whether the handle is still open.
func (f *guestFile) Dev() (uint64, sys.Errno) { return f.fs.device, f.status() }

// Ino 返回按路径顺序预分配的节点编号，同一文件的多个句柄共享该编号。
// Ino returns the inode pre-assigned in sorted path order, shared across all handles to the same file.
func (f *guestFile) Ino() (wazerosys.Inode, sys.Errno) { return f.entry.inode, f.status() }

// IsDir 查询当前句柄对应的节点类型，关闭后同时返回无效描述符错误。
// IsDir reports whether this handle refers to a directory, returning EBADF once closed.
func (f *guestFile) IsDir() (bool, sys.Errno) { return f.entry.isDir, f.status() }

// IsAppend 报告此句柄的追加模式，决定顺序写入是否要重新定位到文件末尾。
// IsAppend reports the append mode of this handle, determining whether sequential writes reposition to EOF.
func (f *guestFile) IsAppend() bool { return f.appendMode }

// SetAppend 允许改变当前句柄的追加模式，已关闭或不可写的句柄不能启用追加。
// SetAppend updates the append mode of this handle; closed or non-writable handles cannot enable append mode.
func (f *guestFile) SetAppend(appendMode bool) sys.Errno {
	if f.closed || appendMode && !f.writable {
		return sys.EBADF
	}
	f.appendMode = appendMode
	return 0
}

// Stat 按共享节点的最新内容生成文件属性，同时报告句柄状态。
// Stat constructs file metadata from the latest content of the shared node and reports the handle status.
func (f *guestFile) Stat() (wazerosys.Stat_t, sys.Errno) { return f.fs.stat(f.entry), f.status() }

// Sync 只检查句柄有效性，内存文件的修改已立即可见，无需刷新宿主存储。
// Sync only validates the handle because changes to in-memory files are immediately visible with no host flush needed.
func (f *guestFile) Sync() sys.Errno { return f.status() }

// Datasync 对内存文件执行与 Sync 相同的有效性检查。
// Datasync performs the same handle validity check as Sync for in-memory files.
func (f *guestFile) Datasync() sys.Errno { return f.status() }

// status 将已关闭状态转换为 WASI 的无效描述符错误。
// status converts the closed state into the WASI bad-file-descriptor errno.
func (f *guestFile) status() sys.Errno {
	if f.closed {
		return sys.EBADF
	}
	return 0
}

// Close 只在第一次关闭时归还共享句柄额度，重复关闭不会重复扣减计数。
// Close releases the shared handle quota only on the first close; repeated calls do not decrement the count again.
func (f *guestFile) Close() sys.Errno {
	if !f.closed {
		f.closed = true
		f.fs.quota.handles--
	}
	return 0
}

// Read 从当前偏移读取，并仅按实际返回的字节数推进顺序读写位置。
// Read reads from the current offset and advances the sequential cursor only by the number of bytes returned.
func (f *guestFile) Read(p []byte) (int, sys.Errno) {
	n, errno := f.Pread(p, f.offset)
	f.offset += int64(n)
	return n, errno
}

// Pread 按给定偏移读取而不移动游标。到达文件末尾时返回零字节，读取量按实际可用内容计费。
// Pread reads at the given offset without moving the cursor, returning zero bytes at EOF and charging only available bytes.
func (f *guestFile) Pread(p []byte, offset int64) (int, sys.Errno) {
	// 先校验句柄、权限、节点类型与边界，避免非法请求或 EOF 误扣配额。
	// Validate handle state, permissions, node type, and bounds first so invalid requests or EOF never charge quota.
	switch {
	case f.closed || !f.readable:
		return 0, sys.EBADF
	case f.entry.isDir:
		return 0, sys.EISDIR
	case offset < 0:
		return 0, sys.EINVAL
	case offset >= int64(len(f.entry.data)):
		return 0, 0
	}
	data := f.entry.data[offset:]
	n := min(len(p), len(data))
	// 先扣除本次实际可读字节数再拷贝，超限后不返回部分数据。
	// Charge the actual readable byte count before copying so exceeding quota returns no partial data.
	if !f.fs.quota.consume(n) {
		return 0, sys.ERANGE
	}
	return copy(p, data[:n]), 0
}

// Write 普通写入从当前游标开始，追加时每次重新取共享文件长度，成功后再移动游标。
// Write starts at the current cursor normally or at the current shared file length in append mode, advancing the cursor on success.
func (f *guestFile) Write(p []byte) (int, sys.Errno) {
	offset := f.offset
	if f.appendMode {
		offset = int64(len(f.entry.data))
	}
	n, errno := f.Pwrite(p, offset)
	if errno == 0 {
		f.offset = offset + int64(n)
	}
	return n, errno
}

// Pwrite 按指定偏移写入，先核对单文件范围与操作预算，
// 需要扩展时再通过 Truncate 检查整棵树的容量。
// Pwrite writes at the specified offset, checking per-file limits and I/O budget first
// and delegating tree-wide capacity checks to Truncate when extending the file.
func (f *guestFile) Pwrite(p []byte, offset int64) (int, sys.Errno) {
	switch {
	case f.closed || !f.writable:
		return 0, sys.EBADF
	case offset < 0:
		return 0, sys.EINVAL
	case len(p) == 0:
		// 零字节写入不扣配额，也不触发文件扩容。
		// Zero-byte writes do not consume quota or trigger file growth.
		return 0, 0
	case offset > maxFileBytes || len(p) > maxFileBytes-int(offset):
		// 使用减法比较避免 offset+len(p) 溢出，单文件超限直接置位整次运行的超限标记。
		// Subtract instead of adding to avoid offset+len(p) overflow; per-file overflow flags the whole run as exceeded.
		f.fs.quota.exceeded = true
		return 0, sys.ERANGE
	}
	if !f.fs.quota.consume(len(p)) {
		return 0, sys.ERANGE
	}
	end := int(offset) + len(p)
	// 若写入越过当前末尾，由 Truncate 负责整棵树容量校验、清零扩容并计收清零成本。
	// If the write extends past EOF, Truncate enforces tree capacity, zero-fills growth, and charges the zeroing cost.
	if end > len(f.entry.data) {
		if errno := f.Truncate(int64(end)); errno != 0 {
			return 0, errno
		}
	}
	return copy(f.entry.data[offset:], p), 0
}

// Truncate 调整文件长度和文件树总量。扩展时另计清零成本，缩短时擦除截断部分，
// 避免再次扩展后暴露旧数据。
// Truncate resizes the file and updates the tree byte total, charging zero-fill cost when growing
// and clearing truncated bytes when shrinking to prevent exposing stale data on later growth.
func (f *guestFile) Truncate(size int64) sys.Errno {
	if f.closed || !f.writable {
		return sys.EBADF
	}
	if size < 0 {
		return sys.EINVAL
	}
	delta := size - int64(len(f.entry.data))
	// 依次校验单文件上限、整棵树剩余容量与扩容清零成本；前项通过后 delta 在正值分支内不会溢出 int。
	// Check per-file limit, remaining tree capacity, and growth zero-fill cost in order; once passed, positive delta fits in int.
	if size > maxFileBytes || delta > int64(maxTreeBytes-f.fs.size) ||
		delta > 0 && !f.fs.quota.consume(int(delta)) {
		f.fs.quota.exceeded = true
		return sys.ERANGE
	}
	if delta > 0 {
		f.entry.data = append(f.entry.data, make([]byte, int(delta))...)
	} else {
		// 显式擦除被截断的底层切片内容，避免后续重新扩容时暴露旧数据。
		// Explicitly clear truncated backing-slice bytes so future extensions cannot expose stale data.
		clear(f.entry.data[size:])
		f.entry.data = f.entry.data[:size]
	}
	f.fs.size += int(delta)
	return 0
}

// Seek 在文件容量上限内按起点、当前位置或末尾定位。目录句柄只允许回到枚举起点。
// Seek repositions within the file size cap relative to start, current offset, or EOF; directory handles may only rewind to start.
func (f *guestFile) Seek(offset seekOffset, whence int) (int64, sys.Errno) {
	if f.closed {
		return 0, sys.EBADF
	}
	if f.entry.isDir {
		if offset == 0 && whence == io.SeekStart {
			f.dirOffset = 0
			return 0, 0
		}
		return 0, sys.EINVAL
	}
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.offset
	case io.SeekEnd:
		base = int64(len(f.entry.data))
	default:
		return 0, sys.EINVAL
	}
	// 使用相对于 base 的减法范围校验，避免 base+offset 溢出；允许定位超出当前 EOF，
	// 但实际扩展推迟到后续写入时由 Truncate 完成。
	// Validate offset relative to base via subtraction to avoid base+offset overflow; seeking past EOF is allowed,
	// with actual extension deferred to Truncate on subsequent writes.
	if offset < -base || offset > maxFileBytes-base {
		return 0, sys.EINVAL
	}
	f.offset = base + offset
	return f.offset, 0
}

// Readdir 从当前目录游标继续读取，跳过已声明但尚未创建的输出，返回稳定顺序中的可见条目。
// Readdir continues from the directory cursor, skipping declared-but-uncreated outputs and returning visible entries in stable order.
func (f *guestFile) Readdir(n int) ([]sys.Dirent, sys.Errno) {
	if f.closed {
		return nil, sys.EBADF
	}
	if !f.entry.isDir {
		return nil, sys.ENOTDIR
	}
	var items []sys.Dirent
	// n <= 0 时返回剩余全部可见条目；未创建的预声明输出也推进 dirOffset，避免后续调用停滞。
	// When n <= 0 return all remaining visible entries; uncreated pre-declared outputs also advance dirOffset to avoid stalling later calls.
	for f.dirOffset < len(f.entry.children) && (n <= 0 || len(items) < n) {
		name := f.entry.children[f.dirOffset]
		f.dirOffset++
		entry := f.fs.entries[name]
		if entry.exists {
			items = append(items, sys.Dirent{Name: path.Base(name), Ino: entry.inode,
				Type: f.fs.stat(entry).Mode.Type()})
		}
	}
	return items, 0
}
