// metadata.go 查询当前已发布构建视图中的产物路径，供上层命令安全定位主产物与导入库。
// metadata.go queries artifact paths from the currently published build view so callers can
// safely locate primary outputs and import libraries.

package build

import (
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
)

// ActiveArtifactPaths 查询上次发布的构建视图，分别返回主产物与导入库路径。
// 参数无效、视图不可读或文件缺失时对应路径为空，调用方可据此省略未构建的条目。
// ActiveArtifactPaths inspects the latest published build view and returns the primary output
// and import-library paths. Empty strings are returned when arguments are invalid, the view
// cannot be read, or files are missing so callers can omit unbuilt artifacts.
func ActiveArtifactPaths(root string, graph model.Graph, nodeID, name, kind, profile string) (output, importLibrary string) {
	if !model.SupportedTarget(graph.Target) || !model.ValidName(profile) || !model.ValidName(name) {
		return "", ""
	}
	mode := filepath.Join(root, ".kaede", "view", graph.Target, profile)
	generation, err := readCurrentView(mode)
	if err != nil || generation == "" {
		return "", ""
	}
	dir := filepath.Join(mode, generation)
	// 带随机后缀的替代视图将实际产物树置于唯一的 products 子目录内。
	// Replacement views carrying a random suffix place the artifact tree under a products subdirectory.
	if strings.ContainsRune(generation, '-') {
		dir = filepath.Join(dir, "products")
	}
	// 通过 OpenRoot 把后续属性查询限制在该视图目录内，避免符号链接或路径越界。
	// Confine subsequent stat lookups to the view directory via OpenRoot to prevent symlink or path escapes.
	view, err := os.OpenRoot(dir)
	if err != nil {
		return "", ""
	}
	defer view.Close()
	u := &unit{key: nodeID + "/" + name, name: name, kind: kind}
	main, implib := outputNames(graph.Target, u)
	rootUnit := &unit{key: graph.Root + "/" + graph.TargetName}
	// 根目标直接使用约定的输出名，依赖静态库则按单元分目录存放以隔离同名归档。
	// Root targets use their conventional output name; dependency static libraries are isolated per unit to avoid collisions.
	if main != "" && kind == "staticlib" && u.key != rootUnit.key {
		main = filepath.Join("archive", storageStem(u), filepath.Base(main))
	}
	file := func(path string) string {
		if path == "" {
			return ""
		}
		path = filepath.Join(storageStem(rootUnit), path)
		// 使用 Lstat 并限定普通文件，跳过符号链接、目录或其他特殊条目。
		// Use Lstat and require regular files, skipping symlinks, directories, and special entries.
		info, err := view.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return ""
		}
		return filepath.Join(dir, path)
	}
	return file(main), file(implib)
}
