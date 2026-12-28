// ide.go 生成并原子发布 IDE 所需的 compile_commands.json 与 debug-maps.json，
// 汇总常规编译、纯头文件库语法检查、生成器回放、配置探测及 C ABI 验证记录。
// ide.go generates and atomically publishes compile_commands.json and debug-maps.json for IDEs,
// aggregating records for normal builds, header-only syntax checks, generator replays,
// configure probes, and C ABI verification.

package build

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/timings"
)

// compileCommand 对应编译数据库中的一条记录。参数逐项保存，以免调用方再次解释引号和空格。
// compileCommand represents a single entry in compile_commands.json. Arguments are stored
// individually so callers never have to re-parse quotes or whitespace.
type compileCommand struct {
	// Directory 记录执行该命令的工作目录（通常为构建单元目录）。
	// Directory is the working directory used when running the command (usually the unit directory).
	Directory string `json:"directory"`
	// File 记录被编译、检查或作为索引主输入的源文件/对象文件路径。
	// File is the primary source or object file compiled, checked, or indexed by this entry.
	File string `json:"file"`
	// Output 记录产物输出路径；纯语法检查等无产物命令可省略。
	// Output is the output artifact path; omitted for commands without an output such as syntax checks.
	Output string `json:"output,omitempty"`
	// Arguments 记录完整 argv（首项为工具可执行文件），避免 shell 转义歧义。
	// Arguments holds the full argv list starting with the tool executable, avoiding shell-escaping ambiguity.
	Arguments []string `json:"arguments"`
}

// debugPathMaps 将可重现构建写入调试信息的逻辑路径映射回本机工作区、生成目录及工具链位置。
// debugPathMaps maps logical paths emitted into debug info by reproducible builds back to
// local workspace, generated output, and toolchain directories.
type debugPathMaps struct {
	Format   int               `json:"format"`   // 固定为 1 / Fixed format version 1
	Target   string            `json:"target"`   // 目标三元组或平台标识 / Target triple or platform identifier
	Profile  string            `json:"profile"`  // 构建配置名（如 debug/release）/ Build profile name (e.g., debug/release)
	Mappings map[string]string `json:"mappings"` // 逻辑路径前缀到本机实际目录的映射 / Logical path prefix to local directory mappings
}

// syncIDE 单独同步 IDE 所需文件，无需同时激活新的构建视图。
// syncIDE synchronizes IDE metadata files standalone without activating a new build view.
func syncIDE(ctx context.Context, opt Options, work string, plans []*plan, generated *generatedInputs) error {
	return syncIDEAnd(ctx, opt, work, plans, generated, nil)
}

// syncIDEAnd 准备配置头和路径映射，再汇集源码、生成器、探测及 ABI 检查的命令。
// 可将发布推迟到外层事务，届时再复核生成输入并切换视图。
// syncIDEAnd prepares generated headers and debug path maps, then collects IDE commands for
// sources, generators, probes, and C ABI checks. Publication may be deferred to an outer
// transaction that verifies generated inputs and switches the active build view together.
func syncIDEAnd(ctx context.Context, opt Options, work string, plans []*plan, generated *generatedInputs, activateView func() error) error {
	defer timings.Start(ctx, timings.IDE)()
	if err := makeBuildDirectory(work); err != nil {
		return err
	}
	debugMaps := debugPathMaps{Format: 1, Target: opt.Target, Profile: opt.Profile,
		Mappings: map[string]string{actioncache.WorkspacePath: opt.Root}}
	b := executor{opt: opt}
	for _, root := range b.toolchainRoot() {
		debugMaps.Mappings[root.LogicalPath] = root.Path
	}
	if err := syncGeneratedHeaders(ctx, opt, work, plans, debugMaps.Mappings); err != nil {
		return err
	}
	for _, p := range plans {
		for _, u := range p.units {
			for _, root := range b.compilePathMaps(u) {
				if _, present := debugMaps.Mappings[root.LogicalPath]; !present {
					debugMaps.Mappings[root.LogicalPath] = root.Path
				}
			}
			for _, source := range u.syntheticSources {
				debugMaps.Mappings[source.root.LogicalPath] = source.root.Path
			}
		}
	}
	// 依次汇总五类记录：常规编译/归档/链接/PCH、纯头文件库语法检查、生成器回放、探测命令、C ABI 验证。
	// Collect five categories of records in order: regular compile/archive/link/PCH commands,
	// header-only syntax checks, generator replay metadata, probe commands, and C ABI witnesses.
	commands, err := ideCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, ideMappedHeaderCommands(opt, plans)...)
	generatorCommands, err := ideGeneratorCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, generatorCommands...)
	probes, err := ideProbeCommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, probes...)
	witnesses, err := ideCABICommands(ctx, opt, work, plans)
	if err != nil {
		return err
	}
	commands = append(commands, witnesses...)
	// 构建发布闭包：在真正写入前再次校验生成输入未变，再原子发布 IDE 文件与可选视图切换。
	// Build a publish closure that re-verifies generated inputs right before atomically publishing
	// IDE files and optionally activating the new build view.
	publish := func() error {
		if err := generated.verify(ctx); err != nil {
			return err
		}
		return publishIDE(ctx, work, commands, debugMaps, activateView)
	}
	if opt.DeferView != nil {
		opt.DeferView(publish)
		return nil
	}
	return publish()
}

