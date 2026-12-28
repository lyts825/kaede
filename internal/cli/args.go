// args.go 定义顶层与子命令元数据表、命令行参数解析、全局诊断选项剥离以及跨选项冲突校验。
// args.go defines the top-level and subcommand metadata table, command-line flag parsing,
// global diagnostic option extraction, and cross-option conflict validation.

package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"kaede/internal/builtinjit"
	"kaede/internal/model"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// command 为命令解析、帮助页和 Shell 补全提供同一份声明。flags 只列允许的选项键，
// 取值形式由选项规格表定义。
// command provides a single declaration shared by argument parsing, help pages, and shell completion.
// flags lists only allowed option keys; value syntax is defined by the option specification table.
type command struct {
	name, group, usage, description string    // 命令名、帮助页分组、用法模板和一行摘要。Command name, help group, usage template, and one-line summary.
	flags, notes, examples          string    // flags 为空格分隔的允许选项键；notes 和 examples 供帮助页展示。flags is a space-separated list of allowed option keys; notes and examples are rendered on help pages.
	subcommands                     []command // 非空时由子命令各自的 flags 控制可用选项。When non-empty, each subcommand's own flags govern allowed options.
}

// projectFlags 提供工程、缓存、仓库和目标选项。后续片段保留开头的空格，
// 保证拼接后仍可按空白拆分出独立选项。
// projectFlags provides project, cache, registry, and target options. Subsequent flag groups keep a leading space
// so concatenation still splits cleanly on whitespace into distinct options.
const projectFlags = "project cache-dir registry-dir target"

// matrixFlags 把特性与条件作为同一组选项复用，
// 使构建、查询和准备依赖使用相同的矩阵选择入口。
// matrixFlags groups feature and condition options for reuse so build, query, and fetch commands
// share the same dependency matrix selection flags.
const matrixFlags = " features all-features no-default-features condition"

// lockNetFlags 组合锁定策略与联网策略，选项之间的互斥关系在解析完一条命令后统一检查。
// lockNetFlags combines lockfile policy and network policy flags; mutual exclusions are checked
// uniformly after a command is parsed.
const lockNetFlags = " locked frozen offline fetch"

// graphFlags 汇集读取目标依赖图所需的公共参数，再由各命令补充专属筛选或输出选项。
// graphFlags aggregates common flags needed to read a target dependency graph, with individual commands
// appending their own filtering or output options.
const graphFlags = projectFlags + matrixFlags + lockNetFlags + " quiet workspace-package env-name"

// buildFlags 在依赖图选择之上增加编译配置、工具链检查和并发度，供需要生成产物的命令共用。
// buildFlags extends graphFlags with build profile, toolchain verification, and concurrency options
// shared by commands that produce artifacts.
const buildFlags = graphFlags + " profile release verify-toolchain verbose jobs allow-native-tools prebuilt"

// compilerFlags 供编译器自检和版本管理复用。
// 可能获取新工具链的子命令还会单独添加下载与来源选项。
// compilerFlags is reused by compiler self-check and version management subcommands.
// Subcommands that may acquire new toolchains append download and source options separately.
const compilerFlags = "project target cache-dir profile release workspace-package env-name offline frozen quiet verbose verify-toolchain compiler json"

