// 文件 cache_path.go 负责定位 kaede 的默认用户缓存目录，
// 在 Windows 上会尽量解析父目录的重解析点以确保暂存与发布位于同一卷。
// File cache_path.go resolves the default user cache directory for kaede.
// On Windows, it resolves reparse points in the parent directory when possible
// so staging and publishing remain on the same volume.

package platform

import (
	"os"
	"path/filepath"
	"runtime"
)

// DefaultCacheDir 用用户缓存目录定位 kaede。Windows 的 LocalAppData 可能由目录联接重定向，
// 尽量解析父目录以让暂存和发布位于同一卷，保留 kaede 条目本身供后续链接检查。
// DefaultCacheDir locates the kaede directory under the user cache directory.
// On Windows, LocalAppData may be redirected by a directory junction; it resolves the parent
// directory when possible so staging and publishing share a volume, while leaving the kaede entry
// itself unresolved for subsequent link checks.
func DefaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		if real, err := CanonicalPath(base); err == nil && filepath.IsAbs(real) {
			base = real
		}
	}
	return filepath.Join(base, "kaede"), nil
}
