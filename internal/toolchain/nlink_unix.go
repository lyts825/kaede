//go:build linux

// nlink_unix.go 提供 Linux 平台的安全工具链文件打开与基于文件描述符的硬链接计数实现。
// Provides safe toolchain file opening and fd-based hard-link counting on Linux.

package toolchain

import (
	"os"
	"syscall"
)

// openToolchainFile 在安装根内以只读、非阻塞方式打开文件，拒绝跟随末级符号链接，
// 避免文件被替换成管道后阻塞。
// Opens a file read-only and non-blocking inside the root without following a trailing symlink, preventing stalls if replaced with a FIFO.
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// fileLinkCount 直接从已打开的描述符读取硬链接数，确保统计对象与正在验证的文件相同。
// Reads the hard-link count directly via Fstat on the open descriptor so it always inspects the exact file being verified.
func fileLinkCount(file *os.File) (uint32, error) {
	var info syscall.Stat_t
	err := syscall.Fstat(int(file.Fd()), &info)
	return uint32(info.Nlink), err
}