// commands 按帮助页显示顺序登记命令和选项。子命令各自声明 flags，
// 避免把同组其他操作的权限或输入选项一并开放。
// commands registers all commands and their options in help-page display order. Each subcommand declares
// its own flags so permissions or input options of sibling operations are not exposed inadvertently.
var commands = []command{
	{
		name: "init", group: "Projects and dependencies",
		usage:       "init [DIR|SCRIPT] [OPTIONS]",
		description: "Create or initialize a C/C++ project, workspace, or single-file script",
		flags:       "lib c shared header-only workspace portable threads script edition quiet",
		notes:       "Omit the directory to initialize the current directory and keep existing files. Use --script to create a single-file script with inline // /// kaede metadata.",
		examples:    "kaede init hello\nkaede init hello --portable\nkaede init workers --threads\nkaede init --lib\nkaede init math --c --shared\nkaede init --script demo.cpp",
	},
	{
		name: "add", group: "Projects and dependencies",
		usage:       "add <[REGISTRY/]PACKAGE[@CONSTRAINT]>... [OPTIONS]\n      kaede add [PACKAGE[@CONSTRAINT]] --path <DIR> [OPTIONS]\n      kaede add --script <FILE> <[REGISTRY/]PACKAGE[@CONSTRAINT]>... [OPTIONS]",
		description: "Add or update direct dependencies and refresh the lockfile (idempotent by default)",
		flags:       projectFlags + " package public optional features when path dev script offline fetch quiet json env no-sync-env",
		notes:       "Repeating an add updates the dependency's constraints, features, or source. In a workspace subdirectory, Kaede detects the current member package.\nAccepts constraints such as pkg@^1.2, pkg>=1.2, and pkg==1.2.0. Use --script to edit the // /// kaede block at the top of the source file.",
		examples:    "kaede add spdlog\nkaede add zlib --when os=linux\nkaede add curated/fmt curated/zlib --registry-dir ./offline-registry\nkaede add util --path ../util\nkaede add --dev doctest\nkaede add --script demo.cpp fmt@^12.2.0",
	},
	{
		name: "remove", group: "Projects and dependencies",
		usage:       "remove <PACKAGE>... [OPTIONS]\n      kaede remove --script <FILE> <PACKAGE>... [OPTIONS]",
		description: "Remove direct dependencies and update the workspace lockfile",
		flags:       projectFlags + " package dev script offline fetch quiet json env no-sync-env",
		notes:       "In a workspace subdirectory, Kaede detects the current member package. Use --script to remove dependencies from the // /// kaede block at the top of the source file.",
		examples:    "kaede remove fmt zlib\nkaede remove fmt -p app --dev\nkaede remove --script demo.cpp fmt",
	},
	{
		name: "lock", group: "Projects and dependencies",
		usage:       "lock [OPTIONS]",
		description: "Generate, check, or upgrade the shared workspace lockfile kaede.lock",
		flags:       "project cache-dir registry-dir check dry-run locked frozen offline fetch upgrade upgrade-package quiet json env no-sync-env",
		notes:       "--check (or --locked) checks whether the lockfile is current without writing it. --frozen skips refresh checks.\nUse -U/--upgrade to upgrade all dependencies, or repeat -P/--upgrade-package <PACKAGE> to upgrade selected packages.",
		examples:    "kaede lock\nkaede lock --check\nkaede lock --dry-run --offline --json\nkaede lock -P fmt\nkaede lock --upgrade\nkaede lock --locked --fetch",
	},
	{
		name: "fetch", group: "Projects and dependencies", usage: "fetch [OPTIONS]",
		description: "Prepare dependency inputs from the existing lockfile without building or modifying the project",
		flags:       projectFlags + matrixFlags + " locked frozen offline all-targets profile release prebuilt workspace-package env-name quiet json",
		notes:       "By default, verify that the manifest matches the lockfile. --all-targets prepares every target and feature combination in the lockfile. --offline uses local inputs only.",
		examples:    "kaede fetch --locked\nkaede fetch --all-targets --locked\nkaede fetch --offline --registry-dir ../deps.zip",
	},
	{
		name: "sync", group: "Projects and dependencies",
		usage:       "sync [TARGET] [OPTIONS]",
		description: "Sync dependency build artifacts and update the IDE compilation database (compile_commands.json)",
		flags:       buildFlags + " compiler no-ide ide-only json no-sync-env",
		notes:       "By default, prepare dependencies for all applicable targets and sync .kaede/ide/compile_commands.json and debug-maps.json.\nUse --ide-only to refresh only the compilation database, or --no-ide to build only dependencies.",
		examples:    "kaede sync\nkaede sync --locked\nkaede sync --ide-only\nkaede sync 'app/*' --release",
	},
	{
		name: "compile", group: "Build and run",
		usage:       "compile <SOURCE> [-o OBJECT] [OPTIONS]\n       kaede compile --check-only <SOURCE>...",
		description: "Check C/C++ sources or compile a single file to an x86-64 or single-threaded Wasm object",
		flags:       "backend memory-safe check-only compiler target edition output cache-dir offline verbose quiet json",
		notes:       "KCC tries to compile integer functions first. For code outside its supported subset, it uses the project-bound or default toolchain. Development builds without a bundled toolchain look for a local installation.\n--check-only checks multiple files together without invoking the native toolchain. Include the definitions of any called functions.\n--memory-safe requires the KCC checks to pass. Heap allocation and function calls require the native backend. Use --backend builtin to restrict compilation to the built-in backend.\nSupports -c, -o, -std=, -x, -I, -D, -O0 through -O3, -g, -Wall, -Wextra, and -Werror.\nAlso accepts /c, /Fo, /std:, /TC, /TP, /I, /D, /Od, /O1, /O2, /Z7, /W3, /W4, and /WX.\nTo check, build, and link an entire project, use kaede build --memory-safe.",
		examples:    "kaede compile --check-only sequence.c main.cpp --json\nkaede compile kernel.c --memory-safe -o kernel.o\nkaede compile -c kernel.c -o kernel.o --backend builtin\nkaede compile /c /std:c++20 /Fokernel.obj kernel.cpp\nkaede compile app.cpp --compiler auto --json\nkaede compile kernel.c --target wasm32-wasip1 --backend builtin -o kernel.o",
	},
	{
		name: "run", group: "Build and run",
		usage:       "run [TARGET|SCRIPT] [OPTIONS] [-- ARGS...]\n      kaede run <APP.wasm> [OPTIONS] [-- ARGS...]",
		description: "Build and run a project target, or run a C/C++ file or WASI application directly",
		flags:       buildFlags + " compiler kcc memory-safe jit jit-stats with script edition no-ide cmake cmake-define timeout engine wasm-cache max-threads allow-dir allow-write-dir allow-manage-dir allow-env",
		notes:       "The project entry point is selected by project.build-system in kaede.toml. Use --cmake to select native CMake project parsing for this invocation.\nWhen the build cache is warm and no compilation is needed, the program starts quietly. Pass a .cpp or .c source file or --script for single-file script mode. Use -w/--with to add temporary dependencies.\nSingle-file C++ scripts use the native toolchain by default. --jit uses clang-repl and supports header-only dependencies.\nWindows and Linux x86-64 support --jit=kcc and --jit=builtin. --jit=auto first checks the whole script with KCC. --jit=hybrid selects a backend per function.\n--memory-safe requires all functions to pass KCC checking. The built-in JIT does not load external dependencies.",
		examples:    "kaede run\nkaede run app -- --help\nkaede run hello.cpp\nkaede run hello.cpp --jit\nkaede run sum.cpp --jit=auto --jit-stats\nkaede run sum.cpp --jit=kcc --timeout 2s\nkaede run sum.cpp --jit=hybrid\nkaede run sum.cpp --jit=builtin\nkaede run --with fmt hello.cpp -- arg1\nkaede run --env-name portable\nkaede run ./demo.wasm -- arg1",
	},
	{
		name: "repl", group: "Build and run",
		usage:       "repl [--jit=auto|kcc|builtin|hybrid|clang] [--edition STANDARD] [-w PACKAGE...] [OPTIONS]",
		description: "Run C++ interactively and reuse session functions and variables",
		flags:       "jit jit-stats memory-safe timeout with edition cache-dir registry-dir quiet" + lockNetFlags,
		notes:       "Defaults to clang-repl and C++20. Repeat --with to load header-only libraries. Enter %quit to exit.\n--jit=auto selects a backend for each input. --jit=hybrid selects per function. --jit=kcc and --jit=builtin select a fixed backend.\nBuilt-in sessions support %reset. --memory-safe requires each input to pass KCC checking.\nSet KAEDE_CLANG_REPL to the absolute path to clang-repl. Run only code you trust.",
		examples:    "kaede repl\nkaede repl --jit=hybrid --jit-stats\nkaede repl --jit=builtin\nkaede repl --with kaede/optimize --with kaede/autodiff --offline",
	},
	{
		name: "test", group: "Build and run",
		usage:       "test [TARGET] [OPTIONS] [-- ARGS...]",
		description: "Build and run selected test targets and summarize results by target",
		flags:       buildFlags + " compiler kcc memory-safe fail-fast no-run timeout engine wasm-cache max-threads no-ide json allow-dir allow-write-dir allow-manage-dir allow-env",
		notes:       "In a workspace with multiple packages, use 'PACKAGE/*' to select all test targets in a member.",
		examples:    "kaede test\nkaede test app-test --locked\nkaede test --jobs 4 --timeout 30s --json",
	},
	{
		name: "build", group: "Build and run",
		usage:       "build [TARGET] [OPTIONS]",
		description: "Build project targets and optionally create a standalone application distribution",
		flags:       buildFlags + " compiler kcc memory-safe bundle sbom no-ide timings daemon json cmake cmake-define",
		notes:       "Successful builds update .kaede/ide/compile_commands.json. Use --no-ide to disable updates.\nIn a workspace with multiple packages, use 'PACKAGE/*' to select all applicable targets in a member.\nThe project entry point is selected by project.build-system in kaede.toml. Without a manifest, Kaede reads a supported CMakeLists.txt. Use --cmake to select native CMake project parsing for this invocation.",
		examples:    "kaede build\nkaede build app --release --bundle --sbom\nkaede build 'app/*' --locked",
	},
	{
		name: "tree", group: "Build and run",
		usage:       "tree [PACKAGE] [OPTIONS]",
		description: "Show the dependency tree, limit its depth, or trace reverse dependency paths",
		flags:       graphFlags + " depth invert json",
		notes:       "Without a package, show the dependency tree for each root target. With a package, show paths to it, version constraints, and features.\nUse -d/--depth to limit the depth, or --invert to trace reverse dependencies from leaf packages or the specified package.",
		examples:    "kaede tree\nkaede tree --depth 2\nkaede tree --invert\nkaede tree fmt --locked",
	},
	{
		name: "metadata", group: "Build and run",
		usage:       "metadata --format-version <1|2> [OPTIONS]",
		description: "Show workspace, target, dependency, and SDK metadata as versioned JSON",
		flags:       graphFlags + " format-version prebuilt profile release",
		examples:    "kaede metadata --format-version 1 --locked --offline\nkaede metadata --format-version 2 --env-name ci --frozen",
	},
	{
		name: "export", group: "Build and run",
		usage:       "export [TARGET] -o <DIR> [OPTIONS]\n      kaede export --offline-mirror <DIR_OR_ZIP> [OPTIONS]",
		description: "Export a library SDK installation prefix with optional CMake integration and SBOM, or export an offline registry mirror",
		flags:       buildFlags + " compiler output cmake sbom offline-mirror from-cmake cmake-define generator json",
		notes:       "Use -o/--output <DIR> to export an SDK, or --offline-mirror <DIR_OR_ZIP> to export an offline mirror for the current lockfile. The options are mutually exclusive.",
		examples:    "kaede export -o ../sdk\nkaede export lib -o ../sdk --cmake --sbom --locked\nkaede export lib -o ../sdk --from-cmake -DBUILD_TESTING=OFF\nkaede export --offline-mirror ../hello-offline.zip",
	},
	{
		name: "explain", group: "Build and run",
		usage:       "explain <PACKAGE_OR_TARGET> [OPTIONS]",
		description: "Show action cache hits for a package or target and explain why actions were rebuilt",
		flags:       "project cache-dir target profile release env-name json",
		notes:       "Use --target, --profile, or --release to filter local cache diagnostic records.",
		examples:    "kaede explain app\nkaede explain fmt --release",
	},
	{
		name: "clean", group: "Build and run",
		usage:       "clean [OPTIONS]",
		description: "Remove build views, work directories, IDE output, or distributions for the current project",
		flags:       "project dist env env-name quiet",
		notes:       "By default, remove build views, work directories, and IDE data under .kaede/. --dist removes only the application distributions under .kaede/dist/.\nUse kaede cache prune or kaede cache clean to manage the shared global cache.",
		examples:    "kaede clean\nkaede clean --dist",
	},
	{
		name: "package", group: "Registry and cache", usage: "package [-o DIR] [OPTIONS]",
		description: "Package a native manifest and verify it offline in an independent consumer project",
		flags:       "project package output registry-dir registry-name sign-key quiet json",
		examples:    "kaede package -o ../release --registry-dir ../dependencies",
	},
	{
		name: "publish", group: "Registry and cache", usage: "publish --registry-dir DIR [--dry-run] [OPTIONS]",
		description: "Verify a native library and publish it to a static sparse registry",
		flags:       "project package registry-dir registry-name sign-key dry-run quiet json",
		examples:    "kaede publish --dry-run --registry-dir ../site\nkaede publish --registry-dir ../site --sign-key ../publisher.pem",
	},
	{
		name: "search", group: "Registry and cache", usage: "search [QUERY] [OPTIONS]",
		description: "Search the index by package name and target, grouping revisions of each package on one page",
		flags:       "project cache-dir registry-dir registry-name target page limit offline quiet json",
		examples:    "kaede search fmt\nkaede search --target wasm32-wasip1 --limit 10 --page 1\nkaede search --offline --registry-dir ./mirror",
	},
	{
		name: "info", group: "Registry and cache", usage: "info <[REGISTRY/]PACKAGE> [OPTIONS]",
		description: "Show package versions, features, supported conditions, and published ABI artifacts",
		flags:       "project cache-dir registry-dir offline quiet json",
		examples:    "kaede info fmt\nkaede info curated/fmt --json --offline",
	},
	{
		name: "registry", group: "Registry and cache",
		usage:       "registry <list|verify|publish|pack|migrate|yank> [OPTIONS]",
		description: "Query and verify a registry, write a legacy offline mirror, or build a static sparse registry",
		examples:    "kaede registry list fmt\nkaede registry verify --registry-dir ./mirror\nkaede registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror\nkaede registry pack ./recipe --source ./upstream.tar.gz --registry-dir ./site",
		subcommands: []command{
			{
				name: "list", usage: "registry list [[REGISTRY/]PACKAGE] [OPTIONS]",
				description: "Query a local or remote registry for packages, versions, revisions, features, and supported platforms",
				flags:       "project cache-dir registry-dir locked frozen offline fetch quiet json",
				notes:       "Use --registry-dir to query from outside a project. --offline or --frozen uses only local directories and caches.",
				examples:    "kaede registry list\nkaede registry list curated/fmt --registry-dir ./offline-registry.zip",
			},
			{
				name: "yank", usage: "registry yank <PACKAGE@VERSION#REVISION> --registry-dir <DIR> [OPTIONS]",
				description: "Preview yanking or restoring a revision in a local sparse registry, then apply using the preview digest",
				flags:       "registry-dir registry-name sign-key undo apply quiet json",
				notes:       "A normal yank excludes the revision from new resolutions and preserves existing locks and historical objects. A signed registry requires the matching signing key.",
				examples:    "kaede registry yank 'fmt@12.2.0#6' --registry-dir ./site --json\nkaede registry yank 'fmt@12.2.0#6' --registry-dir ./site --apply <SHA256>",
			},
			{
				name: "migrate", usage: "registry migrate [OPTIONS]",
				description: "Preview a registry migration and update member manifests and the lockfile together after confirming the preview digest",
				flags:       "project cache-dir registry-dir from to apply offline quiet json",
				notes:       "Migrates from curated to kaede by default. A preview may populate the cache. Repeat the same arguments when applying the migration.",
				examples:    "kaede registry migrate --offline --json\nkaede registry migrate --offline --apply <SHA256>",
			},
			{
				name: "verify", usage: "registry verify [OPTIONS]",
				description: "Verify all snapshots and objects in a local registry directory or offline ZIP using a fresh temporary cache",
				flags:       "registry-dir quiet json",
				notes:       "Specify the registry path with --registry-dir or KAEDE_REGISTRY_DIR.",
				examples:    "kaede registry verify --registry-dir ./mirror",
			},
			{
				name: "publish", usage: "registry publish <REGISTRY> --recipe <DIR> --source <PATH> [OPTIONS]",
				description: "Write a recipe and source to a legacy offline mirror",
				flags:       "registry-dir recipe source quiet json",
				notes:       "For use with legacy offline mirrors. Updates the current index after verifying sources and recipes, and retains historical snapshots. Use registry pack to create a static sparse registry.",
				examples:    "kaede registry publish local --recipe ./recipe --source ./source --registry-dir ./mirror",
			},
			{
				name: "pack", usage: "registry pack <RECIPE_DIR> [OPTIONS]",
				description: "Verify recipes, sources, or prebuilt artifacts and generate a static sparse registry with optional Ed25519 signing",
				flags:       "source registry-dir registry-name artifacts-dir sign-key quiet json",
				notes:       "Use --registry-dir or KAEDE_REGISTRY_DIR to set the output directory. Use --sign-key <PEM> to sign it.",
				examples:    "kaede registry pack ./recipe --source ./upstream.tar.gz --registry-dir ./site\nkaede registry pack ./recipe --artifacts-dir ./artifacts --registry-dir ./site --sign-key ./key.pem",
			},
		},
	},
	{
		name: "cache", group: "Registry and cache",
		usage:       "cache <dir|variants|prune|clean> [OPTIONS]",
		description: "Inspect, prune, or empty the global local cache",
		examples:    "kaede cache dir\nkaede cache prune --dry-run --max-age 30d\nkaede cache clean --dry-run",
		subcommands: []command{
			{
				name: "dir", usage: "cache dir [--cache-dir <DIR>]",
				description: "Print the active global cache directory",
				flags:       "cache-dir",
				examples:    "kaede cache dir",
			},
			{
				name: "variants", usage: "cache variants [OPTIONS]",
				description: "List component variants by build identity. Use --verify to check referenced objects",
				flags:       "cache-dir verify json",
				examples:    "kaede cache variants --verify --json",
			},
			{
				name: "prune", usage: "cache prune [OPTIONS]",
				description: "Prune expired action cache entries, registry objects, and old toolchains according to the retention period",
				flags:       "project cache-dir dry-run max-age quiet",
				notes:       "Pruning is skipped while another Kaede process is active, so running builds can finish.",
				examples:    "kaede cache prune --dry-run --max-age 30d\nkaede cache prune --max-age 7d",
			},
			{
				name: "clean", usage: "cache clean [OPTIONS]",
				description: "Empty the specified or default local cache directory",
				flags:       "cache-dir dry-run quiet",
				notes:       "The cache root is retained. Returns WORKSPACE_BUSY when an active command is using the cache.",
				examples:    "kaede cache clean --dry-run --cache-dir ./kaede-cache\nkaede cache clean --cache-dir ./kaede-cache",
			},
		},
	},
	{
		name: "venv", group: "Virtual environments", usage: "venv [PATH] [OPTIONS]",
		description: "Create or refresh a project, named, or standalone C/C++ environment",
		flags:       buildFlags + " name no-dev include-self layout isolation prompt clear json",
		examples:    "kaede venv\nkaede venv --name ci\nkaede venv --layout isolated\nkaede venv ./lab",
	},
	{
		name: "env", group: "Virtual environments", usage: "env <use|info|list|check|repair|hook> [OPTIONS]",
		description: "Inspect, repair, or activate environments",
		examples:    "kaede env info\nkaede env list\nkaede env repair --verify",
		subcommands: []command{
			{name: "use", usage: "env use <NAME> [OPTIONS]", description: "Set the workspace default environment for local interactive shells", flags: "project json"},
			{name: "info", usage: "env info [OPTIONS]", description: "Show environment, dependency, and toolchain status", flags: "env env-name project json"},
			{name: "list", usage: "env list [OPTIONS]", description: "List environments registered in the cache", flags: "cache-dir json"},
			{name: "check", usage: "env check [OPTIONS]", description: "Verify locks, dependencies, environments, and toolchains offline without building or updating the environment", flags: "env env-name project cache-dir registry-dir offline allow-native-tools quiet json"},
			{name: "repair", usage: "env repair [OPTIONS]", description: "Rebuild an environment from its saved configuration", flags: "env env-name project cache-dir registry-dir offline verify upgrade-toolchain quiet json"},
			{name: "hook", usage: "env hook <bash|zsh|fish|powershell|cmd> [OPTIONS]", description: "Print the activation script for the current shell", flags: "env env-name project"},
		},
	},
	{
		name: "shell", group: "Virtual environments", usage: "shell [--env DIR | --env-name NAME]",
		description: "Start a child shell in a virtual environment", flags: "env env-name project",
		examples: "kaede shell\nkaede shell --env ./lab",
	},
	{
		name: "exec", group: "Virtual environments", usage: "exec [--env DIR | --env-name NAME | --with PKG...] -- <COMMAND> [ARGS ...]",
		description: "Run a command in an existing environment or with temporary dependencies",
		flags:       buildFlags + " env with no-dev layout isolation",
		examples:    "kaede exec -- cmake -S . -B build -G Ninja\nkaede exec --with curated/fmt -- pkg-config --libs fmt",
	},
	{
		name: "compiler", group: "Tools", usage: "compiler <list|bind|info|unbind|configure|check|prepare|repair|pin|unpin> [OPTIONS]",
		description: "Find and bind local C/C++ compilers, verify toolchains, and configure projects",
		examples:    "kaede compiler list\nkaede compiler bind\nkaede compiler configure\nkaede compiler unbind",
		subcommands: []command{
			{name: "list", usage: "compiler list [OPTIONS]", description: "List local C/C++ compiler combinations without running them", flags: "project target json"},
			{name: "info", usage: "compiler info [OPTIONS]", description: "Show the current project's compiler binding, version, path, and installation status without installing or running a compiler", flags: "project target cache-dir env-name json"},
			{name: "check", usage: "compiler check [OPTIONS]", description: "Rerun C and C++ compilation, archiving, and linking checks", flags: compilerFlags},
			{name: "prepare", usage: "compiler prepare [OPTIONS]", description: "Install and verify the toolchain and warm up compilation and linking checks for the current configuration", flags: compilerFlags + " fetch source"},
			{name: "repair", usage: "compiler repair [OPTIONS]", description: "Restore the managed toolchain from a verified release and rerun its checks. Local installations are checked without being modified", flags: compilerFlags + " fetch source"},
			{name: "pin", usage: "compiler pin [OPTIONS]", description: "Verify the toolchain and record its version and digest for the current host and target in kaede-toolchain.toml", flags: compilerFlags,
				notes: "Records version constraints. It does not install software on other machines or change the local binding. Rerun to update the current combination."},
			{name: "unpin", usage: "compiler unpin [OPTIONS]", description: "Remove toolchain version constraints for the current host and target and keep the local binding", flags: "project target env-name quiet json"},
			{name: "bind", usage: "compiler bind [auto|KIND|NUMBER|ABSOLUTE_COMPILER_PATH] [OPTIONS]", description: "Find and test a compiler and save the binding locally for the current project if the test passes", flags: "project target cache-dir quiet json",
				notes: "By default, compatible combinations are tried in discovery order. Use compiler list to see their numbers. Supported kinds include gcc, clang, clang-msvc, and msvc.\nBindings are stored in the current user's configuration directory. Select only trusted local installations.", examples: "kaede compiler bind\nkaede compiler bind gcc\nkaede compiler bind msvc"},
			{name: "unbind", usage: "compiler unbind [OPTIONS]", description: "Remove the local compiler binding for the current project and restore default selection", flags: "project json"},
			{
				name: "configure", usage: "compiler configure [OPTIONS]",
				description: "Verify C/C++ compilation and linking and automatically configure a Kaede project, CMake project, or standalone environment",
				flags:       buildFlags + " compiler mode generator cmake-define json",
				notes: "The project entry point is selected by project.build-system in kaede.toml. Without a manifest, Kaede reads a supported CMakeLists.txt or creates a standalone environment in other directories.\n" +
					"Use --mode to override the mode for this invocation. --mode cmake-external can invoke an installed CMake. Offline or frozen invocations only generate the toolchain environment.",
				examples: "kaede compiler configure\nkaede compiler configure --release --json\nkaede compiler configure --mode kaede",
			},
		},
	},
	{
		name: "daemon", group: "Tools", usage: "daemon <start|status|stop|serve> [OPTIONS]",
		description: "Manage the local build daemon for the current user",
		notes:       "Daemons are isolated by version series and local cache directory. Only kaede build --daemon uses the daemon. Restart it after changing the compiler environment or release files.",
		examples:    "kaede daemon start\nkaede build --daemon --timings\nkaede daemon status\nkaede daemon stop",
		subcommands: []command{
			{name: "start", usage: "daemon start [OPTIONS]", description: "Start the local daemon in the background", flags: "cache-dir json"},
			{name: "status", usage: "daemon status [OPTIONS]", description: "Show process status and preprocessor cache reuse", flags: "cache-dir json"},
			{name: "stop", usage: "daemon stop [OPTIONS]", description: "Stop accepting requests and exit after accepted builds finish", flags: "cache-dir json"},
			{name: "serve", usage: "daemon serve [OPTIONS]", description: "Run the local daemon in the foreground", flags: "cache-dir"},
		},
	},
	{
		name: "version", group: "Tools",
		usage:       "version [OPTIONS]",
		description: "Show the Kaede version and host target triple",
		flags:       "json",
		examples:    "kaede version\nkaede --version",
	},
	{
		name: "help", group: "Tools",
		usage:       "help [COMMAND [SUBCOMMAND]]",
		description: "Show global help or detailed help for a command",
		examples:    "kaede help\nkaede help run\nkaede help cache prune",
	},
	{
		name: "generate-shell-completion", group: "Tools",
		usage:       "generate-shell-completion <powershell|bash|zsh|fish>",
		description: "Generate a completion script for the specified shell",
		examples:    "kaede generate-shell-completion powershell | Out-String | Invoke-Expression\nkaede generate-shell-completion bash > ~/.local/share/bash-completion/completions/kaede",
	},
}

