// module_scan.go 负责发现 C++20 模块依赖关系，支持通过 clang-scan-deps 输出 P1689 规则或回退到预处理流扫描，并构建无环拓扑依赖图。
// module_scan.go discovers C++20 module dependencies via clang-scan-deps (P1689) or streamed preprocessing, and builds an acyclic topological module graph.

package build

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/model"
)

// moduleSource 标识某个构建单元内的一份源码，路径相同但编译环境不同的文件分别扫描。
// moduleSource identifies a source file within a specific build unit so the same path compiled under different environments is scanned separately.
type moduleSource struct {
	unit *unit  // 所属构建单元 / Owning build unit
	path string // 源文件绝对路径 / Absolute source file path
}

// String 将目标键与适合展示的源路径组合起来，便于定位模块声明或导入错误。
// String formats the unit key together with a display-friendly source path for module error diagnostics.
func (src moduleSource) String() string {
	return src.unit.key + "/" + progressSource(src.unit.dir, src.path)
}

// moduleUnit 保存一个翻译单元提供的模块名、直接导入列表和接口属性。
// 纯消费方的 provides 为空；exported 区分接口单元与实现/非导出分区单元。
// moduleUnit records a translation unit's provided module name, direct imports, and interface export flag.
// Pure consumers leave provides empty; exported distinguishes interface units from implementation or non-exported partition units.
type moduleUnit struct {
	source   moduleSource // 对应的源码标识 / Source file identifier
	provides string       // 提供的具名模块或分区名（纯消费方为空）/ Provided named module or partition (empty for consumers)
	requires []string     // 直接导入的模块名列表 / Directly imported module names
	exported bool         // 是否为导出的模块接口单元 / Whether this is an exported module interface unit
}

// moduleGraph 同时按源文件和模块名建立索引，order 中每个提供者都先于使用它的翻译单元。
// moduleGraph indexes discovered module units by both source and logical module name, with order placing every provider before its dependents.
type moduleGraph struct {
	sources   map[moduleSource]*moduleUnit // 按（构建单元，源码路径）索引 / Indexed by (build unit, source path)
	providers map[string]*moduleUnit       // 按逻辑模块名索引唯一提供者 / Indexed by logical module name to its unique provider
	order     []*moduleUnit                // 依赖优先的拓扑顺序 / Dependency-first topological order
}

// moduleExtension 判断扩展名是否明确表示模块接口，
// 即使项目标准不足也需进入扫描流程报告错误。
// moduleExtension reports whether a file extension explicitly denotes a module interface so scanning can still diagnose insufficient language standards.
func moduleExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".cppm", ".ixx":
		return true
	}
	return false
}

// modulePlanCandidate 通过接口扩展名或 C++20 及以上源码中的关键词，
// 判断计划是否需要完整模块扫描。
// modulePlanCandidate checks interface extensions and keywords in C++20+ sources to decide whether the plan needs full module scanning.
func modulePlanCandidate(p *plan) bool {
	for _, u := range p.units {
		for _, src := range u.sources {
			if moduleExtension(src) || sourceLanguage(src) == "c++" && model.CXXLevel(u.standard) >= 2020 && moduleHint(src) {
				return true
			}
		}
	}
	return false
}

// moduleHint 分块查找可能的模块关键词以减少无关扫描。命中仅作提示，
// 注释与条件编译交给后续扫描区分。
// moduleHint scans a file in line chunks for potential module keywords to skip unrelated files; comments and conditional compilation are resolved later.
func moduleHint(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		part, err := reader.ReadSlice('\n')
		if bytes.Contains(part, []byte("module")) || bytes.Contains(part, []byte("import")) {
			return true
		}
		if err != nil && err != bufio.ErrBufferFull {
			return false
		}
	}
}

