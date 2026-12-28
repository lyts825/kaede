// threads.go 管理 WASI 线程组生命周期、线程名额、共享内存模块构造、跨线程 WASI 导入转发以及共享描述符表分级锁。
// threads.go manages WASI thread group lifecycles, thread slots, shared-memory module synthesis, cross-thread WASI import forwarding, and tiered locks for the shared descriptor table.

package wasirun

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/sys"
)

// 线程限额包括主线程。启动入口与宿主导入名称由 WASI 线程接口约定，
// 供模块校验和实际启动共用。
// Thread limits include the main thread. Entry and host import names follow the WASI threads interface
// and are shared by module validation and launch code.
const (
	DefaultThreads = 16                  // 包含主线程在内的默认活跃实例总数。Default max active instances including the main thread.
	MaxThreads     = 64                  // 策略和命令行允许设置的线程数硬上限。Hard upper bound for policy and CLI thread limits.
	threadEntry    = "wasi_thread_start" // 模块需导出的工作线程入口名。Worker thread entry export required from the module.
	threadSpawn    = "thread-spawn"      // wasi 命名空间下提供的线程创建宿主函数名。Host function name under the wasi namespace for spawning threads.
)

// threadGroup 管理一次应用执行的全部线程。
// 每个实例有独立的全局变量、栈、线程局部存储初始化和函数句柄，
// 只有线性内存和包含文件描述符的 WASI 进程上下文由各线程共享。
// threadGroup manages all threads of one application run.
// Each instance has its own globals, stack, TLS initialization, and function handles;
// only linear memory and the WASI process context (including file descriptors) are shared across threads.
type threadGroup struct {
	ctx     context.Context         // 组内共享的取消上下文，携带首个退出/故障原因。Shared group cancellation context carrying the first exit or failure cause.
	stop    context.CancelCauseFunc // 记录首个原因并取消全组线程。Records the first cause and cancels the whole thread group.
	rt      wazero.Runtime          // 启用线程特性的编译引擎运行时。Compiler runtime with threads features enabled.
	mod     wazero.CompiledModule   // 经等待点改写并编译后的模块。Wait-instrumented and compiled module.
	slots   chan struct{}           // 工作线程名额信号量（容量 limit-1，主线程已占 1 席）。Worker thread semaphore (capacity limit-1; main thread occupies 1 slot).
	workers sync.WaitGroup          // 追踪所有已启动的工作协程。Tracks all launched worker goroutines.
	next    atomic.Uint32           // 单调递增的应用线程号（主线程为 1，工作线程从 2 起）。Monotonically increasing app thread ID (main is 1; workers start at 2).
	refused atomic.Bool             // 标记运行期间是否曾因名额或线程号耗尽拒绝 spawn。Records whether spawn was ever refused due to slot or tid exhaustion.
	waits   waitRegistry            // 正在执行原子等待的实例与地址登记表。Registry of instances currently blocked in atomic waits.
	files   processFiles            // 跨线程共享描述符表的分级锁。Tiered locks protecting the cross-thread shared descriptor table.
}

// newThreadGroup 为主线程预留一个名额，剩余容量控制可同时运行的工作实例数。
// newThreadGroup reserves one slot for the main thread; the remaining capacity limits concurrent worker instances.
func newThreadGroup(ctx context.Context, stop context.CancelCauseFunc, limit int) *threadGroup {
	return &threadGroup{ctx: ctx, stop: stop, slots: make(chan struct{}, limit-1)}
}

