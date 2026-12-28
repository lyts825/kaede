// reproducible.go 定义可复现原生构建相关的路径映射、稳定对象命名以及 ELF 调试节过滤脚本，
// 消除工作区、工具链、依赖与临时目录差异对编译输出和静态归档的影响。
// reproducible.go defines path mappings, stable object naming, and ELF debug-section filtering
// scripts for reproducible native builds, removing variance from workspace, toolchain, dependency,
// and temporary directory paths in compiled outputs and static archives.

package build

import (
	"path/filepath"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
)

// translationUnitPrefix 同时用于对象文件命名和 ELF 链接脚本对项目编译单元的识别。
// translationUnitPrefix is used both for object file naming and by the ELF linker script to identify project translation units.
const translationUnitPrefix = "kaede-tu-"

// reproducibleELFScript 解决 Zig 隐式构建 glibc 和编译器运行库时忽略 Clang 路径映射的问题。
// 丢弃这些输入的调试节，保留项目对象及其归档成员的 DWARF 信息。
// 用 INSERT 扩展 lld 默认布局，兼容可执行文件和共享库。
// reproducibleELFScript works around Zig ignoring Clang path remapping when implicitly building
// glibc and compiler runtime libraries. It discards debug sections from those inputs while keeping
// DWARF data for project objects and their archive members, and uses INSERT to extend lld's default
// layout for both executables and shared libraries.
const reproducibleELFScript = `SECTIONS {
  /DISCARD/ : { *(EXCLUDE_FILE (*` + translationUnitPrefix + `*.o) .debug_*) }
} INSERT AFTER .text;
`

// reproducibleELF 仅为使用 Zig 工具链的 Linux 目标启用调试节过滤脚本。
// reproducibleELF enables the debug-section filtering script only for Linux targets built with the Zig toolchain.
func reproducibleELF(opt Options) bool {
	return model.OSForTarget(opt.Target) == "linux" && zigToolchain(opt.Tools)
}

// toolchainRoot 将工具链目录映射到稳定身份。宿主 GNU 工具依赖可变的系统目录，
// 不能作此假设。
// toolchainRoot maps the toolchain directory to a stable immutable identity. Host GNU tools rely
// on mutable system directories, so no immutable root assumption is made for them.
func (b executor) toolchainRoot() []actioncache.ImmutableRoot {
	tools := b.opt.Tools
	if tools.Root == "" || tools.HostGNU() {
		return nil
	}
	return []actioncache.ImmutableRoot{{Path: tools.Root, Digest: tools.ID, LogicalPath: actioncache.ToolchainPath}}
}

// compileRoots 收集当前编译可见的不可变目录。自身生成文件包含私有部分，
// 依赖仅传递公开部分。
// compileRoots collects immutable directories visible to the current compilation. The unit's own
// generated files include private groups, whereas dependencies expose only public groups.
func (b executor) compileRoots(u *unit) []actioncache.ImmutableRoot {
	roots := b.toolchainRoot()
	add := func(used *unit, includePrivate bool) {
		if prebuilt := used.prebuilt; prebuilt != nil && prebuilt.sdk.Immutable {
			roots = append(roots, actioncache.ImmutableRoot{
				Path: prebuilt.sdk.Root, Digest: prebuilt.sdk.SHA256, LogicalPath: actioncache.DependencyPath + "sdk/" + prebuilt.sdk.SHA256,
			})
		}
		if used.sourceTreeSHA256 != "" {
			roots = append(roots, actioncache.ImmutableRoot{
				Path: used.dir, Digest: used.sourceTreeSHA256, LogicalPath: actioncache.DependencyPath + used.sourceTreeSHA256,
			})
		}
		if used.mappedHeaders.Path != "" {
			roots = append(roots, used.mappedHeaders)
		}
		for _, group := range used.generatedGroups {
			if includePrivate || group.public {
				roots = append(roots, group.root)
			}
		}
	}
	// 本单元纳入私有与公开生成组，可见依赖只传递公开生成组。
	// Include both private and public generated groups for this unit; propagate only public groups from dependencies.
	add(u, true)
	u.visitCompileDependencies(func(used *unit) { add(used, false) })
	return unique(roots)
}

