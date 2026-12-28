// dependencies.go 根据环境组件接口推导编译器、宏、标准版本与链接参数。
// dependencies.go derives compiler, macro, C++ standard, and linker flags from environment component interfaces.

package envshim

import (
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/platform"
)

// driverLinks 识别仅查询、预处理、扫描和编译的驱动调用，
// 避免向这些命令加入链接库及运行时参数。
//
// driverLinks detects driver invocations that only query, preprocess, scan, or compile,
// preventing linker libraries and runtime flags from being appended to those commands.
func driverLinks(user []string) bool {
	// 仅传入单个 -v 时用于打印驱动/工具链版本信息，不触发链接。
	// A lone -v prints driver/toolchain version info without invoking the linker.
	if len(user) == 1 && user[0] == "-v" {
		return false
	}
	for _, arg := range user {
		switch arg {
		case "-c", "-E", "-S", "-M", "-MM", "-fsyntax-only", "--version", "-###", "-dumpmachine":
			return false
		}
		if strings.HasPrefix(arg, "-print-") {
			return false
		}
	}
	return true
}

// DependencyFlags 根据直接组件的公开接口推导头文件、宏和最低 C++ 标准，
// 只有需要链接时才展开库依赖并返回后置参数。
// 返回的 compile 应置于用户参数之前，link 应置于用户参数之后。
//
// DependencyFlags derives include paths, macros, and the minimum C++ standard from
// the public interfaces of direct components, expanding library dependencies and returning
// trailing flags only when linking is required. The returned compile flags must precede
// user arguments, and link flags must follow them.
func DependencyFlags(root string, m Metadata, installation Installation, cxx bool, user []string) (compile, link []string, err error) {
	index := Index(installation)
	standard := 0
	// 按 "I:<dir>" 和 "D:<define>" 区分命名空间去重，保留公开闭包中首次出现的顺序。
	// Deduplicate under separate "I:<dir>" and "D:<define>" namespaces while preserving first-seen order in the public closure.
	seen := make(map[string]bool)
	add := func(flag string, args ...string) {
		if !seen[flag] {
			compile = append(compile, args...)
			seen[flag] = true
		}
	}
	for _, c := range PublicClosure(index, m.DirectComponents) {
		i := c.Interface
		for _, dir := range i.IncludeDirs {
			add("I:"+dir, "-isystem", filepath.Join(root, filepath.FromSlash(dir)))
		}
		for _, define := range i.Defines {
			add("D:"+define, "-D"+define)
		}
		standard = max(standard, i.CXXStandard)
	}
	// 用户显式选择的语言标准优先，缺省时才按所有可见组件中最高的要求补充（如 2020 -> -std=c++20）。
	// Respect an explicit user language standard; otherwise fall back to the highest requirement among visible components (e.g., 2020 -> -std=c++20).
	if cxx && standard != 0 && !slices.ContainsFunc(user, func(s string) bool { return strings.HasPrefix(s, "-std=") }) {
		compile = append(compile, "-std=c++"+strconv.Itoa(standard%100))
	}
	// 非 MSVC 的 Windows 目标在静态 C++ 运行库模式下默认追加 -static，但构建共享库（-shared）时除外。
	// Non-MSVC Windows targets default to -static when using a static C++ runtime, except when building a shared library (-shared).
	if m.Toolchain.Flavor != "msvc" && strings.Contains(m.Target, "windows") && m.CXXRuntime == "static" && !slices.Contains(user, "-shared") {
		compile = append(compile, "-static", "-Wno-unused-command-line-argument")
	}
	if !driverLinks(user) {
		return compile, nil, nil
	}
	order, whole, err := linkOrder(index, m.DirectComponents)
	if err != nil {
		return nil, nil, err
	}
	linux := strings.Contains(m.Target, "linux")
	shared := m.CXXRuntime == "shared"
	for _, id := range order {
		i := index[id].Interface
		shared = shared || i.Kind == "sharedlib"
		// 优先使用导入库（如 Windows DLL 的 .lib/.dll.a），不存在时再回退到主库文件。
		// Prefer the import library (e.g., .lib/.dll.a for Windows DLLs), falling back to the primary library file.
		if file := cmp.Or(i.ImportLibrary, i.Library); file != "" {
			name := filepath.Join(root, filepath.FromSlash(file))
			if !whole[id] {
				link = append(link, name)
			} else if m.Toolchain.Flavor == "msvc" {
				link = append(link, "-Xlinker", "/wholearchive:"+name)
			} else {
				link = append(link, "-Wl,--whole-archive", name, "-Wl,--no-whole-archive")
			}
		}
		for _, lib := range i.SystemLibraries {
			// WASI 不具备完整宿主系统库，提前拦截不可用项并给出明确错误码。
			// WASI lacks full host system libraries; reject unavailable entries early with an explicit error code.
			if platform.IsWASI(m.Target) && !platform.WASISystemLibrary(m.Target, lib) {
				return nil, nil, fmt.Errorf("TARGET_UNSUPPORTED: system library %s is unavailable on %s", lib, m.Target)
			}
			if m.Toolchain.Flavor == "msvc" {
				link = append(link, "-Xlinker", "/defaultlib:"+lib+".lib")
			} else {
				link = append(link, "-l"+lib)
			}
		}
	}
	// Linux 共享库需要能从环境 lib 目录装载。指定共享 C++ 运行库时，避免驱动再链接默认实现。
	// Linux shared libraries must resolve from the environment lib directory. When a shared C++ runtime is selected, avoid linking the driver's default implementation.
	if linux && shared {
		link = append(link, "-Xlinker", "-rpath", "-Xlinker", filepath.Join(root, "lib"))
		if m.CXXRuntime == "shared" {
			link = append(link, "-nostdlib++", filepath.Join(root, "lib", "libcpx-cxx.so"))
		}
	}
	return compile, link, nil
}

