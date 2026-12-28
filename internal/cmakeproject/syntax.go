// Package cmakeproject 在进程内解析 kaede 支持的 CMake 语法子集，
// 将本地项目转换为原生构建图。
//
// Package cmakeproject parses the supported subset of CMake syntax in-process and converts
// local projects into native build graphs.
package cmakeproject

import (
	"fmt"
	"strings"
)

// argument 保留参数文本及引用方式，
// 因为变量展开、列表分隔和条件关键字识别都依赖原始引用语法。
//
// argument preserves both argument text and quoting style because variable expansion,
// list splitting, and conditional keyword recognition depend on the original syntax.
type argument struct {
	text string // 解转义前的参数文本。Raw argument text prior to unescaping sentinels.
	kind byte   // 零值表示无引号，双引号和左方括号分别标识对应的引用方式。Zero for unquoted, '"' for quoted, '[' for bracket argument.
}

// command 保存命令来源与尚未展开的参数，只有执行到所在分支时才根据当时的作用域展开。
//
// command records a command's source location and unexpanded arguments; expansion is deferred
// until the enclosing branch actually executes.
type command struct {
	file string     // 所属列表文件路径。Source list file path.
	line int        // 命令起始行号。Starting line number.
	name string     // 小写化命令名。Lowercased command name.
	args []argument // 原始参数列表。Unexpanded arguments.
}

// invalid 为缺少配对符号或参数不合法等项目错误附上文件、行号和命令名。
//
// invalid formats a CMAKE_INVALID error annotated with file, line, and command name.
func (c command) invalid(format string, args ...any) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

// unsupported 标识超出当前解释器支持范围的用法，并给出在项目文件中的具体位置。
//
// unsupported formats a CMAKE_UNSUPPORTED error with the exact project file location.
func (c command) unsupported(format string, args ...any) error {
	return fmt.Errorf("CMAKE_UNSUPPORTED: %s:%d: %s: %s", c.file, c.line, c.name, fmt.Sprintf(format, args...))
}

// lexer 逐字节扫描单个列表文件，同时维护行号以定位跨行参数或注释中的语法错误。
//
// lexer scans a single list file byte-by-byte while tracking line numbers for diagnostics inside
// multi-line arguments or comments.
type lexer struct {
	file, input string // 文件路径与完整文本。File path and input buffer.
	line, pos   int    // 当前 1-based 行号与字节偏移。Current 1-based line number and byte offset.
}

// parse 跳过文件头和注释，按不区分大小写的命令名收集参数，保留条件表达式内部的括号。
//
// parse strips an optional BOM, skips whitespace and comments, collects case-insensitive command
// invocations, and preserves nested parentheses as standalone arguments for condition parsing.
func parse(file, input string) ([]command, error) {
	// 剥离可能存在的 UTF-8 BOM，避免首条命令名解析失败。
	// Strip an optional UTF-8 BOM so the first command name lexes cleanly.
	l := lexer{file: file, input: strings.TrimPrefix(input, "\ufeff"), line: 1}
	var result []command
	for {
		if err := l.space(); err != nil {
			return nil, err
		}
		if l.pos == len(l.input) {
			return result, nil
		}
		line, start := l.line, l.pos
		for identifierByte(l.peek(), l.pos == start) {
			l.take()
		}
		if start == l.pos {
			return nil, l.invalid("expected a command name")
		}
		c := command{file: file, line: line, name: strings.ToLower(l.input[start:l.pos])}
		if err := l.space(); err != nil {
			return nil, err
		}
		if l.peek() != '(' {
			return nil, c.invalid("expected an opening parenthesis")
		}
		l.take()
		// 最外层括号限定命令边界，嵌套括号作为独立参数留给条件解析器。
		// Outer parentheses delimit the command; nested parentheses stay as standalone arguments.
		depth := 1
		for depth != 0 {
			if err := l.space(); err != nil {
				return nil, err
			}
			if l.pos == len(l.input) {
				return nil, c.invalid("missing closing parenthesis")
			}
			switch b := l.peek(); b {
			case '(':
				depth++
				c.args = append(c.args, argument{text: string(l.take())})
			case ')':
				depth--
				l.take()
				if depth != 0 {
					c.args = append(c.args, argument{text: ")"})
				}
			default:
				arg, err := l.argument()
				if err != nil {
					return nil, err
				}
				c.args = append(c.args, arg)
			}
		}
		result = append(result, c)
	}
}

// identifierByte 规定命令名与变量名可用的 ASCII 字符，数字只能出现在首字符之后。
//
// identifierByte reports whether b is a valid ASCII identifier byte for commands and variables;
// digits are permitted only after the first character.
func identifierByte(b byte, first bool) bool {
	return b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || !first && b >= '0' && b <= '9'
}

// invalid 在尚未构造完整命令时按扫描器当前行号报告语法问题。
//
// invalid formats a CMAKE_INVALID syntax error at the lexer's current line number.
func (l *lexer) invalid(message string) error {
	return fmt.Errorf("CMAKE_INVALID: %s:%d: %s", l.file, l.line, message)
}

// peek 查看下一字节而不推进位置，输入结束时以零值表示无可读字节。
//
// peek returns the next byte without advancing, or 0 at end of input.
func (l *lexer) peek() byte {
	if l.pos == len(l.input) {
		return 0
	}
	return l.input[l.pos]
}

// take 消费调用方已经确认存在的字节，遇到换行同步推进诊断行号。
//
// take consumes the next available byte and increments the line counter on newline.
func (l *lexer) take() byte {
	b := l.input[l.pos]
	l.pos++
	if b == '\n' {
		l.line++
	}
	return b
}

