// stdio.go 实现带 16 MiB 总额度限制的标准输出/错误包装以及支持上下文取消的管道流读写泵。
// stdio.go implements combined 16 MiB stdout/stderr quota enforcement and cancellable stream pumps for pipe-backed stdio.

package wasirun

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
)

// outputBudget 在标准输出和标准错误之间共享剩余字节数与错误状态。互斥锁覆盖实际写入，
// 保证两个流一起受限。
// outputBudget shares remaining byte quota and error state between stdout and stderr. The mutex covers actual writes
// so both streams are strictly capped together.
type outputBudget struct {
	files  *processFiles      // 线程模式下的共享描述符锁，单线程为 nil。Shared descriptor lock in threaded mode; nil when single-threaded.
	mu     sync.Mutex         // 串行化 stdout/stderr 的额度扣减与底层写入。Serializes quota deduction and underlying writes across stdout/stderr.
	ctx    context.Context    // 用于判断写失败是否源于整次运行的取消。Used to check whether a write error resulted from overall run cancellation.
	left   int                // stdout 与 stderr 合计剩余可写字节数。Combined remaining writable bytes for stdout and stderr.
	cancel context.CancelFunc // 超限或真实写错时触发整个应用取消。Triggers full app cancellation on quota overflow or real write failure.
	err    error              // 记录首个导致取消的输出错误。Records the first output error that caused cancellation.
}

// limitedOutput 把单个输出目标与整次执行的配额关联起来。
// limitedOutput pairs an individual output writer with the execution-wide output budget.
type limitedOutput struct {
	budget *outputBudget // 共享的输出配额控制器。Shared output budget controller.
	out    io.Writer     // 底层输出目标。Underlying output writer.
}

// Write 先预扣整次请求的字节数，超额时整块拒绝并取消程序。
// 底层写入失败时保留已写入数量和实际错误。
// Write deducts the full request length up front, rejecting the entire write and cancelling the app on overflow.
// On underlying write failure, it preserves the written byte count and actual error.
func (w limitedOutput) Write(p []byte) (int, error) {
	// 必须先释放共享表读锁再获取 budget.mu 或执行可能阻塞的写操作，避免与 fd_close/path_open 死锁。
	// Release the shared table read lock before acquiring budget.mu or blocking on writes to avoid deadlocking with fd_close/path_open.
	defer w.budget.files.pause()()
	w.budget.mu.Lock()
	defer w.budget.mu.Unlock()
	if len(p) > w.budget.left {
		w.budget.err = fmt.Errorf("WASI_RESOURCE_LIMIT: combined output exceeds 16 MiB")
		w.budget.cancel()
		return 0, w.budget.err
	}
	w.budget.left -= len(p)
	n, err := w.out.Write(p)
	if err != nil {
		// 若上下文此前已取消，则保留原始取消原因，不用连带的写入失败覆盖它。
		// If the context was already cancelled, preserve the original cause instead of overwriting it with a cascading write error.
		if w.budget.ctx.Err() == nil {
			w.budget.err = fmt.Errorf("WASI_EXEC_FAILED: %w", err)
		}
		w.budget.cancel()
	}
	return n, err
}

// ioResult 将同一次宿主读写的字节数和错误一起交还调用方，保留部分成功的结果。
// ioResult carries the byte count and error from a single host read or write together, preserving partial progress.
type ioResult struct {
	n   int   // 本次读写的字节数。Number of bytes read or written.
	err error // 本次读写的错误（可能为 nil）。Error returned by the operation (may be nil).
}

// streamPump 每个流最多使用一个工作协程和一块独立缓冲区。阻塞调用可能在取消后才结束，
// 正常写入必须等到真实结果返回，以保持顺序并如实报告短写。
// streamPump uses at most one worker goroutine and one isolated buffer per stream. Blocking calls may finish after cancellation,
// while normal writes wait for the real result to preserve ordering and report short writes accurately.
type streamPump struct {
	request chan []byte   // 无缓冲请求通道，将独立缓冲区移交给工作协程。Unbuffered request channel transferring the isolated buffer to the worker.
	result  chan ioResult // 容量为 1 的结果通道，避免调用方取消后工作协程永久阻塞。Buffered (size 1) result channel so the worker never blocks forever after caller cancellation.
	buf     []byte        // 独立于 Wasm 线性内存的复用缓冲区。Reusable buffer decoupled from Wasm linear memory.
}

// start 启动串行处理请求的协程。结果通道保留一个槽位，即使调用方已因取消返回，
// 当前操作也能送出结果后退出。
// start launches the worker goroutine processing requests serially. The single-slot result channel lets the current operation report back and exit even if the caller cancelled.
func (s *streamPump) start(ctx context.Context, op func([]byte) (int, error)) {
	s.request, s.result = make(chan []byte), make(chan ioResult, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-s.request:
				n, err := op(b)
				s.result <- ioResult{n, err}
			}
		}
	}()
}

