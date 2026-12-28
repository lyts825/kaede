// Windows 平台下的符号链接/目录联接最终路径解析与依赖文件句柄打开实现。
// Windows-specific final path resolution via file handles and dependency file opening.

package actioncache

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// resolvePath 打开搜索路径并从句柄取得最终位置，和实际读取依赖时使用相同的路径解析方式。
// It opens path and resolves its final location from the OS handle, matching how actual dependency reads resolve paths.
func resolvePath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return resolveOpenPath(file, nil)
}

// openDependency 保留已打开文件的句柄，供后续取得最终路径并校验文件身份。
// It opens path and returns the live *os.File handle so callers can query the final path and verify file identity.
func openDependency(path string) (*os.File, error) { return os.Open(path) }

// resolveOpenPath 从 Windows 句柄查询最终路径，按返回长度扩展缓冲区，并还原本机及 UNC 路径前缀。
// It queries the final normalized DOS path from a Windows handle, growing the UTF-16 buffer as needed and stripping extended-length prefixes.
func resolveOpenPath(file *os.File, _ os.FileInfo) (string, error) {
	// 挂载路径上的目录联接可能与手动解析重解析数据的结果不同，应以实际打开的位置为准。
	// Junctions on mounted paths may differ from manually parsing reparse data, so rely on the actual opened target.
	// 先使用栈上 256 宽字符缓冲区覆盖常规路径，不足时按 API 返回的所需长度重新分配。
	// Start with a 256-wchar stack buffer for typical paths and reallocate to the required size if needed.
	var initial [256]uint16
	buffer := initial[:]
	for {
		// flags=0 等价于 FILE_NAME_NORMALIZED | VOLUME_NAME_DOS。
		// flags=0 corresponds to FILE_NAME_NORMALIZED | VOLUME_NAME_DOS.
		size, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if int(size) >= len(buffer) {
			// 按返回长度再多留 1 个 uint16，保证下一次调用无论返回值是否计入结尾 NUL 都能完整写入。
			// Allocate size+1 UTF-16 units so the next call fits regardless of whether size includes the trailing NUL.
			buffer = make([]uint16, size+1)
			continue
		}
		resolved := windows.UTF16ToString(buffer[:size])
		// 先剥离 \\?\UNC\ 再处理 \\?\，因为前者以后者为前缀；否则 UNC 路径会退化成无效的 UNC\server。
		// Strip \\?\UNC\ before \\?\ because the former starts with the latter; otherwise UNC paths degrade to UNC\server.
		if tail, ok := strings.CutPrefix(resolved, "\\\\?\\UNC\\"); ok {
			resolved = "\\\\" + tail
		} else {
			resolved = strings.TrimPrefix(resolved, "\\\\?\\")
		}
		return filepath.Clean(resolved), nil
	}
}
