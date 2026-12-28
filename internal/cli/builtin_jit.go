package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/scanner"
	"time"

	"kaede/internal/builtinjit"
	"kaede/internal/kcc"
	"kaede/internal/model"
)

func inProcessJIT(o options) bool {
	return builtinjit.Mode(o.values["jit"]).Valid()
}

// 内置后端不创建脚本工作区，也不读取外部工具、注册表或依赖锁。
// The built-in backend needs no script workspace, external tools, registries or dependency locks.
func validateBuiltinOptions(o options) error {
	// Report the same first invalid option without sorting all valid ones.
	var invalid string
	var found bool
	for key := range o.values {
		switch key {
		case "jit", "jit-stats", "memory-safe", "script", "edition", "timeout", "quiet", "offline":
		default:
			if !found || key < invalid {
				invalid, found = key, true
			}
		}
	}
	if found {
		return usageError("--jit=%s does not support --%s", o.values["jit"], invalid)
	}
	if !builtinjit.Supported {
		return phase("TARGET_UNSUPPORTED", builtinjit.ErrUnsupported)
	}
	return nil
}

type builtinFile struct {
	path, source string
	config       builtinConfig
}

type builtinConfig struct {
	opt     builtinjit.Options
	timeout time.Duration
	stats   bool
}

func prepareBuiltin(ctx context.Context, in scriptInput, args []string, edition string, o options, out, errOut io.Writer, script *builtinFile) error {
	if model.CXXLevel(edition) < 2011 {
		return usageError("the built-in JIT requires C++11 or later")
	}
	if len(args) != 0 {
		return usageError("--jit=%s supports only int main() without parameters", o.values["jit"])
	}
	m := in.meta
	if len(m.Dependencies)+len(m.Defines)+len(m.SystemLibraries)+len(m.Profiles)+len(m.Registries)+len(m.Mirrors) != 0 {
		return usageError("--jit=%s supports only edition in script metadata. Use --jit or native compilation for dependencies or macros", o.values["jit"])
	}
	if in.repl {
		return builtinREPL(ctx, os.Stdin, out, errOut, o, isTerminalWriter(os.Stdin))
	}
	*script = builtinFile{path: in.path, source: string(in.source), config: builtinOptions(&o)}
	return nil
}

func builtinOptions(o *options) builtinConfig {
	opt := builtinjit.Options{
		Mode:       builtinjit.Mode(o.values["jit"]),
		Frontend:   kcc.ParseJIT,
		MemorySafe: o.values["memory-safe"] != "",
	}
	return builtinConfig{opt: opt, timeout: o.timeout, stats: o.values["jit-stats"] != ""}
}

func (c builtinConfig) eval(ctx context.Context, s *builtinjit.REPL, path, source string, out, errOut io.Writer) error {
	timeout := c.timeout
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	opt := c.opt
	var stats builtinjit.Stats
	if c.stats {
		opt.Stats = &stats
	}
	var err error
	if s == nil {
		err = builtinjit.RunWithOptions(ctx, source, out, opt)
	} else {
		err = s.Eval(ctx, source, out, opt.Stats)
	}
	if stats.Engine != "" {
		if reportErr := json.NewEncoder(errOut).Encode(stats); reportErr != nil && err == nil {
			return phase("RUN_FAILED", reportErr)
		}
	}
	if err == nil {
		return nil
	}
	var syntax *builtinjit.CompileError
	if errors.As(err, &syntax) || errors.Is(err, kcc.ErrUnsupported) || errors.Is(err, kcc.ErrMemorySafety) || errors.Is(err, kcc.ErrJITProof) {
		return phase("BUILD_FAILED", fmt.Errorf("%s:%w", path, err))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return phase("RUN_FAILED", fmt.Errorf("built-in JIT execution timed out (%s): %w", timeout, err))
	}
	return phase("RUN_FAILED", fmt.Errorf("%s:%w", path, err))
}

// 按行累计未闭合的括号，忽略字面量和注释中的括号。语法错误由编译器统一定位。
// Track open delimiters across lines, ignoring literals and comments. Leave diagnostics to the compiler.
type continuation struct {
	depth   int
	comment bool
}

func (p *continuation) more(line string) bool {
	if p.comment {
		_, rest, ok := strings.Cut(line, "*/")
		if !ok {
			return true
		}
		p.comment = false
		line = rest
	}
	var scan scanner.Scanner
	scan.Init(strings.NewReader(line))
	scan.Mode = scanner.ScanStrings | scanner.ScanChars | scanner.ScanComments
	scan.Error = func(*scanner.Scanner, string) {}
	for tag := scan.Scan(); tag != scanner.EOF; tag = scan.Scan() {
		switch tag {
		case '{', '(':
			p.depth++
		case '}', ')':
			p.depth--
		case scanner.Comment:
			text := scan.TokenText()
			p.comment = strings.HasPrefix(text, "/*") && !strings.HasSuffix(text, "*/")
		}
	}
	return p.comment || p.depth > 0
}

func builtinREPL(ctx context.Context, in io.Reader, out, errOut io.Writer, o options, terminal bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 等待终端输入时也能响应 Ctrl+C。扫描器只在输入协程中使用。
	// Keep Ctrl+C responsive while waiting for input. Only the reader goroutine owns the scanner.
	type input struct {
		line string
		err  error
	}
	lines := make(chan input)
	go func() {
		defer close(lines)
		scan := bufio.NewScanner(in)
		scan.Buffer(nil, builtinjit.MaxSource+2)
		for {
			ok := scan.Scan()
			var v input
			if ok {
				v.line = scan.Text()
			} else if scan.Err() != nil {
				v.err = scan.Err()
			} else {
				return
			}
			select {
			case <-ctx.Done():
				return
			case lines <- v:
			}
			if !ok || strings.TrimSpace(v.line) == "%quit" {
				return
			}
		}
	}()
	config := builtinOptions(&o)
	session := builtinjit.NewREPL(config.opt)
	var source strings.Builder
	var state continuation
	for {
		if terminal && o.values["quiet"] == "" {
			if source.Len() == 0 {
				fmt.Fprint(errOut, ">>> ")
			} else {
				fmt.Fprint(errOut, "... ")
			}
		}
		select {
		case <-ctx.Done():
			return phase("RUN_FAILED", ctx.Err())
		case v, ok := <-lines:
			if !ok {
				if source.Len() != 0 {
					return phase("BUILD_FAILED", errors.New("unclosed bracket or comment at the end of session input"))
				}
				return nil
			}
			if v.err != nil {
				return phase("RUN_FAILED", v.err)
			}
			switch strings.TrimSpace(v.line) {
			case "%quit":
				return nil
			case "%reset":
				session.Reset()
				source.Reset()
				state = continuation{}
				continue
			}
			if source.Len()+len(v.line)+1 > builtinjit.MaxSource {
				return usageError("each input must be at most %d bytes", builtinjit.MaxSource)
			}
			source.WriteString(v.line)
			source.WriteByte('\n')
			if state.more(v.line) {
				continue
			}
			err := config.eval(ctx, session, "<repl>", source.String(), out, errOut)
			source.Reset()
			state = continuation{}
			if err != nil {
				if !terminal || o.structured || ctx.Err() != nil {
					return err
				}
				FormatDiagnostic(errOut, err, o.color)
			}
		}
	}
}
