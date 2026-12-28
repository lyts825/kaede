// test.go 实现构建产物的执行与测试调度，涵盖分发目录租约、WASI 沙箱运行、
// 原生子进程管理、并发测试执行以及结构化/文本测试报告输出。
//
// test.go implements product execution and test scheduling, covering leased
// bundle staging, WASI sandbox execution, native subprocess management,
// concurrent test execution, and structured/text test report output.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"kaede/internal/build"
	"kaede/internal/bundle"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// productRunner 汇集运行程序和测试共用的工具链、参数、WASI 授权及已准备模块。
// 每个并发测试另行传入自己的目录和输入输出。
//
// productRunner aggregates the toolchain, arguments, WASI grants, and prepared
// modules shared by program and test runs. Each concurrent test supplies its
// own working directory and I/O streams separately.
type productRunner struct {
	executable      string                   // 当前 kaede 可执行文件路径，透传给原生子进程作为 KAEDE_EXECUTABLE。Current kaede executable path forwarded to native subprocesses as KAEDE_EXECUTABLE.
	grants          wasirun.Grants           // WASI 文件系统与环境变量显式授权。Explicit WASI filesystem and environment variable grants.
	maxThreads      int                      // WASI 执行线程上限，0 表示采用运行器默认策略。Maximum WASI execution threads; 0 uses the runner default policy.
	engine          wasirun.Engine           // 指定的 WASI 执行引擎，空值由运行器选择。Requested WASI execution engine; empty lets the runner choose.
	wasmCache       bool                     // 仅显式请求时在本机复用机器码。Reuse local machine code only when requested.
	prepared        *wasirun.PreparedModules // 预编译/已准备的 WASI 模块缓存，供构建与运行阶段复用。Cache of precompiled/prepared WASI modules reused across build and run phases.
	compilerWorkers int                      // 并发测试 WASI 时分配给单个任务的模块编译线程预算。Per-task module compilation thread budget when running WASI tests concurrently.
	root, target    string                   // 工程根目录与编译目标三元组。Project root directory and target triple.
	tools           *toolchain.Tools         // 已打开的工具链句柄。Handle to the opened toolchain.
	args            []string                 // 透传给目标程序或测试的命令行参数（-- 之后的内容）。Command-line arguments forwarded to the target program or test (after --).
}