// options 保存一条命令的解析结果及执行期间选定的资源。values 保留原始选项值，
// 重复项与需要校验的数值另存为专用字段。
// positional 属于 kaede，forward 原样传给子进程。
// options stores the parsed result of a single command and resources selected during execution.
// values keeps raw option values, while repeatable items and validated numeric values live in dedicated fields.
// positional belongs to kaede, and forward is passed verbatim to the child process.
type options struct {
	repairSnapshot   bool                  // repair 子命令下允许重建本机工具链快照。Allows rebuilding the local toolchain snapshot under the repair subcommand.
	probeProfile     *model.Profile        // 命令入口预计算的编译器自检配置，避免各阶段重复加载清单。Precomputed compiler self-check profile at command entry to avoid reloading manifests across phases.
	compilerRoot     string                // 单文件脚本所在目录，用于查找编译器绑定。Directory of a single-file script, used to locate compiler bindings.
	checkedCompiler  *toolchain.Tools      // 借用已打开的工具链，生命周期由打开它的命令管理。Borrowed handle to an already opened toolchain whose lifecycle is managed by the opening command.
	compilerProbed   bool                  // 本次调用已通过所选 C 与 C++ 驱动的自检。Whether this invocation has already passed probing of the selected C and C++ drivers.
	grants           wasirun.Grants        // 运行 WASI 程序时的只读、读写、管理目录及环境变量授权。Read, write, manage directory and environment variable grants for running WASI programs.
	selection        *environmentSelection // 当前命令解析出的活动虚拟环境选择结果。Resolved active virtual environment selection for the current command.
	values           map[string]string     // 各选项最后一次（或规范化后的）原始值，无值开关存为 "true"。Last (or normalized) raw value of each option; boolean flags are stored as "true".
	features         []string              // --features 解析并去重后的特性列表。Parsed and deduplicated feature list from --features.
	conditions       map[string]string     // --condition 指定的依赖解析矩阵条件。Dependency resolution matrix conditions specified by --condition.
	when             map[string]string     // --when 写入依赖声明的条件限制。Condition constraints written into dependency declarations by --when.
	with             []string              // --with 指定的临时依赖（脚本运行或 exec）。Ephemeral dependencies specified by --with (for script run or exec).
	upgradePackages  []string              // -P/--upgrade-package 指定的定向升级包名列表（已去重）。Deduplicated package names targeted for upgrade via -P/--upgrade-package.
	positional       []string              // kaede 自身消费的位置参数。Positional arguments consumed by kaede itself.
	forward          []string              // -- 之后原样透传给子进程的参数。Arguments after -- forwarded verbatim to the child process.
	jobs             int                   // --jobs 并行任务数，0 表示使用默认策略。Parallel job count from --jobs; 0 uses the default policy.
	depth            int                   // --depth 树展开深度，仅在 hasDepth 为 true 时生效。Tree expansion depth from --depth; effective only when hasDepth is true.
	hasDepth         bool                  // 区分显式 --depth 0 与未指定深度。Distinguishes explicit --depth 0 from an omitted depth flag.
	timeout          time.Duration         // --timeout 子进程或测试运行超时，0 表示不限。Subprocess or test execution timeout from --timeout; 0 means unlimited.
	maxThreads       int                   // --max-threads WASI 最大并发线程数（含主线程）。Maximum concurrent WASI threads (including main thread) from --max-threads.
	help             bool                  // 收到 -h 或 --help。Whether -h or --help was provided.
	helpLong         bool                  // 收到 --help 时输出完整说明和示例。When --help is provided, prints full notes and examples.
	structured       bool                  // 来自全局 --diagnostic-format json，控制错误诊断格式。From global --diagnostic-format json; controls structured error diagnostic output.
	color            string                // 终端颜色模式：auto、always 或 never。Terminal color mode: auto, always, or never.
	releaseScript    func() error          // 单文件脚本模式持有的资源释放回调。Cleanup callback for resources held in single-file script mode.
	cmakeDefinitions map[string]string     // -D 传入的 CMake 变量键值表。CMake variable key-value pairs passed via -D.
	cmakeGraphs      []model.Graph         // 原生 CMake 工程加载后的公共构建图。Common build graphs loaded from a native CMake project.
}

