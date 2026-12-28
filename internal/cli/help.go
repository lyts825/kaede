// help.go 定义命令行选项的共享规格表以及总览/命令级帮助文本渲染逻辑，
// 供参数解析、帮助输出与 shell 补全脚本共用同一份声明。
//
// help.go defines the shared CLI option specification table and the rendering logic
// for index and per-command help pages, keeping argument parsing, help output, and
// shell completion scripts driven by a single source of truth.

package cli

import (
	"fmt"
	"io"
	"strings"
)

// optionSpec 同时描述短选项、取值占位符和默认说明。短名称为零表示没有别名，
// 空占位符表示通常无需取值。
// optionSpec describes a flag's short alias, value placeholder, and default help text.
// A zero short byte means there is no short alias, and an empty value normally means the flag takes no argument.
type optionSpec struct {
	short       byte   // 单字符短选项名，0 表示没有短选项别名。 / Single-character short flag name; 0 means no short alias.
	value       string // 取值占位符（非空通常表示需要参数值，特例见 optionTakesValue）。 / Value placeholder (non-empty usually means a value is required; see optionTakesValue for exceptions).
	description string // 帮助页与补全脚本共用的默认说明文本。 / Default description shared by help pages and shell completion scripts.
}

// optionSpecs 以不含连字符的长名称为键，为解析、帮助和补全提供统一规格。
// 每个命令支持的子集与显示顺序由 commands 规定。
// optionSpecs maps each long option name (without leading dashes) to its unified specification
// for parsing, help rendering, and completions. The subset and display order per command live in commands.
var optionSpecs = map[string]optionSpec{
	"kcc":                 {description: "Try the built-in compiler for integer function object files. Use with --release and -v"},
	"memory-safe":         {description: "Use KCC to check initialization, borrowing, heap deallocation, array bounds, and cross-function lifetimes. Stop if safety cannot be proven"},
	"check-only":          {description: "Check one or more C/C++ source files together with KCC. Implies --memory-safe and produces no object files"},
	"backend":             {value: "auto|builtin|native", description: "auto selects by source, builtin uses only KCC, and native uses only the native toolchain"},
	"compiler":            {value: "SELECTOR", description: "Select auto, gcc, clang, clang-msvc, msvc, a candidate number, or an absolute path. Use default to ignore the binding"},
	"mode":                {value: "MODE", description: "Select auto, kaede, cmake-native (also cmake), cmake-external, or env"},
	"generator":           {value: "NAME", description: "Select a generator for cmake-external mode. Ninja is preferred by default"},
	"cmake-define":        {short: 'D', value: "KEY=VALUE", description: "Set a variable for native CMake project parsing. May be repeated"},
	"env":                 {value: "DIR", description: "Select a virtual environment directory"},
	"env-name":            {value: "NAME", description: "Select a named environment declared in the workspace manifest"},
	"name":                {value: "NAME", description: "Create or refresh an environment by workspace name. Alias for --env-name"},
	"threads":             {description: "Create a threaded wasm32-wasip1-threads project. Implies --portable"},
	"portable":            {description: "Use format 2 and declare native and wasm32-wasip1 portable environments"},
	"no-dev":              {description: "Exclude test targets and their development dependencies"},
	"include-self":        {description: "Build and export the current member's libraries"},
	"layout":              {value: "flat|isolated", description: "Select the header layout. Defaults to flat"},
	"isolation":           {value: "strict|inherit", description: "Select host environment variable isolation. Defaults to strict"},
	"prompt":              {value: "TEXT", description: "Set the prompt name after activation"},
	"clear":               {description: "Allow rebuilding an environment with a different target, profile, or member"},
	"no-sync-env":         {description: "Skip automatic refresh of existing environments"},
	"verify":              {description: "Fully verify the toolchain before rebuilding the environment"},
	"upgrade-toolchain":   {description: "Rebind to the toolchain in the current release"},
	"lib":                 {description: "Create a static library project. The default is an executable project"},
	"c":                   {description: "Create a project or script that uses C source files"},
	"shared":              {description: "Create a shared library project"},
	"header-only":         {description: "Create a header-only library project"},
	"workspace":           {description: "Create a workspace with sample member packages"},
	"script":              {value: "FILE", description: "Path to a single-file C/C++ script (reads and writes inline // /// kaede metadata)"},
	"edition":             {value: "STANDARD", description: "Choose a language standard such as c++17 or c++20. For --c, choose c11, c17, or another supported C standard"},
	"project":             {value: "PATH", description: "Specify a project directory or path to kaede.toml"},
	"cache-dir":           {value: "DIR", description: "Specify the local cache directory. Defaults to KAEDE_CACHE_DIR when set"},
	"registry-dir":        {value: "PATH", description: "Specify a local registry directory or offline ZIP archive"},
	"target":              {short: 't', value: "TRIPLE", description: "Select the target triple"},
	"prebuilt":            {value: "POLICY", description: "Set the prebuilt policy to auto (default), only, or never"},
	"profile":             {short: 'p', value: "PROFILE", description: "Select a build profile such as debug or release"},
	"features":            {value: "NAME[,NAME...]", description: "Enable the comma-separated root workspace features"},
	"all-features":        {description: "Enable all features declared by the selected workspace root package"},
	"all-targets":         {description: "Cover all target, member, and feature combinations in the lockfile"},
	"no-default-features": {description: "Disable default features for the workspace root"},
	"condition":           {value: "KEY=VALUE", description: "Set a matrix condition. May be repeated with different keys"},
	"when":                {value: "KEY=VALUE", description: "Set a dependency condition, such as --when os=linux. Repeat for different keys. Existing conditions are updated by key"},
	"check":               {description: "Verify that the existing kaede.lock matches the manifest without modifying files"},
	"locked":              {description: "Require the existing kaede.lock to match the manifest completely without rewriting it"},
	"frozen":              {description: "Use the existing kaede.lock offline and skip refresh checks. Mutually exclusive with --fetch"},
	"offline":             {description: "Disable all network requests"},
	"fetch":               {description: "Explicitly allow network access to fetch missing cache objects. Mutually exclusive with --offline"},
	"release":             {description: "Use the release build profile. Mutually exclusive with --profile"},
	"verify-toolchain":    {description: "Verify the release toolchain against its manifest or rerun compilation checks on the bound local toolchain"},
	"allow-native-tools":  {description: "Allow workspace native generators to run after sandbox verification"},
	"verbose":             {short: 'v', description: "Show detailed build actions and cache hits"},
	"quiet":               {short: 'q', description: "Hide routine status, progress, and timing summaries"},
	"package":             {short: 'p', value: "PACKAGE", description: "Select a workspace member package. Inferred when run within a member directory"},
	"workspace-package":   {value: "PACKAGE", description: "Select targets only from the specified workspace member"},
	"dev":                 {description: "Operate on the selected package's test-only dependencies [dev-dependencies]"},
	"public":              {description: "Expose the dependency to consumers of this package"},
	"optional":            {description: "Mark the dependency as optional"},
	"path":                {value: "DIR", description: "Add a single local dependency by path relative to the selected workspace member"},
	"with":                {short: 'w', value: "SPEC", description: "Add a temporary dependency to a script or session. May be repeated"},
	"jit":                 {description: "--jit uses Clang by default. =auto selects for the whole input, =hybrid selects per function, and =kcc, =builtin, or =clang selects a fixed backend"},
	"jit-stats":           {description: "Write script JIT selections and fallback counts as JSON to stderr"},
	"wasm-cache":          {description: "Reuse Wasm machine code from the user cache. auto selects an engine based on recorded timings"},
	"jobs":                {short: 'j', value: "N", description: "Limit the number of parallel jobs. Requires a positive integer"},
	"upgrade":             {short: 'U', description: "Upgrade all dependency versions and revisions using the current registry index"},
	"upgrade-package":     {short: 'P', value: "PACKAGE", description: "Upgrade only the specified dependency package. May be repeated"},
	"no-ide":              {description: "Skip automatic updates of .kaede/ide/compile_commands.json"},
	"timings":             {description: "Show cumulative time by phase. With --json, emit timings_ms"},
	"daemon":              {description: "Submit the build to a running local daemon"},
	"ide-only":            {description: "Only generate or refresh the IDE compilation database and debug path mappings"},
	"output":              {short: 'o', value: "DIR", description: "Set the directory for the exported library SDK installation prefix"},
	"cmake":               {description: "Include kaedeConfig.cmake in the SDK export for external CMake projects"},
	"offline-mirror":      {value: "PATH", description: "Export a registry directory or ZIP for offline replay of the current lockfile"},
	"from":                {value: "NAME", description: "Source logical registry name for migration. Defaults to curated"},
	"to":                  {value: "NAME", description: "Destination logical registry name for migration. Defaults to kaede"},
	"apply":               {value: "SHA256", description: "Confirm with the preview digest. Stops if the inputs or proposed changes differ"},
	"undo":                {description: "Restore a yanked revision so it can be used in new resolutions"},
	"registry-name":       {value: "NAME", description: "Select the registry name. Existing directories keep their name and new directories default to local"},
	"page":                {value: "N", description: "Paginate by package name, starting at page 1"},
	"limit":               {value: "N", description: "Package names per page. Defaults to 20, maximum 1000"},
	"artifacts-dir":       {value: "DIR", description: "Set the directory containing local prebuilt archives named by SHA-256"},
	"sign-key":            {value: "PEM", description: "Sign the registry with a PKCS#8 PEM Ed25519 private key"},
	"bundle":              {description: "Create a standalone application distribution with non-system runtime libraries and assets"},
	"sbom":                {description: "Generate an SPDX 2.3 JSON bill of materials with --bundle or SDK export"},
	"json":                {description: "Write structured results as JSON to stdout and disable progress output"},
	"from-cmake":          {description: "Capture the author's CMake install artifacts in a strict environment"},
	"format-version":      {value: "N", description: "Select the metadata JSON format. Version 2 also lists environments, components, and runtime permissions"},
	"depth":               {short: 'd', value: "N", description: "Limit dependency tree depth (0 shows roots only)"},
	"invert":              {description: "Reverse the dependency tree to show paths from each package to its dependents"},
	"recipe":              {value: "DIR", description: "Specify the recipe directory containing port.toml"},
	"source":              {value: "PATH", description: "Specify a local source directory or upstream archive"},
	"fail-fast":           {description: "Stop scheduling tests after the first failure"},
	"no-run":              {description: "Build selected test targets without running them"},
	"engine":              {value: "MODE", description: "Select the WASI execution engine. Defaults to auto. interpreter interprets the code, compiler compiles the full module, and hybrid compiles hot numeric loops. Threaded targets require compiler"},
	"max-threads":         {value: "N", description: "Maximum concurrent threads per WASI application, including the main thread. Defaults to 16, range 1 to 64"},
	"timeout":             {value: "DURATION", description: "Limit execution time for each test, WASI application, or built-in JIT input, for example 2s"},
	"allow-env":           {value: "NAME", description: "Allow a WASI application to read the declared environment variable. May be repeated"},
	"allow-dir":           {value: "SLOT=DIR", description: "Map a read-only directory to /SLOT in a WASI application. May be repeated"},
	"allow-write-dir":     {value: "SLOT=DIR", description: "Allow a WASI application to read and write files under /SLOT. Rename and delete are disabled. May be repeated"},
	"allow-manage-dir":    {value: "SLOT=DIR", description: "Allow a WASI application to read, write, rename, and delete files and empty directories under /SLOT. May be repeated"},
	"dist":                {description: "Only remove the current project's .kaede/dist distribution directory"},
	"dry-run":             {description: "Preview the operation and report the results"},
	"max-age":             {value: "DURATION", description: "Set the cache retention period. Defaults to 30d"},
}

