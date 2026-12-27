package builtinjit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

var ErrUnsupported = errors.New("内置 JIT 仅支持 Windows 和 Linux 的 x86-64 主机")

// ExitError 保留 main 的非零返回值，供命令行将它和编译错误分开报告。
// ExitError preserves a nonzero main result separately from compilation failures.
type ExitError struct{ Code int32 }

func (e *ExitError) Error() string { return fmt.Sprintf("main 返回 %d", e.Code) }

// Run 编译完整脚本。编译失败时不执行任何语句。
// Run compiles the entire script before executing any statement.
func Run(ctx context.Context, source string, out io.Writer) error {
	return RunWithOptions(ctx, source, out, Options{})
}

func RunWithOptions(ctx context.Context, source string, out io.Writer, opt Options) error {
	return new(Session).execute(ctx, source, out, false, opt, nil)
}

// Eval 将一次输入作为一个事务。错误不会污染下一轮变量，已写出的内容无法撤回。
// Eval commits one input at a time. Errors preserve prior state but cannot retract output.
func (s *Session) Eval(ctx context.Context, source string, out io.Writer) error {
	return s.EvalWithOptions(ctx, source, out, Options{})
}

func (s *Session) EvalWithOptions(ctx context.Context, source string, out io.Writer, opt Options) error {
	return s.execute(ctx, source, out, true, opt, nil)
}

func (s *Session) execute(ctx context.Context, source string, out io.Writer, interactive bool, opt Options, repl *REPL) error {
	if opt.Stats != nil {
		*opt.Stats = Stats{}
	}
	if !Supported {
		return ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if repl != nil {
		if p := repl.lookup(source); p != nil {
			*opt.Stats = p.stats
			return p.run(ctx, s.data, out)
		}
	}
	c, err := s.compileWith(source, interactive, opt)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	slots := make([]uint64, max(1, c.slots))
	copy(slots, s.data)
	var prepared *preparedInput
	if len(c.code) > 0 {
		a := generate(c.code, slots)
		if repl != nil {
			prepared = repl.prepare(source, *opt.Stats, c, a, slots)
		}
		if err := a.run(ctx, slots, out); err != nil {
			return err
		}
	}
	if interactive {
		if repl != nil {
			repl.remember(c, prepared)
		}
		s.commit(c, slots)
	} else if status := int32(slots[c.result.slot]); status != 0 {
		return &ExitError{Code: status}
	}
	return nil
}

func (a *image) run(ctx context.Context, slots []uint64, out io.Writer) (err error) {
	addr, release, err := mapCode(a.code)
	if err != nil {
		return fmt.Errorf("内置 JIT 无法创建可执行内存: %w", err)
	}
	defer func() {
		if e := release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	return a.execute(ctx, addr, slots, out)
}

// execute 执行已映射的代码。脚本和 Wasm 循环共用取消检查和受限的恢复入口。
// Scripts and Wasm loops share cancellation checks and compiler-owned resumption points.
func (a *image) execute(ctx context.Context, addr uintptr, slots []uint64, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id := enterCode(addr, &slots[0])
	if id == 0 {
		return nil
	}
	return a.resume(ctx, addr, slots, out, id)
}

// Set up output and heap state only if native code actually signals an event.
func (a *image) resume(ctx context.Context, addr uintptr, slots []uint64, out io.Writer, id uint32) (err error) {
	var output scriptOutput
	defer func() {
		if e := output.flush(out); e != nil && err == nil {
			err = e
		}
	}()
	var heap *heapArena
	for id != 0 {
		if id > uint32(len(a.events)) {
			return errors.New("内置 JIT 返回了无效事件")
		}
		e := &a.events[id-1]
		switch e.op {
		case "trap":
			return fmt.Errorf("%d:%d: %s", e.at.line, e.at.column, e.text)
		case "alloc", "tryAlloc", "resize", "dispose":
			if heap == nil {
				heap = &heapArena{frame: slots}
			}
			slots, err = heap.apply(slots, *e)
			if err != nil {
				return fmt.Errorf("%d:%d: %w", e.at.line, e.at.column, err)
			}
		case "print", "echo", "endl":
			if err := output.write(out, e, slots); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		id = enterCode(addr+uintptr(e.resume), &slots[0])
	}
	if heap != nil {
		if len(heap.live) != 0 {
			return errors.New("KCC JIT 退出时仍有未释放的堆对象")
		}
		copy(heap.frame, slots)
	}
	return nil
}

// Keep a single short insertion until exit. A stream still gets a full
// buffer and flushes on std::endl, errors and normal completion.
type scriptOutput struct {
	first  string
	buffer *bufio.Writer
}

func (o *scriptOutput) flush(out io.Writer) error {
	if o.buffer != nil {
		return o.buffer.Flush()
	}
	if o.first != "" {
		n, err := io.WriteString(out, o.first)
		if err == nil && n != len(o.first) {
			return io.ErrShortWrite
		}
		return err
	}
	return nil
}

func (o *scriptOutput) write(out io.Writer, e *event, slots []uint64) error {
	text := e.text
	if e.x.kind != invalid {
		n := slots[e.x.slot]
		if e.unsigned && e.x.kind == integer {
			n = uint64(uint32(n))
		}
		if o.buffer != nil && e.op == "print" && e.x.kind != real && o.buffer.Available() >= 20 {
			// All decimal 64-bit integers, including the sign, fit here.
			buf := o.buffer.AvailableBuffer()
			if e.unsigned {
				buf = strconv.AppendUint(buf, n, 10)
			} else {
				buf = strconv.AppendInt(buf, int64(n), 10)
			}
			_, err := o.buffer.Write(buf)
			return err
		}
		if e.unsigned {
			text = strconv.FormatUint(n, 10)
		} else {
			text = format(n, e.x.kind, e.op == "echo")
		}
	}
	if e.op == "echo" {
		text += "\n"
	}
	if o.buffer == nil {
		if _, buffered := out.(*bufio.Writer); !buffered && o.first == "" && e.op != "endl" && len(text) <= 256 {
			o.first = text
			return nil
		}
		o.buffer = bufio.NewWriter(out)
		if o.first != "" {
			if _, err := o.buffer.WriteString(o.first); err != nil {
				return err
			}
			o.first = ""
		}
	}
	if _, err := o.buffer.WriteString(text); err != nil {
		return err
	}
	if e.op == "endl" {
		return o.buffer.Flush()
	}
	return nil
}

// cout 默认保留六位有效数字。会话里的裸表达式显示可往返转换的浮点精度。
// cout defaults to six significant digits. Bare expressions use round-trip precision.
func format(bits uint64, k kind, echo bool) string {
	if k == boolean && echo {
		return strconv.FormatBool(bits != 0)
	}
	if k != real {
		return strconv.FormatInt(int64(bits), 10)
	}
	v := math.Float64frombits(bits)
	if math.IsInf(v, 1) {
		return "inf"
	}
	precision := 6
	if echo {
		precision = -1
	}
	return strings.ToLower(strconv.FormatFloat(v, 'g', precision, 64))
}
