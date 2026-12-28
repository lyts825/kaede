// Package wasigen 在确定性的 WASI 环境中执行构建生成器。
// 限制可见文件、宿主调用和指令消耗，避免构建依赖宿主状态。
// Package wasigen runs build generators in a deterministic WASI sandbox,
// restricting visible files, host calls, and instruction fuel so builds cannot depend on host state.
package wasigen

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// PolicyVersion 标识执行策略与解释器版本，必须纳入每个 WASI 生成动作的缓存键。
// PolicyVersion identifies the execution policy and interpreter version and must be included in every WASI action cache key.
const PolicyVersion = "kaede-wasi-preview1-v2/wazero-" + RuntimeVersion

// randomDomain 保留首版生成器的种子域，使更新名称或执行策略后仍能复现已有输出。
// randomDomain preserves the original seed domain to keep generator outputs reproducible across renames and policy updates.
const randomDomain = "cpx-wasi-preview1-v1/wazero-" + RuntimeVersion

// 指令预算只限制模块内的执行量，参数个数、参数总长度以及日志容量还需另外设限。
// Fuel bounds only in-module execution; argument count, argument bytes, and log capacity must be capped separately.
const (
	generatorFuel    = 10_000_000 // 默认单次执行的指令计量预算单位 / Default instruction fuel budget per generator run.
	maxArgumentBytes = 64 << 10   // 用户参数及各自 NUL 终止符的合计字节上限（64 KiB） / Maximum total bytes for user arguments including NUL terminators (64 KiB).
	maxArguments     = 256        // 用户参数最大个数（不含固定程序名 kaede-generator） / Maximum number of user arguments (excluding fixed argv[0] "kaede-generator").
	maxLogBytes      = 1 << 20    // stdout、stderr 各自的丢弃式日志字节上限（1 MiB） / Per-stream discarded log byte cap for stdout and stderr (1 MiB).
)

// Run 只执行已校验且加入指令计量的 WASI 命令。输入和输出名分别相对 /in 和 /out，
// 调用方负责将返回的全部文件作为同一个动作发布。
// Run executes a validated, fuel-metered WASI command with input/output paths relative to /in and /out;
// callers must publish all returned files atomically as one action output.
func Run(ctx context.Context, module []byte, args []string, inputs map[string][]byte, outputs []string) (map[string][]byte, error) {
	return runWithFuel(ctx, module, args, inputs, outputs, generatorFuel)
}

// runWithFuel 在独立解释器中执行一次带预算的生成任务。模块和输入先复制，
// 只有成功且未超限才收集所有声明输出。
// runWithFuel executes one budgeted generator invocation in a fresh interpreter, cloning module and inputs first
// and collecting declared outputs only if execution succeeds within quota.
func runWithFuel(ctx context.Context, module []byte, args []string, inputs map[string][]byte, outputs []string, fuel uint64) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(module) == 0 || len(module) > meterInputBytes {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: invalid generator module size")
	}
	// 复制调用方切片，防止预检、改写期间被并发修改。
	// Clone the caller slice so concurrent mutations cannot affect preflight or rewriting.
	module = slices.Clone(module)
	command, err := generatorArguments(args)
	if err != nil {
		return nil, err
	}
	quota := new(runQuota)
	in, out, err := newGeneratorFS(inputs, outputs, quota)
	if err != nil {
		return nil, err
	}
	if err := validateMeterInput(module); err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	// 使用禁用 SIMD、限制页数并屏蔽调试信息的解释器运行时，确保跨平台确定性。
	// Configure an interpreter runtime with SIMD disabled, memory pages capped, and debug info stripped for cross-platform determinism.
	config := wazero.NewRuntimeConfigInterpreter().
		WithCoreFeatures(api.CoreFeaturesV2.SetEnabled(api.CoreFeatureSIMD, false)).
		WithMemoryLimitPages(meterMemoryPages).
		WithCloseOnContextDone(true).
		WithDebugInfoEnabled(false)
	runtime := wazero.NewRuntimeWithConfig(ctx, config)
	defer runtime.Close(context.Background())
	// 先验证原始模块，避免它引用改写后新增的全局变量。实际执行的计量版本还会单独编译验证。
	// Compile and validate the original module first so it cannot reference globals injected by instrumentation.
	original, err := runtime.CompileModule(ctx, module)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	err = checkGeneratorModule(original)
	closeErr := original.Close(ctx)
	if err != nil || closeErr != nil {
		return nil, errors.Join(err, closeErr)
	}
	metered, meter, err := instrumentModule(module, fuel)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	executable, err := runtime.CompileModule(ctx, metered)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: metered module: %w", err)
	}
	defer executable.Close(context.Background())
	if err := instantiateGeneratorWASI(ctx, runtime, quota); err != nil {
		return nil, err
	}
	mounts := wazero.NewFSConfig().(sysfs.FSConfig).
		WithSysFSMount(in, "/in").(sysfs.FSConfig).
		WithSysFSMount(out, "/out")
	// 固定时钟与伪随机序列。随机读取和两路日志共用本次任务的 I/O 配额，不连接到宿主标准流。
	// Pin clocks and PRNG stream; random reads and both log streams share the run I/O quota and never touch host stdio.
	random := rand.NewChaCha8(sha256.Sum256([]byte(randomDomain)))
	guestConfig := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions().
		WithArgs(command...).
		WithFSConfig(mounts).
		WithWalltime(func() (int64, int32) { return fixedEpoch, 0 }, 1).
		WithNanotime(func() int64 { return 0 }, 1).
		WithRandSource(quotaReader{random, quota}).
		WithStdout(&boundedLog{quota: quota}).
		WithStderr(&boundedLog{quota: quota})
	guest, err := runtime.InstantiateModule(ctx, executable, guestConfig)
	if err != nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: %w", err)
	}
	defer guest.Close(context.Background())
	counter := guest.ExportedGlobal(meter.fuelGlobal)
	if counter == nil {
		return nil, fmt.Errorf("WASI_MODULE_INVALID: metered generator lacks its instruction counter")
	}
	// 实例化时禁用了自动入口，先确认计数器可访问，再显式调用一次 _start。
	// Auto-start is disabled during instantiation; invoke _start explicitly once counter access is confirmed.
	_, err = guest.ExportedFunction("_start").Call(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	// 即使生成器捕获了超限错误并自行返回成功，宿主仍拒绝发布这次不完整的结果。
	// Reject outputs even if the guest caught a quota error and exited 0.
	if quota.exceeded {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: generator exceeded its I/O budget")
	}
	if err != nil {
		var exit *wazerosys.ExitError
		// 裁决顺序：退出码 0 视为正常完成；否则若燃料计数器已置为全 1 哨兵则报告预算耗尽。
		// Precedence: exit code 0 counts as success; otherwise report fuel exhaustion when the counter equals the all-ones sentinel.
		switch {
		case errors.As(err, &exit) && exit.ExitCode() == 0:
		case counter.Get() == fuelExhaustedValue:
			return nil, fmt.Errorf("WASI_FUEL_EXHAUSTED: generator exceeded %d fuel units", fuel)
		default:
			return nil, fmt.Errorf("WASI_EXEC_FAILED: %w", err)
		}
	}
	return out.collect(outputs)
}

