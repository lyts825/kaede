// logical.go 负责本机路径与稳定逻辑路径之间的双向映射，以及编译参数和环境变量的路径规范化。
// logical.go handles bidirectional mapping between native and stable logical paths, plus path canonicalization for arguments and environment variables.

package actioncache

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// 逻辑路径只用于描述动作身份，实际执行仍使用本机路径。
// 无法归入已知根的路径保留 native 标记，避免与映射后的路径混淆。
// Logical paths describe action identity only; actual execution still uses native host paths.
// Paths outside known roots keep the native prefix to avoid colliding with mapped logical paths.
const (
	WorkspacePath    = "/kaede-src"       // 工作区根目录的逻辑名。/ Logical name for the workspace root.
	ToolchainPath    = "/kaede-toolchain" // 工具链根目录的逻辑名。/ Logical name for the toolchain root.
	DependencyPath   = "/kaede-dep/"      // 不可变依赖树逻辑名前缀。/ Logical prefix for immutable dependency trees.
	StagingPath      = "/kaede-stage"     // 生成输入暂存区的逻辑名。/ Logical name for the generated-input staging root.
	cachePath        = "/kaede-cache"     // 独立于工作区的动作缓存根目录逻辑名。/ Logical name for an external action cache root.
	nativePathPrefix = "native:"        // 无法归入任何已知根的绝对路径前缀。/ Prefix for absolute paths outside all known roots.
)

// LogicalArguments 按动作键相同的规则规范化编译参数，供构建方生成可比较的命令记录。
// LogicalArguments canonicalizes compiler arguments using the same rules as action keying so callers can record comparable commands.
func LogicalArguments(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyArguments()
}

// LogicalEnvironment 仅替换已知环境变量中的路径，保留其他值及 PATH 中各目录的优先级。
// LogicalEnvironment replaces paths only in known environment variables, preserving all other values and PATH entry precedence.
func LogicalEnvironment(a Action) []string {
	a.paths = pathMappings(a)
	return a.keyEnvironment()
}

// pathMapping 关联一个本机根目录与其在动作记录中的稳定名称。
// pathMapping associates a native host root directory with its stable name in action records.
type pathMapping struct {
	disk    string // 已清理的本机绝对根目录。/ Cleaned native absolute root directory.
	logical string // 对应的逻辑路径前缀。/ Corresponding logical path prefix.
}

// pathMappings 按物理根路径长度降序匹配，
// 让工作区内部的暂存目录和依赖树优先使用自己的逻辑名。
// pathMappings builds root mappings sorted by descending physical path length so nested staging and dependency roots win over enclosing roots.
func pathMappings(a Action) []pathMapping {
	paths := make([]pathMapping, 0, len(a.ImmutableRoots)+2)
	for _, root := range a.ImmutableRoots {
		if root.LogicalPath != "" {
			paths = append(paths, pathMapping{root.Path, root.LogicalPath})
		}
	}
	paths = append(paths, pathMapping{a.Workspace, WorkspacePath})
	if a.StagingRoot != "" {
		paths = append(paths, pathMapping{a.StagingRoot, StagingPath})
	}
	// 缓存目录与工作区相同时不重复注册，以免覆盖工作区的逻辑名。
	// Skip registering CacheDir when it equals Workspace so it does not shadow the workspace logical name.
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) {
		paths = append(paths, pathMapping{a.CacheDir, cachePath})
	}
	// 按物理长度稳定降序排列，保证最深层根目录优先命中且等长条目保持原有优先级。
	// Stable descending sort ensures the deepest root matches first while preserving input order for ties.
	slices.SortStableFunc(paths, func(a, b pathMapping) int { return len(b.disk) - len(a.disk) })
	return paths
}

// logicalPath 将属于已知根的路径转换为斜杠分隔的逻辑路径，跨卷或位于根外时保留本机身份。
// logicalPath converts a path under a known root to a slash-separated logical path, preserving native identity across volumes or outside roots.
func (a Action) logicalPath(disk string) string {
	for _, mapping := range a.paths {
		// 使用 Rel 判断目录边界，避免 /ws 误匹配同前缀兄弟目录 /ws2。
		// Use filepath.Rel to enforce directory boundaries so /ws never matches sibling /ws2.
		relative, err := filepath.Rel(mapping.disk, disk)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		if relative == "." {
			return mapping.logical
		}
		return mapping.logical + "/" + filepath.ToSlash(relative)
	}
	return nativePathPrefix + disk
}

