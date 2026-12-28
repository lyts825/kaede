// runtime.go 实现 WASI 模块校验、导入白名单核对、清单检查以及单线程/多线程应用的运行入口。
// runtime.go implements WASI module validation, import allowlist checks, manifest inspection, and single/multi-threaded execution entry points.

package wasirun

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

// Options 描述一次运行的宿主设置。Prepared 可接收构建阶段的校验结果，
// 权限、参数和标准流仍按本次调用重新配置。
// Options describes host settings for a single run. Prepared may supply build-time validation results,
// while permissions, arguments, and standard streams are reconfigured per invocation.
type Options struct {
	HybridStats     *HybridStats     // 可选的单次运行统计。Optional per-run hybrid counters.
	PersistentCache bool             // 显式启用本机机器码缓存与自动引擎计时。Opt in to local compiled code and engine timings.
	RequireManifest bool             // true 时拒绝无同名 .json 描述文件的裸模块。When true, rejects bare modules lacking a sidecar .json descriptor.
	Engine          Engine           // 执行引擎偏好；空串视同 Auto。Execution engine preference; empty string behaves like Auto.
	CompilerWorkers int              // 编译并行度上限；<= 0 时按 CPU 与代码量自动估算。Upper bound on parallel compilation workers; <= 0 auto-estimates from CPU and code size.
	Prepared        *PreparedModules // 可选的构建阶段预校验缓存，按 SHA-256 一次性移交。Optional pre-validated module cache handed off once by SHA-256.
	Args            []string         // 传给应用的命令行参数（不含 argv[0] 程序名）。Command-line arguments passed to the app (excluding argv[0]).
	Stdin           io.Reader        // 可选标准输入；线程模式下经可取消读取包装。Optional standard input; wrapped with cancellable reads in threaded mode.
	Stdout, Stderr  io.Writer        // 可选标准输出/错误，合计共享 16 MiB 配额。Optional stdout/stderr sharing a combined 16 MiB output budget.
	Timeout         time.Duration    // 单次运行超时；0 默认 30s，最大 1h。Per-run timeout; 0 defaults to 30s, max 1h.
	MaxThreads      int              // 含主线程在内的线程上限；0 默认 DefaultThreads，最大 MaxThreads。Thread cap including the main thread; 0 defaults to DefaultThreads, max MaxThreads.
	Grants          Grants           // 调用方显式授予的环境变量与目录挂载。Environment variables and directory mounts explicitly granted by the caller.
	PolicyFile      string           // 可选策略 JSON 文件路径，用于进一步收紧授权与线程数。Optional policy JSON file path to further restrict grants and thread count.
}

// ExitError 保留应用主动返回的非零退出码（Code），供上层区分程序退出和运行时故障。
// ExitError preserves a non-zero exit code (Code) returned by the application via proc_exit so callers can distinguish program exits from runtime failures.
type ExitError struct{ Code uint32 }

// Error 以统一的执行错误标识展示退出状态，原始数值仍可从 Code 读取。
// Error formats the exit status with the standard execution failure prefix; the raw code remains accessible via Code.
func (e *ExitError) Error() string {
	return fmt.Sprintf("WASI_EXEC_FAILED: application exited with status %d", e.Code)
}

// permitted 按函数名筛选允许导入的 Preview 1 接口。
// 实际调用还受签名检查和已挂载目录的权限限制。
// permitted allowlists Preview 1 imports by function name.
// Actual invocations remain bounded by signature verification and mounted directory permissions.
func permitted(name string) bool {
	switch name {
	case "args_get", "args_sizes_get", "environ_get", "environ_sizes_get",
		"clock_res_get", "clock_time_get", "random_get", "proc_exit", "sched_yield", "poll_oneoff",
		"fd_advise", "fd_allocate", "fd_close", "fd_datasync", "fd_fdstat_get", "fd_fdstat_set_flags",
		"fd_fdstat_set_rights", "fd_filestat_get", "fd_filestat_set_size", "fd_filestat_set_times", "fd_pread",
		"fd_prestat_dir_name", "fd_prestat_get", "fd_pwrite", "fd_read", "fd_readdir", "fd_renumber", "fd_seek", "fd_sync", "fd_tell", "fd_write",
		"path_create_directory", "path_filestat_get", "path_filestat_set_times", "path_open",
		"path_readlink", "path_remove_directory", "path_rename", "path_unlink_file":
		return true
	}
	return false
}