// initAllowsBareScript 判断 --script 是否只切换创建模式。
// init 的脚本路径是可选的位置参数，其他命令从选项本身取路径。
// initAllowsBareScript reports whether --script merely toggles script creation mode.
// For init the script path is an optional positional argument, whereas other commands read it from the flag value.
func initAllowsBareScript(cmd command) bool {
	return cmd.name == "init"
}

// optionTakesValue 在通用规格上处理 init --script 和 clean --env 两个无值开关，
// 保证解析器、帮助页和补全脚本采用同一规则。
// optionTakesValue applies the boolean-switch exceptions for init --script and clean --env
// on top of the shared optionSpecs so the parser, help text, and completion scripts agree.
func optionTakesValue(cmd command, key string) bool {
	return optionSpecs[key].value != "" && !(key == "script" && initAllowsBareScript(cmd)) &&
		!(key == "env" && cmd.name == "clean")
}

// diagnosticOption 等全局选项的拼写与说明在总览和各命令帮助中共用，
// 实际解析发生在 ParseInvocation。
// diagnosticOption and the related global option labels/descriptions are shared between index and command help;
// actual parsing happens in ParseInvocation.
const diagnosticOption = "--diagnostic-format json"                                          // 启用 JSON 错误诊断的全局选项写法。 / Global option syntax for JSON error diagnostics.
const diagnosticDescription = "Write errors as JSON. Can appear before or after the command" // diagnosticOption 的默认中文说明。 / Default description for diagnosticOption.
const colorOption = "--color <auto|always|never>"                                            // 控制终端着色的全局选项写法。 / Global option syntax for terminal color control.
const colorDescription = "Control terminal colors. Defaults to auto and honors NO_COLOR"     // colorOption 的默认中文说明。 / Default description for colorOption.

