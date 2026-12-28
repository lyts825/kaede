// engine.go 实现 WASI 执行引擎选择、启发式编译决策、编译并行度规划与本机编译回退逻辑。
// engine.go implements WASI execution engine selection, compilation heuristics, compile worker planning, and native compiler fallback logic.

package wasirun

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"golang.org/x/sys/cpu"
)

// Engine 表示宿主执行偏好，不参与构建或锁文件的键计算。
// Engine represents the host execution preference and does not participate in build or lockfile key computation.
type Engine string

// 自动模式按模块和运行条件选择执行方式。解释与编译模式表达调用方的偏好，
// 共享内存模块还受引擎能力约束。
// Auto mode selects an execution strategy based on module shape and runtime conditions. Interpreter and Compiler express caller preference,
// while shared-memory modules remain subject to engine capability constraints.
const (
	Auto        Engine = "auto"        // 自动在解释与编译之间择优。Automatically chooses between interpreter and compiler.
	Interpreter Engine = "interpreter" // 强制使用解释器执行。Forces interpreter execution.
	Hybrid      Engine = "hybrid"      // 解释执行并即时编译热点数值循环。Interpret with native hot loops.
	Compiler    Engine = "compiler"    // 强制使用本机编译引擎执行。Forces native compiler execution.
)

// Valid 只接受显式列出的引擎名。选项未填写的情形由运行入口单独处理。
// Valid accepts only the explicitly listed engine names. Empty options are handled separately at the runtime entry point.
func (e Engine) Valid() bool {
	return e == Auto || e == Interpreter || e == Compiler || e == Hybrid
}

// executionPlan 将宿主编译并行度与应用线程配额分开。
// 并发测试可进一步限制每个程序的编译任务数。
// executionPlan separates host compilation parallelism from the application's thread quota.
// Concurrent tests can further cap compilation workers per program.
type executionPlan struct {
	cacheDir string
	history  *engineHistory
	engine   Engine // 最终选定的执行引擎（Interpreter 或 Compiler）。Selected execution engine (Interpreter or Compiler).
	workers  int    // 编译并行工作线程数；解释模式下为 0。Number of parallel compilation workers; 0 in interpreter mode.
}

// planExecution 结合用户偏好、模块形态和剩余时间选择引擎，
// 再按可用 CPU 和代码量估算编译并行度。
// planExecution picks an engine from caller preference, module shape, and remaining time,
// then estimates compilation parallelism from available CPUs and code size.
func (p *program) planExecution(ctx context.Context, opt Options, a *access) executionPlan {
	if opt.Engine == Hybrid && p.manifest.Threads == nil {
		return executionPlan{engine: Hybrid}
	}
	// 共享内存指令依赖编译引擎，即使应用只允许使用一个线程也一样。
	// Shared-memory instructions require the compiler engine, even when the application is limited to a single thread.
	if p.manifest.Threads == nil && opt.Engine != Compiler &&
		(opt.Engine == Interpreter || !p.worthCompiling(ctx, opt.Args, a)) {
		return executionPlan{engine: Interpreter}
	}
	cores := runtime.GOMAXPROCS(0)
	if opt.CompilerWorkers > 0 {
		cores = min(cores, opt.CompilerWorkers)
	}
	// 每个工作线程都要创建编译器。小命令按代码量减少启动开销，
	// 大型 libc++ 模块则限制同时驻留的编译器数量（上限 6，每 24 KiB 代码分配 1 个，至少 1 个）。
	// Each worker allocates its own compiler instance. Small commands scale down to reduce startup overhead,
	// while large libc++ modules cap resident compilers (max 6, 1 per 24 KiB of code, minimum 1).
	const bytesPerWorker = 24 << 10
	workers := min(cores, 6, p.shape.functions, (p.shape.codeBytes+bytesPerWorker-1)/bytesPerWorker)
	return executionPlan{engine: Compiler, workers: max(workers, 1)}
}

// worthCompiling 估计一次运行能否抵消编译开销。时间不足或代码过大时优先解释执行，
// 读取已授权文件时还会参考输入规模。单线程应用可以显式选择引擎。
// worthCompiling estimates whether a single run will amortize compilation overhead. It prefers interpretation when time is tight or code is large,
// and factors in input size when reading granted files. Single-threaded apps can still override the engine explicitly.
func (p *program) worthCompiling(ctx context.Context, args []string, a *access) bool {
	// 剩余超时不足 100ms 时编译大概率得不偿失，直接走解释器。
	// With less than 100ms remaining, compilation is unlikely to pay off, so use the interpreter directly.
	if deadline, timed := ctx.Deadline(); timed && time.Until(deadline) < 100*time.Millisecond {
		return false
	}
	// 代码节超过 512 KiB 时默认解释执行（显式指定 compiler 除外）；64 KiB 以下视为紧凑命令。
	// Modules whose code section exceeds 512 KiB default to interpretation (unless compiler is requested); under 64 KiB counts as compact.
	const compact, batch = 64 << 10, 512 << 10
	if p.shape.codeBytes > batch {
		return false
	}
	imports := p.manifest.Imports
	// 同时具备打开与读取能力且已挂载目录时，以输入规模抽样决定是否编译。
	// When both path_open and fd_read are imported with mounted directories, sample input size to decide whether to compile.
	if slices.Contains(imports, "path_open") && slices.Contains(imports, "fd_read") && len(a.roots) > 0 {
		return a.batchInput(ctx)
	}
	// 支持参数的短命令在无参数时常常只打印帮助或运行内置示例。
	// Compact commands that accept args often just print help or run a built-in example when invoked with no arguments.
	return p.shape.codeBytes <= compact && (len(args) != 0 || !slices.Contains(imports, "args_get"))
}