// prepare 先用解释器校验原始字节并提取实际的模块声明，检查和构建阶段都无需申请可执行内存。
// 成功后由调用方接管运行时，任何中途失败都会关闭已分配的资源。
// prepare validates raw bytes with the interpreter and extracts actual module declarations without allocating executable memory during checks or builds.
// On success the caller owns the runtime; any intermediate failure closes allocated resources.
func prepare(ctx context.Context, data []byte, hash string) (*program, error) {
	return prepareRuntime(ctx, data, hash, false)
}

// prepareRuntime 只允许本次执行专用的解释器并行校验副本。
// Parallel preparation belongs to one invocation, never to a shared description.
func prepareRuntime(ctx context.Context, data []byte, hash string, overlap bool) (*program, error) {
	return prepareRun(ctx, data, hash, overlap, overlap)
}

func prepareRun(ctx context.Context, data []byte, hash string, hybrid, overlap bool) (*program, error) {
	var shape moduleShape
	if len(data) > MaxModuleSize {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: maximum module size is %d bytes", MaxModuleSize)
	}
	if err := checkSections(data, &shape); err != nil {
		return nil, err
	}
	shared := shape.shared
	cfg := wazero.NewRuntimeConfigInterpreter()
	if shared.Maximum != 0 {
		cfg = cfg.WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesThreads)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, cfg.WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true))
	// 仅在全部校验完成后置 ok=true，保证中途任一错误路径都能回收解释器运行时。
	// Set ok=true only after all checks pass so every early error path reclaims the interpreter runtime.
	ok := false
	defer func() {
		if !ok {
			_ = rt.Close(context.Background())
		}
	}()
	// Keep permissions and the digest tied to the original module. A
	// reduced description requires validation of both views and must
	// never become an executable fallback.
	var variant *hybridPlan
	var wg sync.WaitGroup
	var description []byte
	if hybrid && shared.Maximum == 0 && shape.codeBytes >= 4<<10 && len(data) <= maxHybridBytes {
		variant = &hybridPlan{}
		modified, code := planLoops(data, &description)
		if overlap {
			wg.Go(func() { variant.build(ctx, modified, code, nil) })
		} else {
			variant.build(ctx, modified, code, rt)
		}
		defer func() {
			wg.Wait()
			if !ok {
				_ = variant.close()
			}
		}()
	}
	var mod wazero.CompiledModule
	var err error
	if description != nil {
		mod, err = rt.CompileModule(ctx, description)
		wg.Wait()
		if variant.mod == nil || err != nil {
			if mod != nil {
				_ = mod.Close(ctx)
			}
			description = nil
		}
	}
	if description == nil {
		mod, err = rt.CompileModule(ctx, data)
	}
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	if hash == "" {
		hash = digest(data)
	}
	// 复核 wazero 解析的导入内存与节预检提取的共享内存标记严格一致。
	// Confirm that wazero's parsed imported memory matches the shared-memory flag extracted by section prechecks.
	if (shared.Maximum != 0) != (len(mod.ImportedMemories()) == 1) {
		return nil, fmt.Errorf("WASI_IMPORT_DENIED: imported memory")
	}
	// 入口必须由模块自身提供，避免把宿主导入函数直接作为应用入口。
	// The entry point must be defined by the module itself, preventing an imported host function from serving as _start.
	entry := mod.ExportedFunctions()["_start"]
	if entry == nil || len(entry.ParamTypes()) != 0 || len(entry.ResultTypes()) != 0 {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: expected _start() without results")
	}
	if _, _, imported := entry.Import(); imported {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: imported entry")
	}
	m := Manifest{Format: 1, Target: Target, ABI: ABI, Entry: "_start", SHA256: hash, Imports: []string{}}
	if shared.Maximum != 0 {
		m.Target, m.Threads = ThreadsTarget, &shared
		m.Imports = append(m.Imports, "env.memory")
		if worker := mod.ExportedFunctions()[threadEntry]; worker != nil {
			// 工作线程入口必须由模块自行定义且签名严格为 (i32, i32) -> ()。
			// The worker thread entry must be module-defined with exact signature (i32, i32) -> ().
			_, _, imported := worker.Import()
			if imported || !slices.Equal(worker.ParamTypes(), []api.ValueType{api.ValueTypeI32, api.ValueTypeI32}) || len(worker.ResultTypes()) != 0 {
				return nil, fmt.Errorf("WASI_MODULE_INVALID: expected wasi_thread_start(i32, i32) without results")
			}
			shared.Entry = threadEntry
		}
	}
	// 只在有导入或线程宿主时构造 WASI。并行副本可用时，仅编译一次宿主定义，
	// 原模块仍逐项核对签名。副本在授权完成前不实例化任何宿主模块。
	// For a usable parallel copy compile WASI once, checking the original imports
	// against its definitions without installing a host in the speculative runtime.
	var defs map[string]api.FunctionDefinition
	if shape.functionImports != 0 || shared.Maximum != 0 {
		wg.Wait()
		if variant != nil && variant.own != nil && variant.mod != nil {
			variant.wasi, err = wasi_snapshot_preview1.NewBuilder(variant.own).Compile(ctx)
			if err == nil {
				defs = variant.wasi.ExportedFunctions()
			} else {
				variant.mod = nil
			}
		}
		if defs == nil {
			if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
				return nil, fmt.Errorf("WASI_EXEC_FAILED: %w", err)
			}
			defs = rt.Module(ABI).ExportedFunctionDefinitions()
		}
	}
	// 逐项比对宿主定义的参数和返回类型。线程创建属于独立的 wasi 命名空间，
	// 还要求模块提供配套的工作线程入口。
	// Compare parameter and result types against host definitions. Thread spawning lives in the separate wasi namespace
	// and additionally requires a matching worker thread entry export.
	for _, fn := range mod.ImportedFunctions() {
		ns, name, valid := fn.Import()
		if valid && ns == "wasi" && name == threadSpawn && m.Threads != nil {
			i32 := []api.ValueType{api.ValueTypeI32}
			if !slices.Equal(fn.ParamTypes(), i32) || !slices.Equal(fn.ResultTypes(), i32) || shared.Entry == "" {
				return nil, fmt.Errorf("WASI_MODULE_INVALID: wasi.thread-spawn(i32) -> i32 requires wasi_thread_start(i32, i32)")
			}
			m.Imports = append(m.Imports, ns+"."+name)
			continue
		}
		def := defs[name]
		if !valid || ns != ABI || !permitted(name) || def == nil {
			return nil, fmt.Errorf("WASI_IMPORT_DENIED: %s.%s", ns, name)
		}
		if !slices.Equal(def.ParamTypes(), fn.ParamTypes()) || !slices.Equal(def.ResultTypes(), fn.ResultTypes()) {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: incorrect signature for %s.%s", ns, name)
		}
		m.Imports = append(m.Imports, name)
	}
	slices.Sort(m.Imports)
	if m.Threads != nil || description != nil {
		// Neither a thread group nor a description uses this interpreter
		// module for execution. Release its instructions immediately.
		// Thread groups reuse only host WASI exports. Release the app's interpreter IR before wait rewriting and native code allocation.
		if err := mod.Close(ctx); err != nil {
			return nil, err
		}
		mod = nil
	}
	ok = true
	return &program{rt: rt, mod: mod, manifest: m, shape: shape, hybrid: variant}, nil
}

