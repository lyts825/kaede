// workspace.go 实现工程与工作区根目录发现、默认成员包推断、成员声明安全校验
// 以及共享缓存目录定位。
//
// workspace.go implements project and workspace root discovery, default member
// inference, safe workspace-member matching, and shared cache directory lookup.

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/platform"
)

// errNoProject 区分未发现工程和发现工程后读取失败的情况，
// 只有前者可以继续尝试独立环境等入口。
//
// errNoProject distinguishes "no project found" from errors reading a discovered
// project; only the former allows falling back to standalone environment flows.
var errNoProject = errors.New("no kaede.toml found")

// projectRoot 复用工作区发现规则，只返回共享清单和锁文件所在的根目录。
//
// projectRoot reuses workspace discovery and returns only the root directory
// containing the shared manifest and lockfile.
func projectRoot(start string) (string, error) {
	root, _, err := projectContext(start)
	return root, err
}

// projectContext 从目录或指定的 kaede.toml 向上查找工程根。最近的清单若属于上层工作区，
// 返回工作区根。只有未传 --project 时才推断成员包名，便于在子目录执行 add 等命令。
//
// projectContext walks upward from a directory or kaede.toml file to find the
// project root. If the nearest manifest is listed as a member of an enclosing
// workspace, that workspace root is returned. Member inference runs only when
// --project was omitted so subcommands like add can target the current package.
func projectContext(start string) (string, string, error) {
	explicit := start != ""
	if start == "" {
		start = "."
	}
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Base(dir), "kaede.toml") {
			return "", "", usageError("project path %q must point to a directory or kaede.toml", start)
		}
		dir = filepath.Dir(dir)
		// 文件名的大小写比较只是初筛，还要核实用户指定的文件与实际会打开的清单是同一个文件。
		// Case-insensitive basename matching is only a pre-check; verify with SameFile
		// that the supplied path resolves to the exact kaede.toml we will open.
		canonical, err := os.Stat(filepath.Join(dir, "kaede.toml"))
		if err != nil {
			return "", "", err
		}
		if !os.SameFile(info, canonical) {
			return "", "", usageError("project path %q must point to kaede.toml", start)
		}
	}

	var nearest string
	var nearestInfo os.FileInfo
	// 保留首次找到的工程作为候选，继续向上检查是否有清单将它明确列为成员，
	// 避免无关的上级工程截获请求。
	// Remember the nearest manifest as a candidate and keep walking upward to see
	// whether an ancestor workspace explicitly lists it as a member.
	for current := dir; ; current = filepath.Dir(current) {
		manifest := filepath.Join(current, "kaede.toml")
		info, err := os.Stat(manifest)
		if nearest == "" {
			switch {
			case errors.Is(err, os.ErrNotExist):
			case err != nil:
				return "", "", err
			case !info.Mode().IsRegular():
				return "", "", usageError("%q must be a regular manifest file", manifest)
			default:
				nearest = current
				nearestInfo, err = os.Stat(current)
				if err != nil {
					return "", "", err
				}
			}
		} else if err == nil && info.Mode().IsRegular() && listsMember(current, manifest, nearestInfo) {
			member := ""
			if !explicit {
				member = readPackageName(filepath.Join(nearest, "kaede.toml"))
			}
			return current, member, nil
		}
		// 继续向上查找直到文件系统根目录，确认是否存在将 nearest 列为成员的上级工作区。
		// Stop only at the filesystem root after checking for enclosing workspaces.
		if filepath.Dir(current) == current {
			break
		}
	}
	// 保留 errNoProject 链供调用方区分“不在工程中”与“清单读取/格式失败”，同时带 USAGE: 前缀用于错误分类。
	// Wrap errNoProject so callers distinguish "outside a project" from manifest
	// read/parse failures, while keeping the USAGE: prefix for error classification.
	if nearest == "" {
		return "", "", fmt.Errorf("USAGE: searching parent directories from %q: %w", dir, errNoProject)
	}
	return nearest, "", nil
}

// readPackageName 为默认成员选择读取包名，无法提取时返回空串，把完整清单诊断留给解析器。
//
// readPackageName extracts the package name for default member selection,
// returning empty on read/parse failure so full diagnostics happen in the parser.
func readPackageName(file string) string {
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var doc struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return ""
	}
	return doc.Package.Name
}

// listsMember 判断上层工作区是否列出了当前工程。过滤不安全的相对路径后按目录身份比较，
// 避免仅凭路径字符串判定归属。
//
// listsMember checks whether an ancestor workspace lists member in its members
// array, filtering unsafe relative paths and comparing file identity via SameFile.
func listsMember(dir, file string, member os.FileInfo) bool {
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	// 这里只解析成员列表，选定工作区后由解析器结合工程上下文报告其他字段的问题。
	// Parse only workspace.members here; the resolver reports issues in other fields.
	var doc struct {
		Workspace struct {
			Members []string `toml:"members"`
		} `toml:"workspace"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return false
	}
	// 拒绝绝对路径、Windows 盘符/反斜杠和任何 ".." 片段，防止成员声明越出工作区根目录。
	// Reject absolute paths, Windows drive/backslash forms, and ".." segments so
	// member entries cannot escape the workspace root.
	for _, relative := range doc.Workspace.Members {
		if !filepath.IsLocal(relative) || strings.ContainsAny(relative, "\\:") || slices.Contains(strings.Split(relative, "/"), "..") {
			continue
		}
		path := filepath.Join(dir, filepath.FromSlash(relative))
		info, err := os.Stat(path)
		if err == nil && os.SameFile(info, member) {
			return true
		}
	}
	return false
}

// cacheDirectory 依次采用命令行参数、KAEDE_CACHE_DIR 或平台默认缓存目录，
// 并在交给后续阶段前转成绝对路径。
//
// cacheDirectory resolves the cache directory from the CLI flag, KAEDE_CACHE_DIR,
// or the platform default, returning an absolute path for downstream stages.
func cacheDirectory(value string) (string, error) {
	if value == "" {
		value = os.Getenv("KAEDE_CACHE_DIR")
	}
	if value == "" {
		base, err := platform.DefaultCacheDir()
		if err != nil {
			return "", fmt.Errorf("cannot locate the user cache. Specify a directory with --cache-dir or KAEDE_CACHE_DIR: %w", err)
		}
		value = base
	}
	return filepath.Abs(value)
}
