// project.go 驱动 CMake 列表文件的加载、作用域与缓存管理、变量展开、命令分派与路径边界检查。
// project.go drives CMake list-file loading, scope/cache management, variable expansion,
// command dispatch, and project-boundary path validation.

package cmakeproject

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"kaede/internal/model"
)

// project 保存同一项目的目标、别名、缓存变量和解析预算：
//   - root 为已解析符号链接后的项目根目录，作为越界检查基准；
//   - buildType 由 --profile 映射为 Debug 或 Release；
//   - targets 与 order 分别提供按名查找和按声明顺序输出；
//   - cache 存放命令行 -D 定义和 option 默认值；
//   - active 跟踪当前调用栈中打开的文件，防止递归包含环；
//   - remaining 为全项目共享的命令执行预算上限（初始 50000）。
//
// 各列表文件的普通变量由调用时的作用域单独维护。
//
// project holds targets, aliases, cache entries, and parsing budgets for one project:
//   - root is the symlink-resolved project root used as the boundary for path validation;
//   - buildType maps --profile to Debug or Release;
//   - targets and order provide lookup by name and emission in declaration order;
//   - cache stores CLI -D definitions and option defaults;
//   - active tracks files currently open on the call stack to detect recursive include cycles;
//   - remaining is the shared command budget across the whole project (initialized to 50000).
//
// Ordinary list-file variables are maintained separately in each call's scope map.
type project struct {
	ctx                   context.Context    // 取消与超时上下文。Cancellation context.
	root, name, buildType string             // 规范根目录、项目名与构建类型。Canonical root, project name, and build type.
	targets               map[string]*target // 按目标名索引。Targets indexed by name.
	order                 []*target          // 按声明顺序保存的目标列表。Targets in declaration order.
	aliases               map[string]string  // ALIAS 到真实目标名的映射。Map from ALIAS name to real target name.
	cache                 map[string]string  // -D 与 option() 缓存变量。Cache variables from -D and option().
	active                map[string]bool    // 当前递归调用栈上的文件集合。Files currently open on the stack.
	remaining             int                // 剩余可执行命令预算。Remaining command budget.
}

// Load 在调用方指定的平台与配置下解析本地项目文件，
// 结合命令行定义构造内存清单和各目标的原生构建图。
//
// Load parses the local CMake project for the requested target triple and build profile,
// combining CLI definitions to construct in-memory manifests and native build graphs per target.
func Load(ctx context.Context, root, targetTriple, profile string, definitions map[string]string) ([]model.Graph, error) {
	// 先规范化项目根的符号链接，后续所有路径越界判断均以该真实目录为界。
	// Resolve symlinks on the project root first so all boundary checks share this canonical directory.
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	buildType, ok := map[string]string{"debug": "Debug", "release": "Release"}[profile]
	if !ok {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: configuration %q is unsupported. Use debug or release", profile)
	}
	p := project{ctx: ctx, root: root, buildType: buildType, targets: map[string]*target{}, aliases: map[string]string{},
		cache: map[string]string{}, active: map[string]bool{}, remaining: 50000}
	for key, value := range definitions {
		if err := writableVariable(key); err != nil {
			return nil, fmt.Errorf("CMAKE_UNSUPPORTED: -D%s: %w", key, err)
		}
		if strings.HasSuffix(key, "_EXTENSIONS") && strings.HasPrefix(key, "CMAKE_") && truth(value) {
			return nil, fmt.Errorf("CMAKE_UNSUPPORTED: GNU extension mode %s", key)
		}
		p.cache[key] = value
	}
	if v, exists := p.cache["CMAKE_BUILD_TYPE"]; exists && !strings.EqualFold(v, buildType) {
		return nil, fmt.Errorf("CMAKE_UNSUPPORTED: use --profile to select the build configuration (-DCMAKE_BUILD_TYPE=%s)", v)
	}
	p.cache["CMAKE_BUILD_TYPE"] = buildType
	scope := map[string]string{"CMAKE_SOURCE_DIR": filepath.ToSlash(root), "PROJECT_SOURCE_DIR": filepath.ToSlash(root)}
	// 项目中的平台条件按编译目标求值，交叉编译时不能沿用运行 kaede 的宿主平台。
	// Evaluate platform conditionals against the target triple rather than the host running kaede.
	switch model.OSForTarget(targetTriple) {
	case "windows":
		scope["WIN32"], scope["CMAKE_SYSTEM_NAME"] = "1", "Windows"
	case "linux":
		scope["UNIX"], scope["CMAKE_SYSTEM_NAME"] = "1", "Linux"
	}
	entry := command{file: filepath.Join(root, "CMakeLists.txt"), line: 1, name: "project"}
	file, err := p.path(entry, root, "CMakeLists.txt", false)
	if err != nil {
		return nil, err
	}
	if err := p.read(file, root, scope, 0); err != nil {
		return nil, err
	}
	if p.name == "" {
		p.name = "cmake-project"
	}
	return p.graphs(targetTriple)
}

