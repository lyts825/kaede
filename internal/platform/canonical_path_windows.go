// 文件 canonical_path_windows.go 提供 Windows 平台的规范路径解析实现，
// 通过已打开文件句柄查询最终路径并标准化扩展长度与 UNC 前缀。
// File canonical_path_windows.go provides canonical path resolution on Windows
// by querying the final path from an open file handle and normalizing extended-length and UNC prefixes.

package platform

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// CanonicalPath 从已打开的文件句柄取得最终路径，
// 并将扩展长度路径和 UNC 路径还原为常规写法。
// CanonicalPath retrieves the final path from an open file handle
// and converts extended-length and UNC prefixes back to standard notation.
func CanonicalPath(name string) (string, error) {
	file, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer file.Close()
	// 挂载路径可能可以正常打开，但逐级解析祖先目录中的重解析数据却找不到目标。
	// 查询句柄可直接取得系统实际打开的位置。
	// Mounted paths may open cleanly while step-by-step reparse resolution of ancestor directories fails.
	// Querying the handle directly returns the actual location opened by the OS.
	var initial [256]uint16
	buffer := initial[:]
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		// 缓冲区不足时返回值是包含结尾 NUL 的所需 UTF-16 长度，扩容后重新查询。
		// When the buffer is too small, the return value is the required UTF-16 length including the trailing NUL; resize and retry.
		if int(n) >= len(buffer) {
			buffer = make([]uint16, n+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:n])
		// 须先识别 \\?\UNC\ 再剥离普通 \\?\，避免网络共享路径退化成 UNC\server\share。
		// Strip \\?\UNC\ before plain \\?\ so network share paths do not degrade to UNC\server\share.
		if tail, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			resolved = `\\` + tail
		} else {
			resolved = strings.TrimPrefix(resolved, `\\?\`)
		}
		return filepath.Clean(resolved), nil
	}
}