// scanModules 用实际编译配置扫描计划内符合语言要求的 C++ 文件，
// 仅将提供或使用模块的单元加入依赖图。
// scanModules scans eligible C++ sources in the plan using their actual compile flags and adds only units that provide or import modules to the graph.
func (b executor) scanModules(ctx context.Context, p *plan) (*moduleGraph, error) {
	var units []*moduleUnit
	for _, u := range p.units {
		for _, path := range u.sources {
			if sourceLanguage(path) != "c++" {
				continue
			}
			src := moduleSource{u, path}
			if model.CXXLevel(u.standard) < 2020 {
				// 显式模块接口扩展名在低于 C++20 时必须直接报错，普通 C++ 文件则跳过。
				// Explicit module interface extensions must fail below C++20, while ordinary C++ files are skipped.
				if moduleExtension(path) {
					return nil, fmt.Errorf("MODULE_UNSUPPORTED: %s requires C++20 or newer", src)
				}
				continue
			}
			// 先补入强制包含的预编译头语义再剔除抑制警告参数，使扫描能看到头中声明的模块关系。
			// Add textual forced-include PCH flags before stripping warning-suppression flags so declarations inside PCH headers are visible.
			tool, flags := b.nativeCompileFlags(p, u, path)
			flags = pchTextualFlags(u, path, flags)
			found, err := b.scanModuleSource(ctx, src, tool, scanFlags(flags))
			if err != nil {
				return nil, fmt.Errorf("MODULE_SCAN_FAILED: %s: %w", src, err)
			}
			if found.provides != "" || len(found.requires) != 0 {
				found.source = src
				units = append(units, &found)
			}
		}
	}
	return orderModuleGraph(units)
}

// scanModuleSource 直接解析已预处理的 SDK 源码。其他文件优先用已验证的扫描器，
// 条件不满足时读取预处理输出。
// scanModuleSource parses preprocessed SDK sources directly; other files prefer verified clang-scan-deps and fall back to streaming preprocessor output.
func (b executor) scanModuleSource(ctx context.Context, src moduleSource, compiler string, flags []string) (moduleUnit, error) {
	if module, _ := src.unit.sdkModule(src.path); module.Preprocessed {
		// SDK 中已预处理的接口可直接做词法扫描，无需再次调用外部编译器。
		// Preprocessed SDK interfaces can be lexed directly without invoking an external compiler.
		file, err := os.Open(src.path)
		if err != nil {
			return moduleUnit{}, err
		}
		defer file.Close()
		return scanPreprocessedModule(file)
	}
	// 非 Zig 工具链且命令长度允许内联时，优先使用随工具链验证过的 clang-scan-deps。
	// Prefer the verified bundled clang-scan-deps on non-Zig toolchains when the command fits inline.
	if !zigToolchain(b.opt.Tools) && inlineModuleScan(compiler, src.path, flags) {
		for _, executable := range []string{"bin/clang-scan-deps", "bin/clang-scan-deps.exe"} {
			if scanner, ok := b.opt.Tools.VerifiedFile(executable); ok {
				return b.scanP1689(ctx, src, scanner, compiler, flags)
			}
		}
	}
	// 通过管道边预处理边解析。解析失败时关闭读端以解除写入阻塞，最终优先报告解析错误。
	// Stream preprocessor output directly into the parser via a pipe; close the reader on parse failure to unblock the writer and prefer reporting parse errors.
	reader, writer := io.Pipe()
	// result 承载异步解析协程返回的模块记录与错误。
	// result carries the parsed module record and error from the background goroutine.
	type result struct {
		record moduleUnit
		err    error
	}
	parsed := make(chan result, 1)
	go func() {
		record, err := scanPreprocessedModule(reader)
		_ = reader.CloseWithError(err)
		parsed <- result{record, err}
	}()
	args := append(slices.Clone(flags), "-E", filepath.ToSlash(src.path))
	toolErr := b.commandOutput(ctx, src.unit.dir, compiler, args, writer)
	_ = writer.Close()
	scan := <-parsed
	if scan.err != nil {
		return moduleUnit{}, scan.err
	}
	return scan.record, toolErr
}