// ideMappedHeaderCommands 为纯头文件库的声明头和映射头创建语法检查记录，
// 按扩展名和公开语言标准选择解析方式。
// ideMappedHeaderCommands emits syntax-only check records for declared and mapped headers of
// header-only libraries, selecting the parsing language from file extension and public standard.
func ideMappedHeaderCommands(opt Options, plans []*plan) []compileCommand {
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			if u.kind != "header-only" {
				continue
			}
			header := *u
			header.standard = cmp.Or(u.publicStandard, p.profile.CXXStandard, "c++20")
			paths := u.declaredHeaders(false)
			for _, alias := range slices.Sorted(maps.Keys(u.headerMap)) {
				paths = append(paths, filepath.Join(u.mappedHeaders.Path, filepath.FromSlash(alias)))
			}
			for _, source := range paths {
				language := "c"
				switch strings.ToLower(filepath.Ext(source)) {
				case ".hh", ".hpp", ".hxx":
					language = "c++"
				// .h 默认按 C 解析，仅当包显式声明公开 C++ 标准时才视为 C++ 头文件。
				// Parse .h files as C by default; treat them as C++ headers only when a public C++ standard is declared.
				case ".h":
					if u.publicStandard != "" {
						language = "c++"
					}
				default:
					continue
				}
				tool, flags := compileLanguageFlags(opt, p, &header, source, language+"-header", true)
				args := append([]string{tool}, flags...)
				args = append(args, syntaxOnlyFlag(opt.Tools), source)
				key := strings.Join(append([]string{u.dir}, args...), "\x00")
				if !seen[key] {
					seen[key] = true
					commands = append(commands, compileCommand{Directory: u.dir, File: source, Arguments: args})
				}
			}
		}
	}
	return commands
}

