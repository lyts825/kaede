// 本文件对原始及预处理后的汇编输入执行保守词法审查，判定是否可以安全启用动作缓存。
// This file conservatively audits raw and preprocessed assembly inputs to determine whether action caching is safe.

package build

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
)

// 限制为审查汇编依赖而保留的字节数（8 MiB）。读取范围不足以确认输入时应停用缓存，
// 不能只依赖 C 编译器的依赖清单。
// Cap the bytes buffered for assembly dependency auditing (8 MiB). Disable caching whenever input cannot be fully verified instead of trusting the C compiler's depfile alone.
const (
	maxAssemblyAudit    = 8 << 20
	assemblyAuditReason = "assembler dependencies are not covered by the C dependency file"
)

// rawAssemblyDigest 对通过词法检查的原始汇编计算摘要，缓存以此确认读取的仍是同一份源文件。
// 无法确认时返回停用缓存的原因，语法和读写错误仍由正常编译流程报告。
// rawAssemblyDigest hashes raw assembly that passes lexical auditing so caching can verify the exact source file.
// Returns a cache-disable reason when verification is impossible; syntax and I/O errors remain reported by normal compilation.
func rawAssemblyDigest(source string) (string, string) {
	file, err := os.Open(source)
	if err != nil {
		return "", "assembly source could not be audited"
	}
	defer file.Close()
	// 多读 1 字节，使 auditAssembly 能准确区分“恰好达到上限”与“超出上限”。
	// Read one extra byte so auditAssembly can distinguish "exactly at limit" from "exceeds limit".
	data, err := io.ReadAll(io.LimitReader(file, maxAssemblyAudit+1))
	if err != nil {
		return "", "assembly source could not be audited"
	}
	if reason := auditAssembly(data, false); reason != "" {
		return "", reason
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), ""
}

// assemblyAudit 在预处理器输出流中保留有限字节供检查。超限后继续消费输出，
// 让工具完成依赖清单和诊断。
// assemblyAudit buffers a bounded prefix of preprocessor output for auditing. Once the limit is exceeded it keeps draining the stream so the tool can finish emitting its depfile and diagnostics.
type assemblyAudit struct {
	data     []byte // 未超限时累积的预处理输出内容 / Accumulated preprocessed output while within limit
	tooLarge bool   // 一旦超过 maxAssemblyAudit 即置位并丢弃已缓冲数据 / Set when output exceeds maxAssemblyAudit, releasing buffered data
}

// Write 超出上限即释放已有缓冲，仍报告已接收全部字节，避免中途阻断预处理。
// Write releases the buffer once the limit is exceeded while reporting all bytes consumed so preprocessing is never interrupted.
func (a *assemblyAudit) Write(data []byte) (int, error) {
	if !a.tooLarge && len(data) <= maxAssemblyAudit-len(a.data) {
		a.data = append(a.data, data...)
	} else {
		a.tooLarge = true
		a.data = nil
	}
	return len(data), nil
}

// reason 返回不能复用的具体原因，空串表示在限定语法下未发现无法追踪的输入。
// reason returns why caching must be disabled, or an empty string when no untracked inputs were detected within the supported subset.
func (a *assemblyAudit) reason() string {
	if a.tooLarge {
		return "assembler output exceeds the audit size limit"
	}
	return auditAssembly(a.data, true)
}

