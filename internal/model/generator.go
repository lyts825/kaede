// generator.go 定义目标内代码/资源生成器模型、依赖拓扑排序与声明校验逻辑。
// Defines target generator models, topological dependency ordering, and declaration validation.

package model

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Generator 描述一个目标内的生成步骤。Inputs 和 Outputs 列出文件边界，
// DependsOn 列出需要先执行的其他生成器。
//
// Generator describes a code or asset generation step inside a target. Inputs and Outputs
// declare its file boundaries; DependsOn lists sibling generators that must run first.
type Generator struct {
	// Name 为目标内唯一的生成器名称。
	// Name is the unique generator name within the target.
	Name string `toml:"name"`
	// Kind 指定生成器类型："embed"、"template"、"wasi" 或 "tool"。
	// Kind selects the generator type: "embed", "template", "wasi", or "tool".
	Kind string `toml:"kind"`
	// Inputs 为生成器声明的输入文件相对路径列表（embed/template 须恰有 1 项）。
	// Inputs lists declared relative input file paths (embed and template require exactly one).
	Inputs []string `toml:"inputs"`
	// Outputs 为生成器声明的输出文件相对路径列表（至少 1 项，embed/template 须恰有 1 项）。
	// Outputs lists declared relative output file paths (at least one; embed and template require exactly one).
	Outputs []string `toml:"outputs"`
	// DependsOn 列出必须在本生成器之前执行完毕的同目标生成器名称。
	// DependsOn lists sibling generator names that must complete before this generator runs.
	DependsOn []string `toml:"depends-on,omitempty"`
	// Public 为 true 时将生成输出暴露给依赖方，要求全部输出均为头文件。
	// Public exposes generated outputs to consumers when true; requires every output to be a header.
	Public bool `toml:"public,omitempty"`
	// Symbol 仅用于 embed 类型，指定生成的 C 标识符名称。
	// Symbol is used only by embed generators to name the emitted C identifier.
	Symbol string `toml:"symbol,omitempty"`
	// Variables 仅用于 template 类型，定义模板替换变量（禁止使用保留变量名）。
	// Variables is used only by template generators to supply substitution variables (reserved names forbidden).
	Variables map[string]string `toml:"variables,omitempty"`
	// Module 仅用于 wasi 类型，指定便携式 .wasm 模块的相对路径。
	// Module is used only by wasi generators to specify the portable .wasm module relative path.
	Module string `toml:"module,omitempty"`
	// Tool 在 wasi 中为可选的构建依赖别名；在 tool 中为必填的 "alias/target" 形式。
	// Tool is an optional build-dependency alias for wasi, or a required "alias/target" reference for tool.
	Tool string `toml:"tool,omitempty"`
	// Args 为传给 tool/wasi 生成器的参数列表；含 "${" 时须为已声明的 ${input:...} 或 ${output:...} 引用。
	// Args lists arguments passed to tool/wasi generators; placeholders containing "${" must reference declared inputs or outputs.
	Args []string `toml:"args,omitempty"`
}

// generatorIdentifier 约束嵌入资源的符号名和生成器变量名，
// 避免在生成源码时把任意文本当成标识符。
// generatorIdentifier constrains embedded symbol names and template variable names so arbitrary text is never emitted as an identifier.
var generatorIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// GeneratorArgument 只识别独占整个参数的输入或输出引用。这里检查引用语法和路径，
// 文件是否属于该生成器的声明集合由 validateGenerator 核对。
//
// GeneratorArgument recognizes only standalone ${input:...} or ${output:...} argument
// references, checking syntax and path safety; membership in the generator's declared
// sets is verified by validateGenerator.
func GeneratorArgument(arg string) (kind, name string, reference bool) {
	if !strings.HasPrefix(arg, "${") || !strings.HasSuffix(arg, "}") {
		return "", "", false
	}
	kind, name, ok := strings.Cut(arg[2:len(arg)-1], ":")
	return kind, name, ok && (kind == "input" || kind == "output") && validateGeneratedPath(name) == nil
}

// GeneratedHeader 判断输出能否用作头文件，公开生成结果时也使用这份扩展名列表。
//
// GeneratedHeader reports whether a filename extension designates a header file; the
// same list governs public generator outputs.
func GeneratedHeader(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inc", ".inl":
		return true
	}
	return false
}

// GeneratedSource 标识应计入编译单元的生成文件，包括汇编源码和 C++ 模块接口。
//
// GeneratedSource identifies generated files that should be compiled as translation
// units, including assembly sources and C++ module interface files.
func GeneratedSource(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".cp", ".s", ".cppm", ".ixx", ".mpp":
		return true
	}
	return false
}

