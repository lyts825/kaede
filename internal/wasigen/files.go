// files.go 实现隔离的虚拟输入/输出目录树与共享运行配额，
// 包括有界随机源、丢弃式日志计量以及确定性文件元数据。
// files.go implements isolated virtual input/output directory trees and the shared run quota,
// including a bounded random source, discard-only log metering, and deterministic file metadata.

package wasigen

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// 固定虚拟文件时间，限制单个文件、目录树和句柄数量。累计读写量与操作次数还需独立计数，
// 避免反复读写小文件绕过总量限制。
// Pin virtual file timestamps and cap per-file, tree, and handle counts; cumulative I/O bytes and operations
// are tracked separately so repeated small reads or writes cannot bypass total limits.
const (
	fixedEpoch   = int64(1_640_995_200) // 固定的虚拟时间戳（2022-01-01T00:00:00Z，Unix 秒） / Fixed virtual timestamp (2022-01-01T00:00:00Z, Unix seconds).
	maxFileBytes = 16 << 20             // 单个虚拟文件最大字节数（16 MiB） / Maximum byte size of a single virtual file (16 MiB).
	maxTreeBytes = 32 << 20             // 单棵虚拟目录树最大总字节数（32 MiB） / Maximum total byte size of a virtual directory tree (32 MiB).
	maxIOBytes   = 128 << 20            // 累计文件 I/O、随机源和日志总字节上限（128 MiB） / Cumulative byte cap across file I/O, random reads, and logs (128 MiB).
	maxIOActions = 1 << 18              // 累计计量 I/O 操作次数上限（262144） / Maximum count of metered I/O operations (262144).
	maxFileCount = 256                  // 单棵树允许声明的最多文件数 / Maximum number of declared files per tree.
	maxFileDepth = 32                   // 虚拟路径允许的最大目录深度（按 "/" 数量约束） / Maximum directory depth allowed for virtual paths (bounded by "/" count).
	maxFilePath  = 1024                 // 虚拟路径最大字节长度 / Maximum byte length of a virtual path.
	maxHandles   = 128                  // 输入树与输出树合计允许同时打开的最大句柄数 / Maximum concurrently open handles across input and output trees combined.
)

// runQuota 两个虚拟文件系统、标准输出、标准错误和随机源共享同一次生成的配额，
// 只由一个未启用 Wasm 线程的命令访问。
// runQuota is shared across both virtual filesystems, stdout, stderr, and the random source for a single run,
// accessed exclusively by a single-threaded Wasm command (threads disabled).
type runQuota struct {
	bytes, operations, handles int    // 累计 I/O 字节数、操作次数与当前未关闭句柄数 / Cumulative I/O bytes, operation count, and currently open handle count.
	hostWork                   uint64 // 累计宿主调用估算成本，上限为 maxHostWork / Cumulative estimated host-call work capped at maxHostWork.
	exceeded                   bool   // 粘性超限标志，一旦置位则本轮输出必须被拒绝 / Sticky overflow flag; once set, outputs from this run must be rejected.
}

// consume 同时扣减字节和操作次数，一旦超限就保持失败状态，后续小请求不能恢复本次运行。
// consume charges both bytes and operation count; once exceeded it stays latched so later small requests cannot recover the run.
func (q *runQuota) consume(size int) bool {
	if q.exceeded || size > maxIOBytes-q.bytes || q.operations >= maxIOActions {
		q.exceeded = true
		return false
	}
	q.bytes += size
	q.operations++
	return true
}

// quotaReader 为确定性随机源附加与文件读写相同的 I/O 预算。
// quotaReader applies the same I/O budget as file reads/writes to the deterministic random source.
type quotaReader struct {
	reader io.Reader // 底层确定性随机流 / Underlying deterministic random stream.
	quota  *runQuota // 共享的运行配额 / Shared run quota.
}

// Read 先按请求长度检查预算，通过后才消费底层数据，避免超限调用推进随机流。
// Read checks the budget for the requested length before consuming from the underlying reader so failed calls never advance the stream.
func (r quotaReader) Read(p []byte) (int, error) {
	if !r.quota.consume(len(p)) {
		return 0, sys.ERANGE
	}
	return r.reader.Read(p)
}