// run 编译应用并建立共享内存、宿主调用和取消时的唤醒机制。
// 主线程退出后等待所有工作实例及唤醒协程结束，再释放运行时。
// run compiles the app and sets up shared memory, host calls, and cancellation wakeups.
// After the main thread exits, it waits for all workers and the waker goroutine before closing the runtime.
func (g *threadGroup) run(p *program, config wazero.ModuleConfig, data []byte, plan executionPlan) error {
	ctx := g.ctx
	// 即使只允许一个实例，共享内存也需要编译引擎提供的机器内存模型。
	// Even with only one allowed instance, shared memory requires the compiler engine's hardware memory model.
	rt, err := compilerRuntime(ctx, true, plan.cacheDir)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background())
	g.rt = rt
	// 主线程使用编号 1。应用看到的线程号必须为正且小于 2 的 29 次方，与宿主线程号无关。
	// The main thread uses ID 1. Guest thread IDs must be positive and below 2^29, independent of host OS thread IDs.
	g.next.Store(1)
	if err := g.compile(plan.compileContext(ctx), data, p.shape.functionImports); err != nil {
		return err
	}
	// 共享内存模块要存活到全部线程退出，尤其要保证应用取消后仍可调用其中的 notify。
	// The shared-memory module must stay alive until all threads exit, especially so notify remains callable after cancellation.
	req := p.manifest.Threads
	env, err := rt.InstantiateWithConfig(ctx, sharedModule(req.Minimum, req.Maximum), config.WithName("env").WithStartFunctions())
	if err != nil {
		return err
	}
	if err := g.installImports(env, p.rt.Module(ABI)); err != nil {
		return err
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-done:
		case <-ctx.Done():
			g.waits.wake(env, done)
		}
	}()
	err = g.invoke("_start")
	if err == nil {
		err = sys.NewExitError(0)
	}
	// 保留最先触发取消的原因。严格按“等工作线程退出 -> 关闭 done -> 等唤醒协程结束”收尾，
	// 确保不会遗留仍阻塞在原子等待中的线程，也不会提前关闭 env 内存模块。
	// Preserve the first cancellation cause. Tear down strictly in order (wait workers -> close done -> wait waker)
	// so no thread remains blocked in an atomic wait and env is not closed early.
	g.stop(err)
	g.workers.Wait()
	close(done)
	<-finished
	err = context.Cause(ctx)
	var exit *sys.ExitError
	// 若曾发生线程拒绝且最终并非显式退出码，将底层取消包装为资源超限错误。
	// If any spawn was refused and the final error is not an explicit exit code, wrap the cancellation as a resource-limit error.
	if g.refused.Load() && !errors.As(err, &exit) {
		return fmt.Errorf("WASI_RESOURCE_LIMIT: thread limit %d reached: %w", cap(g.slots)+1, err)
	}
	return err
}

// invoke 每次调用创建一个匿名实例，显式运行所选入口，结束时只关闭当前实例。
// invoke instantiates an anonymous module per call, runs the chosen entry explicitly, and closes only that instance on return.
func (g *threadGroup) invoke(entry string, args ...uint64) error {
	if err := g.ctx.Err(); err != nil {
		return err
	}
	// 保留编译器生成的模块初始化逻辑，禁用默认的 _start 自动调用。
	// 工作线程再创建子线程时也不能重复执行主入口。
	// Keep compiler-generated module init logic while disabling automatic _start execution
	// so spawning worker threads never re-runs the main entry point.
	instance, err := g.rt.InstantiateModule(g.ctx, g.mod, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return err
	}
	defer instance.Close(context.Background())
	_, err = instance.ExportedFunction(entry).Call(g.ctx, args...)
	return err
}

// reserve 优先立即取得名额。所有名额都占用时，只为即将退出的实例短暂等待。
// reserve tries to acquire a slot immediately; when all slots are busy, it waits briefly for an exiting instance.
func (g *threadGroup) reserve() bool {
	if cap(g.slots) == 0 {
		return false
	}
	select {
	case g.slots <- struct{}{}:
		return true
	default:
	}
	// libc 在工作线程返回前就会唤醒 pthread_join，给该实例时间完成收尾并归还名额。
	// 等待必须有界，因为占用名额的线程本身也可能正在申请子线程。
	// libc wakes pthread_join before the worker returns, so allow brief time for instance teardown to free a slot.
	// The wait must be bounded because slot holders may themselves be trying to spawn child threads.
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case g.slots <- struct{}{}:
		return true
	case <-g.ctx.Done():
	case <-timer.C:
	}
	return false
}

// spawn 分配应用线程号并异步调用线程入口。启动前的失败由当前函数归还名额，
// 启动后由工作协程在退出时归还。
// spawn allocates a guest thread ID and invokes the thread entry asynchronously. Failures before launch release the slot here;
// after launch, the worker goroutine releases it on exit.
func (g *threadGroup) spawn(arg uint32) uint32 {
	const failed = ^uint32(0)
	if g.ctx.Err() != nil {
		return failed
	}
	if !g.reserve() {
		// WASI 用负值表示创建失败，使 pthread_create 可以返回 EAGAIN，让应用自行处理资源不足。
		// WASI uses a negative value for spawn failure so pthread_create can return EAGAIN and let the app handle resource exhaustion.
		g.refused.Store(true)
		return failed
	}
	if g.ctx.Err() != nil {
		<-g.slots
		return failed
	}
	tid := g.next.Add(1)
	if tid >= 1<<29 {
		<-g.slots
		g.refused.Store(true)
		return failed
	}
	// 名额归还权转移给工作协程；defer 按 LIFO 执行，因此先归还 slots 再触发 workers.Done()。
	// Slot ownership transfers to the worker goroutine; LIFO defers release slots before calling workers.Done().
	g.workers.Add(1)
	go func() {
		defer g.workers.Done()
		defer func() { <-g.slots }()
		if err := g.invoke(threadEntry, uint64(tid), uint64(arg)); err != nil {
			g.stop(err)
		}
	}()
	return tid
}

