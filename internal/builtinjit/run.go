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
func (a *image) execute(ctx context.Context, addr uintptr, slots []uint64, out io.Writer) (err error) {
	// 合并连续的 << 写操作。std::endl 和所有退出路径都刷新已产生的输出。
	// Coalesce insertions. Flush on std::endl and on all exits, including traps.
	var buffer *bufio.Writer
	defer func() {
		if buffer != nil {
			if e := buffer.Flush(); e != nil && err == nil {
				err = e
			}
		}
	}()
	entry := addr
	var heap *heapArena
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := enterCode(entry, &slots[0])
		if id == 0 {
			if heap != nil {
				if len(heap.live) != 0 {
					return errors.New("KCC JIT 退出时仍有未释放的堆对象")
				}
				copy(heap.frame, slots)
			}
			return nil
		}
		if int(id) > len(a.events) {
			return errors.New("内置 JIT 返回了无效事件")
		}
		e := a.events[id-1]
		switch e.op {
		case "trap":
			return fmt.Errorf("%d:%d: %s", e.at.line, e.at.column, e.text)
		case "alloc", "tryAlloc", "resize", "dispose":
			if heap == nil {
				heap = &heapArena{frame: slots}
			}
			slots, err = heap.apply(slots, e)
			if err != nil {
				return fmt.Errorf("%d:%d: %w", e.at.line, e.at.column, err)
			}
		case "print", "echo", "endl":
			text := e.text
			if e.unsigned {
				n := slots[e.x.slot]
				if e.x.kind == integer {
					n = uint64(uint32(n))
				}
				text = strconv.FormatUint(n, 10)
			} else if e.x.kind != invalid {
				text = format(slots[e.x.slot], e.x.kind, e.op == "echo")
			}
			if e.op == "echo" {
				text += "\n"
			}
			if buffer == nil {
				buffer = bufio.NewWriter(out)
			}
			if _, err := buffer.WriteString(text); err != nil {
				return err
			}
			if e.op == "endl" {
				if err := buffer.Flush(); err != nil {
					return err
				}
			}
		}
		entry = addr + uintptr(e.resume)
	}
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