// Describe 从模块文件推导可用于打包的描述信息，固定原始字节摘要和导入列表。
// 检查期间不执行入口，也不挂载宿主资源。
// Describe derives a packageable manifest from a module file, pinning the raw digest and import list
// without executing _start or mounting host resources.
func Describe(ctx context.Context, file string) (Manifest, error) {
	return (*PreparedModules)(nil).Describe(ctx, file)
}

// DescribeBytes 直接验证内存中的模块并返回描述信息，调用结束时释放校验用运行时。
// DescribeBytes validates an in-memory module and returns its manifest, releasing the validation runtime on return.
func DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	return (*PreparedModules)(nil).DescribeBytes(ctx, data)
}

// Inspect 有配套描述文件时，核实它与模块一致后返回其中的权限和构建来源。
// 裸模块只能报告从字节码推导出的信息。
// Inspect verifies a sidecar descriptor against the module and returns its permissions and build provenance when present.
// Bare modules report only information derived from bytecode.
func Inspect(ctx context.Context, file string) (Manifest, error) {
	data, descriptor, err := readModule(file)
	if err != nil {
		return Manifest{}, err
	}
	if descriptor == nil {
		return DescribeBytes(ctx, data)
	}
	actual, err := (*PreparedModules)(nil).describe(ctx, data, descriptor.SHA256)
	if err != nil {
		return Manifest{}, err
	}
	if err = verifyImports(descriptor, actual); err != nil {
		return Manifest{}, err
	}
	return *descriptor, nil
}

