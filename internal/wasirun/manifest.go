// Package wasirun 负责校验和执行 WASI 命令行应用。
// 构建时使用的生成器由 wasigen 单独计量并确定性地执行，不继承应用权限。
// Package wasirun validates and executes WASI command-line applications.
// Build-time generators are metered and executed deterministically by wasigen without inheriting application permissions.
package wasirun

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"kaede/internal/model"
)

// 模块和描述文件分别限制大小。内存上限以 WebAssembly 页为单位，每页 64 KiB。
// Modules and descriptor files have separate size caps. Memory limits are measured in WebAssembly pages of 64 KiB each.
const (
	Target         = model.WASITarget         // 普通单线程 WASI 目标名。Standard single-threaded WASI target name.
	ThreadsTarget  = model.WASIThreadsTarget  // 启用共享内存线程扩展的 WASI 目标名。WASI target name with shared-memory threads extension enabled.
	ABI            = "wasi_snapshot_preview1" // 支持的 WASI ABI 名称。Supported WASI ABI name.
	MaxModuleSize  = 16 << 20                 // 单个 Wasm 模块最大字节数（16 MiB）。Maximum size of a single Wasm module (16 MiB).
	maxDescriptor  = 1 << 20                  // 描述文件（.json）与策略文件的最大字节数（1 MiB）。Maximum size of descriptor (.json) and policy files (1 MiB).
	maxMemoryPages = 1024                     // 线性内存页数上限（64 MiB）。Upper bound on linear memory pages (64 MiB).
)

// Capabilities 沿用项目清单的权限分类和名称，供策略文件列出允许的资源。
// Capabilities reuses the project manifest's permission categories and names so policy files can list allowed resources.
type Capabilities = model.WASICapabilities

// Permissions 同时保留必需和可选声明，授权阶段只对缺失的必需项报错。
// Permissions retains both required and optional declarations; authorization fails only when required items are missing.
type Permissions = model.WASIPermissions

// ThreadRequirements 记录共享内存的页数范围。只有模块导出了合法的线程入口时，
// Entry 才有值。
// ThreadRequirements records shared-memory page bounds. Entry is populated only when the module exports a valid thread entry point.
type ThreadRequirements struct {
	Entry   string `json:"entry,omitempty"` // 合法的线程入口函数名（wasi_thread_start），未导出时为空。Valid thread entry export name (wasi_thread_start), empty if not exported.
	Minimum uint32 `json:"min_pages"`       // 共享内存初始页数。Initial shared-memory page count.
	Maximum uint32 `json:"max_pages"`       // 共享内存最大页数。Maximum shared-memory page count.
}

// Manifest 将模块的摘要、导入表、目标及线程约束与构建信息放在同一份描述文件中。
// Permissions 只声明应用需要的能力，实际资源由每次运行时的授权决定。
// Manifest bundles the module digest, import list, target, thread constraints, and build provenance into a single descriptor.
// Permissions declares what the app requests; actual access is determined by per-run authorization.
type Manifest struct {
	Threads     *ThreadRequirements `json:"threads,omitempty"`          // 仅多线程模块非空。Non-nil only for threaded modules.
	Format      int                 `json:"format"`                     // 描述格式版本，当前固定为 1。Descriptor format version, currently fixed at 1.
	Target      string              `json:"target"`                     // 目标平台（Target 或 ThreadsTarget）。Target platform (Target or ThreadsTarget).
	ABI         string              `json:"abi"`                        // 固定为 wasi_snapshot_preview1。Fixed to wasi_snapshot_preview1.
	Entry       string              `json:"entry"`                      // 应用入口名，当前固定为 _start。Application entry export, currently fixed to _start.
	SHA256      string              `json:"sha256"`                     // 原始模块字节的小写十六进制 SHA-256 摘要。Lowercase hex SHA-256 digest of raw module bytes.
	Imports     []string            `json:"imports"`                    // 排序后的导入清单（含 env.memory、wasi.thread-spawn 及 Preview 1 函数名）。Sorted import list (including env.memory, wasi.thread-spawn, and Preview 1 functions).
	Permissions Permissions         `json:"permissions"`                // 应用声明的必需与可选权限。Required and optional permissions declared by the application.
	BuildID     string              `json:"build_id,omitempty"`         // 可选构建标识。Optional build identifier.
	Toolchain   string              `json:"toolchain_sha256,omitempty"` // 可选工具链摘要。Optional toolchain digest.
	Lock        string              `json:"lock_sha256,omitempty"`      // 可选锁文件摘要。Optional lockfile digest.
	Arguments   []string            `json:"compiler_flags,omitempty"`   // 可选编译参数快照。Optional snapshot of compiler flags.
}

