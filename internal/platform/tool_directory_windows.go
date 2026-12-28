// tool_directory_windows.go 实现 Windows 工具沙箱内工作目录短路径联接的创建与校验。
// tool_directory_windows.go implements creation and validation of short
// directory junction aliases inside a Windows tool sandbox work area.

package platform

import (
	"fmt"
	"os"
	"path/filepath"
)

// ShortDirectory 在暂存区内部为工作目录创建短路径。目标必须位于会话根内，
// 别名必须位于 work 下并由调用方随该次操作的状态一起清理。
// ShortDirectory creates a short directory alias inside the staging area. The
// target must lie within s.Root and alias must lie strictly under work, where
// the caller cleans it up alongside the operation's state.
func (s *WindowsToolSandbox) ShortDirectory(physical, alias string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.ctx.Err(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(physical) || !filepath.IsAbs(alias) {
		return "", fmt.Errorf("Windows tool directory and alias must be absolute stage paths")
	}
	relative, err := filepath.Rel(s.Root, physical)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("Windows tool directory %q is outside the stage", physical)
	}
	// alias 必须严格位于 work 子目录下（不可等于 work 本身）。
	// alias must lie strictly beneath the work subdirectory (not equal to work).
	work := filepath.Join(s.Root, "work")
	aliasPath, err := filepath.Rel(work, alias)
	if err != nil || !filepath.IsLocal(aliasPath) || aliasPath == "." {
		return "", fmt.Errorf("Windows tool directory alias %q is outside the work area", alias)
	}
	short := filepath.Join(s.Drive, "work", aliasPath)
	if pathLength(short) >= maxProcessPath {
		return "", fmt.Errorf("Windows tool directory alias %q is too long", short)
	}
	// 用 Lstat 确保目标目录与别名父目录均非重解析点或非常规条目。
	// Use Lstat to ensure both the target and the alias parent are plain
	// directories rather than reparse points or special entries.
	for _, name := range []string{physical, filepath.Dir(alias)} {
		info, err := os.Lstat(name)
		if err != nil {
			return "", err
		}
		if info.Mode().Type() != os.ModeDir {
			return "", fmt.Errorf("Windows tool directory %q must be ordinary", name)
		}
	}
	// 联接目标写成映射盘符路径 s.Drive\relative，确保 AppContainer 按会话内可见路径解析。
	// Target the mapped drive path s.Drive\relative so the AppContainer resolves
	// the junction through its session-visible namespace.
	if err := createDirectoryAlias(alias, filepath.Join(s.Drive, relative)); err != nil {
		return "", err
	}
	return short, nil
}