// boundedLog 为每路标准输出设置独立的日志上限，同时将其计入任务的共享配额。
// boundedLog enforces a per-stream log byte cap while also charging the run's shared quota.
type boundedLog struct {
	quota *runQuota // 共享的运行配额 / Shared run quota.
	count int       // 当前输出流已累计接收的字节数 / Cumulative bytes accepted on this stream.
}

// Write 对写入的字节计量但不保存内容，单路或总量超限都会使整次生成失败。
// Write meters written bytes without retaining them; exceeding either the per-stream cap or total quota fails the run.
func (w *boundedLog) Write(p []byte) (int, error) {
	if len(p) > maxLogBytes-w.count || !w.quota.consume(len(p)) {
		w.quota.exceeded = true
		return 0, sys.ERANGE
	}
	w.count += len(p)
	return len(p), nil
}

// generatorFS 以预先声明的路径集合模拟输入或输出目录。每棵树单独统计容量，
// 共用句柄和操作预算。
// generatorFS simulates an input or output directory from a pre-declared path set; each tree tracks its own byte size
// while sharing handle and operation budgets.
type generatorFS struct {
	sys.UnimplementedFS

	entries  map[string]*fileEntry // 规范化相对路径到节点（含根目录 "." 与自动补齐的父目录） / Map from normalized relative paths to entries (including root "." and synthesized parent dirs).
	readOnly bool                  // true 为输入树（dev=1），false 为输出树（dev=2） / True for the read-only input tree (dev=1), false for the output tree (dev=2).
	size     int                   // 本树当前所有已存储文件字节总数，上限为 maxTreeBytes / Total bytes currently stored in this tree, capped at maxTreeBytes.
	device   uint64                // 虚拟设备号，用于区分输入树与输出树的 Stat.Dev / Virtual device ID distinguishing input and output trees in Stat.Dev.
	quota    *runQuota             // 与另一棵树、日志和随机源共享的运行配额 / Run quota shared with the sibling tree, logs, and random source.
}

// fileEntry 保存虚拟文件或目录的内容及稳定编号。输出可预先登记路径，
// 只有真正创建后 exists 才为真。
// fileEntry stores the content and stable inode of a virtual file or directory. Outputs may be pre-registered
// with exists set to true only once actually created.
type fileEntry struct {
	data     []byte          // 文件字节内容；目录为空 / File byte content; empty for directories.
	children []string        // 按路径字典序排列的直接子项完整相对路径 / Direct child relative paths sorted lexicographically.
	inode    wazerosys.Inode // 按路径排序预分配的稳定节点编号（从 1 开始） / Stable inode pre-assigned in sorted path order (starting at 1).
	isDir    bool            // 是否为目录节点 / Whether this entry is a directory.
	exists   bool            // 输入文件与目录初始为 true；输出文件在 OpenFile 成功后才置为 true / Initially true for inputs and directories; set true for outputs only after OpenFile succeeds.
}

// newGeneratorFS 构造相互隔离的只读输入树和可写输出树，复制输入内容并预先登记输出名称，
// 避免访问宿主文件系统。
// newGeneratorFS builds isolated read-only input and writable output trees, cloning input data and pre-registering output paths
// so the host filesystem is never accessed.
func newGeneratorFS(inputs map[string][]byte, outputs []string, quota *runQuota) (*generatorFS, *generatorFS, error) {
	if len(inputs) > maxFileCount || len(outputs) == 0 || len(outputs) > maxFileCount {
		return nil, nil, fmt.Errorf("WASI_RESOURCE_LIMIT: invalid declared file count")
	}
	newFS := func(readOnly bool, device uint64) *generatorFS {
		return &generatorFS{readOnly: readOnly, device: device, quota: quota,
			entries: map[string]*fileEntry{".": {isDir: true, exists: true}}}
	}
	in := newFS(true, 1)
	// 按排序后的路径逐项复制输入内容并累加整树大小，消除 map 迭代顺序对错误与 inode 的影响。
	// Clone inputs and accumulate tree size in sorted path order so map iteration order cannot affect errors or inodes.
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		data := inputs[name]
		if len(data) > maxFileBytes || len(data) > maxTreeBytes-in.size {
			return nil, nil, fmt.Errorf("WASI_RESOURCE_LIMIT: declared input files exceed their byte budget")
		}
		if err := in.add(name, slices.Clone(data)); err != nil {
			return nil, nil, err
		}
		in.size += len(data)
	}
	// 输出树仅预先登记允许创建的目标名，初始内容为空且 exists 为 false。
	// The output tree only pre-registers permitted targets with empty content and exists set to false.
	out := newFS(false, 2)
	for _, name := range outputs {
		if err := out.add(name, nil); err != nil {
			return nil, nil, err
		}
	}
	in.prepare()
	out.prepare()
	return in, out, nil
}

