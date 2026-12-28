// targets.go 管理 CMake 目标声明、属性作用域合并、语言标准提升以及构建图生成。
// targets.go manages CMake target declarations, usage-requirement propagation, language standard
// promotion, and final build-graph construction.

package cmakeproject

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/model"
)

// usage 保存头文件目录、预处理宏和最低语言标准，同一结构分别表示自身与消费方的需求。
//
// usage holds include directories, preprocessor definitions, and minimum C/C++ language standards,
// reused for both a target's own compile settings and its propagated interface requirements.
type usage struct {
	includes, defines []string // 包含目录与宏定义列表。Include directories and macro definitions.
	c, cxx            string   // 最低 C 与 C++ 语言标准。Minimum C and C++ language standards.
}

// link 暂存链接项、声明位置和可见性，等全部目标声明完成后再解析别名和引用。
//
// link defers a link dependency together with its declaration command and visibility until all
// targets in the project have been declared.
type link struct {
	decl        command // 声明该链接依赖的命令。Command declaring this link edge.
	name, scope string  // 目标或库名及 PRIVATE/PUBLIC/INTERFACE 可见性。Library name and visibility scope.
}

// target 关联原始声明和原生目标：compile 汇总本目标生效的 PRIVATE/PUBLIC 要求，
// public 汇总向下游传播的 INTERFACE/PUBLIC 要求，links 延后到 graphs 阶段统一解析。
//
// target pairs a CMake declaration with its native model.Target: compile collects PRIVATE/PUBLIC
// requirements for this target, public collects INTERFACE/PUBLIC requirements propagated downstream,
// and links are resolved later during graphs().
type target struct {
	decl    command      // 目标声明命令。Target declaration command.
	model   model.Target // 输出的原生目标模型。Resulting native target model.
	compile usage        // 自身编译需求。Target's own compile requirements.
	public  usage        // 对外传播需求。Propagated interface requirements.
	links   []link       // 待解析的链接依赖。Deferred link dependencies.
}

// addTarget 注册可执行目标、库或指向已声明目标的别名，
// 按显式库类型或 BUILD_SHARED_LIBS 确定链接方式。
//
// addTarget registers an executable, library, or ALIAS referencing an existing target, resolving
// library linkage from explicit keywords or BUILD_SHARED_LIBS.
func (p *project) addTarget(c command, dir string, args []string, scope map[string]string) error {
	if len(args) == 0 {
		return c.invalid("expected a target name")
	}
	name, rest := args[0], args[1:]
	if _, exists := p.aliases[name]; exists || p.targets[name] != nil {
		return c.invalid("target %q already exists", name)
	}
	// ALIAS 目标只能指向已声明的真实目标，不允许指向另一个别名。
	// ALIAS targets must refer to an already-declared real target, never to another alias.
	if len(rest) > 0 && rest[0] == "ALIAS" {
		if len(rest) != 2 || p.targets[rest[1]] == nil {
			return c.invalid("ALIAS requires a previously declared target")
		}
		p.aliases[name] = rest[1]
		return nil
	}
	if !model.ValidName(name) {
		return c.unsupported("target name %q", name)
	}
	// 库类型优先级：显式 STATIC/SHARED/INTERFACE > BUILD_SHARED_LIBS > 默认 staticlib。
	// Library kind precedence: explicit STATIC/SHARED/INTERFACE > BUILD_SHARED_LIBS > default staticlib.
	kind := "bin"
	if c.name == "add_library" {
		kind = "staticlib"
		if value, _ := p.lookup(scope, "BUILD_SHARED_LIBS"); truth(value) {
			kind = "sharedlib"
		}
		if len(rest) != 0 {
			switch rest[0] {
			case "STATIC", "SHARED", "INTERFACE":
				kind = map[string]string{"STATIC": "staticlib", "SHARED": "sharedlib", "INTERFACE": "header-only"}[rest[0]]
				rest = rest[1:]
			}
		}
	}
	if len(rest) != 0 && slices.Contains([]string{"WIN32", "EXCLUDE_FROM_ALL", "IMPORTED", "OBJECT", "MODULE", "UNKNOWN"}, rest[0]) {
		return c.unsupported("target type or option %q", rest[0])
	}
	t := &target{decl: c, model: model.Target{Name: name, Kind: kind}}
	// 在目标声明处捕获默认语言标准，后续作用域变化不应回写已建立的目标。
	// Snapshot default language standards at declaration time so later scope edits do not mutate it.
	if kind != "header-only" {
		var err error
		if standard, exists := p.lookup(scope, "CMAKE_C_STANDARD"); exists && standard != "" {
			err = t.compile.standard("c_std_" + standard)
		}
		if standard, exists := p.lookup(scope, "CMAKE_CXX_STANDARD"); err == nil && exists && standard != "" {
			err = t.compile.standard("cxx_std_" + standard)
		}
		if err != nil {
			return c.unsupported("%s", err)
		}
	}
	for _, source := range rest {
		if err := p.addSource(t, c, dir, source); err != nil {
			return err
		}
	}
	p.targets[name], p.order = t, append(p.order, t)
	return nil
}