// ideCABICommands 持久化 C ABI 验证源码及语法检查命令。
// 公开接口与实现配置不同的库会留下两组记录。
// ideCABICommands persists C ABI witness sources and their syntax-only check commands.
// Libraries whose public interface and producer configuration differ emit two sets of records.
func ideCABICommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	b := executor{opt: opt}
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if u.cABI == nil {
				continue
			}
			interfaces := []bool{false}
			if cABIProducerDiffers(u) {
				interfaces = append(interfaces, true)
			}
			for _, producer := range interfaces {
				tool, args := opt.Tools.CC, b.cABICompilerArgs(u, producer)
				if zigToolchain(opt.Tools) {
					// Zig 驱动参数不直接被 clangd 理解，替换为等效的 IDE 前端参数并剔除原 CCArgs 前缀。
					// Zig driver flags are not understood directly by clangd; swap in equivalent IDE
					// frontend flags and strip the original CCArgs prefix.
					var prefix []string
					tool, prefix = zigIDECommand(opt.Tools, "c", "0")
					args = append(prefix, args[len(opt.Tools.CCArgs):]...)
					args = append(args, ideFlags(opt.Tools, "c")...)
				}
				key := digest(strings.Join(append([]string{u.dir, tool}, args...), "\x00"))
				source := filepath.Join(work, "ide-c-abi", opt.Target, opt.Profile, u.cABI.key[:24], key[:20], "witness.c")
				if seen[source] {
					continue
				}
				seen[source] = true
				if err := platform.WriteFile(source, []byte(u.cABI.source()), 0o644); err != nil {
					return nil, err
				}
				args = append(args, "-fsyntax-only", source)
				commands = append(commands, compileCommand{Directory: u.dir, File: source, Arguments: append([]string{tool}, args...)})
			}
		}
	}
	return commands, nil
}

// ideProbeCommands 按目标、配置、可见性、输出风格和宏名划分探测目录，
// 跨计划复用相同目录的命令记录。
// ideProbeCommands partitions probe directories by target, profile, visibility, output style,
// and macro name, deduplicating command records across plans that share the same directory.
func ideProbeCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	b := executor{opt: opt}
	var commands []compileCommand
	seen := make(map[string]bool)
	base := filepath.Join(work, "ide-probes", opt.Target, opt.Profile)
	for _, p := range plans {
		for _, u := range p.units {
			for _, config := range u.configure {
				visibility := "private"
				if config.Public {
					visibility = "public"
				}
				for _, probe := range config.Probes {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					pathKey := probeKey(config, probe)
					macro := probe.Macro[:min(len(probe.Macro), 24)]
					dir := filepath.Join(base, digest(u.generatedDir)[:20], visibility+"-"+cmp.Or(probeOutputStyle(probe), "decimal"), macro+"-"+pathKey)
					if seen[dir] {
						continue
					}
					seen[dir] = true
					added, err := b.ideProbe(p, u, probe, dir, "kaede_probe_header_"+pathKey)
					if err != nil {
						return nil, fmt.Errorf("export probe %s/%s/%s: %w", u.key, config.Header, probe.Macro, err)
					}
					commands = append(commands, added...)
				}
			}
		}
	}
	return commands, nil
}