// readFile 限制单次分配并拒绝非常规文件。返回的切片只暴露实际内容，调用方另行校验摘要。
// readFile caps single allocations and rejects non-regular files. The returned slice exposes only actual bytes; callers verify digests separately.
func readFile(name string, limit int) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: expected a regular file %s", name)
	}
	if info.Size() < 0 || info.Size() > int64(limit) {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: %s exceeds %d bytes", name, limit)
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// 多读一个字节以发现 Stat 后增长的文件；正常读完时返回 EOF/ErrUnexpectedEOF 是预期行为。
	// 若最终读取长度不等于 info.Size()，说明文件在读取期间发生增长或缩短。
	// Read one extra byte to detect files that grew after Stat; EOF/ErrUnexpectedEOF is expected at normal completion.
	// A final byte count differing from info.Size() indicates the file grew or shrank while being read.
	body := make([]byte, int(info.Size())+1)
	n, err := io.ReadFull(f, body)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, err
	}
	if n != len(body)-1 {
		return nil, fmt.Errorf("INTEGRITY_FAILURE: size changed while reading %s", name)
	}
	// 使用三索引切片限制容量，防止调用方 append 时覆写底层哨兵字节或产生别名问题。
	// Use a three-index slice to cap capacity so caller appends cannot overwrite the sentinel byte or alias memory.
	return body[:n:n], nil
}

// decode 要求输入恰好包含一个 JSON 值。拒绝未知字段和尾随数据，
// 以免忽略权限或格式配置错误。
// decode requires the input to contain exactly one JSON value, rejecting unknown fields and trailing data
// so permission or format configuration errors are never ignored.
func decode(name string, dst any) error {
	body, err := readFile(name, maxDescriptor)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: %s: %w", name, err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("WASI_MODULE_INVALID: trailing JSON in %s", name)
	}
	return nil
}

// digest 生成与应用描述文件中 SHA-256 字段一致的小写十六进制摘要。
// digest computes the lowercase hex SHA-256 digest matching the manifest descriptor field.
func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// readModule 读取模块及同名的 .json 描述文件。仅在描述文件不存在时按裸模块返回，
// 已存在但格式错误、摘要不符或权限无效都会中止加载。
// readModule reads a module together with its sidecar .json descriptor. It returns a bare module only when the sidecar does not exist;
// malformed descriptors, digest mismatches, or invalid permissions abort loading.
func readModule(file string) ([]byte, *Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		if errors.As(err, new(*os.PathError)) {
			return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
		}
		return nil, nil, err
	}
	sidecar := file + ".json"
	// 用 Lstat 检查存在性：仅在确实不存在时视为裸模块；符号链接或权限错误仍交给 decode 失败退出。
	// Check existence via Lstat: treat as a bare module only when truly absent; symlinks or permission errors still fail inside decode.
	if _, err := os.Lstat(sidecar); errors.Is(err, os.ErrNotExist) {
		return data, nil, nil
	}
	var m Manifest
	if err := decode(sidecar, &m); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if m.Format != 1 || m.ABI != ABI || !model.IsWASI(m.Target) || m.Entry != "_start" {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: unsupported application descriptor %s", sidecar)
	}
	if digest(data) != m.SHA256 {
		return nil, nil, fmt.Errorf("INTEGRITY_FAILURE: %s SHA-256 differs from %s", file, sidecar)
	}
	if err := m.Permissions.Validate(); err != nil {
		return nil, nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	return data, &m, nil
}