// read 读取单个列表文件，限制递归深度、文本大小与整个项目的命令总数。
// 条件栈在每个文件内独立配对。
//
// read loads and executes a single list file, enforcing recursion depth, file size, UTF-8 validity,
// and the project-wide command budget. Conditional stacks are paired independently per file.
func (p *project) read(file, source string, scope map[string]string, depth int) error {
	// 限制递归深度、阻止循环包含，并限制单文件为 2 MiB 以内的合法 UTF-8。
	// Bound recursion depth, prevent include cycles, and require valid UTF-8 within 2 MiB per file.
	if depth > 64 || p.active[file] {
		return fmt.Errorf("CMAKE_INVALID: %s: CMake file nesting is too deep or contains a cycle", file)
	}
	p.active[file] = true
	defer delete(p.active, file)
	f, err := os.Open(file)
	if err != nil {
		return fmt.Errorf("CMAKE_INVALID: %w", err)
	}
	// 在多读 1 字节的 LimitReader 上判断长度，准确拦截恰好超过 2 MiB 的文件。
	// Read up to maxListFile+1 bytes so files strictly larger than 2 MiB are detected cleanly.
	const maxListFile = 2 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxListFile+1))
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("CMAKE_INVALID: %w", err)
	}
	if len(data) > maxListFile || !utf8.Valid(data) {
		return fmt.Errorf("CMAKE_INVALID: %s: expected a UTF-8 text file no larger than 2 MiB", file)
	}
	commands, err := parse(file, string(data))
	if err != nil {
		return err
	}
	if len(commands) > p.remaining {
		return fmt.Errorf("CMAKE_UNSUPPORTED: %s: too many CMake commands", file)
	}
	p.remaining -= len(commands)
	// include 共用调用方作用域，但当前文件与目录只在本次读取期间有效，
	// 返回时恢复原值或未定义状态（依赖 Go 1.22+ 循环变量每次迭代独立绑定）。
	// include shares the caller's scope while temporarily overriding current file/dir variables
	// and restoring them on return (relying on Go 1.22+ per-iteration loop variable bindings).
	for k, value := range map[string]string{"CMAKE_CURRENT_LIST_FILE": file, "CMAKE_CURRENT_LIST_DIR": filepath.Dir(file), "CMAKE_CURRENT_SOURCE_DIR": source} {
		old, present := scope[k]
		scope[k] = filepath.ToSlash(value)
		defer func() {
			if present {
				scope[k] = old
			} else {
				delete(scope, k)
			}
		}()
	}
	var stack []conditional
	for _, c := range commands {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		switch c.name {
		case "if", "elseif", "else", "endif":
			stack, err = p.condition(c, stack, scope)
		default:
			if active(stack) {
				err = p.execute(c, source, scope, depth)
			}
		}
		if err != nil {
			return err
		}
	}
	if len(stack) != 0 {
		return stack[len(stack)-1].start.invalid("missing endif()")
	}
	return nil
}

