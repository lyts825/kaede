package kcc

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

type token struct {
	s            string
	line, column int32 // Both fit within MaxSourceBytes + 1.
}

type parseError struct{ error }

func (t token) fail(format string, args ...any) {
	panic(parseError{fmt.Errorf("%d:%d: %s", t.line, t.column, fmt.Sprintf(format, args...))})
}

func letter(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || b == '_'
}

var punctuation = func() [256]bool {
	var t [256]bool
	for _, b := range "{}[](),;?:+-*/%<>=!&|^~" {
		t[b] = true
	}
	return t
}()

func digit(b byte) bool { return '0' <= b && b <= '9' }

// Keep macro names and reserved identifiers out of the symbol table. The
// supported dialects share one conservative list, including operator keywords.
func identifier(t token) string {
	s := t.s
	if s == "" || !letter(s[0]) {
		t.fail("expected an identifier, got %q", s)
	}
	if s[0] == '_' || strings.Contains(s, "__") {
		t.fail("unsupported reserved identifier %q", s)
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
		t.fail("cannot use the keyword or predefined name %q", s)
	}
	return s
}

// Translation phases before comment removal can turn the next line into
// part of a comment. Reject ambiguous inputs even inside ignored text.
func checkSource(source []byte) {
	// Check the whole input before lexing to preserve the diagnostic order.
	// Most files need no line-by-line diagnostics or newline normalization.
	if bytes.IndexByte(source, 0) < 0 && bytes.IndexByte(source, '\\') < 0 &&
		!bytes.Contains(source, []byte("??")) && utf8.Valid(source) {
		cr := bytes.Count(source, []byte{'\r'})
		if cr == 0 || cr == bytes.Count(source, []byte("\r\n")) {
			return
		}
	}
	for line, rest := int32(1), source; len(rest) > 0; line++ {
		s, next, nl := bytes.Cut(rest, []byte{'\n'})
		if nl {
			s = bytes.TrimSuffix(s, []byte{'\r'})
		}
		at := func(i int) token { return token{line: line, column: int32(utf8.RuneCount(s[:i])) + 1} }
		// MSVC and GNU drivers can disagree on where a // comment ends.
		if i := bytes.IndexByte(s, '\r'); i >= 0 {
			at(i).fail("lone carriage returns are unsupported. Use LF or CRLF")
		}
		bad := bytes.IndexByte(s, 0)
		if bad < 0 && !utf8.Valid(s) {
			for i := 0; i < len(s); {
				r, size := utf8.DecodeRune(s[i:])
				if r == utf8.RuneError && size == 1 {
					bad = i
					break
				}
				i += size
			}
		}
		if bad >= 0 {
			at(bad).fail("source contains NUL or invalid UTF-8")
		}
		if i := bytes.Index(s, []byte("??")); i >= 0 {
			at(i).fail("possible trigraph is unsupported")
		}
		if tail := bytes.TrimRight(s, " \t\v\f"); nl && bytes.HasSuffix(tail, []byte{'\\'}) {
			at(len(tail) - 1).fail("backslash line continuation is unsupported")
		}
		rest = next
	}
}

// The parser needs one token of lookahead. Only keep its spelling and
// position. Saved tokens point into the same immutable source copy.
type lexer struct {
	src           []byte
	text          string
	line, column  int32
	offset, count int
	proof         bool // Only the whole-program checker understands headers and std:: names.
}

func (l *lexer) start(source []byte) {
	src := bytes.TrimPrefix(source, []byte("\ufeff"))
	checkSource(src)
	l.src, l.line, l.column = src, 1, 1
}

func (l *lexer) next() token {
	t, n := l.scan()
	if n > 0 {
		if l.text == "" {
			l.text = string(l.src[l.offset-n:])
		}
		end := len(l.text) - (len(l.src) - l.offset)
		t.s = l.text[end-n : end]
	}
	return t
}

// scan returns a span ending at offset. A digest consumes the bytes
// directly. Only the parser needs immutable strings for saved tokens.
func (l *lexer) scan() (token, int) {
	const maxTokens = 131072
	src, line, column := l.src[l.offset:], l.line, l.column
	l.offset = len(l.src) // don't resume a failed scan during diagnostic recovery
	for len(src) > 0 {
		// Only comments can contain non-ASCII text or span multiple lines.
		switch src[0] {
		case ' ', '\t', '\f', '\v', '\r':
			n := 1
			for n < len(src) && (src[n] == ' ' || src[n] == '\t') {
				n++
			}
			column += int32(n)
			src = src[n:]
			continue
		case '\n':
			line++
			column = 1
			src = src[1:]
			continue
		case '/':
			if bytes.HasPrefix(src, []byte("//")) {
				n := bytes.IndexByte(src, '\n')
				if n < 0 {
					column += int32(utf8.RuneCount(src))
					src = nil
				} else {
					line++
					column = 1
					src = src[n+1:]
				}
				continue
			}
			if bytes.HasPrefix(src, []byte("/*")) {
				i := bytes.Index(src[2:], []byte("*/"))
				if i < 0 {
					token{line: line, column: column}.fail("unterminated block comment")
				}
				comment := src[:i+4]
				if lines := bytes.Count(comment, []byte{'\n'}); lines > 0 {
					line += int32(lines)
					last := bytes.LastIndexByte(comment, '\n')
					column = 1 + int32(utf8.RuneCount(comment[last+1:]))
				} else {
					column += int32(utf8.RuneCount(comment))
				}
				src = src[len(comment):]
				continue
			}
		}
		t := token{line: line, column: column}
		n := 1
		switch {
		case letter(src[0]), digit(src[0]):
			for n < len(src) && (letter(src[n]) || digit(src[n])) {
				n++
			}
			if n > 256 {
				t.fail("identifier or literal exceeds 256 bytes")
			}
			// 0xE+1, for example, is a single preprocessing number.
			if digit(src[0]) && n < len(src) && (src[n] == '+' || src[n] == '-') && strings.IndexByte("eEpP", src[n-1]) >= 0 {
				t.fail("preprocessing number contains adjacent signs")
			}
		case src[0] == '"' && len(src) >= 3 && src[1] == 'C' && src[2] == '"':
			if len(src) > 3 && letter(src[3]) {
				t.fail("expected a delimiter after the language linkage string")
			}
			n = 3
		case l.proof && (src[0] == '#' || src[0] == '.'):
		case src[0] == '#' || (src[0] == '%' && len(src) > 1 && src[1] == ':'):
			t.fail("unsupported preprocessor directive")
		case punctuation[src[0]]:
			if len(src) >= 2 {
				switch string(src[:2]) {
				case "<<", ">>":
					n = 2
					if len(src) >= 3 && src[2] == '=' {
						n++
					}
				case "++", "--", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "&&", "||", "==", "!=", "<=", ">=":
					n = 2
				case "::":
					if !l.proof {
						t.fail("unsupported operator %q", string(src[:2]))
					}
					n = 2
				case "<:", "<%", ":>", "%>", "->":
					t.fail("unsupported operator %q", string(src[:2]))
				}
			}
		default:
			r, _ := utf8.DecodeRune(src)
			t.fail("unsupported character %q", r)
		}
		if l.count >= maxTokens {
			t.fail("token count exceeds 131072")
		}
		l.count++
		l.offset = len(l.src) - len(src) + n
		l.line, l.column = line, column+int32(n)
		return t, n
	}
	return token{line: line, column: column}, 0
}