// generatorArguments 限制调用方提供的参数个数和包含各项终止符的总字节数，
// 并补入固定的程序名。
// generatorArguments caps caller-supplied argument count and total bytes (including NUL terminators)
// and prepends the fixed program name.
func generatorArguments(args []string) ([]string, error) {
	if len(args) > maxArguments {
		return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: too many generator arguments")
	}
	size := 0
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: generator argument includes a NUL byte")
		}
		// 使用 >= 为当前参数末尾的 NUL 终止符预留 1 字节，同时避免加法溢出。
		// Use >= to reserve 1 byte for the trailing NUL terminator while avoiding addition overflow.
		if len(arg) >= maxArgumentBytes-size {
			return nil, fmt.Errorf("WASI_RESOURCE_LIMIT: generator arguments exceed their byte budget")
		}
		size += len(arg) + 1
	}
	return append([]string{"kaede-generator"}, args...), nil
}

// checkGeneratorModule 要求命令在模块内定义无参数、无返回值的 _start，
// 禁止导入内存和许可范围外的宿主函数。
// checkGeneratorModule requires a locally defined ()->() _start export,
// forbidding imported memories and any host imports outside the Preview 1 allowlist.
func checkGeneratorModule(module wazero.CompiledModule) error {
	if len(module.ImportedMemories()) != 0 {
		return fmt.Errorf("WASI_IMPORT_DENIED: imported memory is forbidden")
	}
	for _, fn := range module.ImportedFunctions() {
		namespace, name, _ := fn.Import()
		if namespace != wasi_snapshot_preview1.ModuleName || !permittedWASIFunction(name) {
			return fmt.Errorf("WASI_IMPORT_DENIED: %s.%s", namespace, name)
		}
	}
	entry := module.ExportedFunctions()["_start"]
	if entry == nil || len(entry.ParamTypes()) != 0 || len(entry.ResultTypes()) != 0 {
		return fmt.Errorf("WASI_MODULE_INVALID: expected a WASI _start command")
	}
	if _, _, imported := entry.Import(); imported {
		return fmt.Errorf("WASI_MODULE_INVALID: _start must be defined by the metered module")
	}
	return nil
}

// permittedWASIFunction 列出生成器允许声明的 Preview 1 导入，
// 实际调用还需通过宿主工作量和虚拟文件系统检查。
// 排除删除、改名、链接、调度让出等可破坏预声明输出树或引入宿主不确定性的接口。
// permittedWASIFunction lists the Preview 1 imports a generator may declare;
// calls still pass host work metering and virtual filesystem checks, while delete/rename/link/yield ops are excluded.
func permittedWASIFunction(name string) bool {
	switch name {
	case "args_get", "args_sizes_get", "environ_get", "environ_sizes_get",
		"clock_res_get", "clock_time_get", "random_get", "proc_exit", "poll_oneoff",
		"fd_advise", "fd_close", "fd_datasync", "fd_fdstat_get", "fd_fdstat_set_flags",
		"fd_fdstat_set_rights", "fd_filestat_get", "fd_filestat_set_size", "fd_pread",
		"fd_prestat_dir_name", "fd_prestat_get", "fd_pwrite", "fd_read",
		"fd_readdir", "fd_seek", "fd_sync", "fd_tell", "fd_write",
		"path_create_directory", "path_filestat_get", "path_open":
		return true
	default:
		return false
	}
}