// lookup 普通作用域优先于缓存变量，允许局部声明遮蔽命令行传入的默认值。
//
// lookup checks the local scope before cache variables, allowing local bindings to shadow defaults.
func (p *project) lookup(scope map[string]string, key string) (string, bool) {
	if value, ok := scope[key]; ok {
		return value, true
	}
	value, ok := p.cache[key]
	return value, ok
}

// expand 展开当前作用域的变量并保留引用语义。括号参数保持原样，双引号参数保持为一项，
// 无引号参数可拆成列表。
//
// expand interpolates variables in the current scope while preserving quoting semantics:
// bracket arguments stay verbatim, double-quoted arguments remain single items, and unquoted
// arguments split on unescaped semicolons into lists.
func (p *project) expand(c command, scope map[string]string) ([]argument, error) {
	const maxArguments = 10000
	var results []argument
	for _, arg := range c.args {
		if len(results) >= maxArguments {
			return nil, c.unsupported("too many arguments")
		}
		// 括号参数（'['）按原文保留，既不展开变量也不按分号拆分。
		// Bracket arguments ('[') are kept verbatim without expansion or semicolon splitting.
		if arg.kind == '[' {
			results = append(results, arg)
			continue
		}
		text := arg.text
		if strings.Contains(text, "$ENV{") || strings.Contains(text, "$CACHE{") {
			return nil, c.unsupported("environment variable and explicit cache references")
		}
		// 循环展开 ${VAR}，单次结果上限 2 MiB，不支持嵌套变量引用、$ENV{} 或 $CACHE{}。
		// Expand ${VAR} sequentially up to 2 MiB; nested references, $ENV{}, and $CACHE{} are unsupported.
		var value strings.Builder
		for {
			before, rest, found := strings.Cut(text, "${")
			value.WriteString(before)
			if !found {
				break
			}
			key, after, ok := strings.Cut(rest, "}")
			if !ok || !variableName(key) {
				return nil, c.unsupported("cannot expand variable reference %q", rest)
			}
			v, found := p.lookup(scope, key)
			if !found && strings.HasPrefix(key, "CMAKE_") {
				return nil, c.unsupported("built-in variable %s", key)
			}
			value.WriteString(v)
			if value.Len() > 2<<20 {
				return nil, c.unsupported("expanded variable is too long")
			}
			text = after
		}
		v := value.String()
		if len(v) > 2<<20 {
			return nil, c.unsupported("expanded variable is too long")
		}
		// 双引号参数（'"'）保留为单一参数，不再按分号拆分成列表。
		// Double-quoted arguments ('"') remain a single item without splitting on semicolons.
		if arg.kind == '"' {
			results = append(results, argument{unescape(v), '"'})
			continue
		}
		// 在还原转义字符前先按分号分隔，避免把字面分号误拆成两个参数。
		// Split on semicolons before unescaping so escaped semicolons remain literal characters.
		for part := range strings.SplitSeq(v, ";") {
			if part != "" {
				results = append(results, argument{unescape(part), 0})
			}
			if len(results) > maxArguments {
				return nil, c.unsupported("too many arguments")
			}
		}
	}
	return results, nil
}

// unescape 在变量和列表处理结束后恢复词法阶段临时保存的分号与美元符号。
//
// unescape restores escaped semicolons and dollar signs encoded as sentinels during lexing.
func unescape(s string) string {
	s = strings.ReplaceAll(s, string(escapedSemicolon), ";")
	return strings.ReplaceAll(s, string(escapedDollar), "$")
}

// variableName 按解析器支持的标识符语法检查整个变量名，空名称不合法。
//
// variableName validates that key is a non-empty identifier matching the parser's ASCII rules.
func variableName(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		if !identifierByte(key[i], i == 0) {
			return false
		}
	}
	return true
}

// writableVariable 将可修改的 CMake 内置变量限定为构建类型、语言标准和扩展开关等受支持项。
//
// writableVariable restricts writable CMAKE_* built-in variables to supported build-type,
// language-standard, and extension settings.
func writableVariable(key string) error {
	if !variableName(key) {
		return fmt.Errorf("invalid variable name %q", key)
	}
	if strings.HasPrefix(key, "CMAKE_") {
		switch key {
		case "CMAKE_BUILD_TYPE", "CMAKE_C_STANDARD", "CMAKE_CXX_STANDARD", "CMAKE_C_STANDARD_REQUIRED", "CMAKE_CXX_STANDARD_REQUIRED":
		case "CMAKE_C_EXTENSIONS", "CMAKE_CXX_EXTENSIONS":
		default:
			return fmt.Errorf("built-in variable %s", key)
		}
	}
	return nil
}