// nativeCompileFlags 在编译参数中加入路径映射，
// 消除工作区、依赖和临时目录在文件名与调试信息中的差异。
// nativeCompileFlags appends path-remapping flags to eliminate workspace, dependency, and staging
// directory differences from embedded filenames and debug information.
func (b executor) nativeCompileFlags(p *plan, u *unit, source string) (string, []string) {
	tool, flags := compileFlags(b.opt, p, u, source, false)
	if b.opt.Tools.CL() {
		return tool, flags
	}
	maps := b.compilePathMaps(u)
	if generated, ok := u.syntheticSources[source]; ok {
		maps = append(maps, generated.root)
	}
	if len(u.configure) != 0 || len(u.generatedHeaders()) != 0 {
		maps = append(maps, actioncache.ImmutableRoot{Path: b.stage, LogicalPath: actioncache.StagingPath})
	}
	// 先映射工作区，再映射更具体的工具链和依赖目录，兼容缓存位于工作区内的布局。
	// Map the workspace first, then more specific toolchain and dependency roots to support caches nested inside the workspace.
	for _, mapping := range maps {
		if !strings.ContainsRune(mapping.Path, '=') {
			// Clang 按字符串前缀匹配，末尾补分隔符以免误改同前缀的兄弟目录。
			// Clang matches prefixes textually, so append a separator to avoid rewriting sibling directories with a shared prefix.
			prefix := strings.TrimRight(mapping.Path, string(filepath.Separator)) + string(filepath.Separator)
			flags = append(flags, "-ffile-prefix-map="+prefix+"="+mapping.LogicalPath+"/")
			if slash := filepath.ToSlash(prefix); slash != prefix {
				flags = append(flags, "-ffile-prefix-map="+slash+"="+mapping.LogicalPath+"/")
			}
		}
	}
	// 带分隔符的前缀无法匹配目录本身。反向查找合适的逻辑路径，单独设置调试信息中的编译目录。
	// A prefix with a trailing separator cannot match the directory itself; search backwards for the most specific logical path and set the debug compilation dir explicitly.
	for i := len(maps) - 1; i >= 0; i-- {
		mapping := maps[i]
		if rel, err := filepath.Rel(mapping.Path, u.dir); err == nil && filepath.IsLocal(rel) {
			compDir := mapping.LogicalPath
			if rel != "." {
				compDir += "/" + filepath.ToSlash(rel)
			}
			if b.opt.Tools.GCC() {
				flags = append(flags, "-fdebug-prefix-map="+u.dir+"="+compDir)
			} else {
				flags = append(flags, "-fdebug-compilation-dir="+compDir)
			}
			break
		}
	}
	return tool, flags
}

// compilePathMaps 将工作区放在默认映射位置，再追加可见的工具链和依赖目录。
// compilePathMaps places the workspace as the default mapping and appends visible toolchain and dependency roots.
func (b executor) compilePathMaps(u *unit) []actioncache.ImmutableRoot {
	return append([]actioncache.ImmutableRoot{{Path: b.opt.Root, LogicalPath: actioncache.WorkspacePath}}, b.compileRoots(u)...)
}

// objectName 为每个源文件生成稳定的对象名，让相同文件名的不同翻译单元可以进入同一归档。
// objectName derives a stable object filename for each source file so distinct translation units
// with identical basenames can coexist in the same static archive.
func (u *unit) objectName(source string) string {
	// 归档成员表会保留对象文件名。普通源码按包相对路径取摘要，生成源码则用生成器身份，
	// 避免工作区的绝对路径或随机暂存目录影响归档内容。
	// Archive member tables record object filenames. Hash package-relative paths for regular sources
	// and generator identity for generated sources so absolute workspace or staging paths never leak into archives.
	if generated, ok := u.syntheticSources[source]; ok {
		return translationUnitPrefix + digest("\x00synthesize/" + generated.file)[:20] + ".o"
	}
	if generated, ok := u.generatedSources[source]; ok {
		return translationUnitPrefix + digest("\x00generate/" + generated.generator + "/" + generated.relative)[:20] + ".o"
	}
	relative, err := filepath.Rel(u.dir, source)
	if err != nil {
		relative = source
	}
	return translationUnitPrefix + digest(filepath.ToSlash(relative))[:20] + ".o"
}