// verifyImports 核对目标、线程约束及排序后的导入表。裸模块没有可供比对的外部声明。
// verifyImports checks target, thread requirements, and sorted import lists; bare modules have no external descriptor to compare.
func verifyImports(descriptor *Manifest, actual Manifest) error {
	if descriptor != nil && (descriptor.Target != actual.Target || (descriptor.Threads == nil) != (actual.Threads == nil) ||
		descriptor.Threads != nil && *descriptor.Threads != *actual.Threads) {
		return fmt.Errorf("INTEGRITY_FAILURE: WASI target or thread requirements differ from descriptor")
	}
	if descriptor != nil && !slices.Equal(descriptor.Imports, actual.Imports) {
		return fmt.Errorf("INTEGRITY_FAILURE: WASI import list differs from descriptor")
	}
	return nil
}

// Run 执行应用并将退出或校验错误交给调用方处理。需要获知实际目标时可调用 RunTarget。
// Run executes the application and returns exit or validation errors. Use RunTarget when the resolved target name is needed.
func Run(ctx context.Context, file string, opt Options) error {
	_, err := RunTarget(ctx, file, opt)
	return err
}

// RunTarget 校验运行参数、解析授权并执行模块，同时返回识别出的目标平台。
// 识别前以普通 WASI 为默认值，读取描述文件或验证模块后再更新目标。
// RunTarget validates options, resolves authorization, executes the module, and returns the detected target platform.
// It defaults to standard WASI before reading the descriptor or validating the module.
func RunTarget(ctx context.Context, file string, opt Options) (string, error) {
	if opt.HybridStats != nil {
		*opt.HybridStats = HybridStats{}
	}
	target := Target
	if opt.Engine != "" && !opt.Engine.Valid() {
		return target, fmt.Errorf("USAGE: engine must be auto, interpreter, compiler or hybrid")
	}
	if opt.Engine == Hybrid && opt.PersistentCache {
		return target, fmt.Errorf("USAGE: --engine hybrid cannot be combined with --wasm-cache")
	}
	if opt.Timeout == 0 {
		opt.Timeout = 30 * time.Second
	}
	if opt.Timeout < 0 || opt.Timeout > time.Hour {
		return target, fmt.Errorf("USAGE: WASI timeout must be positive and at most 1h")
	}
	if opt.MaxThreads == 0 {
		opt.MaxThreads = DefaultThreads
	}
	if opt.MaxThreads < 1 || opt.MaxThreads > MaxThreads {
		return target, fmt.Errorf("USAGE: max-threads must be between 1 and %d", MaxThreads)
	}
	ctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	defer cancel()
	data, manifest, err := readModule(file)
	if err != nil {
		return target, err
	}
	if manifest != nil {
		target = manifest.Target
	} else if opt.RequireManifest {
		return target, fmt.Errorf("INTEGRITY_FAILURE: missing required WASI descriptor")
	}
	a, err := authorize(manifest, opt.Grants, opt.PolicyFile)
	if err != nil {
		return target, err
	}
	defer a.close()
	var hash string
	if manifest != nil {
		// readModule 已用本次读取的字节核实摘要。按摘要取出的运行时只归本次调用所有，
		// 不能在两次执行间共享。
		// readModule has verified the digest against the bytes just read. The runtime taken by digest belongs solely to this run
		// and must not be shared across executions.
		hash = manifest.SHA256
	} else if opt.Prepared != nil && len(data) <= maxPreparedBytes {
		// 裸模块也只能在授权后按当前内容领取同一命令预先校验的运行时。
		hash = digest(data)
	}
	var p *program
	if hash != "" {
		p = opt.Prepared.take(hash)
		if p != nil && p.hybrid != nil && opt.Engine != Hybrid {
			// An engine change requires an ordinary, fully compiled original.
			if err := p.close(); err != nil {
				return target, err
			}
			p = nil
		}
	}
	if p == nil {
		p, err = prepareRun(ctx, data, hash, opt.Engine == Hybrid, opt.parallelHybrid())
		if err != nil {
			return target, err
		}
	}
	defer p.close()
	target = p.manifest.Target
	if err := verifyImports(manifest, p.manifest); err != nil {
		return target, err
	}
	if p.manifest.Threads != nil && (opt.Engine == Interpreter || opt.Engine == Hybrid) {
		return target, fmt.Errorf("TARGET_UNSUPPORTED: WASI threads require the compiler engine")
	}
	// 策略可收紧用户请求的线程上限，不能借此增加可用线程数。
	// Policy may tighten the caller's thread cap, never raise it.
	if a.maxThreads > 0 {
		opt.MaxThreads = min(opt.MaxThreads, a.maxThreads)
	}
	err = p.execute(ctx, file, data, opt, &a)
	return target, err
}