// indexHelp 按固定分组输出命令总览和全局选项，详细模式额外提供从初始化到运行的示例。
// indexHelp writes the top-level command overview and global options in fixed groups;
// long mode additionally prints quick-start examples from init to run.
func indexHelp(w io.Writer, colorMode string, long bool) {
	ui := newTerminalUI(w, colorMode)
	fmt.Fprintf(w, "%s  %s\n\n", ui.bold("kaede"), ui.dim("Fast, deterministic C/C++ package manager and build tool"))
	fmt.Fprintf(w, "%s  kaede <COMMAND> [OPTIONS]\n      kaede [GLOBAL OPTIONS]\n", ui.bold("Usage"))
	// 按预设顺序分组打印命令，保证总览结构稳定易读。
	// Emit commands in a fixed group order so the overview layout stays stable.
	groups := []string{"Projects and dependencies", "Build and run", "Registry and cache", "Virtual environments", "Tools"}
	for _, group := range groups {
		fmt.Fprintf(w, "\n%s\n", ui.bold(group))
		for _, cmd := range commands {
			if cmd.group != group {
				continue
			}
			fmt.Fprintf(w, "  %s %s\n", ui.cyan(fmt.Sprintf("%-26s", cmd.name)), cmd.description)
		}
	}
	fmt.Fprintf(w, "\n%s\n", ui.bold("Global options"))
	fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "Show brief (-h) or full (--help) help")
	fmt.Fprintf(w, "  %-31s %s\n", "-V, --version", "Show the version and host target triple")
	fmt.Fprintf(w, "  %-31s %s\n", "--licenses", "Show third-party licenses for bundled components")
	fmt.Fprintf(w, "  %-31s %s\n", colorOption, colorDescription)
	fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	// 仅在 --help 详细模式下展示快速开始示例。
	// Show quick-start examples only in long (--help) mode.
	if long {
		fmt.Fprintf(w, "\n%s\n", ui.bold("Quick start"))
		fmt.Fprintln(w, "  kaede init hello && cd hello && kaede run")
		fmt.Fprintln(w, "  kaede run hello.cpp")
		fmt.Fprintln(w, "  kaede run --with curated/fmt hello.cpp")
	}
	fmt.Fprintf(w, "\n%s\n", ui.dim("Use kaede <COMMAND> -h for a summary, or kaede <COMMAND> --help or kaede help <COMMAND> for full help."))
}