// installImports 通过共享内存模块转发 WASI 调用，让所有实例使用同一张进程文件表。
// 默认实现为每个实例维护独立描述符，不能并发修改同一张表。
// installImports forwards WASI calls through the shared-memory module so all instances share a single process file descriptor table.
// The default implementation keeps separate descriptors per instance and cannot safely mutate one shared table concurrently.
func (g *threadGroup) installImports(env, wasi api.Module) error {
	_, err := g.rt.NewHostModuleBuilder("wasi").NewFunctionBuilder().WithFunc(g.spawn).Export(threadSpawn).Instantiate(g.ctx)
	if err != nil {
		return err
	}
	builder := g.rt.NewHostModuleBuilder(ABI)
	defs := wasi.ExportedFunctionDefinitions()
	seen := map[string]bool{}
	for _, imp := range g.mod.ImportedFunctions() {
		ns, name, _ := imp.Import()
		if ns != ABI || seen[name] {
			continue
		}
		seen[name] = true
		def := defs[name]
		fn := def.GoFunction()
		usesFiles := strings.HasPrefix(name, "fd_") || strings.HasPrefix(name, "path_") || name == "poll_oneoff"
		call := api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
			// proc_exit 结束整个进程。先记录退出状态并取消同组线程，再中断当前调用。
			// proc_exit terminates the entire process. Record exit status and cancel the thread group before aborting the current call.
			if name == "proc_exit" {
				exit := sys.NewExitError(uint32(stack[0]))
				g.stop(exit)
				panic(exit)
			}
			if usesFiles {
				unlock := g.files.acquire(name, stack)
				defer unlock()
			}
			if ctx.Err() != nil {
				panic(sys.NewExitError(sys.ExitCodeContextCanceled))
			}
			switch f := fn.(type) {
			case api.GoModuleFunction:
				// 传入 env 而非当前线程实例，确保所有线程共享同一张文件描述符表与线性内存。
				// Pass env instead of the thread instance so every thread shares the same file descriptor table and linear memory.
				f.Call(ctx, env, stack)
			case api.GoFunction:
				f.Call(ctx, stack)
			default:
				panic("missing WASI implementation: " + name)
			}
		})
		builder.NewFunctionBuilder().WithGoModuleFunction(call, def.ParamTypes(), def.ResultTypes()).Export(name)
	}
	_, err = builder.Instantiate(g.ctx)
	return err
}

// processFiles 分开保护共享描述符表和文件偏移量。先取得描述符锁再锁表，
// 这样阻塞读取时能保留当前描述符，同时允许其他线程打开不同文件。
// processFiles protects the shared descriptor table and per-file offsets separately. Acquiring descriptor locks before table locks
// preserves the current descriptor during blocking reads while allowing other threads to open different files.
type processFiles struct {
	table       sync.RWMutex       // 保护描述符表的增删与重编号（读锁允许多线程并发读写不同 fd）。Guards descriptor table additions, removals, and renumbering (RLock allows concurrent I/O on distinct fds).
	descriptors [3 + 64]sync.Mutex // 0..2 为 stdin/stdout/stderr 专用锁，其余 64 把锁按 fd 条带复用。Dedicated locks for fds 0..2 (stdio); remaining 64 locks are striped across higher fds.
}

// stripe 为三个标准流各保留一把锁。其余描述符映射到固定数量的锁，
// 避免锁数量随应用传入的编号增长。
// stripe reserves dedicated locks for the three standard streams and hashes all other fds into a fixed stripe array
// so lock count does not grow with application-supplied descriptor numbers.
func (f *processFiles) stripe(fd uint32) uint32 {
	if fd < 3 {
		return fd
	}
	return 3 + (fd-3)%uint32(len(f.descriptors)-3)
}