// ideProbe 写出 IDE 可访问的探测源码，返回与探测方式相应的预处理、编译或链接命令。
// ideProbe writes probe source code to an IDE-accessible directory and returns the preprocess,
// compile, or link commands matching the probe kind.
func (b executor) ideProbe(p *plan, u *unit, probe model.Probe, dir, marker string) ([]compileCommand, error) {
	source := filepath.Join(dir, "probe.c")
	if probe.Language == "c++" {
		source += "pp"
	}
	local := b.opt.Tools.CL() || b.opt.Tools.HostGNU()
	text := probeSource(probe, marker)
	if local {
		text = localProbeSource(probe, marker)
	}
	if err := platform.WriteFile(source, []byte(text), 0o644); err != nil {
		return nil, err
	}
	tool, flags := b.probeCompiler(p, u, probe.Language, true)
	command := func(file, output, tool string, args []string) compileCommand {
		return compileCommand{Directory: u.dir, File: file, Output: output, Arguments: append([]string{tool}, args...)}
	}
	// 本地 CL/GNU 非链接探测直接走常规编译命令；其余工具链按探测类型分别输出 .i、.ll 或可执行文件。
	// Non-link probes on local CL/GNU toolchains use regular compile commands; other toolchains
	// emit .i (preprocess), .ll (LLVM IR), or executables according to probe kind.
	if local && probe.Kind != "link" {
		object := filepath.Join(dir, "probe.o")
		return []compileCommand{command(source, object, tool, compileArguments(flags, source, object, ""))}, nil
	}
	switch probe.Kind {
	case "header":
		output := filepath.Join(dir, "probe.i")
		args := append(probeGuardFlags(flags, probe, source), "-E", "-o", output)
		return []compileCommand{command(source, output, tool, args)}, nil
	case "compile", "sizeof", "endian", "define":
		output := filepath.Join(dir, "probe.ll")
		return []compileCommand{command(source, output, tool, probeCompileArguments(flags, source, output))}, nil
	case "link":
		link, err := b.probeLinkCommand(p, u, probe)
		if err != nil {
			return nil, err
		}
		object, output := filepath.Join(dir, "probe.o"), filepath.Join(dir, "probe.exe")
		return []compileCommand{
			command(source, object, tool, compileArguments(flags, source, object, "")),
			command(object, output, link.tool, link.arguments(object, output)),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported probe kind %q", probe.Kind)
	}
}

// ideCommands 从计划推导编译数据库记录。源码按完整编译环境去重，
// 对象和库放入独立的 IDE 工作目录。
// ideCommands derives compile_commands.json entries from build plans. Source files are deduplicated
// by their full compilation environment, and objects/libraries are routed into isolated IDE directories.
func ideCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	commands := []compileCommand{}
	var artifactCommands []compileCommand
	objects := make(map[string]string)
	pchCommands := make(map[string]bool)
	base := filepath.Join(work, "ide-objects", opt.Target, opt.Profile)
	linker, _ := opt.Tools.VerifiedFile("bin/ld.lld.exe")
	var linkScript string
	for i, p := range plans {
		domain := filepath.Join(base, fmt.Sprintf("%d-%s", i, storageStem(p.root)))
		for _, u := range p.units {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			main, implib := outputNames(opt.Target, u)
			if u.prebuilt != nil {
				u.output, u.importLibrary = u.prebuilt.file(u.prebuilt.component.Library), u.prebuilt.file(u.prebuilt.component.ImportLibrary)
				continue
			}
			if main == "" {
				continue
			}
			// 依赖静态库按存储摘要隔离子目录，防止不同计划中的同名静态库互相覆盖。
			// Isolate dependency static libraries under a storage-stem subdirectory so identically
			// named archives from different plans do not overwrite each other.
			if u.kind == "staticlib" && u != p.root {
				main = filepath.Join("archive", storageStem(u), filepath.Base(main))
			}
			u.output = filepath.Join(domain, main)
			if implib != "" {
				u.importLibrary = filepath.Join(domain, implib)
				if err := os.MkdirAll(filepath.Dir(u.importLibrary), 0o755); err != nil {
					return nil, err
				}
			}
			inputs := make([]actioncache.Input, 0, len(u.sources))
			for _, source := range u.sources {
				tool, flags := compileFlags(opt, p, u, source, true)
				module := p.moduleSource(u, source)
				refs := p.moduleReferences(module)
				if !opt.Tools.HostGNU() && !opt.Tools.CL() && canUsePCH(u, source, module) {
					command := idePCHCommand(opt, p, u, source, base)
					if !pchCommands[command.Output] {
						pchCommands[command.Output] = true
						artifactCommands = append(artifactCommands, command)
					}
				}
				flags = append(flags, refs.actual...)
				if module != nil && module.provides != "" {
					flags = append(flags, "-x", "c++-module")
				}
				flags = pchTextualFlags(u, source, flags)
				// 同一源文件可能在多个目标下使用不同的宏或模块参数，不能只按文件路径合并命令。
				// The same source file may be compiled with different macros or module flags across
				// targets, so deduplicate by full directory/source/tool/flags key rather than path alone.
				key := strings.Join(append([]string{u.dir, source, tool}, flags...), "\x00")
				object := objects[key]
				if object == "" {
					object = filepath.Join(base, "o", digest(key)[:20], u.objectName(source))
					objects[key] = object
					args := compileArguments(flags, source, object, "")
					commands = append(commands, compileCommand{
						Directory: u.dir, File: source, Output: object, Arguments: append([]string{tool}, args...),
					})
				}
				inputs = append(inputs, actioncache.Input{Path: object, Kind: "object"})
			}
			var tool string
			var args []string
			if u.kind == "staticlib" {
				tool, args = opt.Tools.AR, archiveArguments(opt, u.output, inputs, false)
			} else {
				if linkScript == "" && reproducibleELF(opt) {
					linkScript = filepath.Join(base, "kaede-"+digest(reproducibleELFScript)+".ld")
					if err := platform.WriteFile(linkScript, []byte(reproducibleELFScript), 0o644); err != nil {
						return nil, err
					}
				}
				linkInputs, systems := plannedLinkInputs(p, u, inputs)
				libraries, _, err := systemLibraries(opt.Tools, systems)
				if err != nil {
					return nil, fmt.Errorf("link %s: %w", u.key, err)
				}
				tool, args = linkArguments(opt, p, u, u.output, u.importLibrary, linker, linkScript, linkInputs, libraries, false)
			}
			// 归档和链接记录以输入对象为索引，避免与 Clang 工具为同一源文件选择的编译命令竞争。
			// Index archive and link records by an input object file so they do not compete with
			// the compile command Clang tooling picks for the same source file.
			artifactCommands = append(artifactCommands, compileCommand{
				Directory: u.dir, File: inputs[0].Path, Output: u.output, Arguments: append([]string{tool}, args...),
			})
		}
	}
	slices.SortStableFunc(commands, func(a, b compileCommand) int { return strings.Compare(a.File, b.File) })
	commands = append(commands, artifactCommands...)
	for _, cmd := range commands {
		if err := os.MkdirAll(filepath.Dir(cmd.Output), 0o755); err != nil {
			return nil, err
		}
	}
	return commands, nil
}