// space 连续跳过空白、行注释和带配对分隔符的括号注释，未闭合的注释立即报错。
//
// space skips whitespace, line comments, and balanced bracket comments, failing on unclosed comments.
func (l *lexer) space() error {
	for l.pos < len(l.input) {
		switch l.peek() {
		case ' ', '\t', '\r', '\n':
			l.take()
		case '#':
			l.take()
			if end, ok := l.bracketEnd(); ok {
				if _, err := l.bracket(end); err != nil {
					return err
				}
			} else {
				for l.pos < len(l.input) && l.take() != '\n' {
				}
			}
		default:
			return nil
		}
	}
	return nil
}

// bracketEnd 识别由方括号与若干等号构成的起始标记。
// 只有完整匹配时才推进并返回对应的结束标记。
//
// bracketEnd recognizes Lua-style long-bracket openers ([=[), advancing and returning the
// matching closing delimiter only on a complete match.
func (l *lexer) bracketEnd() (string, bool) {
	// 识别 Lua 风格的长括号起始标记 [=[...]=[，等号数量用于配对结束标记。
	// Match Lua-style long-bracket openers [=[...]=[; the count of '=' pairs with the closing delimiter.
	if l.peek() != '[' {
		return "", false
	}
	i := l.pos + 1
	for i < len(l.input) && l.input[i] == '=' {
		i++
	}
	if i == len(l.input) || l.input[i] != '[' {
		return "", false
	}
	end := "]" + l.input[l.pos+1:i] + "]"
	l.pos = i + 1
	return end, true
}

// bracket 原样读取到匹配的结束标记，计入正文占用的行数并去掉紧随起始标记的换行。
//
// bracket reads verbatim until the matching closing delimiter, counting enclosed newlines and
// stripping a single immediately following line ending per CMake rules.
func (l *lexer) bracket(end string) (string, error) {
	start := l.pos
	offset := strings.Index(l.input[start:], end)
	if offset < 0 {
		return "", l.invalid("unterminated bracket argument or comment")
	}
	text := l.input[start : start+offset]
	l.line += strings.Count(text, "\n")
	l.pos += offset + len(end)
	// 按 CMake 规范剥离紧跟在起始标记后的首个换行（CRLF 或 LF）。
	// Strip the single leading newline (CRLF or LF) immediately after the opener per CMake spec.
	return strings.TrimPrefix(strings.TrimPrefix(text, "\r\n"), "\n"), nil
}

// escapedSemicolon 暂存被转义的分号，使其在变量展开后不会被当作列表分隔符。
// 因词法器拒绝源文本中的未转义控制字符，\x01 与 \x02 不会与正常输入冲突。
//
// escapedSemicolon is a sentinel byte preserving escaped semicolons across variable expansion
// and list splitting. Safe because the lexer rejects raw control bytes in source text.
const escapedSemicolon = '\x01'

// escapedDollar 暂存被转义的美元符号，避免后续把字面量识别为变量引用。
//
// escapedDollar is a sentinel byte keeping escaped '$' literals from triggering variable expansion.
const escapedDollar = '\x02'

// argument 解析括号、双引号和无引号参数。括号内容直接保留，
// 其他形式先处理转义与续行再交给展开阶段。
//
// argument parses bracket, double-quoted, and unquoted arguments. Bracket arguments stay verbatim,
// while the other forms process escapes and line continuations prior to variable expansion.
func (l *lexer) argument() (argument, error) {
	if end, ok := l.bracketEnd(); ok {
		value, err := l.bracket(end)
		return argument{value, '['}, err
	}
	var result argument
	if l.peek() == '"' {
		result.kind = l.take()
	}
	var value strings.Builder
	for l.pos < len(l.input) {
		b := l.peek()
		if result.kind == '"' && b == '"' {
			l.take()
			result.text = value.String()
			return result, nil
		}
		if result.kind == 0 && strings.ContainsRune(" \t\r\n()#", rune(b)) {
			break
		}
		l.take()
		if b != '\\' {
			// 拒绝裸双引号及除 \t/\r/\n 外的控制字符，确保内部哨兵字节无法被源文本伪造。
			// Reject bare quotes and control bytes other than \t/\r/\n so source text cannot spoof sentinels.
			if b == '"' || b < ' ' && b != '\t' && b != '\r' && b != '\n' {
				return argument{}, l.invalid("cannot read argument. Use a separate quoted or bracket argument")
			}
			value.WriteByte(b)
			continue
		}
		if l.pos == len(l.input) {
			return argument{}, l.invalid("incomplete escape sequence")
		}
		switch b := l.take(); b {
		// 反斜杠加换行（\<CR><LF> 或 \<LF>）视为续行符直接丢弃。
		// Treat backslash-newline (\<CR><LF> or \<LF>) as a line continuation and discard it.
		case '\r':
			if l.peek() != '\n' {
				return argument{}, l.invalid("invalid newline escape")
			}
			l.take()
		case '\n':
		case 'n':
			value.WriteByte('\n')
		case 'r':
			value.WriteByte('\r')
		case 't':
			value.WriteByte('\t')
		case ';':
			value.WriteByte(escapedSemicolon)
		case '$':
			value.WriteByte(escapedDollar)
		default:
			if identifierByte(b, false) {
				return argument{}, l.invalid("invalid escape sequence \\" + string(b))
			}
			value.WriteByte(b)
		}
	}
	if result.kind == '"' {
		return argument{}, l.invalid("unterminated quoted argument")
	}
	result.text = value.String()
	return result, nil
}