// inlineModuleScan 判断能否把整条编译命令直接放在扫描器的参数列表中。
// inlineModuleScan reports whether the entire compiler invocation can be passed inline to clang-scan-deps.
func inlineModuleScan(compiler, source string, flags []string) bool {
	if runtime.GOOS != "windows" {
		return true
	}
	// 扫描器的 -- 边界不采用编译驱动的响应文件格式。
	// Windows 长命令改走支持响应文件的离线预处理。
	// clang-scan-deps does not expand driver response files past --; long Windows commands fall back to preprocessing.
	size := len(compiler) + len(source)
	for _, flag := range flags {
		size += len(flag) + 1
	}
	return size <= responseThreshold
}

// moduleScannerExecutable 识别独立的依赖扫描器，
// 避免对它的整条参数列表套用编译器的引用规则。
// moduleScannerExecutable identifies the standalone dependency scanner executable so compiler-specific quoting rules are not applied to its full argument list.
func moduleScannerExecutable(path string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe") == "clang-scan-deps"
}

// p1689Unit 映射 P1689 中用于判别具名模块、接口和头文件单元的字段。
// p1689Unit maps the P1689 JSON fields used to distinguish named modules, interfaces, and header units.
type p1689Unit struct {
	LogicalName    string `json:"logical-name"`          // 模块或头文件逻辑名 / Logical module or header name
	IsInterface    bool   `json:"is-interface"`          // 是否为导出接口单元 / Whether the unit is a module interface
	UniqueOnSource bool   `json:"unique-on-source-path"` // 是否按源路径唯一标识（即头文件单元）/ True for header units unique by source path
	LookupMethod   string `json:"lookup-method"`         // 查找方式（仅接受 by-name）/ Lookup method (only by-name is accepted)
}

// scanP1689 让 clang-scan-deps 按本翻译单元的实际参数输出一份 P1689 依赖规则。
// scanP1689 invokes clang-scan-deps with the translation unit's flags to emit a P1689 dependency rule.
func (b executor) scanP1689(ctx context.Context, src moduleSource, scanner, compiler string, flags []string) (moduleUnit, error) {
	// P1689 需要主输出名。扫描不会写出这个对象文件，真实路径要等验证后由调度器分配。
	// P1689 requires a primary output name; scanning does not write it, and real paths are assigned later by the scheduler.
	args := append([]string{"-format=p1689", "--", compiler}, flags...)
	args = append(args, "-c", filepath.ToSlash(src.path), "-o", "kaede-module-scan.o")
	var stdout bytes.Buffer
	if err := b.commandOutput(ctx, src.unit.dir, scanner, args, &stdout); err != nil {
		return moduleUnit{}, err
	}
	return readP1689(&stdout)
}

// readP1689 仅接受单个翻译单元的指定版本规则。限制每份源码最多提供一个具名模块，
// 拒绝头文件单元。
// readP1689 parses a single translation unit in P1689 version 1 revision 0 format, allowing at most one named module provider and rejecting header units.
func readP1689(input io.Reader) (moduleUnit, error) {
	var document struct {
		Version  int `json:"version"`
		Revision int `json:"revision"`
		Rules    []struct {
			Provides []p1689Unit `json:"provides"`
			Requires []p1689Unit `json:"requires"`
		} `json:"rules"`
	}
	dec := json.NewDecoder(input)
	if err := dec.Decode(&document); err != nil {
		return moduleUnit{}, err
	}
	// 严格要求单个 JSON 对象且版本、修订号和规则数量都与期望格式完全一致。
	// Strictly require a single JSON object matching version 1, revision 0, and exactly one rule.
	if dec.Decode(new(any)) != io.EOF || document.Version != 1 || document.Revision != 0 || len(document.Rules) != 1 {
		return moduleUnit{}, fmt.Errorf("expected one P1689 version 1, revision 0 translation unit")
	}
	rule := document.Rules[0]
	var unit moduleUnit
	for _, provide := range rule.Provides {
		// unique-on-source-path 标志表示头文件单元而非具名模块。
		// unique-on-source-path identifies a header unit rather than a named module.
		if unit.provides != "" || provide.UniqueOnSource || !validModuleName(provide.LogicalName) {
			return moduleUnit{}, fmt.Errorf("invalid or multiple named module providers in P1689 output")
		}
		unit.provides, unit.exported = provide.LogicalName, provide.IsInterface
	}
	for _, require := range rule.Requires {
		// 仅允许按具名模块查找的导入，拒绝基于路径的头文件单元导入。
		// Accept only named-module by-name imports; reject path-based header-unit imports.
		if !validModuleName(require.LogicalName) || require.UniqueOnSource || (require.LookupMethod != "" && require.LookupMethod != "by-name") {
			return moduleUnit{}, fmt.Errorf("MODULE_UNSUPPORTED: header-unit imports are unsupported")
		}
		unit.requires = append(unit.requires, require.LogicalName)
	}
	unit.requires = unique(unit.requires)
	return unit, nil
}

