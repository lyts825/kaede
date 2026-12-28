//go:build !windows

// 文件 canonical_path_other.go 提供非 Windows 平台的规范路径解析实现，
// 通过标准库解析符号链接得到实际路径。
// File canonical_path_other.go provides canonical path resolution on non-Windows platforms
// by evaluating symlinks via the standard library.

package platform

import "path/filepath"

// CanonicalPath 解析已有条目路径中的符号链接，路径不存在或解析失败时返回文件系统错误。
// CanonicalPath resolves symlinks in an existing path entry, returning a filesystem error
// if the path does not exist or resolution fails.
func CanonicalPath(name string) (string, error) {
	return filepath.EvalSymlinks(name)
}