// acquire 按 WASI 操作选用表读锁或写锁。返回的函数按相反顺序释放本次调用持有的所有锁。
// acquire selects a table read or write lock based on the WASI operation and returns an unlock closure releasing all acquired locks in reverse order.
func (f *processFiles) acquire(name string, stack []uint64) func() {
	switch name {
	case "path_open", "path_create_directory", "path_rename", "path_unlink_file", "path_remove_directory", "path_filestat_set_times":
		// 路径级修改仅操作共享描述符表，不持有单个描述符锁。
		// Path-level mutations lock only the shared descriptor table without acquiring individual descriptor locks.
		f.table.Lock()
		return f.table.Unlock
	case "poll_oneoff":
		f.table.RLock()
		return f.table.RUnlock
	}
	first := f.stripe(uint32(stack[0]))
	last := first
	// 重编号会同时修改两个描述符。按锁编号递增获取，同一把锁只取一次，
	// 避免交叉重编号时相互等待。
	// Renumbering modifies two descriptors at once. Lock them in ascending stripe order (once if identical)
	// to avoid deadlocks on crossed renumber calls.
	if name == "fd_renumber" {
		other := f.stripe(uint32(stack[1]))
		first, last = min(first, other), max(first, other)
	}
	// 锁顺序不变量：先锁描述符（升序），再锁 table；释放时严格按相反顺序解锁。
	// Lock-order invariant: lock descriptors (ascending) first, then table; unlock strictly in reverse order.
	f.descriptors[first].Lock()
	if last != first {
		f.descriptors[last].Lock()
	}
	var table sync.Locker = f.table.RLocker()
	switch name {
	case "fd_close", "fd_renumber", "fd_fdstat_set_flags":
		table = &f.table
	}
	table.Lock()
	return func() {
		table.Unlock()
		if last != first {
			f.descriptors[last].Unlock()
		}
		f.descriptors[first].Unlock()
	}
}

// pause fd_read、fd_write 和 poll_oneoff 在解析描述符后才调用标准流或时钟回调。
// 回调阻塞前暂时释放表读锁，返回 WASI 前恢复。单线程模式没有共享表。
// pause temporarily releases the table read lock before blocking stdio/clock callbacks invoked by fd_read, fd_write, and poll_oneoff,
// restoring it before returning to WASI. It is a no-op in single-threaded mode.
func (f *processFiles) pause() func() {
	if f == nil {
		return func() {}
	}
	f.table.RUnlock()
	return f.table.RLock
}

// appendBlock 先写无符号变长编码的字节长度，再追加原始内容，可用于编码节和函数体。
// appendBlock writes an unsigned LEB128 byte length followed by raw contents, usable for encoding sections and function bodies.
func appendBlock(out []byte, contents []byte) []byte {
	return append(binary.AppendUvarint(out, uint64(len(contents))), contents...)
}

// sharedModule 生成导出共享内存和 notify 的最小模块。初始值和上限都要与声明匹配，
// 若起始页数超出链接时的堆边界，wasi-libc 可能漏算多出的页，导致线程局部存储分配失败。
// sharedModule synthesizes a minimal module exporting shared memory and notify. Initial and maximum page counts must match the declaration;
// if initial pages exceed the link-time heap boundary, wasi-libc may overlook extra pages and fail TLS allocation.
func sharedModule(minimum, maximum uint32) []byte {
	out := []byte("\x00asm\x01\x00\x00\x00")
	out = appendBlock(append(out, 1), []byte{1, 0x60, 1, 0x7f, 0}) // 类型节：(i32) -> ()。Type section: (i32) -> ().
	out = appendBlock(append(out, 3), []byte{1, 0})                // 函数节：1 个函数，签名索引 0。Function section: 1 function using type 0.
	memory := binary.AppendUvarint([]byte{1, 3}, uint64(minimum))  // 内存节：1 块共享内存（flags=3: shared|hasMax）。Memory section: 1 shared memory (flags=3: shared|hasMax).
	memory = binary.AppendUvarint(memory, uint64(maximum))
	out = appendBlock(append(out, 5), memory)
	out = appendBlock(append(out, 7), []byte("\x02\x06memory\x02\x00\x06notify\x00\x00")) // 导出 memory(0) 与 notify(0)。Export memory(0) and notify(0).
	// 代码节：local.get 0, i32.const -1（唤醒全部等待者）, memory.atomic.notify align=4, drop, end
	// Code section: local.get 0, i32.const -1 (wake all waiters), memory.atomic.notify align=4, drop, end.
	body := []byte{0, 0x20, 0, 0x41, 0x7f, 0xfe, 0, 2, 0, 0x1a, 0x0b}
	return appendBlock(append(out, 10), appendBlock([]byte{1}, body))
}