// orderModuleGraph 检查提供者唯一性、导入可见性和依赖环，
// 再按深度优先遍历的完成顺序排列模块。
// orderModuleGraph verifies provider uniqueness, import visibility, and acyclicity, then orders modules in DFS post-order.
func orderModuleGraph(units []*moduleUnit) (*moduleGraph, error) {
	g := &moduleGraph{sources: make(map[moduleSource]*moduleUnit), providers: make(map[string]*moduleUnit)}
	for _, u := range units {
		g.sources[u.source] = u
		if u.provides == "" {
			continue
		}
		if previous := g.providers[u.provides]; previous != nil {
			return nil, fmt.Errorf("MODULE_DUPLICATE: %q provided by %s and %s", u.provides, previous.source, u.source)
		}
		g.providers[u.provides] = u
	}
	// active 标识当前递归栈，done 标识已经排好序的单元。只有回到前者才构成环。
	// active tracks the current DFS recursion stack while done marks finished units; revisiting an active node indicates a cycle.
	active := make(map[*moduleUnit]bool)
	done := make(map[*moduleUnit]bool)
	var stack []*moduleUnit
	var visit func(*moduleUnit) error
	visit = func(u *moduleUnit) error {
		if done[u] {
			return nil
		}
		if active[u] {
			// 只截取栈中从环起点到当前节点的一段，输出完整的闭合依赖环。
			// Slice the stack from the cycle entry to the current node to format the exact closed dependency cycle.
			start := slices.Index(stack, u)
			cycle := make([]string, 0, len(stack)-start+1)
			for _, at := range stack[start:] {
				cycle = append(cycle, at.provides)
			}
			return fmt.Errorf("MODULE_CYCLE: %s", strings.Join(append(cycle, u.provides), " -> "))
		}
		active[u] = true
		stack = append(stack, u)
		// 计划中存在同名提供者还不够，导入方必须能通过自己的编译依赖访问它。
		// Having a provider somewhere in the plan is insufficient; the importer must reach it through compile dependencies.
		visible := map[*unit]bool{u.source.unit: true}
		u.source.unit.visitCompileDependencies(func(dep *unit) { visible[dep] = true })
		for _, name := range u.requires {
			provider := g.providers[name]
			if provider == nil {
				return fmt.Errorf("MODULE_MISSING: %s imports %q, which has no provider", u.source, name)
			}
			if !visible[provider.source.unit] {
				return fmt.Errorf("MODULE_MISSING: %s imports %q from %s without a visible dependency", u.source, name, provider.source)
			}
			if err := visit(provider); err != nil {
				return err
			}
		}
		stack = stack[:len(stack)-1]
		delete(active, u)
		done[u] = true
		g.order = append(g.order, u)
		return nil
	}
	for _, u := range units {
		if err := visit(u); err != nil {
			return nil, err
		}
	}
	return g, nil
}