// addSource 只把可编译的源文件加入目标，并将其规范为项目相对路径。
// 纯接口库不允许带编译单元。
//
// addSource adds compilable source files to a target as project-relative slash paths, rejecting
// translation units on INTERFACE (header-only) libraries.
func (p *project) addSource(t *target, c command, dir, source string) error {
	file, err := p.path(c, dir, source, false)
	if err != nil {
		return err
	}
	if file == t.decl.file {
		return c.invalid("project file cannot be used as a source: %q", source)
	}
	switch strings.ToLower(filepath.Ext(file)) {
	case ".h", ".hh", ".hpp", ".hxx", ".inl":
		return nil // 头文件由包含依赖发现，无需单独编译。Headers are discovered via includes, not compiled directly.
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".cp":
		if t.model.Kind == "header-only" {
			return c.unsupported("compilable sources in an INTERFACE library")
		}
	default:
		return c.unsupported("source file type %q", source)
	}
	rel, _ := filepath.Rel(p.root, file)
	t.model.Sources = append(t.model.Sources, filepath.ToSlash(rel))
	return nil
}

// targetCommand 解析 target_* 命令中可重复切换的作用域，
// 按属性类型分别登记源码、包含目录、宏、标准和链接项。
//
// targetCommand parses target_* commands with repeatable visibility keywords and records sources,
// include directories, macros, language features, and link dependencies accordingly.
func (p *project) targetCommand(c command, dir string, args []string) error {
	if len(args) == 0 || p.targets[args[0]] == nil {
		return c.invalid("expected a declared target")
	}
	t := p.targets[args[0]]
	if len(args) < 2 {
		return c.invalid("expected target properties")
	}
	scope := ""
	if c.name == "target_link_libraries" && !visibility(args[1]) {
		scope = "PUBLIC" // 未写作用域的形式默认向下游传递链接依赖。Unscoped form defaults to PUBLIC propagation.
	}
	for _, value := range args[1:] {
		if visibility(value) {
			scope = value
			continue
		}
		if scope == "" {
			return c.unsupported("option %q, expected PRIVATE, PUBLIC, or INTERFACE", value)
		}
		if t.model.Kind == "header-only" && scope != "INTERFACE" {
			return c.invalid("an INTERFACE library requires INTERFACE scope")
		}
		// 本次只规划源码树内的构建，跳过安装接口，展开构建接口，其他未实现的生成器表达式报错。
		// Only in-tree builds are planned: skip INSTALL_INTERFACE, unwrap BUILD_INTERFACE, and reject other generator expressions.
		if c.name == "target_include_directories" && strings.HasPrefix(value, "$<INSTALL_INTERFACE:") && strings.HasSuffix(value, ">") {
			continue
		}
		if c.name == "target_include_directories" && strings.HasPrefix(value, "$<BUILD_INTERFACE:") && strings.HasSuffix(value, ">") {
			value = strings.TrimSuffix(strings.TrimPrefix(value, "$<BUILD_INTERFACE:"), ">")
		}
		if strings.Contains(value, "$<") {
			return c.unsupported("generator expression %q", value)
		}
		switch c.name {
		case "target_sources":
			if scope != "PRIVATE" {
				return c.unsupported("sources propagated to dependent targets")
			}
			if err := p.addSource(t, c, dir, value); err != nil {
				return err
			}
		// CMake 关键字 debug/optimized/general 会按配置切换库，此处暂不支持；
		// 含 "::" 的名称允许先登记，留到 graphs 阶段核验是否为本地别名。
		// Per-config keywords (debug/optimized/general) are unsupported; names containing "::"
		// are deferred to graphs() to verify whether they match a local alias.
		case "target_link_libraries":
			if scope == "INTERFACE" && t.model.Kind != "header-only" {
				return c.unsupported("interface-only link dependencies in a non-INTERFACE library")
			}
			if value == "debug" || value == "optimized" || value == "general" || !model.ValidName(value) && !strings.Contains(value, "::") {
				return c.unsupported("link item %q", value)
			}
			t.links = append(t.links, link{c, value, scope})
		case "target_include_directories":
			dir, err := p.path(c, dir, value, true)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(p.root, dir)
			t.applyUsage(scope, func(u *usage) { u.includes = append(u.includes, filepath.ToSlash(rel)) })
		case "target_compile_definitions":
			value = strings.TrimPrefix(value, "-D")
			key, _, _ := strings.Cut(value, "=")
			if !variableName(key) || strings.ContainsAny(value, "\r\n\x00") {
				return c.unsupported("macro definition %q", value)
			}
			t.applyUsage(scope, func(u *usage) { u.defines = append(u.defines, value) })
		case "target_compile_features":
			if err := (&usage{}).standard(value); err != nil {
				return c.unsupported("%s", err)
			}
			t.applyUsage(scope, func(u *usage) { _ = u.standard(value) })
		}
	}
	return nil
}