// execute 为本次调用构造参数、标准流和文件系统，按模块类型启动单实例或线程组，
// 最后把底层退出原因转换为命令可识别的错误。
// execute configures arguments, stdio, and filesystems for this run, launches a single instance or thread group according to module type,
// and translates underlying exit causes into command-level errors.
func (p *program) execute(parent context.Context, file string, data []byte, opt Options, a *access) (resultErr error) {
	if err := parent.Err(); err != nil {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: %w (timeout %s)", err, opt.Timeout)
	}
	// 所有 Wasm 调用与宿主 I/O 共用取消信号。某个线程导致程序退出时，
	// 阻塞在标准输入或休眠中的其他线程也要能结束等待。
	// All Wasm calls and host I/O share one cancellation signal so threads blocked on stdin or sleep exit when another thread terminates the app.
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	argv := append([]string{filepath.Base(file)}, opt.Args...)
	size := 0
	// 按传给 WASI 的字节数计费，每个参数还需一个结尾的 NUL 字节。
	// Account for bytes passed to WASI, including the trailing NUL byte for each argument.
	for _, arg := range argv {
		size += len(arg) + 1
		if strings.ContainsRune(arg, 0) || size > 128<<10 || len(argv) > 1024 {
			return fmt.Errorf("WASI_RESOURCE_LIMIT: invalid or excessive arguments")
		}
	}
	var group *threadGroup
	var files *processFiles
	if p.manifest.Threads != nil {
		group = newThreadGroup(ctx, stop, opt.MaxThreads)
		files = &group.files
	}
	// stdout 与 stderr 共享 16 MiB 输出总额度；超限或写错会调用 stop 终止整组线程。
	// stdout and stderr share a 16 MiB combined quota; exceeding it or hitting a write error calls stop to cancel all threads.
	budget := &outputBudget{ctx: ctx, files: files, left: 16 << 20, cancel: func() { stop(nil) }}
	config := wazero.NewModuleConfig().WithArgs(argv...).WithName("").
		WithRandSource(rand.Reader).WithSysNanotime().WithSysWalltime().WithNanosleep(func(ns int64) {
		if ns <= 0 {
			return
		}
		// 休眠前暂释共享描述符表读锁，避免阻塞其他线程打开或关闭文件。
		// Release the shared descriptor table read lock before sleeping so other threads can open or close files.
		defer files.pause()()
		timer := time.NewTimer(time.Duration(ns))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	})
	if opt.Stdin != nil {
		config = config.WithStdin(&cancelReader{ctx: ctx, in: opt.Stdin, files: files})
	}
	if opt.Stdout != nil {
		config = config.WithStdout(limitedOutput{budget, commandOutput(ctx, opt.Stdout)})
	}
	if opt.Stderr != nil {
		config = config.WithStderr(limitedOutput{budget, commandOutput(ctx, opt.Stderr)})
	}
	config, err := a.configure(config)
	if err != nil {
		return err
	}
	if ctx.Err() == nil {
		plan, planErr := p.cachedPlan(ctx, opt, a, p.planExecution(ctx, opt, a))
		if planErr != nil {
			return planErr
		}
		if plan.history != nil {
			defer func() {
				if resultErr == nil {
					plan.history.record(plan.engine)
				}
			}()
		}
		if group != nil {
			err = group.run(p, config, data, plan)
		} else if plan.engine == Hybrid {
			err = p.runHybrid(ctx, config, data, opt.HybridStats)
		} else {
			err = p.runSingle(ctx, config, data, plan, opt.Engine)
		}
	}
	// 输出超限和父上下文超时都可能使引擎只报告取消，优先返回触发取消的具体原因；
	// 其次区分应用退出码 0、非零 ExitError、已有领域错误前缀与其他运行时故障。
	// Both output-limit trips and parent timeouts may surface as generic cancellations, so report the specific cause first;
	// then distinguish exit code 0, non-zero ExitError, existing domain-prefixed errors, and other runtime failures.
	if budget.err != nil {
		return budget.err
	}
	if parent.Err() != nil {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: %w (timeout %s)", parent.Err(), opt.Timeout)
	}
	if err == nil {
		return nil
	}
	var exit *sys.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == 0 {
			return nil
		}
		return &ExitError{Code: exit.ExitCode()}
	}
	if strings.HasPrefix(err.Error(), "WASI_") || strings.HasPrefix(err.Error(), "TARGET_UNSUPPORTED:") {
		return err
	}
	return fmt.Errorf("WASI_EXEC_FAILED: %w", err)
}