// transfer 允许等待请求或结果时响应取消。写入前复制应用数据，读取完成后才回填，
// 避免取消后宿主仍在访问应用内存。
// transfer honors cancellation while waiting to send requests or receive results. It copies app data before writing and copies back only after reading finishes,
// preventing the host from touching Wasm memory after cancellation.
func (s *streamPump) transfer(ctx context.Context, p []byte, read bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	size := len(p)
	if read {
		// 限制单次可取消管道读取的缓冲区上限（64 KiB），避免大请求触发过量分配。
		// Cap single cancellable pipe reads at 64 KiB so large requests do not cause excessive allocation.
		size = min(size, 64<<10)
	}
	if cap(s.buf) < size {
		s.buf = make([]byte, size)
	}
	buf := s.buf[:size]
	if !read {
		copy(buf, p)
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case s.request <- buf:
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case v := <-s.result:
		if read {
			copy(p, buf[:v.n])
		}
		return v.n, v.err
	}
}

// regularFile 仅在能确认文件为常规文件时允许直接读写，
// 无法取得元数据时保留可取消的等待路径。
// regularFile permits direct I/O only when the handle is confirmed to be a regular file;
// if metadata cannot be queried, the cancellable pump path is kept.
func regularFile(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode().IsRegular()
}

// pipeOutput 为可能阻塞的输出端维护独立的传输协程，首次写入时才启动。
// pipeOutput maintains a dedicated pump goroutine for potentially blocking outputs, starting lazily on the first write.
type pipeOutput struct {
	ctx  context.Context // 运行级取消上下文。Run-scoped cancellation context.
	out  io.Writer       // 底层输出流。Underlying output writer.
	pump streamPump      // 可取消写入传输泵。Cancellable write pump.
}

// commandOutput 为非常规文件和 io.PipeWriter 包装可取消的输出。
// 常规文件及其他自定义写入器沿用调用方的实现。
// commandOutput wraps non-regular *os.File handles and io.PipeWriter instances with cancellable output.
// Regular files and other custom writers keep the caller's implementation.
func commandOutput(ctx context.Context, w io.Writer) io.Writer {
	switch f := w.(type) {
	case *os.File:
		if regularFile(f) {
			return w
		}
	case *io.PipeWriter:
	default:
		return w
	}
	return &pipeOutput{ctx: ctx, out: w}
}

// Write 在首次写入时初始化传输通道。两个输出流已由 outputBudget.mu 串行化，无需再次加锁。
// Write initializes the pump on the first write; both streams are already serialized by outputBudget.mu so no extra lock is needed.
func (w *pipeOutput) Write(p []byte) (int, error) {
	if w.pump.request == nil {
		w.pump.start(w.ctx, w.out.Write)
	}
	return w.pump.transfer(w.ctx, p, false)
}

// cancelReader 对同一标准输入的并发读取排队，并在首次使用时决定能否直接读取常规文件。
// cancelReader serializes concurrent reads on stdin and decides on first use whether a regular file can be read directly.
type cancelReader struct {
	files  *processFiles   // 线程模式下的共享描述符锁，单线程为 nil。Shared descriptor lock in threaded mode; nil when single-threaded.
	ctx    context.Context // 运行级取消信号。Run-scoped cancellation context.
	in     io.Reader       // 底层标准输入来源。Underlying standard input source.
	mu     sync.Mutex      // 对多个线程并发读取标准输入进行排队。Serializes concurrent stdin reads across threads.
	pump   streamPump      // 非常规文件（如管道）使用的可取消读取协程。Cancellable read pump used for non-regular inputs such as pipes.
	direct bool            // 首次调用判定为常规 *os.File 后直接同步读取，省去额外协程。Set true after first call detects a regular *os.File to bypass the pump goroutine.
}

// Read 等待输入期间暂时让出共享文件操作权。管道等输入通过传输协程读取，
// 取消时无需等待底层系统调用结束。
// Read temporarily releases the shared file-table read lock while waiting for input. Non-regular sources such as pipes use the pump
// so cancellation does not block on the underlying syscall.
func (r *cancelReader) Read(p []byte) (int, error) {
	// 锁顺序不变量：等待输入与争用 r.mu 之前先暂停共享表读锁，返回 WASI 前恢复。
	// Lock-order invariant: pause the shared table read lock before contending on r.mu or waiting for input, and resume before returning to WASI.
	defer r.files.pause()()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if !r.direct && r.pump.request == nil {
		f, ok := r.in.(*os.File)
		r.direct = ok && regularFile(f)
		if !r.direct {
			r.pump.start(r.ctx, r.in.Read)
		}
	}
	if r.direct {
		return r.in.Read(p)
	}
	return r.pump.transfer(r.ctx, p, true)
}