// auditAssembly 仅认可受支持工具链中可识别的集成汇编语法。
// 未知指令和展开方式交由禁用缓存的编译路径处理。
// auditAssembly accepts only the recognized subset of integrated assembler syntax in supported toolchains.
// Unknown directives and expansions fall back to the uncached compilation path.
func auditAssembly(data []byte, preprocessed bool) string {
	if len(data) > maxAssemblyAudit {
		return "assembler input exceeds the audit size limit"
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "assembler input contains a NUL byte"
	}
	// start 表示下一项处于语句开头。分号、换行和标签之后都可能紧跟一条读文件的指令。
	// start tracks whether the next token begins a statement; file-reading directives can follow newlines, semicolons, or labels.
	start := true
	for len(data) != 0 {
		c := data[0]
		switch {
		case c == ' ' || c == '\t':
			data = data[1:]
		case assemblyLineEnd(c) || c == ';':
			start = true
			data = data[1:]
		// 预处理器会写入行标记，原始源文件自带的数字行标记则超出了这里可确认的语法。
		// Preprocessors emit line markers, whereas numeric line markers in raw sources fall outside what this auditor proves.
		case c == '#' && start:
			end := assemblyEndOfLine(data)
			if !preprocessed {
				text := bytes.TrimLeft(data[1:end], " \t")
				if len(text) != 0 && text[0] >= '0' && text[0] <= '9' {
					return "source-supplied assembler line marker"
				}
			}
			data = data[end:]
		case bytes.HasPrefix(data, []byte("//")):
			data = data[assemblyEndOfLine(data):]
		case bytes.HasPrefix(data, []byte("/*")):
			end := bytes.Index(data[2:], []byte("*/"))
			if end < 0 {
				return "unterminated assembler comment"
			}
			// end 相对于 data[2:]，因此跳过 "/*" (2) + 正文 (end) + "*/" (2)。
			// end is relative to data[2:], so skip "/*" (2) + body (end) + "*/" (2).
			data = data[end+4:]
		case c == '"':
			if start {
				return "quoted assembler label or instruction"
			}
			next := assemblyEndOfString(data)
			if next == 0 {
				return "ambiguous assembler string"
			}
			data = data[next:]
		// 反斜杠（续行或转义展开）、单引号、控制字符及非 ASCII 字节均不在安全子集内。
		// Backslashes (continuations/escapes), single quotes, control bytes, and non-ASCII bytes are outside the safe subset.
		case c == '\\' || c == '\'' || c < ' ' || c >= 127:
			return "assembler input uses an unproved token or expansion"
		case assemblyNameByte(c):
			end := 1
			for end < len(data) && assemblyNameByte(data[end]) {
				end++
			}
			word := string(data[:end])
			data = data[end:]
			// 语句开头的标识符若紧跟冒号则是标签，消费冒号后仍维持 start=true 以便审查其后的指令。
			// An identifier followed by ':' at statement start is a label; keep start=true after consuming ':' to audit the following directive or instruction.
			if start {
				data = bytes.TrimLeft(data, " \t")
				if len(data) != 0 && data[0] == ':' {
					data = data[1:]
					continue
				}
			}
			// .include 和 .incbin 可引入 C 依赖文件里没有的内容，即使出现在非语句开头也拒绝复用。
			// .include and .incbin can pull in files absent from the C depfile, so reject reuse even outside statement start.
			if c == '.' {
				directive := strings.ToLower(word)
				if directive == ".include" || directive == ".incbin" || start && !safeAssemblyDirective(directive) {
					return "untracked assembler directive " + directive[:min(64, len(directive))]
				}
			}
			start = false
		default:
			// 语句开头出现未知标点或操作符时无法判定指令边界，直接禁用缓存。
			// Unknown punctuation or operators at statement start make instruction boundaries ambiguous, so disable caching.
			if start {
				return "ambiguous start of assembler statement"
			}
			data = data[1:]
		}
	}
	return ""
}

// assemblyLineEnd 分别识别回车和换行，使扫描同时适用于不同平台的文本。
// assemblyLineEnd recognizes CR and LF separately so scanning handles line endings across platforms.
func assemblyLineEnd(c byte) bool { return c == '\n' || c == '\r' }

// assemblyEndOfLine 返回首个换行符的位置，最后一行没有换行符时返回缓冲区长度。
// assemblyEndOfLine returns the offset of the first line terminator, or len(data) if the final line has none.
func assemblyEndOfLine(data []byte) int {
	if end := bytes.IndexAny(data, "\r\n"); end >= 0 {
		return end
	}
	return len(data)
}

// assemblyEndOfString 从起始引号扫描到闭引号之后，跳过转义字符。
// 跨行、含空字节或未闭合时返回零。
// assemblyEndOfString scans from the opening quote past the closing quote while skipping escapes.
// Returns 0 if the string spans lines, contains NUL, or is unterminated.
func assemblyEndOfString(data []byte) int {
	for i := 1; i < len(data); i++ {
		switch data[i] {
		case '"':
			return i + 1
		case '\\':
			i++
			if i == len(data) || assemblyLineEnd(data[i]) {
				return 0
			}
		case '\n', '\r', 0:
			return 0
		}
	}
	return 0
}

// assemblyNameByte 规定标签和指令名可以连续消费的字节，避免把带点号的完整名字拆开。
// assemblyNameByte defines bytes allowed within a contiguous label or directive token so dotted names stay intact.
func assemblyNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == '$'
}

// safeAssemblyDirective 列出审查范围内不另读外部文件的汇编指令，
// 未列入的指令会阻止缓存复用。
// safeAssemblyDirective lists audited assembler directives known not to read external files;
// any unlisted directive prevents cache reuse.
func safeAssemblyDirective(name string) bool {
	switch name {
	case ".text", ".data", ".bss", ".section", ".subsection", ".pushsection", ".popsection", ".previous",
		".globl", ".global", ".local", ".extern", ".weak", ".weak_definition", ".weak_reference", ".private_extern",
		".hidden", ".protected", ".internal", ".type", ".size", ".symver", ".comm", ".lcomm", ".set", ".equ", ".equiv",
		".align", ".balign", ".p2align", ".ascii", ".asciz", ".string", ".byte", ".2byte", ".4byte", ".8byte",
		".short", ".hword", ".word", ".long", ".quad", ".zero", ".space", ".skip", ".fill", ".float", ".double",
		".uleb128", ".sleb128", ".att_syntax", ".intel_syntax", ".syntax", ".arch", ".cpu", ".inst",
		".def", ".scl", ".endef", ".cfi_startproc", ".cfi_endproc", ".cfi_def_cfa", ".cfi_def_cfa_offset",
		".cfi_def_cfa_register", ".cfi_adjust_cfa_offset", ".cfi_offset", ".cfi_restore", ".cfi_remember_state",
		".cfi_restore_state", ".seh_proc", ".seh_endproc", ".seh_endprologue", ".seh_pushreg",
		".seh_stackalloc", ".seh_setframe", ".seh_savereg", ".seh_savexmm":
		return true
	}
	return false
}