// Invocation 将全局诊断格式、结果格式和色彩设置与子命令参数分开。JSON 控制错误输出，
// ResultJSON 表示请求结构化结果。
// Invocation separates global diagnostic format, result format, and color settings from subcommand arguments.
// JSON controls error diagnostic output, while ResultJSON indicates a request for structured command results.
type Invocation struct {
	Args       []string // 剥离全局诊断与颜色选项后的命令行参数（保留 -- 及其后内容）。CLI arguments with global diagnostic and color flags stripped (preserving -- and everything after it).
	JSON       bool     // 是否通过 --diagnostic-format json 要求以 JSON 输出错误诊断。Whether --diagnostic-format json requests JSON error diagnostics.
	ResultJSON bool     // 参数中是否包含 --json，指示命令请求结构化结果输出。Whether --json appears in arguments, indicating a request for structured result output.
	Color      string   // 生效的颜色模式：auto、always 或 never；任一 JSON 输出启用时强制为 never。Effective color mode (auto, always, or never); forced to never when any JSON output is enabled.
	Executable string   // 当前 kaede 可执行文件路径，供守护进程或隔离验证子进程复用。Path to the current kaede executable, reused by the daemon or isolated verification subprocesses.
}

// ParseInvocation 提取全局参数，保留命令及其余参数的相对顺序。即便遇到用法错误，
// 也返回已识别的输出设置供入口报告错误。
// ParseInvocation extracts global options while preserving the relative order of the command and remaining arguments.
// Even when a usage error is encountered, recognized output settings are still returned so the entrypoint can report the error.
func ParseInvocation(args []string) (Invocation, error) {
	inv := Invocation{Args: make([]string, 0, len(args)), Color: "auto"}
	var problem error
	seenDiag := false
	seenColor := false
	jsonResult := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			// 终止符后的 --color 或 --json 等选项属于子程序，连同分隔符一起留给命令解析器。
			// Flags like --color or --json after the terminator belong to the child program; keep them and -- for the command parser.
			inv.Args = append(inv.Args, args[i:]...)
			break
		}
		key, value, assigned := strings.Cut(a, "=")
		switch key {
		case "--diagnostic-format":
			// 仅在分离参数恰好为 "json" 时消费下一个词，避免把紧随的子命令或标志误吞为值。
			// Consume the next token only when it is literally "json", preventing subsequent subcommands or flags from being swallowed as the value.
			if !assigned && i+1 < len(args) && args[i+1] == "json" {
				i++
				value = args[i]
			}
			if value != "json" {
				problem = usageError("--diagnostic-format requires the value json")
			} else {
				inv.JSON = true
			}
			if seenDiag {
				problem = usageError("duplicate --diagnostic-format option")
			}
			seenDiag = true
		case "--color":
			// 分离式取值若缺失或形如选项，则记录错误但继续扫描，确保后续全局设置仍可用于错误渲染。
			// If a separate value is missing or looks like a flag, record the error and continue scanning so later global settings still apply to error rendering.
			if !assigned {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
					problem = usageError("--color requires auto, always, or never")
					seenColor = true
					continue
				}
				i++
				value = args[i]
			}
			switch value {
			case "auto", "always", "never":
				inv.Color = value
			default:
				problem = usageError("--color accepts auto, always, or never, got %q", value)
			}
			if seenColor {
				problem = usageError("duplicate --color option")
			}
			seenColor = true
		default:
			// 仅精确匹配 --json；命令级是否允许该选项仍交由 parse 校验。
			// Match --json exactly; whether the specific command allows it is still validated by parse.
			jsonResult = jsonResult || a == "--json"
			inv.Args = append(inv.Args, a)
		}
	}
	// 结果格式仍由具体命令验证。任一输出通道要求 JSON 时，强制关闭终端颜色控制序列。
	// Result format is still validated per command. Force terminal color escape sequences off whenever any output channel requests JSON.
	inv.ResultJSON = jsonResult
	if inv.JSON || jsonResult {
		inv.Color = "never"
	}
	return inv, problem
}

