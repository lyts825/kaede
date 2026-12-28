// scan.go 在编译前执行轻量级预处理扫描，收集头文件依赖、探测编译器预定义宏、
// 审计时间宏诊断是否被禁用，并对预处理汇编输出进行安全检查。
// scan.go runs lightweight preprocessing scans before compilation to collect header dependencies,
// probe compiler predefined macros, audit whether date/time macro diagnostics are suppressed, and
// inspect preprocessed assembly output.

package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"kaede/internal/actioncache"
)

// undefinedMacroProbe 按需向实际编译器查询预定义宏，首次查询结果由后续调用共享。
// 只预处理空文件，不载入项目头文件或运行配置脚本。探测失败时无法证明宏未定义，
// 编译将放弃复用。
// undefinedMacroProbe lazily queries the real compiler for predefined macros and caches the result
// across calls. It preprocesses only an empty file without loading project headers or running
// configure scripts; if probing fails, macros cannot be proven undefined and caching is skipped.
func (b executor) undefinedMacroProbe(ctx context.Context, dir, tool string, flags []string) func(string) bool {
	probe := sync.OnceValue(func() map[string]bool {
		// 存在强制包含头或模块参数时，仅凭空文件无法代表真实预处理环境，直接放弃推断。
		// When force-included headers or module flags are present, an empty file cannot represent the real preprocessing environment, so bail out.
		for _, arg := range flags {
			if strings.HasPrefix(arg, "-include") || strings.HasPrefix(arg, "-imacros") || strings.HasPrefix(arg, "-fmodule") {
				return nil
			}
		}
		if b.scratch == nil || b.scratch.prepare() != nil {
			return nil
		}
		file, err := os.CreateTemp(b.stage, "predefined-*.c")
		if err != nil {
			return nil
		}
		defer os.Remove(file.Name())
		if file.Close() != nil {
			return nil
		}
		args := append(scanFlags(flags), "-E", "-dM", file.Name())
		var out bytes.Buffer
		if err := b.commandOutput(ctx, dir, tool, args, &out); err != nil {
			return nil
		}
		names := map[string]bool{}
		for line := range strings.SplitSeq(out.String(), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			def, ok := strings.CutPrefix(line, "#define ")
			if !ok {
				return nil
			}
			// 剥离对象式宏的值以及函数式宏的参数列表，只保留宏名。
			// Strip object-like macro values and function-like parameter lists so only the macro name remains.
			name, _, _ := strings.Cut(def, " ")
			name, _, _ = strings.Cut(name, "(")
			names[name] = true
		}
		// 必须见到 __clang__ 才确认返回的是可信的 Clang 预定义宏列表。
		// Require __clang__ to confirm the output is a trustworthy Clang predefined-macro dump.
		if !names["__clang__"] {
			return nil
		}
		return names
	})
	return func(name string) bool { defined := probe(); return defined != nil && !defined[name] }
}

// scanCompileInputs 用一次预处理收集头文件依赖和时间宏诊断。
// 对带预处理的汇编同时审查展开后的汇编指令。
// scanCompileInputs runs a single preprocessing pass to gather header dependencies and date/time
// macro diagnostics, while also auditing expanded instructions for preprocessed assembly.
func (b executor) scanCompileInputs(ctx context.Context, dir, tool string, flags []string, source, dep string, preprocessedAssembly bool) error {
	var dates datePragmaAudit
	var assembler assemblyAudit
	var output io.Writer = &dates
	if preprocessedAssembly {
		source = filepath.ToSlash(source)
		output = io.MultiWriter(&dates, &assembler)
	}
	// 单独用 -M 会抑制警告，包括实际展开的日期和时间宏，因此用 -E 配合 -MD。
	// -M alone suppresses warnings including expanded date/time macros, so run -E together with -MD instead.
	args := append(scanFlags(flags), "-E", "-MD", "-MF", dep, "-MT", "kaede-target", "-Wsystem-headers", "-Werror=date-time", source)
	if err := b.commandOutput(ctx, dir, tool, args, output); err != nil {
		if strings.Contains(err.Error(), "[-Werror,-Wdate-time]") {
			return actioncache.ErrTimeMacro
		}
		return err
	}
	dates.finishLine()
	if dates.suppressed {
		return fmt.Errorf("%w: compiler input disables the diagnostic", actioncache.ErrTimeMacro)
	}
	if preprocessedAssembly {
		if reason := assembler.reason(); reason != "" {
			return actioncache.UnverifiedInput(assemblyAuditReason + ": " + reason)
		}
	}
	return nil
}

// datePragmaAudit 在预处理输出中检查可能降低时间宏诊断级别的 pragma，
// 包括宏展开后的 _Pragma。
// 只保留每行的开头，避免把整个翻译单元载入内存。
// datePragmaAudit scans preprocessed output for pragmas (including expanded _Pragma directives)
// that could downgrade or silence date/time macro diagnostics. It retains only the start of each
// line to avoid buffering an entire translation unit in memory.
type datePragmaAudit struct {
	line       [512]byte // 当前行前 512 字节缓冲 / Fixed buffer for the first 512 bytes of the current line
	size       int       // line 中已填入的有效字节数 / Number of valid bytes currently stored in line
	suppressed bool      // 一旦检出降级或截断的诊断指令即保持为 true / Latches true once a downgrading or truncated diagnostic pragma is detected
}

// Write 组合跨写入边界的行前缀。发现诊断被抑制后继续接收数据，以便编译器正常完成输出。
// Write reassembles line prefixes across write boundaries and keeps draining input even after
// detecting suppression so the compiler can finish writing normally.
func (a *datePragmaAudit) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 && !a.suppressed {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		a.size += copy(a.line[a.size:], line)
		if !complete {
			break
		}
		a.finishLine()
		data = rest
	}
	return size, nil
}

// finishLine 识别 Clang 和 GCC 的诊断调整指令，检查后重置行缓冲，
// 最后一行也可由调用方主动提交。
// finishLine inspects Clang and GCC diagnostic pragmas, resets the line buffer, and allows callers
// to flush the trailing line explicitly.
func (a *datePragmaAudit) finishLine() {
	if a.suppressed {
		return
	}
	line := bytes.TrimLeft(a.line[:a.size], " \t")
	a.size = 0
	if len(line) == 0 || line[0] != '#' {
		return
	}
	fields := strings.Fields(string(line[1:]))
	if len(fields) < 4 || fields[0] != "pragma" || (fields[1] != "clang" && fields[1] != "GCC") || fields[2] != "diagnostic" {
		return
	}
	if fields[3] != "ignored" && fields[3] != "warning" {
		return
	}
	// 选项被截断时无法确认诊断仍然有效，按可能被抑制处理。Clang 通常输出短指令。
	// Treat truncated directives conservatively as suppressed since the diagnostic cannot be proven active; Clang normally emits short lines.
	a.suppressed = len(fields) < 5 || !strings.HasSuffix(fields[4], `"`) ||
		fields[4] == `"-Wdate-time"` || fields[4] == `"-Weverything"`
}