// execute 将活动分支中的命令分派到本地解释器。未实现的命令明确报告，
// 不转交外部 CMake 进程。
//
// execute dispatches commands in active branches to the in-process interpreter, explicitly
// rejecting unimplemented commands instead of invoking an external CMake binary.
func (p *project) execute(c command, source string, scope map[string]string, depth int) error {
	args, err := p.expand(c, scope)
	if err != nil {
		return err
	}
	values := make([]string, len(args))
	for i, a := range args {
		values[i] = a.text
	}
	switch c.name {
	// cmake_minimum_required 仅校验参数形态，不执行版本号下限比较。
	// Validate argument shape only; no minimum version comparison is performed.
	case "cmake_minimum_required":
		if len(values) < 2 || len(values) > 3 || values[0] != "VERSION" || len(values) == 3 && values[2] != "FATAL_ERROR" {
			return c.invalid("expected VERSION <VERSION>")
		}
		return nil
	case "project":
		return p.nameProject(c, source, values, scope)
	case "set", "option":
		return p.setVariable(c, values, scope)
	// message 仅在 FATAL_ERROR 或 SEND_ERROR 时中止解析，其余级别静默忽略。
	// Abort only on FATAL_ERROR or SEND_ERROR; ignore other message severities.
	case "message":
		if len(values) != 0 && (values[0] == "FATAL_ERROR" || values[0] == "SEND_ERROR") {
			return c.invalid("%s", strings.Join(values[1:], ""))
		}
		return nil
	case "add_subdirectory", "include":
		if len(values) != 1 {
			return c.unsupported("expected a single path within the project")
		}
		// 子目录获得作用域副本并更换源码根。include 相对当前列表文件解析，继续使用调用方的作用域。
		// Subdirectories receive a cloned scope and new source root; include resolves relative to the
		// current list file and shares the caller's scope.
		if c.name == "add_subdirectory" {
			dir, err := p.path(c, source, values[0], true)
			if err != nil {
				return err
			}
			file, err := p.path(c, dir, "CMakeLists.txt", false)
			if err != nil {
				return err
			}
			return p.read(file, dir, maps.Clone(scope), depth+1)
		}
		file, err := p.path(c, filepath.Dir(c.file), values[0], false)
		if err != nil {
			return err
		}
		return p.read(file, source, scope, depth+1)
	case "add_executable", "add_library":
		return p.addTarget(c, source, values, scope)
	case "target_sources", "target_include_directories", "target_compile_definitions", "target_compile_features", "target_link_libraries":
		return p.targetCommand(c, source, values)
	default:
		return c.unsupported("command")
	}
}

// nameProject 更新当前目录的项目名称、源码目录和可选版本，
// 只有根目录的 project 命令才能确定全局项目名。
//
// nameProject updates project name, source directory, and optional version variables for the
// current directory; only the root project() call sets the global project name.
func (p *project) nameProject(c command, source string, args []string, scope map[string]string) error {
	if len(args) == 0 || !model.ValidName(args[0]) {
		return c.invalid("expected a portable project name")
	}
	name := args[0]
	if source == p.root {
		p.name = name
		scope["CMAKE_PROJECT_NAME"] = name
	}
	scope["PROJECT_NAME"] = name
	scope["PROJECT_SOURCE_DIR"] = filepath.ToSlash(source)
	scope[name+"_SOURCE_DIR"] = filepath.ToSlash(source)
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "LANGUAGES":
		case "C", "CXX":
		case "VERSION", "DESCRIPTION", "HOMEPAGE_URL":
			if i+1 >= len(args) {
				return c.invalid("%s is missing an argument", args[i])
			}
			if args[i] == "VERSION" {
				scope["PROJECT_VERSION"] = args[i+1]
				scope[name+"_VERSION"] = args[i+1]
			}
			i++
		default:
			return c.unsupported("project language or keyword %q", args[i])
		}
	}
	return nil
}

