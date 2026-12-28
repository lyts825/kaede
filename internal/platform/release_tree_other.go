//go:build !windows

// release_tree_other.go 实现非 Windows 平台上的已验证发布目录创建逻辑。
// release_tree_other.go implements creation of verified release directories on
// non-Windows platforms.

package platform

import "os"

// CreateReleaseDirectory 为已验证的发布文件创建独立目录，仅向所有者申请读写和执行权限。
// CreateReleaseDirectory creates an isolated directory for verified release
// files with read, write, and execute permissions granted only to the owner.
func CreateReleaseDirectory(path string) error { return os.Mkdir(path, 0o700) }
