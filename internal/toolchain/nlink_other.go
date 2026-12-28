//go:build !linux && !windows

// nlink_other.go 为非 Linux/非 Windows 平台提供受限文件打开和硬链接计数占位实现。
// Provides constrained file opening and unavailable hard-link count stubs on non-Linux, non-Windows hosts.

package toolchain

import (
	"fmt"
	"os"
)

// openToolchainFile 使用宿主提供的目录根接口读取安装文件，
// 保持与其他平台相同的相对路径边界。
// Opens an installed toolchain file through os.Root to preserve the same relative-path boundary as other platforms.
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

// fileLinkCount 在无法查验硬链接数的宿主上明确报错，避免缺少该项证据时通过全量验证。
// Explicitly returns an error on hosts where hard-link counts cannot be verified so full verification never passes without that check.
func fileLinkCount(_ *os.File) (uint32, error) {
	return 0, fmt.Errorf("toolchain hard link verification is unavailable on this host")
}