// OrderGenerators 按依赖关系先排生产者，再排使用方。从清单顺序依次访问各项，
// 避免映射遍历顺序影响彼此独立的步骤。
//
// OrderGenerators topologically sorts generators so producers precede consumers. Visiting
// in manifest order prevents map iteration order from perturbing independent steps.
func OrderGenerators(generators []Generator) ([]Generator, error) {
	byName := make(map[string]Generator, len(generators))
	for _, generator := range generators {
		if _, duplicate := byName[generator.Name]; duplicate || !ValidName(generator.Name) {
			return nil, fmt.Errorf("invalid or repeated generator name %q", generator.Name)
		}
		byName[generator.Name] = generator
	}
	state := make(map[string]uint8, len(generators))
	ordered := make([]Generator, 0, len(generators))
	var visit func(string) error
	visit = func(name string) error {
		generator, exists := byName[name]
		if !exists {
			return fmt.Errorf("unknown generator %q", name)
		}
		// 未访问的状态为 0。再次遇到访问中的节点表示出现环，已排入结果的共享依赖无需重复处理。
		// State 0 is unvisited, 1 is active (cycle detected if re-entered), and 2 is completed (shared dep skipped).
		switch state[name] {
		case 1:
			return fmt.Errorf("generator dependency cycle at %q", name)
		case 2:
			return nil
		}
		state[name] = 1
		for _, dependency := range generator.DependsOn {
			if err := visit(dependency); err != nil {
				return fmt.Errorf("generator %q depends on %q: %w", name, dependency, err)
			}
		}
		state[name] = 2
		ordered = append(ordered, generator)
		return nil
	}
	for _, generator := range generators {
		if err := visit(generator.Name); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}

// generatorPath 同时保留声明时的准确拼写（name）和生产者（owner），便于从输入追溯必需的依赖边。
//
// generatorPath retains both the exact declared output spelling (name) and its owning
// generator (owner) so consumer inputs can be checked for exact spelling and explicit depends-on edges.
type generatorPath struct{ name, owner string }

// validateGenerators 先检查依赖图，再为生成文件和目录登记名称。
// 输出不得与其他生成器、公开头别名或配置头同名。
//
// validateGenerators validates the dependency graph before registering generated file and
// directory names, ensuring outputs never collide with other generators, public header
// aliases, or configure headers.
func validateGenerators(target Target) error {
	if len(target.Generate) == 0 {
		return nil
	}
	// 第一遍：校验名称合法性与依赖图无环性。
	// Pass 1: Validate generator names and verify the dependency graph is acyclic.
	if _, err := OrderGenerators(target.Generate); err != nil {
		return err
	}
	// 预先将 public-header-map 与 configure 的输出路径纳入冲突集合（小写键）。
	// Seed the collision set (lowercased keys) with public-header-map and configure header outputs.
	outputs := make(map[string]generatorPath)
	directories := make(map[string]string)
	paths := make(map[string]bool)
	for name := range target.PublicHeaderMap {
		paths[strings.ToLower(name)] = true
	}
	for _, config := range target.Configure {
		paths[strings.ToLower(config.Header)] = true
	}
	// 第二遍：校验每个生成器并登记输出文件与各级父目录，拦截重名、文件/目录占用及目录大小写冲突。
	// Pass 2: Validate each generator and register outputs plus parent directories, rejecting
	// duplicates, file/directory collisions, and directory case conflicts.
	for _, generator := range target.Generate {
		if err := validateGenerator(generator); err != nil {
			return fmt.Errorf("generate.%s: %w", generator.Name, err)
		}
		for _, output := range generator.Outputs {
			key := strings.ToLower(output)
			if _, found := outputs[key]; found || paths[key] {
				return fmt.Errorf("generate.%s: output %q conflicts with another generated file", generator.Name, output)
			}
			if directory := directories[key]; directory != "" {
				return fmt.Errorf("generate.%s: output %q conflicts with generated directory %q", generator.Name, output, directory)
			}
			for dir := path.Dir(output); dir != "."; dir = path.Dir(dir) {
				key := strings.ToLower(dir)
				if file, found := outputs[key]; found {
					return fmt.Errorf("generate.%s: output %q has another generated file %q as a parent", generator.Name, output, file.name)
				}
				if previous := directories[key]; previous != "" && previous != dir {
					return fmt.Errorf("generate.%s: generated directory %q conflicts with %q", generator.Name, dir, previous)
				}
				directories[key] = dir
			}
			outputs[key] = generatorPath{name: output, owner: generator.Name}
		}
	}
	// 第三遍：等所有输出登记完再检查使用方，允许引用后声明的生产者。
	// 输入必须逐字匹配输出，且使用方需要显式声明对生产者的依赖。
	// Pass 3: Check consumers after all outputs are registered so forward references work.
	// Inputs must match output spelling verbatim and explicitly list the producer in depends-on.
	for _, generator := range target.Generate {
		for _, input := range generator.Inputs {
			if output, found := outputs[strings.ToLower(input)]; found &&
				(input != output.name || !slices.Contains(generator.DependsOn, output.owner)) {
				return fmt.Errorf("generate.%s: input %q must name the exact %q output and declare depends-on = [%q]", generator.Name, input, output.name, output.owner)
			}
		}
	}
	return nil
}

// validateGenerator 校验单个生成器的文件集合和专属选项。公开输出限于头文件，
// 内置转换要求单输入单输出，外部工具还需标明模块或构建依赖。
//
// validateGenerator validates a single generator's file sets and kind-specific options.
// Public outputs are limited to headers, built-in transforms require one input and one
// output, and external generators must identify a WASI module or build-dependency tool.
func validateGenerator(g Generator) error {
	if len(g.Outputs) == 0 {
		return fmt.Errorf("outputs must declare at least one file")
	}
	if err := validateNames(g.DependsOn); err != nil {
		return fmt.Errorf("depends-on: %w", err)
	}
	// 校验输入/输出路径各自合法且在大小写不敏感意义下无重复。
	// Validate that inputs and outputs are portable paths with no case-insensitive duplicates per list.
	for _, group := range []struct {
		name  string
		paths []string
	}{{"inputs", g.Inputs}, {"outputs", g.Outputs}} {
		seen := make(map[string]bool, len(group.paths))
		for _, name := range group.paths {
			if err := validateGeneratedPath(name); err != nil {
				return fmt.Errorf("%s: %w", group.name, err)
			}
			key := strings.ToLower(name)
			if seen[key] {
				return fmt.Errorf("%s: repeated path %q", group.name, name)
			}
			seen[key] = true
		}
	}
	for _, output := range g.Outputs {
		if g.Public && !GeneratedHeader(output) {
			return fmt.Errorf("public outputs must be headers, got %q", output)
		}
	}
	// 拒绝混入属于其他生成器种类的专属字段。
	// Reject fields belonging to a different generator kind.
	if g.Kind != "embed" && g.Symbol != "" || g.Kind != "template" && g.Variables != nil ||
		g.Kind != "wasi" && g.Module != "" || g.Kind != "wasi" && g.Kind != "tool" && (g.Tool != "" || g.Args != nil) {
		return fmt.Errorf("generator contains fields for a different kind")
	}
	switch g.Kind {
	case "embed", "template":
		if len(g.Inputs) != 1 || len(g.Outputs) != 1 {
			return fmt.Errorf("%s requires exactly one input and one output", g.Kind)
		}
		if g.Kind == "embed" && (!generatorIdentifier.MatchString(g.Symbol) || !GeneratedHeader(g.Outputs[0])) {
			return fmt.Errorf("embed requires a C identifier symbol and a header output")
		}
		// 模板变量名须为合法标识符且不得覆盖内置元数据变量，值中禁止 NUL 字节。
		// Template variable names must be valid identifiers that do not shadow built-in metadata; values forbid NUL bytes.
		for _, key := range sortedKeys(g.Variables) {
			if !generatorIdentifier.MatchString(key) || strings.ContainsRune(g.Variables[key], 0) ||
				slices.Contains([]string{"PACKAGE_NAME", "PACKAGE_VERSION", "TARGET", "PROFILE"}, key) {
				return fmt.Errorf("invalid or reserved template variable %q", key)
			}
		}
	case "wasi":
		if validateGeneratedPath(g.Module) != nil || strings.ToLower(path.Ext(g.Module)) != ".wasm" || g.Tool != "" && !ValidName(g.Tool) {
			return fmt.Errorf("wasi requires a portable .wasm module and an optional build dependency alias as tool")
		}
	case "tool":
		alias, bin, ok := strings.Cut(g.Tool, "/")
		if !ok || !ValidName(alias) || !ValidName(bin) {
			return fmt.Errorf("tool requires a build-dependency alias and binary target as alias/target")
		}
	default:
		return fmt.Errorf("unsupported generator kind %q", g.Kind)
	}
	// 普通参数原样保留。包含占位符时只接受已声明的文件引用，不能把路径嵌进任意文本。
	// Plain arguments pass through verbatim; placeholders containing "${" must be standalone declared file references.
	for _, arg := range g.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("args must not contain NUL or a newline")
		}
		if !strings.Contains(arg, "${") {
			continue
		}
		kind, name, ref := GeneratorArgument(arg)
		if !ref || kind == "input" && !slices.Contains(g.Inputs, name) || kind == "output" && !slices.Contains(g.Outputs, name) {
			return fmt.Errorf("invalid or undeclared file argument %q", arg)
		}
	}
	return nil
}
