// shim.go 负责安装统一的工具入口程序（kaede-shim）并创建各工具角色别名。
// shim.go installs the unified tool shim binary (kaede-shim) and creates per-role aliases.

package env

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"kaede/internal/envshim"
	"kaede/internal/platform"
	"github.com/klauspost/compress/zstd"
)

// shimSHA256 保存打包时注入的压缩入口程序摘要，解压前先核对原始字节。
// shimSHA256 stores the digest of the compressed shim binary injected at release build time and checked before decompression.
var shimSHA256 string

// shimSource 保护开发构建中可覆盖的入口程序来源，读取时只在锁内取得路径副本。
// shimSource guards the overridable shim binary path in development builds; callers copy the path while holding the read lock.
var shimSource struct {
	sync.RWMutex
	path string
}

// SetShimBinary 设置无内嵌程序时使用的入口二进制路径，优先级高于环境变量。
// SetShimBinary sets the shim binary path used when no embedded bundle is present, taking precedence over the environment variable.
func SetShimBinary(path string) {
	shimSource.Lock()
	defer shimSource.Unlock()
	shimSource.path = path
}

// installShims 安装统一入口，再为每个工具角色创建对应名称。发行构建先验证并限量解压，
// 开发构建按 SetShimBinary > KAEDE_SHIM_BINARY > executable > os.Executable 的顺序从本地复制。
// installShims installs the unified shim binary and exposes it under each tool role name.
// Release builds verify and decompress the embedded bundle under strict size limits, while dev builds
// copy locally in priority order: SetShimBinary > KAEDE_SHIM_BINARY > executable > os.Executable.
func installShims(stage, executable, flavor string) error {
	// 解压体积与解码内存上限均为 32 MiB，防范损坏或异常膨胀的内嵌压缩包。
	// Cap both decompressed output and decoder memory at 32 MiB to defend against corrupted or oversized bundles.
	const limit = 32 << 20
	base := envshim.Program(stage, "kaede-shim")
	shimSource.RLock()
	override := shimSource.path
	shimSource.RUnlock()
	if override == "" {
		override = os.Getenv("KAEDE_SHIM_BINARY")
	}
	if len(shimBundle) == 0 {
		if override == "" {
			override = executable
		}
		if override == "" {
			var err error
			override, err = os.Executable()
			if err != nil {
				return err
			}
		}
		if err := copyFile(override, base, 0o755); err != nil {
			return err
		}
	} else {
		// 发行构建忽略本地 override，强制核验内嵌字节的 SHA-256 后再解压。
		// Release builds ignore local overrides and strictly verify the embedded bytes' SHA-256 before decompressing.
		if envshim.Digest([]byte(shimBundle)) != shimSHA256 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: embedded shim digest mismatch")
		}
		decoder, err := zstd.NewReader(strings.NewReader(shimBundle), zstd.WithDecoderMaxWindow(1<<20), zstd.WithDecoderMaxMemory(limit))
		if err != nil {
			return err
		}
		defer decoder.Close()
		// 多读 1 字节用于准确判断是否超过 limit，避免静默截断。
		// Read up to limit+1 bytes to detect oversized payloads accurately instead of silently truncating.
		data, err := io.ReadAll(io.LimitReader(decoder, limit+1))
		if err != nil || len(data) == 0 || len(data) > limit {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid embedded shim size: %v", err)
		}
		if err := platform.AtomicWrite(base, 0o755, func(out io.Writer) error {
			_, err := io.Copy(out, bytes.NewReader(data))
			return err
		}); err != nil {
			return err
		}
	}
	roles := envshim.Roles
	if flavor == "msvc" {
		// 限制切片容量，确保追加 MSVC 专用角色时不会写到全局角色列表的底层数组。
		// Cap slice capacity so appending MSVC-only roles never mutates the global role list's backing array.
		roles = append(roles[:len(roles):len(roles)], envshim.MSVCRoles...)
	}
	for _, role := range roles {
		dest := envshim.Program(stage, role)
		var err error
		// Windows 优先用硬链接，其他平台用同目录相对符号链接，文件系统不支持时回退到复制。
		// Prefer hard links on Windows and same-directory relative symlinks elsewhere, falling back to copying if unsupported.
		if runtime.GOOS == "windows" {
			err = os.Link(base, dest)
		} else {
			err = os.Symlink(filepath.Base(base), dest)
		}
		if err != nil {
			if err := copyFile(base, dest, 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}