// linkOrder 按消费方先于被依赖库的顺序排列链接输入，同时合并所有入边提出的整库链接要求。
//
// linkOrder orders link inputs with consumers before their dependencies while merging
// whole-archive requirements from all incoming edges.
func linkOrder(index map[string]Component, roots []string) ([]string, map[string]bool, error) {
	var order []string
	whole := make(map[string]bool)
	// state 记录三色 DFS 状态：0 未访问，1 正在递归栈中（再次遇到即成环），2 已完成。
	// state tracks three-color DFS status: 0 unvisited, 1 on recursion stack (re-entry indicates a cycle), 2 finished.
	state := make(map[string]int)
	var visit func(string) error
	visit = func(id string) error {
		switch state[id] {
		case 1:
			return fmt.Errorf("library component dependency cycle involving %s", id)
		case 2:
			return nil
		}
		state[id] = 1
		i := index[id].Interface
		// 共享库已自行链接私有依赖，其他库还要把私有依赖传递到最终链接命令。
		// Shared libraries already link their own private dependencies; other kinds must propagate them to the final link command.
		edges := i.Public
		if i.Kind != "sharedlib" {
			edges = slices.Concat(edges, i.Private)
		}
		// 逆序访问依赖和根节点，最后反转后序遍历结果，在满足依赖约束的同时尽量保留声明顺序。
		// Visit edges and roots in reverse and then reverse the post-order output to preserve declaration order while honoring dependency constraints.
		for j := len(edges) - 1; j >= 0; j-- {
			edge := edges[j]
			// 任一入边要求 whole-archive 时即升级该依赖的整库链接标记。
			// Promote the dependency to whole-archive linking if any incoming edge requests it.
			whole[edge.ID()] = whole[edge.ID()] || edge.WholeArchive
			if err := visit(edge.ID()); err != nil {
				return err
			}
		}
		order = append(order, id)
		state[id] = 2
		return nil
	}
	for j := len(roots) - 1; j >= 0; j-- {
		if err := visit(roots[j]); err != nil {
			return nil, nil, err
		}
	}
	slices.Reverse(order)
	return order, whole, nil
}