// setVariable 处理 option 默认值与 set 局部赋值，保留已有选项，
// 拒绝更改选定的构建类型或启用 GNU 扩展。
//
// setVariable handles option() defaults and local set() assignments, preserving pre-existing
// definitions while rejecting build-type overrides and GNU extensions.
func (p *project) setVariable(c command, args []string, scope map[string]string) error {
	if len(args) == 0 {
		return c.invalid("expected a variable name")
	}
	key := args[0]
	if err := writableVariable(key); err != nil {
		return c.unsupported("%s", err)
	}
	// option 仅在作用域和缓存均未定义时写入默认缓存值，保留命令行 -D 覆盖。
	// Write option() defaults into cache only when undefined in both scope and cache, keeping CLI -D overrides.
	if c.name == "option" {
		if len(args) < 2 || len(args) > 3 {
			return c.invalid("expected a variable name, description, and optional default")
		}
		if _, exists := p.lookup(scope, key); !exists {
			p.cache[key] = "OFF"
			if len(args) == 3 && truth(args[2]) {
				p.cache[key] = "ON"
			}
		}
		return nil
	}
	value := strings.Join(args[1:], ";")
	for _, arg := range args[1:] {
		if arg == "CACHE" || arg == "PARENT_SCOPE" {
			return c.unsupported("set(%s) argument %s", key, arg)
		}
	}
	if key == "CMAKE_BUILD_TYPE" && !strings.EqualFold(value, p.buildType) {
		return c.unsupported("use --profile to select CMAKE_BUILD_TYPE")
	}
	if strings.HasSuffix(key, "_EXTENSIONS") && strings.HasPrefix(key, "CMAKE_") && truth(value) {
		return c.unsupported("GNU extension mode %s", key)
	}
	// 仅传入变量名时只删除当前作用域的绑定，不清除 cache 中已有的默认值。
	// Calling set(VAR) with no value removes only the local scope binding, leaving cache entries intact.
	if len(args) == 1 {
		delete(scope, key)
	} else {
		scope[key] = value
	}
	return nil
}

// path 仅解析明确给出的本地文件或目录，解析符号链接后再次检查项目边界及文件类型。
//
// path resolves an explicit local file or directory, re-verifying project-root confinement
// and entry type after evaluating symlinks.
func (p *project) path(c command, dir, name string, directory bool) (string, error) {
	// 禁止通配符、分号、空字节与生成器表达式；相对路径先基于 dir 拼接，再经 EvalSymlinks 验证不逃逸出 p.root。
	// Reject globs, semicolons, NULs, and generator expressions; resolve relative paths against dir
	// and verify via EvalSymlinks that the result stays inside p.root.
	if name == "" || strings.ContainsAny(name, "*?[;\x00") || strings.Contains(name, "$<") {
		return "", c.unsupported("path %q", name)
	}
	file := filepath.FromSlash(name)
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	file, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", c.invalid("%s", err)
	}
	rel, err := filepath.Rel(p.root, file)
	if err != nil || !filepath.IsLocal(rel) {
		return "", c.unsupported("path outside the project %q", name)
	}
	info, err := os.Stat(file)
	if err != nil {
		return "", c.invalid("%s", err)
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return "", c.invalid("unexpected path type for %q", name)
	}
	return file, nil
}

// truth 按受支持的 CMake 假值、数字零和 -NOTFOUND 后缀（区分大小写）解释变量值。
//
// truth interprets a variable value according to CMake false literals, numeric zero, and
// case-sensitive -NOTFOUND suffixes.
func truth(value string) bool {
	switch strings.ToUpper(value) {
	case "", "0", "FALSE", "OFF", "NO", "N", "IGNORE", "NOTFOUND":
		return false
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil {
		return n != 0
	}
	return !strings.HasSuffix(value, "-NOTFOUND")
}