// execute 先为构建产物创建可运行的分发目录，持有租约直到执行结束。
// 超时和返回的运行耗时从打包完成后开始计算，不包括准备分发目录的开销。
//
// execute first creates a runnable distribution bundle for the build product
// and holds its lease until execution finishes. Both the timeout and reported
// elapsed duration start after bundling completes, excluding staging overhead.
func (r productRunner) execute(ctx context.Context, name string, p build.Product, dir string, stdin io.Reader, timeout time.Duration, out, errOut io.Writer) (path string, elapsed time.Duration, resultErr error) {
	path, release, err := bundle.CreateLeasedContext(ctx, r.root, r.target, p, r.tools)
	if err != nil {
		return p.Path, 0, phase("BUNDLE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	started := time.Now()
	// WASI 产物在进程内由沙箱引擎执行，强制要求清单并加载可选策略文件。
	// WASI products run in-process under the sandbox engine, requiring a manifest
	// and loading the optional policy file from KAEDE_WASI_POLICY.
	if platform.IsWASI(r.target) {
		err := wasirun.Run(ctx, path, wasirun.Options{
			Args: r.args, Stdin: stdin, Stdout: out, Stderr: errOut,
			Grants: r.grants, Timeout: timeout, MaxThreads: r.maxThreads,
			PolicyFile: os.Getenv("KAEDE_WASI_POLICY"), RequireManifest: true,
			Engine: r.engine, PersistentCache: r.wasmCache, Prepared: r.prepared, CompilerWorkers: r.compilerWorkers,
		})
		return path, time.Since(started), err
	}
	// 原生目标作为子进程启动，并按平台准备动态库等运行时路径。
	// Native targets run as subprocesses with platform-specific runtime paths
	// (such as dynamic library search paths) prepared beforehand.
	child := exec.CommandContext(ctx, path, r.args...)
	child.Dir, child.Stdin = dir, stdin
	child.Stdout, child.Stderr = out, errOut
	child.Env = bundle.RunEnvironment(child.Environ(), r.target)
	// 在 PATH 之外启动的 kaede 也能由宿主脚本通过 KAEDE_EXECUTABLE 找回。WASI 分支已提前返回，
	// 只接收显式授权的环境变量。
	// Expose KAEDE_EXECUTABLE so host scripts can locate a kaede binary invoked from
	// outside PATH. The WASI branch has already returned and only receives
	// explicitly granted environment variables.
	if r.executable != "" {
		child.Env = append(child.Env, "KAEDE_EXECUTABLE="+r.executable)
	}
	releasePaths, err := platform.PrepareProcessPaths(child, "")
	if err != nil {
		return path, time.Since(started), phase(nativeFailureCode(name), err)
	}
	if releasePaths != nil {
		defer releaseAfter(&resultErr, releasePaths)
	}
	if err := platform.RunCommand(ctx, child); err != nil {
		if timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("test exceeded %s: %w", timeout, err)
		}
		return path, time.Since(started), phase(nativeFailureCode(name), fmt.Errorf("%s (%s): %w", p.Name, path, err))
	}
	return path, time.Since(started), nil
}

// testResult 保存单个测试的输出和执行状态。退出码使用指针区分正常退出零与没有退出码，
// failure 只用于进程内错误传递。
//
// testResult records the output and execution status of a single test. ExitCode
// is a pointer to distinguish a clean zero exit from a missing exit code, and
// failure is used solely for in-process error propagation.
type testResult struct {
	Package  string `json:"package"`             // 所属包名。Owning package name.
	Name     string `json:"name"`                // 测试目标名。Test target name.
	Path     string `json:"path"`                // 产物或分发可执行文件路径。Product or bundled executable path.
	Status   string `json:"status"`              // 执行状态："passed"、"failed" 或 "skipped"。Execution status: "passed", "failed", or "skipped".
	Duration int64  `json:"duration_ms"`         // 单项测试耗时（毫秒）。Duration of this test in milliseconds.
	Stdout   string `json:"stdout"`              // 捕获的标准输出。Captured standard output.
	Stderr   string `json:"stderr"`              // 捕获的标准错误。Captured standard error.
	ExitCode *int   `json:"exit_code,omitempty"` // 进程或 WASI 模块退出码；无法取得时为 nil。Process or WASI module exit code; nil when unavailable.
	TimedOut bool   `json:"timed_out,omitempty"` // 是否因超过限时而被中止。Whether execution was aborted due to timeout.
	Error    string `json:"error,omitempty"`     // 失败详情文本。Human-readable failure detail.
	failure  error  // 原始错误对象，供上层提取诊断码与退出状态。Original error value for diagnostic code and exit-status extraction.
}

// testReport 以固定顺序汇总各目标的测试结果，
// 附带本次目标平台、配置和可选的本机编译器身份。
//
// testReport summarizes test results across targets in deterministic order,
// along with the target platform, profile, and optional local compiler identity.
type testReport struct {
	Compiler        *toolchain.Candidate `json:"compiler,omitempty"`         // 本机编译器信息（仅本机工具链模式填充）。Local compiler metadata (populated only for local toolchains).
	ToolchainDigest string               `json:"toolchain_digest,omitempty"` // 工具链摘要。Toolchain digest.
	Command         string               `json:"command"`                    // 固定为 "test"。Always "test".
	Target          string               `json:"target"`                     // 编译目标三元组。Target triple.
	Profile         string               `json:"profile"`                    // 构建配置名。Build profile name.
	Passed          int                  `json:"passed"`                     // 通过数量。Number of passed tests.
	Failed          int                  `json:"failed"`                     // 失败数量。Number of failed tests.
	Skipped         int                  `json:"skipped"`                    // 跳过数量（含 --no-run 与 --fail-fast 未启动项）。Number of skipped tests (including --no-run and unstarted --fail-fast items).
	Duration        int64                `json:"duration_ms"`                // 整体测试耗时（毫秒）。Total test run duration in milliseconds.
	Tests           []testResult         `json:"tests"`                      // 按包名、测试名排序的结果列表。Results ordered by package name and test name.
}

// runTests 按包名和测试名预排结果，再由有限数量的工作协程领取任务。
// 最终汇报和首个失败的选择不依赖并发完成顺序。
//
// runTests pre-sorts result slots by package and test name before dispatching
// work to a bounded worker pool. Final reporting and first-failure selection
// are independent of concurrent completion order.
func runTests(ctx context.Context, runner productRunner, products []build.Product, profile string, started time.Time, o options, out, errOut io.Writer) (string, error) {
	ordered := slices.Clone(products)
	slices.SortFunc(ordered, func(a, b build.Product) int {
		if n := strings.Compare(a.Package, b.Package); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	report := testReport{Command: "test", Target: runner.target, Profile: profile, Tests: make([]testResult, len(ordered))}
	if runner.tools != nil && runner.tools.Local != nil {
		report.Compiler, report.ToolchainDigest = runner.tools.Local, runner.tools.ID
	}
	// 先把全部目标标为跳过。仅构建、提前结束或取消时，未执行的目标仍会出现在报告中。
	// Pre-populate all entries as skipped so unexecuted targets still appear in
	// the report for --no-run, early stops, or cancellations.
	for i, product := range ordered {
		report.Tests[i] = testResult{Package: product.Package, Name: product.Name, Path: product.Path, Status: "skipped"}
	}
	noRun := o.values["no-run"] != ""
	if !noRun {
		workers := min(len(ordered), max(1, o.jobs))
		if workers > 1 && platform.IsWASI(runner.target) {
			// 并行执行多个 WASI 测试时平分模块编译预算，避免每个测试都按整机并行度再启动编译任务。
			// Split the module compilation budget across concurrent WASI tests so each
			// test does not oversubscribe the machine with full GOMAXPROCS parallelism.
			runner.compilerWorkers = max(1, runtime.GOMAXPROCS(0)/workers)
		}
		var stdin io.Reader
		// 只有串行且不限时的测试才接入终端输入。Unix 上限时测试需要独立进程组，
		// 控制终端输入会让它留在调用方的进程组中。
		// Wire terminal stdin only for serial, untimed tests. Timed tests on Unix
		// require a separate process group, and inheriting controlling tty stdin
		// would keep them in the caller's process group.
		if workers == 1 && o.timeout == 0 {
			stdin = os.Stdin
		}
		var group sync.WaitGroup
		var mu sync.Mutex
		next, stopped := 0, false
		for range workers {
			group.Go(func() {
				for {
					// 互斥锁只保护任务分配和停止标记。领取后独占对应结果槽位，执行期间不占锁。
					// The mutex guards only index dispatch and the stop flag; once claimed,
					// each worker owns its result slot and runs without holding the lock.
					mu.Lock()
					if stopped || next == len(ordered) || ctx.Err() != nil {
						mu.Unlock()
						return
					}
					i := next
					next++
					mu.Unlock()
					result := runTest(ctx, runner, ordered[i], stdin, o.timeout)
					if result.failure != nil && o.values["fail-fast"] != "" {
						// 快速失败只阻止继续分派任务，已经开始的测试仍会收集自己的结果。
						// Fail-fast only stops dispatching new tasks; already running tests still
						// record their outcomes.
						mu.Lock()
						stopped = true
						mu.Unlock()
					}
					report.Tests[i] = result
				}
			})
		}
		group.Wait()
	}
	// 按预排顺序统计各状态并锁定首个失败项，确保报告和诊断不随并发完成顺序漂移。
	// Tally statuses and pick the first failure in pre-sorted order so reports
	// and diagnostics do not drift with concurrent completion timing.
	var firstFailure error
	var subject string
	for _, result := range report.Tests {
		switch result.Status {
		case "passed":
			report.Passed++
		case "failed":
			report.Failed++
			if firstFailure == nil {
				firstFailure, subject = result.failure, result.Name
			}
		default:
			report.Skipped++
		}
	}
	// 上下文在测试开始前已取消时没有单项失败记录，仍需将取消原因作为 TEST_FAILED 返回。
	// If the context was canceled before any test ran, still surface the
	// cancellation cause as TEST_FAILED.
	if firstFailure == nil && ctx.Err() != nil {
		firstFailure = phase("TEST_FAILED", ctx.Err())
	}
	duration := time.Since(started)
	report.Duration = duration.Milliseconds()
	// 即使存在失败用例也先输出完整报告，并通过 errors.Join 同时保留失败原因和输出写入错误。
	// Always emit the full report even when tests fail, joining the test failure
	// with any output write error.
	if o.values["json"] != "" {
		return subject, errors.Join(firstFailure, writeJSON(out, report))
	}
	return subject, errors.Join(firstFailure, writeTestText(out, errOut, report, noRun, o.values["quiet"] != "", o.color, duration))
}

// runTest 隔离捕获单个测试的两个输出流，分别识别宿主进程和 WASI 模块的退出错误，
// 并独立记录是否超时。
//
// runTest captures stdout and stderr separately for a single test, extracts
// exit codes from either host processes or WASI modules, and records timeouts.
func runTest(ctx context.Context, runner productRunner, product build.Product, stdin io.Reader, timeout time.Duration) testResult {
	var stdout, stderr bytes.Buffer
	path, elapsed, err := runner.execute(ctx, "test", product, product.Directory, stdin, timeout, &stdout, &stderr)
	result := testResult{Package: product.Package, Name: product.Name, Path: path, Status: "passed", Duration: elapsed.Milliseconds(),
		Stdout: stdout.String(), Stderr: stderr.String(), failure: err}
	if err == nil {
		code := 0
		result.ExitCode = &code
		return result
	}
	result.Status, result.Error = "failed", err.Error()
	result.TimedOut = errors.Is(err, context.DeadlineExceeded)
	var child *exec.ExitError
	var guest *wasirun.ExitError
	if errors.As(err, &guest) {
		code := int(guest.Code)
		result.ExitCode = &code
	}
	if errors.As(err, &child) {
		code := child.ExitCode()
		result.ExitCode = &code
	}
	return result
}

// writeTestText 按报告顺序回放每项测试的标准输出和错误输出。静默模式仅隐藏状态与汇总，
// 未运行时只列出产物路径。
//
// writeTestText replays each test's stdout and stderr in report order. Quiet
// mode hides only status lines and summaries, while --no-run lists built paths.
func writeTestText(out, errOut io.Writer, report testReport, noRun, quiet bool, colorMode string, duration time.Duration) error {
	ui := newTerminalUI(out, colorMode)
	for _, result := range report.Tests {
		if _, err := io.WriteString(out, result.Stdout); err != nil {
			return err
		}
		if _, err := io.WriteString(errOut, result.Stderr); err != nil {
			return err
		}
		if quiet {
			continue
		}
		// 测试输出未以换行结尾时补一个换行，避免状态行拼接到程序输出末尾。
		// Append a trailing newline when stdout lacks one so the status line starts
		// cleanly on the next line.
		if result.Stdout != "" && !strings.HasSuffix(result.Stdout, "\n") {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		if noRun {
			if _, err := fmt.Fprintf(out, "test  %s  %s\n", result.Name, result.Path); err != nil {
				return err
			}
			continue
		}
		status := ui.boldGreen("PASS")
		switch result.Status {
		case "failed":
			if result.TimedOut {
				status = ui.boldRed("TIMEOUT")
			} else {
				status = ui.boldRed("FAIL")
			}
		case "skipped":
			status = ui.yellow("SKIP")
		}
		if _, err := fmt.Fprintf(out, "%s  %s  %s\n", status, result.Name, ui.dim(formatDuration(time.Duration(result.Duration)*time.Millisecond))); err != nil {
			return err
		}
	}
	if !quiet && !noRun {
		_, err := fmt.Fprintf(out, "Tests: %d passed, %d failed in %s.\n", report.Passed, report.Failed, ui.dim(formatDuration(duration)))
		return err
	}
	return nil
}