// visibility 识别可以切换后续目标属性传播范围的三个关键字。
//
// visibility reports whether value is one of the three CMake scope keywords.
func visibility(value string) bool {
	return value == "PRIVATE" || value == "PUBLIC" || value == "INTERFACE"
}

// applyUsage 将 PRIVATE 属性用于本目标，将 INTERFACE 属性传给消费方，
// PUBLIC 同时作用于两侧。
//
// applyUsage applies PRIVATE attributes to the target itself, INTERFACE attributes to downstream
// consumers, and PUBLIC attributes to both.
func (t *target) applyUsage(scope string, apply func(*usage)) {
	if scope != "INTERFACE" {
		apply(&t.compile)
	}
	if scope != "PRIVATE" {
		apply(&t.public)
	}
}

// cStandards 按标准演进顺序排列支持的 C 语言版本，空串代表尚未指定。
// cStandards orders supported C standards chronologically; empty string means unspecified.
var cStandards = []string{"", "c90", "c99", "c11", "c17", "c23"}

// standard 接受语言标准形式的编译特性，重复声明时为 C 与 C++ 分别保留最高要求。
//
// standard parses c_std_* / cxx_std_* compile features, keeping the highest required standard per language.
func (u *usage) standard(value string) error {
	if version, ok := strings.CutPrefix(value, "cxx_std_"); ok && model.CXXLevel("c++"+version) != 0 {
		if model.CXXLevel("c++"+version) > model.CXXLevel(u.cxx) {
			u.cxx = "c++" + version
		}
		return nil
	}
	if version, ok := strings.CutPrefix(value, "c_std_"); ok && slices.Contains(cStandards, "c"+version) {
		if slices.Index(cStandards, "c"+version) > slices.Index(cStandards, u.c) {
			u.c = "c" + version
		}
		return nil
	}
	return fmt.Errorf("compile feature %q", value)
}

// merge 合并传递的公开编译要求，目录和宏保留首次出现的次序，标准只升不降。
//
// merge folds transitive public usage requirements, preserving first-seen order for includes and
// defines while monotonically raising language standards.
func (u *usage) merge(v usage) {
	for _, dir := range v.includes {
		if !slices.Contains(u.includes, dir) {
			u.includes = append(u.includes, dir)
		}
	}
	for _, define := range v.defines {
		if !slices.Contains(u.defines, define) {
			u.defines = append(u.defines, define)
		}
	}
	if slices.Index(cStandards, v.c) > slices.Index(cStandards, u.c) {
		u.c = v.c
	}
	if model.CXXLevel(v.cxx) > model.CXXLevel(u.cxx) {
		u.cxx = v.cxx
	}
}