// publishIDE 在独占锁内恢复上次中断的发布，比较并成组更新编译数据库和调试映射，
// 必要时一并激活构建视图。
// publishIDE recovers any interrupted publication under an exclusive lock, compares and updates
// compile_commands.json and debug-maps.json together, and optionally activates the build view.
func publishIDE(ctx context.Context, work string, commands []compileCommand, debugMaps debugPathMaps, activateView func() error) (resultErr error) {
	state := filepath.Dir(work)
	dest, backup := filepath.Join(state, "ide"), filepath.Join(work, "ide-previous")
	release, err := platform.LeaseFile(ctx, filepath.Join(state, "leases", "ide.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	hasDest, err := platform.RecoverDirectory(dest, backup)
	if err != nil {
		return err
	}
	if hasDest {
		unchanged := true
		for _, file := range []struct {
			name  string
			value any
		}{
			{"compile_commands.json", commands},
			{"debug-maps.json", debugMaps},
		} {
			var encoded bytes.Buffer
			encoder := json.NewEncoder(&encoded)
			encoder.SetIndent("", "  ")
			if err := encoder.Encode(file.value); err != nil {
				return err
			}
			existing, err := os.ReadFile(filepath.Join(dest, file.name))
			if err != nil || !bytes.Equal(existing, encoded.Bytes()) {
				unchanged = false
				break
			}
		}
		// IDE 文件未变时跳过目录替换，但本次构建仍可能产生需要激活的新视图。
		// Skip directory replacement when IDE files are unchanged, but still activate a new view if provided.
		if unchanged {
			if activateView != nil {
				return activateView()
			}
			return nil
		}
	}
	stage, err := os.MkdirTemp(work, "ide-stage-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	if hasDest {
		// 保留旧的生成头文件和其他工具放在 IDE 目录中的内容，再一起替换本次维护的两份文档。
		// Preserve existing generated headers and third-party files in the IDE directory, then replace the two managed JSON files together.
		if err := os.CopyFS(stage, os.DirFS(dest)); err != nil {
			return err
		}
	}
	for _, file := range []struct {
		name  string
		value any
	}{
		{"compile_commands.json", commands},
		{"debug-maps.json", debugMaps},
	} {
		if err := platform.AtomicWrite(filepath.Join(stage, file.name), 0o644, func(out io.Writer) error {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			return encoder.Encode(file.value)
		}); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return platform.PublishDirectoryAnd(stage, dest, backup, hasDest, activateView)
}