// physicalPath 用当前动作的根目录还原持久化路径。还原后再映射一次，
// 只有逻辑名完全一致才接受，防止路径在另一台主机上指向不同的目录范围。
// physicalPath resolves a persisted logical path against the current action roots and round-trips it to ensure identical logical identity.
func (a Action) physicalPath(logical string) (string, bool) {
	if disk, ok := strings.CutPrefix(logical, nativePathPrefix); ok {
		return disk, filepath.IsAbs(disk) && a.logicalPath(disk) == logical
	}
	for _, mapping := range a.paths {
		if logical == mapping.logical {
			return mapping.disk, a.logicalPath(mapping.disk) == logical
		}
		relative, ok := strings.CutPrefix(logical, mapping.logical+"/")
		// fs.ValidPath 拒绝绝对路径、空段和 ".."，Localize 再拦截宿主非法名称。
		// fs.ValidPath rejects absolute paths, empty segments, and ".."; filepath.Localize rejects host-invalid names.
		if !ok || !fs.ValidPath(relative) {
			continue
		}
		tail, err := filepath.Localize(relative)
		if err != nil {
			return "", false
		}
		disk := filepath.Join(mapping.disk, tail)
		// 往返校验确保还原后的路径未被更深层的映射（如工作区内的暂存目录）遮蔽。
		// Round-trip verification guarantees the resolved path is not shadowed by a deeper mapping such as a staging root inside the workspace.
		return disk, a.logicalPath(disk) == logical
	}
	return "", false
}

// keyArguments 保持编译器参数顺序，只在确定是路径的位置替换绝对路径。
// 内部用 NUL 标记已转换的值，避免与用户传入的普通文本碰撞。
// keyArguments preserves compiler argument order and rewrites absolute paths only in recognized path positions.
// Converted values carry an internal NUL prefix so they cannot collide with literal user text.
func (a Action) keyArguments() []string {
	args := slices.Clone(a.Args)
	for i, arg := range args {
		if filepath.IsAbs(arg) && cleanArgumentPath(arg) {
			args[i] = "\x00" + a.logicalPath(arg)
			continue
		}
		// 前缀映射只转换等号左侧的本机路径，保留末尾分隔符和右侧的目标拼写。
		// For -ffile-prefix-map, rewrite only the left-hand host path while preserving any trailing separator and the right-hand target spelling.
		if rest, ok := strings.CutPrefix(arg, "-ffile-prefix-map="); ok {
			if from, to, ok := strings.Cut(rest, "="); ok && filepath.IsAbs(from) {
				native := filepath.FromSlash(from)
				clean := filepath.Clean(native)
				if native == clean || native == clean+string(filepath.Separator) {
					logical := a.logicalPath(clean)
					if strings.HasSuffix(native, string(filepath.Separator)) {
						logical += "/"
					}
					args[i] = "-ffile-prefix-map=\x00" + logical + "=" + to
				}
			}
			continue
		}
		// 仅识别固定前缀紧接绝对路径的编译/链接选项，避免误改用户宏或普通字符串参数。
		// Match only known compiler/linker options immediately followed by an absolute path so macros and ordinary strings stay intact.
		for _, prefix := range []string{"--sysroot=", "--ld-path=", "-resource-dir=", "-isystem", "-iquote", "-idirafter", "-I", "-L"} {
			if disk, ok := strings.CutPrefix(arg, prefix); ok && filepath.IsAbs(disk) && cleanArgumentPath(disk) {
				args[i] = prefix + "\x00" + a.logicalPath(disk)
				break
			}
		}
	}
	return args
}

// cleanArgumentPath 仅接受无需折叠目录分量的路径，避免规范化步骤改变编译器实际遍历的路径。
// cleanArgumentPath accepts only paths that require no segment folding so canonicalization cannot alter what the compiler traverses.
func cleanArgumentPath(disk string) bool {
	return filepath.Clean(disk) == filepath.FromSlash(disk)
}

// keyEnvironment 按宿主规则处理环境变量名。PATH 逐段映射，
// 临时目录和 Zig 缓存变量按单一路径映射。
// keyEnvironment handles variable names using host case rules, mapping PATH entry-by-entry and temp/Zig cache variables as single paths.
func (a Action) keyEnvironment() []string {
	environment := slices.Clone(a.Environment)
	for i, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch pathID(key) {
		case pathID("PATH"):
			// PATH 按列表分隔符逐项转换，保持原有查找优先级不变。
			// Rewrite each PATH segment individually while preserving search order precedence.
			parts := strings.Split(value, string(filepath.ListSeparator))
			for j, disk := range parts {
				if filepath.IsAbs(disk) && cleanArgumentPath(disk) {
					parts[j] = "\x00" + a.logicalPath(disk)
				}
			}
			environment[i] = key + "=" + strings.Join(parts, string(filepath.ListSeparator))
		case pathID("TMPDIR"), pathID("TMP"), pathID("TEMP"), pathID("ZIG_GLOBAL_CACHE_DIR"), pathID("ZIG_LOCAL_CACHE_DIR"):
			if filepath.IsAbs(value) && cleanArgumentPath(value) {
				environment[i] = key + "=\x00" + a.logicalPath(value)
			}
		}
	}
	return environment
}