// graphs 在全部目标声明后解析依赖并检测环，分别计算自身编译配置与向下游传播的接口。
// 所有可编译目标共用一个包节点，各自生成一张以本目标为入口的构建图。
//
// graphs resolves target dependencies and detects link cycles after all targets are declared,
// computing each target's effective compile settings and propagated interface. All buildable
// targets share one package node while producing one model.Graph rooted at each target.
func (p *project) graphs(triple string) ([]model.Graph, error) {
	manifest := &model.Manifest{Format: 1, Package: model.Package{Name: p.name, Version: "0.0.0"}}
	var roots []string
	// interfaces 缓存已完成遍历的对外接口以避免重复展开；active 仅记录当前递归栈以检测环。
	// interfaces memoizes resolved public usage to avoid redundant walks; active tracks the recursion stack for cycle detection.
	interfaces := make(map[string]usage, len(p.order))
	active := make(map[string]bool)
	var visit func(*target) (usage, error)
	visit = func(t *target) (usage, error) {
		out := t.public
		if cached, exists := interfaces[t.model.Name]; exists {
			return cached, nil
		}
		if active[t.model.Name] {
			return usage{}, t.decl.unsupported("link dependency cycle involving %q", t.model.Name)
		}
		active[t.model.Name] = true
		defer delete(active, t.model.Name)
		effective := t.compile
		t.model.LocalDependencies = map[string]bool{}
		for _, link := range t.links {
			name := link.name
			if alias, exists := p.aliases[name]; exists {
				name = alias
			}
			dep := p.targets[name]
			// 未命中本地目标的普通名称可作为系统库，无法解析的命名空间目标不能直接作为库名传给链接器。
			// Unmatched plain names are passed through as system libraries; unresolved namespaced targets error out.
			if dep == nil {
				if !model.ValidName(name) {
					return usage{}, link.decl.unsupported("unresolved imported target %q", name)
				}
				t.model.SystemLibraries = append(t.model.SystemLibraries, name)
				continue
			}
			if dep.model.Kind == "bin" {
				return usage{}, link.decl.unsupported("linking executable target %q as a library", name)
			}
			dependentUsage, err := visit(dep)
			if err != nil {
				return usage{}, err
			}
			// 依赖的公开接口如何使用取决于当前这条边，私有依赖只影响本目标的实际编译。
			// LocalDependencies 以 OR 聚合：同一目标若同时通过 PRIVATE 和 PUBLIC/INTERFACE 被依赖，按对外暴露处理。
			// Edge visibility determines how a dependency's public usage propagates; LocalDependencies
			// ORs all edges so a target linked both privately and publicly is exposed downstream.
			if link.scope != "INTERFACE" {
				effective.merge(dependentUsage)
			}
			if link.scope != "PRIVATE" {
				out.merge(dependentUsage)
			}
			t.model.Dependencies = append(t.model.Dependencies, name)
			t.model.LocalDependencies[name] = t.model.LocalDependencies[name] || link.scope != "PRIVATE"
		}
		t.model.IncludeDirs, t.model.Defines = effective.includes, effective.defines
		t.model.CStandard, t.model.CXXStandard = effective.c, effective.cxx
		interfaces[t.model.Name] = out
		return out, nil
	}
	for _, t := range p.order {
		if _, err := visit(t); err != nil {
			return nil, err
		}
		manifest.Targets = append(manifest.Targets, t.model)
		if t.model.Kind != "header-only" {
			if len(t.model.Sources) == 0 {
				return nil, t.decl.invalid("target %q has no compilable sources", t.model.Name)
			}
			roots = append(roots, t.model.Name)
		}
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: %s: no executable targets or compilable libraries found", p.root)
	}
	// 所有目标共用同一个包节点，但为每个可编译目标分别生成一张构建图。
	// All targets share the same package node, with one model.Graph emitted per buildable target.
	nodes := map[string]*model.Node{p.name: {ID: p.name, Dir: p.root, Manifest: manifest, WorkspaceMember: true}}
	graphs := make([]model.Graph, 0, len(roots))
	for _, name := range roots {
		graphs = append(graphs, model.Graph{Root: p.name, TargetName: name, Nodes: nodes, Host: model.HostTarget(), Target: triple})
	}
	return graphs, nil
}
