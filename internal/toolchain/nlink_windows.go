// nlink_windows.go 提供 Windows 平台的安全工具链文件打开与基于句柄的硬链接计数实现。
// Provides constrained toolchain file opening and handle-based hard-link counting on Windows.

package toolchain

import (
	"os"

	"golang.org/x/sys/windows"
)

// openToolchainFile 通过受限安装根打开文件，文件身份和属性由通用校验流程复核。
// Opens a file through the restricted os.Root; file identity and attributes are rechecked by the shared verification flow.
func openToolchainFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

// fileLinkCount 查询正在验证的 Windows 文件句柄所对应的链接总数，无需再按路径打开。
// Queries the total hard-link count for the already open Windows file handle without reopening by path.
func fileLinkCount(file *os.File) (uint32, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return info.NumberOfLinks, err
}