// runSingle 在单个实例中执行入口。仅当自动选择的编译器不可用时才允许回退，
// 显式要求编译或其他错误均直接返回。
// runSingle executes the entry point in a single instance. Fallback is allowed only when an auto-selected compiler is unavailable;
// explicit compiler requests and all other errors are returned directly.
func (p *program) runSingle(ctx context.Context, config wazero.ModuleConfig, data []byte, plan executionPlan, requested Engine) error {
	if plan.engine == Compiler {
		err := p.translate(ctx, plan, data)
		if err != nil {
			// 回退路径不作为编译成功的计时样本。
			// Never attribute an interpreter fallback to a successful compilation.
			plan.history = nil
		}
		if err != nil && (requested == Compiler || !errors.Is(err, errCompilerUnavailable)) {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 如果翻译期间无法分配可执行内存，就用同一份已验证字节重建先前释放的解释器代码。
	// If executable memory cannot be allocated during translation, recompile the previously released interpreter module from the same verified bytes.
	if p.mod == nil {
		mod, err := p.rt.CompileModule(ctx, data)
		if err != nil {
			return err
		}
		p.mod = mod
	}
	if plan.history != nil {
		plan.history.entered = time.Now()
	}
	_, err := p.rt.InstantiateModule(ctx, p.mod, config)
	return err
}

// translate 保留原来的 WASI 宿主以便回退，先释放应用的解释器代码，再生成本机代码。
// 编译成功后才整体切换运行时，避免两份大型应用代码同时驻留。
// translate keeps the original WASI host for fallback, releases the app's interpreter code first, and then generates native code.
// It swaps runtimes only after compilation succeeds so two large copies of app code do not reside in memory simultaneously.
func (p *program) translate(ctx context.Context, plan executionPlan, data []byte) error {
	rt, err := compilerRuntime(ctx, false, plan.cacheDir)
	if err != nil {
		return err
	}
	if err := p.mod.Close(ctx); err != nil {
		_ = rt.Close(context.Background())
		return err
	}
	p.mod = nil
	mod, err := compileNative(plan.compileContext(ctx), rt, data)
	if err != nil {
		_ = rt.Close(context.Background())
		return err
	}
	_ = p.close()
	p.rt, p.mod = rt, mod
	return nil
}

// compileContext 仅在需要并行编译时向上下文附加工作线程数，单任务沿用引擎默认路径。
// compileContext attaches the worker count to the context only when parallel compilation is needed; single-worker runs use the engine default path.
func (p executionPlan) compileContext(ctx context.Context) context.Context {
	if p.workers > 1 {
		return experimental.WithCompilationWorkers(ctx, p.workers)
	}
	return ctx
}

// errCompilerUnavailable 标记宿主缺少编译条件的错误，自动模式据此决定是否可以回退。
// errCompilerUnavailable marks errors where the host lacks compiler support, allowing auto mode to decide whether to fall back.
var errCompilerUnavailable = errors.New("TARGET_UNSUPPORTED: WASI compiler unavailable")

// compilerRuntime 检查宿主架构并创建编译运行时。仅在创建和编译阶段捕获异常，
// 应用开始执行后即使首条指令也可能产生外部影响，不能重启执行。
// compilerRuntime checks host architecture support and constructs a compiler runtime. Panics are recovered only during creation and compilation,
// because once execution begins even the first instruction may have side effects and cannot be replayed.
func compilerRuntime(ctx context.Context, threads bool, cacheDir string) (rt wazero.Runtime, err error) {
	if runtime.GOARCH != "amd64" || !cpu.X86.HasSSE41 {
		return nil, fmt.Errorf("%w: x86-64 with SSE4.1 required", errCompilerUnavailable)
	}
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("%w: %v", errCompilerUnavailable, why)
		}
		if err != nil && rt != nil {
			_ = rt.Close(context.Background())
			rt = nil
		}
	}()
	cfg := wazero.NewRuntimeConfigCompiler()
	if threads {
		cfg = cfg.WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads)
	}
	cfg = cfg.WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true)
	if cacheDir != "" {
		cache, e := wazero.NewCompilationCacheWithDir(cacheDir)
		if e != nil {
			return nil, fmt.Errorf("CACHE_FAILED: Wasm: %w", e)
		}
		rt = &cachedRuntime{Runtime: wazero.NewRuntimeWithConfig(ctx, cfg.WithCompilationCache(cache)), cache: cache}
	} else {
		rt = wazero.NewRuntimeWithConfig(ctx, cfg)
	}
	// 线程模式需要把 WASI 调用统一转发到共享内存模块，不能直接实例化默认 Preview 1 宿主。
	// Threaded mode forwards all WASI calls through the shared-memory module, so the default Preview 1 host must not be instantiated directly.
	if !threads {
		_, err = wasi_snapshot_preview1.Instantiate(ctx, rt)
	}
	return rt, err
}

// compileNative 把编译阶段的 panic 转换为编译器不可用错误。
// 正常返回的模块校验错误保持原样。
// compileNative converts compilation-phase panics into errCompilerUnavailable while preserving ordinary module validation errors.
func compileNative(ctx context.Context, rt wazero.Runtime, data []byte) (mod wazero.CompiledModule, err error) {
	defer func() {
		if why := recover(); why != nil {
			err = fmt.Errorf("%w: %v", errCompilerUnavailable, why)
		}
	}()
	return rt.CompileModule(ctx, data)
}