// commandHelp 根据命令声明依次列出用法、子命令和可用选项。长帮助展示说明，
// 带子命令的简短帮助也保留调用示例。
// commandHelp renders usage, subcommands, and supported flags from a command definition.
// Long help adds notes; commands with subcommands also keep examples in short help.
func commandHelp(w io.Writer, cmd command, colorMode string, long bool) {
	ui := newTerminalUI(w, colorMode)
	fmt.Fprintf(w, "%s  kaede %s\n\n%s\n", ui.bold("Usage"), cmd.usage, cmd.description)
	if len(cmd.subcommands) != 0 {
		fmt.Fprintf(w, "\n%s\n", ui.bold("Subcommands"))
		for _, sub := range cmd.subcommands {
			fmt.Fprintf(w, "  %s %s\n", ui.cyan(fmt.Sprintf("%-14s", sub.name)), sub.description)
		}
	}
	if cmd.flags != "" {
		fmt.Fprintf(w, "\n%s\n", ui.bold("Options"))
		// 严格按 cmd.flags 声明的顺序渲染选项标签、取值占位符及命令专属说明。
		// Render option labels, value placeholders, and command-specific descriptions in cmd.flags order.
		for key := range strings.FieldsSeq(cmd.flags) {
			spec := optionSpecs[key]
			label := "--" + key
			if spec.short != 0 {
				label = fmt.Sprintf("-%c, %s", spec.short, label)
			}
			val := spec.value
			if cmd.name == "compile" && key == "output" {
				val = "FILE"
			}
			if !optionTakesValue(cmd, key) {
				val = ""
			}
			if val != "" {
				label += " <" + val + ">"
			}
			desc := optionDescription(cmd.name, key, spec.description)
			fmt.Fprintf(w, "  %-31s %s\n", label, desc)
		}
		fmt.Fprintf(w, "  %-31s %s\n", "-h, --help", "Show help for this command")
		fmt.Fprintf(w, "  %-31s %s\n", colorOption, colorDescription)
		fmt.Fprintf(w, "  %-31s %s\n", diagnosticOption, diagnosticDescription)
	}
	// notes 仅在 --help 详版展示；带子命令的命令即使使用 -h 也保留 examples 以便快速上手。
	// notes are shown only in long (--help) output; commands with subcommands keep examples even in -h for quick discovery.
	if long && cmd.notes != "" {
		fmt.Fprintf(w, "\n%s\n", ui.bold("Notes"))
		for line := range strings.SplitSeq(cmd.notes, "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
	if cmd.examples != "" && (long || len(cmd.subcommands) != 0) {
		fmt.Fprintf(w, "\n%s\n", ui.bold("Examples"))
		for line := range strings.SplitSeq(cmd.examples, "\n") {
			fmt.Fprintln(w, "  "+line)
		}
	}
}

// optionDescription 根据当前操作解释同名选项的不同用途，其余场景直接使用共享规格表的说明。
// optionDescription returns command-specific help text when a flag has a specialized meaning,
// falling back to the shared description from optionSpecs otherwise.
func optionDescription(cmdName, key, fallback string) string {
	switch {
	case cmdName == "repl" && key == "memory-safe":
		return "Check and run each input using KCC only. Borrows, arrays, and heap objects must stay within a function or block"
	case cmdName == "run" && key == "memory-safe":
		return "Require KCC to prove memory access safety. Script JIT checks integer array bounds, heap object allocation and deallocation, and cross-function borrowing"
	case cmdName == "compile" && key == "output":
		return "Set the object file path. Defaults to a same-name .o or .obj in the current directory"
	case cmdName == "compile" && key == "compiler":
		return "Use the specified native toolchain directly, for example auto, gcc, clang, clang-msvc, or msvc"
	case cmdName == "compile" && key == "edition":
		return "Language standard. Defaults to C17 or C++20"
	case (cmdName == "prepare" || cmdName == "repair") && key == "source":
		return "Specify a toolchain archive, local directory, or HTTPS mirror root. Network access requires --fetch"
	case cmdName == "clean" && key == "env":
		return "Remove the selected project environment. Use --env-name to select it by name"
	case cmdName == "variants" && key == "verify":
		return "Verify cached object digests against variant receipts"
	case cmdName == "configure" && key == "offline":
		return "Disable network access for Kaede dependency resolution. The project controls external CMake configuration"
	case (cmdName == "build" || cmdName == "run") && key == "cmake":
		return "Select CMakeLists.txt as the native build input"
	case key == "script" && cmdName == "init":
		return "Create a single-file C/C++ script with inline // /// kaede metadata"
	case key == "features" && cmdName == "add":
		return "Enable comma-separated features for each dependency added by this command"
	case key == "dev" && cmdName == "remove":
		return "Remove from the selected package's test dependencies [dev-dependencies]"
	case key == "fetch" && (cmdName == "add" || cmdName == "remove"):
		return "Explicitly fetch missing cache objects over the network. Enabled by default when an online registry is configured"
	case key == "cache-dir" && (cmdName == "dir" || cmdName == "prune" || cmdName == "clean"):
		return "Select the cache directory to operate on. Overrides KAEDE_CACHE_DIR"
	default:
		return fallback
	}
}
