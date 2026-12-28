// 文件 assets.go 负责包资源路径的逐级安全校验与受限通配符遍历，
// 确保所有匹配到的目录和文件均位于包根内且不含符号链接或非常规条目。
// File assets.go provides step-by-step safety validation and confined glob traversal
// for bundle asset paths, ensuring matched directories and files stay inside the
// bundle root without symlinks or irregular entries.

package platform

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

// AssetPathInfo 从包根开始逐级执行 Lstat，拒绝路径中间的链接和非常规条目。
// 末级类型由 directory 决定，其余各级都必须是目录。
// AssetPathInfo performs Lstat on each path component starting from the bundle root,
// rejecting symlinks and irregular entries along the way.
// The final component's required type is determined by directory, while all intermediate components must be directories.
func AssetPathInfo(root *os.Root, name string, directory bool) (fs.FileInfo, error) {
	parts := strings.Split(name, "/")
	var info fs.FileInfo
	for i := range parts {
		current := strings.Join(parts[:i+1], "/")
		var err error
		// 使用 Lstat 而不跟随符号链接，防止路径中间借由链接跳出包根或指向非常规条目。
		// Use Lstat without following symlinks so intermediate links cannot escape the bundle root or target irregular entries.
		info, err = root.Lstat(current)
		if err != nil {
			return nil, err
		}
		// 中间各级必须是目录；只有末级且 directory 为 false 时要求普通文件（FileMode 类型位为 0）。
		// Intermediate components must be directories; only the final component with directory==false requires a regular file (FileMode type bits == 0).
		want := os.FileMode(0)
		if directory || i < len(parts)-1 {
			want = os.ModeDir
		}
		if info.Mode().Type() != want {
			return nil, fmt.Errorf("bundle asset path %q must use ordinary directories and files", current)
		}
	}
	return info, nil
}

// AssetMatches 返回资源匹配清单和去除通配部分后的目录前缀。通配模式只遍历可能匹配的子树，
// Root.FS 将遍历限制在包内，即使读取期间包内容发生变化也一样。
// AssetMatches returns the matched asset names and the directory prefix before the first glob component.
// It traverses only subtrees that can match the pattern, and Root.FS confines traversal inside the bundle
// even if the bundle contents change concurrently while reading.
func AssetMatches(ctx context.Context, root *os.Root, patternPath string) (names []string, prefix string, err error) {
	// 字面路径无需遍历，直接交给后续资源读取步骤检查。
	// Literal paths require no traversal and are passed directly to subsequent asset reading checks.
	if !strings.ContainsAny(patternPath, "*?[") {
		return []string{patternPath}, path.Dir(patternPath), nil
	}
	// 切分出不含通配符的最长目录前缀；若存在非根前缀，先逐级核验其均为普通目录，
	// 避免后续遍历落在链接或非常规目录上。
	// Extract the longest directory prefix without glob metacharacters.
	// If it is not the root prefix, verify each component is an ordinary directory before walking
	// so traversal does not start on a symlink or irregular directory.
	parts := strings.Split(patternPath, "/")
	firstGlob := 0
	for !strings.ContainsAny(parts[firstGlob], "*?[") {
		firstGlob++
	}
	prefix = path.Join(parts[:firstGlob]...)
	if prefix == "" {
		prefix = "."
	} else if _, err := AssetPathInfo(root, prefix, true); err != nil {
		return nil, "", err
	}
	pattern := parts[firstGlob:]
	err = fs.WalkDir(root.FS(), prefix, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == prefix {
			if !entry.IsDir() {
				return fmt.Errorf("bundle asset glob root %q must be an ordinary directory", name)
			}
			return nil
		}
		// 忽略大小写跳过 .git 和 .kaede 目录，防止版本控制或工具元数据混入包资源；
		// 同名非目录条目只忽略不中断遍历。
		// Skip .git and .kaede directories case-insensitively to prevent VCS or tool metadata
		// from entering bundle assets; non-directory entries with those names are ignored without skipping the parent.
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), ".kaede") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		relative := name
		if prefix != "." {
			relative = strings.TrimPrefix(name, prefix+"/")
		}
		components := strings.Split(relative, "/")
		if entry.IsDir() || entry.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			// 目录能匹配任一模式前缀才值得继续下降。同样的判定也用于区分相关路径上的链接与无关条目。
			// Descend only into directories that can match some pattern prefix.
			// The same reachability check distinguishes links on relevant paths from unrelated entries.
			reachable := false
			for i := 1; i <= len(pattern); i++ {
				if MatchPathGlob(pattern[:i], components) {
					reachable = true
					break
				}
			}
			// 符号链接或非常规条目若位于可达路径上必须报错，不可静默忽略以免掩盖篡改。
			// Symlinks or irregular entries on a reachable path must return an error rather than being silently ignored,
			// so potential tampering is not masked.
			if entry.Type() != os.ModeDir {
				if reachable {
					return fmt.Errorf("bundle asset glob encounters a link or irregular entry %q", name)
				}
				return nil
			}
			if !reachable {
				return fs.SkipDir
			}
			return nil
		}
		if MatchPathGlob(pattern, components) {
			// WalkDir 只对目录和链接/非常规条目进了上面的分支，此处再次确认匹配到的叶节点为常规文件。
			// Only directories, symlinks, and irregular entries take the branch above;
			// reconfirm here that the matched leaf entry is a regular file.
			if !entry.Type().IsRegular() {
				return fmt.Errorf("bundle asset %q must be an ordinary file", name)
			}
			names = append(names, name)
		}
		return nil
	})
	if err == nil && len(names) == 0 {
		err = fmt.Errorf("bundle asset glob %q matched no files", patternPath)
	}
	return names, prefix, err
}