// shortOptionKey 只在当前命令可用的选项中查找短名称，其他命令占用同一字母时不会互相干扰。
// shortOptionKey searches for a short flag only among options allowed by the current command,
// so different commands can reuse the same short letter without interfering.
func shortOptionKey(cmd command, short byte) string {
	for key := range strings.FieldsSeq(cmd.flags) {
		if optionSpecs[key].short == short {
			return key
		}
	}
	return ""
}

// shortOption 将短选项及其紧邻的值规范化为长选项。无值开关后若仍有字符则保留原文，
// 交给解析器报告错误。
// shortOption normalizes a short option and any attached value into its long option form.
// If a boolean flag has trailing characters, the raw argument is preserved so the parser reports an error.
func shortOption(cmd command, arg string) string {
	if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
		return arg
	}
	key := shortOptionKey(cmd, arg[1])
	if key == "" {
		return arg
	}
	if len(arg) > 2 {
		// 无值开关不接受粘连字符（如 -qv 组合短选项不受支持），保留原文交由上层报错。
		// Boolean flags do not accept attached characters (clustered short flags like -qv are unsupported); keep the raw text for upstream error reporting.
		if optionSpecs[key].value == "" {
			return arg
		}
		// 兼容 -pfoo 与 -p=foo 两种紧邻赋值写法，统一规范化为 --key=value。
		// Support both -pfoo and -p=foo attached value syntaxes, normalizing both to --key=value.
		return "--" + key + "=" + strings.TrimPrefix(arg[2:], "=")
	}
	return "--" + key
}