// filePathValid 限制虚拟路径的长度和深度，拒绝无效的相对路径、反斜杠、冒号及空字节。
// filePathValid caps virtual path length and depth, rejecting invalid relative paths, backslashes, colons, and NUL bytes.
func filePathValid(name string) bool {
	return len(name) <= maxFilePath && fs.ValidPath(name) && strings.Count(name, "/") < maxFileDepth &&
		!strings.ContainsAny(name, "\\\x00:")
}

// add 为声明的文件建立节点并补齐父目录，提前拒绝重复名称或同时作为文件和目录的路径。
// add creates an entry for a declared file and synthesizes missing parent directories, rejecting duplicates or file/dir conflicts early.
func (f *generatorFS) add(name string, data []byte) error {
	if name == "." || !filePathValid(name) {
		return fmt.Errorf("WASI_PATH_INVALID: invalid declared file %q", name)
	}
	if f.entries[name] != nil {
		return fmt.Errorf("WASI_PATH_INVALID: conflicting declared file %q", name)
	}
	f.entries[name] = &fileEntry{data: data, exists: f.readOnly}
	// 沿路径向上补齐父目录；遇到已登记目录即可提前结束（其祖先必然已存在）。
	// Walk upward creating missing parent directories; stop at an existing directory since its ancestors already exist.
	for current := path.Dir(name); current != "."; current = path.Dir(current) {
		if entry := f.entries[current]; entry != nil {
			if entry.isDir {
				break
			}
			return fmt.Errorf("WASI_PATH_INVALID: file %q conflicts with a directory", current)
		}
		f.entries[current] = &fileEntry{isDir: true, exists: true}
	}
	return nil
}

// prepare 按路径排序后分配 inode 并填充子项列表，使目录枚举不依赖 Go 映射的迭代顺序。
// prepare assigns inodes and populates child lists in sorted path order so directory enumeration never depends on Go map order.
func (f *generatorFS) prepare() {
	names := slices.Sorted(maps.Keys(f.entries))
	for i, name := range names {
		f.entries[name].inode = wazerosys.Inode(i + 1)
		if name != "." {
			dir := f.entries[path.Dir(name)]
			dir.children = append(dir.children, name)
		}
	}
}

// collect 按声明清单提取实际创建的文件，区分内容为空的文件与从未创建的输出。
// collect extracts actually created files matching the declared list, distinguishing empty files from outputs never created.
func (f *generatorFS) collect(names []string) (map[string][]byte, error) {
	result := make(map[string][]byte, len(names))
	for _, name := range names {
		entry := f.entries[name]
		if !entry.exists {
			return nil, fmt.Errorf("WASI_OUTPUT_MISSING: generator did not create %q", name)
		}
		result[name] = entry.data
	}
	return result, nil
}

// lookup 规范根路径并查找已登记的节点。即使输出尚未创建也可返回节点，
// 存在性由具体操作判断。
// lookup normalizes the root path and resolves a registered entry, returning uncreated output entries so callers decide existence rules.
func (f *generatorFS) lookup(name string) (*fileEntry, sys.Errno) {
	// WASI 预打开根描述符时可能传入空路径。
	// WASI may pass an empty path when referring to a pre-opened root descriptor.
	if name == "" {
		name = "."
	}
	if !filePathValid(name) {
		return nil, sys.EACCES
	}
	entry := f.entries[name]
	if entry == nil {
		return nil, sys.ENOENT
	}
	return entry, 0
}

