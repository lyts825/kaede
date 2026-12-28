// toolchain_pins.go 定义工程级可选工具链约束文件 kaede-toolchain.toml 的结构、校验、编码与安全读取逻辑。
// toolchain_pins.go defines the schema, validation, encoding, and safe loading for the optional kaede-toolchain.toml file.

package model

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// ToolchainFile 是工程根目录内可选的工具链约束文件，与依赖锁分开维护。
// ToolchainFile is the optional toolchain pin file at the project root, maintained separately from the dependency lockfile.
const ToolchainFile = "kaede-toolchain.toml"

// maxPinBytes 限制工程工具链约束文件的最大长度，避免为少量宿主与目标记录读取异常大的输入。
// maxPinBytes bounds the maximum size of kaede-toolchain.toml to avoid reading oversized files for a handful of entries.
const maxPinBytes = 64 << 10

// ToolchainPin 只约束独立选出的工具链身份。
// 工程不能借此指定下载地址、主机程序路径或命令行。
// ToolchainPin pins only the identity of an independently selected toolchain.
// Projects cannot use it to specify download URLs, host binary paths, or command lines.
type ToolchainPin struct {
	// Host 为运行编译器工具的宿主平台三元组（目前仅支持 WindowsTarget 或 LinuxTarget）。
	// Host is the platform triple executing compiler tools (currently WindowsTarget or LinuxTarget).
	Host string `toml:"host" json:"host"`
	// Target 为产物目标平台三元组（MSVCTarget 仅允许配对 WindowsTarget 宿主）。
	// Target is the output target platform triple (MSVCTarget may only pair with WindowsTarget).
	Target string `toml:"target" json:"target"`
	// Flavor 为工具链类别标识（须符合 ValidName）。
	// Flavor is the toolchain flavor identifier (must satisfy ValidName).
	Flavor string `toml:"flavor" json:"flavor"`
	// Version 为工具链版本字符串（非空、首尾无空白、不含控制字符且上限 512 字节）。
	// Version is the toolchain version string (non-empty, trimmed, control-free, at most 512 bytes).
	Version string `toml:"version" json:"version"`
	// SHA256 为工具链发行包的规范小写 64 位十六进制摘要。
	// SHA256 is the canonical lowercase 64-hex-digit digest of the toolchain distribution.
	SHA256 string `toml:"sha256" json:"sha256"`
}

// ToolchainPins 按主机与目标组合保存约束，同一工程可分别固定多种交叉编译工具链。
// ToolchainPins stores pins keyed by host/target pairs so one project can pin multiple cross-compilation toolchains.
type ToolchainPins struct {
	// Format 为文件格式版本号，当前固定为 1。
	// Format is the file format version, currently fixed at 1.
	Format int `toml:"format"`
	// Entries 列出各 (Host, Target) 组合的工具链固定版本记录，组合不可重复。
	// Entries lists unique (Host, Target) toolchain pin records.
	Entries []ToolchainPin `toml:"toolchain"`
}

// ForTarget 只查找当前主机到指定目标的约束。返回条目的副本，未约束的组合返回 nil。
// ForTarget looks up the pin for the current host and given target, returning a copy or nil if unpinned.
func (pins ToolchainPins) ForTarget(target string) *ToolchainPin {
	for _, p := range pins.Entries {
		if p.Host == HostTarget() && p.Target == target {
			return &p
		}
	}
	return nil
}

// validate 检查平台组合唯一且受支持，并要求工具链版本和小写摘要能稳定比较。
// validate verifies that host/target pairs are unique and supported, and that versions and lowercase digests compare stably.
func (pins ToolchainPins) validate() error {
	if pins.Format != 1 {
		return fmt.Errorf("unsupported format %d", pins.Format)
	}
	seen := make(map[[2]string]bool)
	for _, p := range pins.Entries {
		// 每个 (Host, Target) 二元组只能固定一条工具链；MSVC ABI 仅可在 Windows 宿主上交叉或原生构建。
		// Each (Host, Target) pair may be pinned once; MSVC ABI targets require a Windows host.
		key := [2]string{p.Host, p.Target}
		if seen[key] || (p.Host != WindowsTarget && p.Host != LinuxTarget) || !SupportedTarget(p.Target) ||
			(p.Target == MSVCTarget && p.Host != WindowsTarget) {
			return fmt.Errorf("invalid or duplicate toolchain pair %q -> %q", p.Host, p.Target)
		}
		seen[key] = true
		// 强制小写 SHA-256 与规范版本串，保证跨平台文本比对结果一致。
		// Enforce lowercase SHA-256 and canonical version strings for consistent cross-platform text comparison.
		if !ValidName(p.Flavor) || !validDigest(p.SHA256) || p.SHA256 != strings.ToLower(p.SHA256) ||
			p.Version == "" || len(p.Version) > 512 || strings.TrimSpace(p.Version) != p.Version ||
			strings.IndexFunc(p.Version, unicode.IsControl) >= 0 {
			return fmt.Errorf("invalid flavor, version or sha256 for %s -> %s", p.Host, p.Target)
		}
	}
	return nil
}

// Encode 写出前复用读取时的校验规则和大小限制，防止生成无法重新加载的约束文件。
// Encode reuses validation and size limits before marshaling to prevent writing files that fail to reload.
func (pins ToolchainPins) Encode() ([]byte, error) {
	if err := pins.validate(); err != nil {
		return nil, err
	}
	data, err := toml.Marshal(pins)
	if len(data) > maxPinBytes {
		return nil, fmt.Errorf("%s exceeds 64 KiB", ToolchainFile)
	}
	return data, err
}

// ReadToolchainPins 文件缺失时返回空的格式 1 配置。已存在的文件必须是有界的普通文件，
// 未知字段、缺少格式号或内容不合法都会作为配置错误返回。
// ReadToolchainPins returns an empty format-1 value when absent. Existing files must be bounded regular files,
// and unknown fields, missing format numbers, or invalid entries are returned as configuration errors.
func ReadToolchainPins(root string) (pins ToolchainPins, err error) {
	pins.Format = 1
	if root == "" {
		return pins, nil
	}
	path := filepath.Join(root, ToolchainFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return pins, nil
	}
	// 统一在函数退出时为非 nil 错误补上 CONFIG_INVALID 错误码与文件路径。
	// Decorate any non-nil return error with the CONFIG_INVALID code and file path on exit.
	defer func() {
		if err != nil {
			err = fmt.Errorf("CONFIG_INVALID: %s: %w", path, err)
		}
	}()
	if err != nil {
		return pins, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPinBytes {
		return pins, errors.New("expected a regular file no larger than 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return pins, err
	}
	defer f.Close()
	// 路径检查和打开之间文件可能被替换。核对句柄身份后仍限制读取量，防止文件继续增长。
	// The file may be swapped between Lstat and Open; confirm handle identity and still bound reads against growth.
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		return pins, errors.New("toolchain file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPinBytes+1))
	if err != nil {
		return pins, err
	}
	if len(data) > maxPinBytes {
		return pins, errors.New("toolchain file exceeds 64 KiB")
	}
	// 清除为文件缺失情况设置的默认值，要求实际文件显式声明格式。
	// Clear the missing-file default so actual files must declare format explicitly.
	pins.Format = 0
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&pins); err != nil {
		return pins, err
	}
	return pins, pins.validate()
}