// usageError 给参数错误添加统一的 USAGE 诊断码，供进程入口映射退出状态。
// usageError prefixes argument errors with the standard USAGE diagnostic code so the process entrypoint can map the exit status.
func usageError(format string, args ...any) error {
	return fmt.Errorf("USAGE: "+format, args...)
}

// repeatableOption 列出允许出现多次的选项。后续解析按各自规则累积列表、授权或键值对。
// repeatableOption reports whether an option may appear multiple times; parsing accumulates lists, grants, or key-value maps per option rules.
func repeatableOption(key string) bool {
	return key == "allow-env" || key == "allow-dir" || key == "allow-write-dir" || key == "allow-manage-dir" || key == "condition" || key == "when" || key == "with" || key == "upgrade-package" || key == "cmake-define"
}

// parse 对照当前命令的选项表解析参数。先逐个检查类型和重复项，
// 再处理别名、跨选项冲突和矩阵条件。
// parse parses arguments against the current command's allowed flags table.
// It first validates types and duplicates per flag, then resolves aliases, cross-option conflicts, and matrix conditions.
func parse(cmd command, args []string) (options, error) {
	o := options{values: make(map[string]string), color: "auto"}
	allowed := strings.Fields(cmd.flags)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if cmd.name != "run" && cmd.name != "test" && cmd.name != "exec" {
				return o, usageError("%s does not accept program arguments", cmd.name)
			}
			// 子程序参数不再展开短选项或检查取值，原样保留其顺序和内容。
			// Child program arguments are neither short-option expanded nor value-checked; preserve order and contents verbatim.
			o.forward = args[i+1:]
			break
		}
		if a == "--help" {
			// --help 启用完整帮助（含 notes 和示例），-h 仅输出精简帮助。
			// --help enables full help output (with notes and examples); -h outputs compact help only.
			o.help = true
			o.helpLong = true
			continue
		}
		if a == "-h" {
			o.help = true
			continue
		}
		// 单个 "-" 视为普通位置参数，不作为选项解析。
		// A lone "-" is treated as an ordinary positional argument rather than an option.
		if !strings.HasPrefix(a, "-") || a == "-" {
			o.positional = append(o.positional, a)
			continue
		}
		a = shortOption(cmd, a)
		if !strings.HasPrefix(a, "--") {
			return o, withHint(usageError("unknown option %s", a), fmt.Sprintf("run `kaede %s --help` to see available options", cmd.name))
		}
		k, v, assigned := strings.Cut(a[2:], "=")
		if !slices.Contains(allowed, k) {
			// add/remove 常被误传 --locked/--frozen，单独给出指向 lock --locked --fetch 的提示。
			// add/remove often receive --locked/--frozen by mistake; provide a tailored hint pointing to lock --locked --fetch.
			if (k == "frozen" || k == "locked") && (cmd.name == "add" || cmd.name == "remove") {
				return o, withHint(
					usageError("%s does not support --%s", cmd.name, k),
					"editing dependencies requires updating the lockfile. To fetch missing objects for the existing lockfile, run `kaede lock --locked --fetch`",
				)
			}
			return o, withHint(usageError("%s does not support --%s", cmd.name, k), suggestFlag(cmd.name, k, allowed))
		}
		if _, exists := o.values[k]; exists && !repeatableOption(k) {
			return o, usageError("duplicate --%s option", k)
		}
		takesValue := optionTakesValue(cmd, k)
		// 后端只允许用等号指定，保留 --jit 文件.cpp 原有的位置参数语义。
		// An optional backend must use '=' so bare --jit never consumes the script path.
		if k == "jit" && assigned {
			if !builtinjit.Mode(v).Valid() && v != "clang" {
				return o, usageError("--jit accepts auto, kcc, builtin, hybrid, or clang after an equals sign. --jit by itself uses clang-repl")
			}
		} else if !takesValue {
			if assigned {
				return o, usageError("--%s is a flag and does not take a value", k)
			}
			v = "true"
		} else {
			// 分离式取值不能吞掉后续选项。需要传入以连字符开头的值时可以使用等号赋值形式。
			// Separate values must not consume a subsequent flag; use --key=value when passing values that start with a hyphen.
			if !assigned {
				i++
				if i == len(args) || strings.HasPrefix(args[i], "-") {
					return o, usageError("--%s requires an argument", k)
				}
				v = args[i]
			}
			if v == "" {
				return o, usageError("--%s requires a non-empty argument", k)
			}
		}
		switch k {
		case "engine":
			if !wasirun.Engine(v).Valid() {
				return o, usageError("--engine accepts only auto, interpreter, compiler, or hybrid")
			}
		case "max-threads":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > wasirun.MaxThreads {
				return o, usageError("--max-threads must be an integer from 1 to %d, including the main thread", wasirun.MaxThreads)
			}
			o.maxThreads = n
		case "timeout":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return o, usageError("--timeout requires a positive duration, such as 30s or 5m")
			}
			o.timeout = d
		case "workspace-package", "registry-name":
			if !model.ValidName(v) {
				return o, usageError("--%s requires a valid package name", k)
			}
		case "upgrade-package":
			if !model.ValidName(v) {
				return o, usageError("--%s requires a valid package name", k)
			}
			if !slices.Contains(o.upgradePackages, v) {
				o.upgradePackages = append(o.upgradePackages, v)
			}
		case "allow-dir":
			o.grants.Read = append(o.grants.Read, v)
		case "allow-write-dir":
			o.grants.Write = append(o.grants.Write, v)
		case "allow-manage-dir":
			o.grants.Manage = append(o.grants.Manage, v)
		case "allow-env":
			o.grants.Env = append(o.grants.Env, v)
		case "with":
			if strings.TrimSpace(v) == "" {
				return o, usageError("--with requires a non-empty dependency specification")
			}
			o.with = append(o.with, v)
		case "depth":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return o, usageError("--depth requires a non-negative integer, got %q", v)
			}
			// 显式深度零表示只展示根层，必须和未设置深度时的默认遍历区分开。
			// An explicit depth of 0 shows only the root level and must be distinguished from omitted depth (full traversal).
			o.depth = n
			o.hasDepth = true
		case "jobs":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return o, usageError("--jobs requires a positive integer, got %q", v)
			}
			o.jobs = n
		case "layout":
			if v != "flat" && v != "isolated" {
				return o, usageError("--layout accepts only flat or isolated")
			}
		case "isolation":
			if v != "strict" && v != "inherit" {
				return o, usageError("--isolation accepts only strict or inherit")
			}
		case "features":
			for _, item := range strings.Split(v, ",") {
				f := strings.TrimSpace(item)
				if !model.ValidName(f) || slices.Contains(o.features, f) {
					return o, usageError("invalid or duplicate feature name %q", f)
				}
				o.features = append(o.features, f)
			}
		case "condition", "when":
			key, value, ok := strings.Cut(v, "=")
			if !ok || key == "" || value == "" {
				return o, usageError("--%s requires a KEY=VALUE condition supported by the manifest, got %q", k, v)
			}
			// --condition 选择本次解析的矩阵组合，--when 写入依赖声明。两者分别检查键的唯一性。
			// --condition selects the matrix combination for this resolution, while --when writes into dependency declarations; check key uniqueness separately.
			conditions := &o.conditions
			if k == "when" {
				conditions = &o.when
			}
			if *conditions == nil {
				*conditions = make(map[string]string)
			}
			if _, exists := (*conditions)[key]; exists {
				return o, usageError("duplicate condition %q", key)
			}
			(*conditions)[key] = value
		case "cmake-define":
			// 允许空值（如 -DFOO=），用于显式清空或定义空字符串 CMake 变量。
			// Empty values (such as -DFOO=) are allowed to explicitly clear or define empty-string CMake variables.
			key, value, ok := strings.Cut(v, "=")
			if !ok || key == "" {
				return o, usageError("-D requires a CMake variable assignment KEY=VALUE")
			}
			if o.cmakeDefinitions == nil {
				o.cmakeDefinitions = make(map[string]string)
			}
			o.cmakeDefinitions[key] = value
		}
		if k == "prebuilt" && v != "auto" && v != "only" && v != "never" {
			return o, usageError("--prebuilt requires auto, only, or never")
		}
		o.values[k] = v
	}
	// 请求帮助时仍检查单个选项的语法，跳过只有实际执行才需要的组合约束。
	// When help is requested, individual option syntax is still validated, while cross-option execution constraints are skipped.
	if o.help {
		return o, nil
	}
	// --name 是 --env-name 的别名（供 venv 使用），统一归一到 env-name 便于后续逻辑判断。
	// --name is an alias for --env-name (used by venv); normalize it to env-name for downstream checks.
	if alias := o.values["name"]; alias != "" {
		if o.values["env-name"] != "" {
			return o, usageError("choose either --name or --env-name")
		}
		o.values["env-name"] = alias
	}
	if name := o.values["env-name"]; name != "" {
		if !model.ValidEnvironmentName(name) {
			return o, usageError("invalid environment name %q", name)
		}
		// clean 的 --env 是清理范围开关，其他命令的 --env 则显式指定路径，
		// 两者与命名环境的兼容规则不同。
		// On clean, --env is a scope switch, whereas on other commands --env specifies an explicit path;
		// they follow different compatibility rules with named environments.
		if o.values["env"] != "" && cmd.name != "clean" || cmd.name == "clean" && o.values["env"] == "" ||
			len(o.with) != 0 || o.values["script"] != "" || o.values["all-targets"] != "" || o.values["from-cmake"] != "" ||
			cmd.name == "venv" && len(o.positional) != 0 || cmd.name == "run" && len(o.positional) > 0 && isScriptPath(o.positional[0]) {
			return o, usageError("--env-name selects a workspace environment by name. To remove one, use clean --env --env-name <NAME>")
		}
	}
	// 除 clean 外，显式 --env 目录不能与 --dist、--project 或临时依赖 --with 混用。
	// Except for clean, an explicit --env directory cannot be combined with --dist, --project, or ephemeral --with dependencies.
	if o.values["env"] != "" && (o.values["dist"] != "" || o.values["project"] != "" && cmd.name != "clean" || len(o.with) != 0) {
		return o, usageError("--env cannot be combined with other environment or directory selectors for this command")
	}
	if cmd.name == "exec" && len(o.with) != 0 && o.values["workspace-package"] != "" {
		return o, usageError("exec --with creates a standalone temporary environment, so --workspace-package cannot select a workspace member")
	}
	if o.values["jit-stats"] != "" && !inProcessJIT(o) {
		return o, usageError("--jit-stats requires --jit=auto, --jit=kcc, --jit=builtin, or --jit=hybrid")
	}
	if o.values["memory-safe"] != "" && (o.values["jit"] != "" || cmd.name == "repl") &&
		(!inProcessJIT(o) || o.values["jit"] == "builtin") {
		return o, usageError("JIT --memory-safe requires --jit=kcc, --jit=auto, or --jit=hybrid")
	}
	if o.values["kcc"] != "" && o.values["jit"] != "" {
		return o, usageError("--kcc and --jit cannot be used together")
	}
	if o.values["quiet"] != "" && o.values["verbose"] != "" {
		return o, usageError("choose either --quiet or --verbose")
	}
	if o.values["locked"] != "" && o.values["frozen"] != "" {
		return o, usageError("--locked and --frozen cannot be used together")
	}
	if o.values["offline"] != "" && o.values["fetch"] != "" {
		return o, usageError("--offline and --fetch cannot be used together")
	}
	if o.values["no-ide"] != "" && o.values["ide-only"] != "" {
		return o, usageError("--no-ide and --ide-only cannot be used together")
	}
	if o.values["engine"] == string(wasirun.Hybrid) && o.values["wasm-cache"] != "" {
		return o, usageError("--engine hybrid does not support --wasm-cache")
	}
	if o.values["no-run"] != "" && (o.vmOptions() || o.values["fail-fast"] != "" || len(o.forward) > 0) {
		return o, usageError("--no-run only builds test targets and cannot be combined with test arguments, resource limits, or --fail-fast")
	}
	// --release 统一映射为 --profile release，避免下游同时检查两个键。
	// Normalize --release to --profile release so downstream code only needs to inspect one key.
	if o.values["release"] != "" {
		if o.values["profile"] != "" {
			return o, usageError("choose either --release or --profile")
		}
		o.values["profile"] = "release"
	}
	if err := model.ValidateMatrixConditions(o.conditions); err != nil {
		return o, usageError("invalid matrix condition: %v", err)
	}
	if o.values["frozen"] != "" && o.values["fetch"] != "" {
		return o, usageError("--frozen and --fetch cannot be used together. Use --locked --fetch to fetch missing objects for the existing lockfile")
	}
	return o, nil
}

// lookup 从顶层命令表精确匹配名称，拼写建议由调用方在失败时生成。
// lookup performs an exact match against the top-level commands table; spelling suggestions are generated by the caller on failure.
func lookup(name string) (command, bool) {
	for _, cmd := range commands {
		if cmd.name == name {
			return cmd, true
		}
	}
	return command{}, false
}

// lookupSubcommand 将名称解析限制在指定父命令下，返回该子命令自己的参数表和帮助内容。
// lookupSubcommand restricts name resolution to the specified parent command and returns the subcommand's own flags and help metadata.
func lookupSubcommand(parent command, name string) (command, bool) {
	for _, sub := range parent.subcommands {
		if sub.name == name {
			return sub, true
		}
	}
	return command{}, false
}