// OpenFile 先核对访问模式、节点状态和句柄预算，再更新内容与存在标记。
// 创建标志只对预先声明的输出有效。
// OpenFile validates access mode, entry state, and handle budget before mutating content or exists;
// creation flags only apply to pre-declared outputs.
func (f *generatorFS) OpenFile(name string, flag sys.Oflag, _ fs.FileMode) (sys.File, sys.Errno) {
	entry, errno := f.lookup(name)
	if errno != 0 {
		return nil, errno
	}
	writing := flag&(sys.O_WRONLY|sys.O_RDWR) != 0
	// 所有权限、存在性与句柄数校验必须先于截断和 exists 置位，避免失败调用产生副作用。
	// All permission, existence, and handle-count checks must precede truncation and setting exists so failed opens leave no side effects.
	switch {
	case f.readOnly && (writing || flag&(sys.O_CREAT|sys.O_TRUNC) != 0):
		return nil, sys.EROFS
	case !entry.exists && flag&sys.O_CREAT == 0:
		return nil, sys.ENOENT
	case entry.exists && flag&(sys.O_CREAT|sys.O_EXCL) == sys.O_CREAT|sys.O_EXCL:
		return nil, sys.EEXIST
	case entry.isDir && (writing || flag&sys.O_TRUNC != 0):
		return nil, sys.EISDIR
	case !entry.isDir && flag&sys.O_DIRECTORY != 0:
		return nil, sys.ENOTDIR
	case f.quota.handles >= maxHandles:
		f.quota.exceeded = true
		return nil, sys.EAGAIN
	}
	if flag&sys.O_TRUNC != 0 {
		f.size -= len(entry.data)
		entry.data = nil
	}
	f.quota.handles++
	entry.exists = true
	// O_RDONLY 在 WASI 中为 0，因此未设 O_WRONLY 即同时覆盖只读与读写模式。
	// O_RDONLY is 0 in WASI, so absence of O_WRONLY covers both read-only and read-write modes.
	return &guestFile{fs: f, entry: entry, readable: flag&sys.O_WRONLY == 0,
		writable: writing, appendMode: flag&sys.O_APPEND != 0}, 0
}

// Stat 查询已存在的文件元数据，尚未创建的声明输出按不存在处理。
// Stat returns metadata for existing files; declared outputs that have not yet been created are reported as ENOENT.
func (f *generatorFS) Stat(name string) (wazerosys.Stat_t, sys.Errno) {
	entry, errno := f.lookup(name)
	if errno != 0 {
		return wazerosys.Stat_t{}, errno
	}
	if !entry.exists {
		return wazerosys.Stat_t{}, sys.ENOENT
	}
	return f.stat(entry), 0
}

// Lstat 复用普通查询逻辑，生成器的虚拟文件树中没有符号链接。
// Lstat delegates to Stat because the virtual tree contains no symbolic links.
func (f *generatorFS) Lstat(name string) (wazerosys.Stat_t, sys.Errno) { return f.Stat(name) }

// Mkdir 目录已由声明路径推导生成。只读树禁止修改，输出树也不允许在运行中任意增加目录。
// Mkdir rejects creating directories at runtime since directories are derived from declared paths; read-only trees return EROFS.
func (f *generatorFS) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if f.readOnly {
		return sys.EROFS
	}
	entry, errno := f.lookup(name)
	if errno != 0 {
		return errno
	}
	if entry.exists {
		return sys.EEXIST
	}
	return sys.EACCES
}

// stat 根据虚拟设备、稳定编号和固定时间生成属性，屏蔽宿主的文件权限与时间变化。
// stat synthesizes attributes from the virtual device, stable inode, and fixed epoch, hiding host permissions and timestamps.
func (f *generatorFS) stat(entry *fileEntry) wazerosys.Stat_t {
	mode := fs.FileMode(0o444)
	if entry.isDir {
		mode = fs.ModeDir | 0o555
	} else if !f.readOnly {
		mode = 0o644
	}
	// 只读树文件为 0444，目录为 0555，可写输出文件为 0644；时间戳统一转换为纳秒。
	// Read-only files are 0444, directories are 0555, and writable outputs are 0644; timestamps are converted to nanoseconds.
	const epochNanos = fixedEpoch * 1_000_000_000
	return wazerosys.Stat_t{Dev: f.device, Ino: entry.inode, Mode: mode, Nlink: 1,
		Size: int64(len(entry.data)), Atim: epochNanos, Mtim: epochNanos, Ctim: epochNanos}
}
