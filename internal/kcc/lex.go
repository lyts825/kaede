package kcc

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type token struct {
	s            string
	line, column int
}

type parseError struct{ error }

func (t token) fail(format string, args ...any) {
	panic(parseError{fmt.Errorf("%d:%d: %s", t.line, t.column, fmt.Sprintf(format, args...))})
}

func letter(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || b == '_'
}

func digit(b byte) bool { return '0' <= b && b <= '9' }

// Keep macro names and reserved identifiers out of the symbol table. The
// supported dialects share one conservative list, including operator keywords.
func identifier(t token) string {
	s := t.s
	if s == "" || !letter(s[0]) {
		t.fail("需要标识符，读到 %q", s)
	}
	if s[0] == '_' || strings.Contains(s, "__") {
		t.fail("不支持保留标识符 %q", s)
	}
	switch s {
	case "alignas", "alignof", "and", "and_eq", "asm", "auto", "bitand", "bitor", "bool", "break",
		"case", "catch", "char", "char8_t", "char16_t", "char32_t", "class", "compl", "concept", "const",
		"consteval", "constexpr", "constinit", "const_cast", "continue", "co_await", "co_return", "co_yield",
		"decltype", "default", "delete", "do", "double", "dynamic_cast", "else", "enum", "explicit", "export",
		"extern", "false", "float", "for", "friend", "goto", "if", "inline", "int", "long", "mutable", "namespace",
		"new", "noexcept", "not", "not_eq", "nullptr", "operator", "or", "or_eq", "private", "protected", "public",
		"register", "reinterpret_cast", "requires", "restrict", "return", "short", "signed", "sizeof", "static",
		"static_assert", "static_cast", "struct", "switch", "template", "this", "thread_local", "throw", "true",
		"try", "typedef", "typeof", "typeof_unqual", "typeid", "typename", "union", "unsigned", "using", "virtual",
		"void", "volatile", "wchar_t", "while", "xor", "xor_eq", "contract_assert",
		"linux", "unix", "i386", "WIN32", "WIN64", "WINNT":
		t.fail("不能使用关键字或预定义名称 %q", s)
	}
	return s
}

// Translation phases before comment removal can turn the next line into
// part of a comment. Reject ambiguous inputs even inside ignored text.
func checkSource(src string) {
	for line, rest := 1, src; rest != ""; line++ {
		s, next, nl := strings.Cut(rest, "\n")
		// MSVC and GNU drivers can disagree on where a // comment ends.
		if i := strings.IndexByte(s, '\r'); i >= 0 {
			token{line: line, column: utf8.RuneCountInString(s[:i]) + 1}.fail("不支持单独的回车符，请使用 LF 或 CRLF")
		}
		bad := strings.IndexByte(s, 0)
		if bad < 0 && !utf8.ValidString(s) {
			for i, r := range s {
				if _, size := utf8.DecodeRuneInString(s[i:]); r == utf8.RuneError && size == 1 {
					bad = i
					break
				}
			}
		}
		if bad >= 0 {
			token{line: line, column: utf8.RuneCountInString(s[:bad]) + 1}.fail("源码包含 NUL 或无效的 UTF-8")
		}
		if i := strings.Index(s, "??"); i >= 0 {
			token{line: line, column: utf8.RuneCountInString(s[:i]) + 1}.fail("不支持可能的三字符组")
		}
		if tail := strings.TrimRight(s, " \t\v\f"); nl && strings.HasSuffix(tail, "\\") {
			token{line: line, column: utf8.RuneCountInString(tail)}.fail("不支持反斜杠续行")
		}
		rest = next
	}
}

func lex(source []byte) []token {
	src := strings.TrimPrefix(string(source), "\ufeff")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	checkSource(src)
	var tokens []token
	line, column := 1, 1
	for len(src) > 0 {
		t := token{line: line, column: column}
		n := 1
		switch {
		case strings.HasPrefix(src, "//"):
			n = strings.IndexByte(src, '\n')
			if n < 0 {
				n = len(src)
			}
		case strings.HasPrefix(src, "/*"):
			i := strings.Index(src[2:], "*/")
			if i < 0 {
				t.fail("块注释未结束")
			}
			n = i + 4
		case strings.IndexByte(" \t\n\v\f", src[0]) >= 0:
		case letter(src[0]), digit(src[0]):
			for n < len(src) && (letter(src[n]) || digit(src[n])) {
				n++
			}
			if n > 256 {
				t.fail("标识符或字面量超过 256 字节")
			}
			// 0xE+1, for example, is a single preprocessing number.
			if digit(src[0]) && n < len(src) && (src[n] == '+' || src[n] == '-') && strings.IndexByte("eEpP", src[n-1]) >= 0 {
				t.fail("预处理数字中含有相邻的正负号")
			}
			t.s = src[:n]
		case strings.HasPrefix(src, "\"C\""):
			if len(src) > 3 && letter(src[3]) {
				t.fail("语言链接字符串后需要分隔符")
			}
			n = 3
			t.s = src[:n]
		case src[0] == '#' || strings.HasPrefix(src, "%:"):
			t.fail("不支持预处理指令")
		case strings.IndexByte("{}(),;?:+-*/%<>=!&|^~", src[0]) >= 0:
			if len(src) >= 2 {
				switch src[:2] {
				case "<<", ">>":
					n = 2
					if len(src) >= 3 && src[2] == '=' {
						n++
					}
				case "++", "--", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "&&", "||", "==", "!=", "<=", ">=":
					n = 2
				case "<:", "<%", ":>", "%>", "::", "->":
					t.fail("不支持运算符 %q", src[:2])
				}
			}
			t.s = src[:n]
		default:
			r, _ := utf8.DecodeRuneInString(src)
			t.fail("不支持字符 %q", r)
		}
		if t.s != "" {
			if len(tokens) >= 131072 {
				t.fail("词法单元超过 131072 个")
			}
			tokens = append(tokens, t)
		}
		if i := strings.LastIndexByte(src[:n], '\n'); i >= 0 {
			line += strings.Count(src[:n], "\n")
			column = 1 + utf8.RuneCountInString(src[i+1:n])
		} else {
			column += utf8.RuneCountInString(src[:n])
		}
		src = src[n:]
	}
	return append(tokens, token{line: line, column: column})
}
