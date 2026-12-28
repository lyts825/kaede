package builtinjit

import (
	"text/scanner"
	"unicode/utf8"
)

func regionName(s string) bool {
	switch s {
	case "void", "new", "delete", "malloc", "calloc", "realloc", "free", "make_unique", "make_unique_for_overwrite", "unique_ptr":
		return true
	}
	return false
}

func scriptPair(s string) bool {
	switch s {
	case "++", "--", "+=", "-=", "*=", "/=", "%=", "<=", ">=", "==", "!=", "&&", "||", "::", "<<", ">>", "&=", "|=", "^=":
		return true
	}
	return false
}

func asciiLetter(c byte) bool { return c == '_' || c|32 >= 'a' && c|32 <= 'z' }
func asciiDigit(c byte) bool  { return c >= '0' && c <= '9' }

// Comments often precede an otherwise simple script. Keep byte offsets
// for slicing, but count UTF-8 runes for columns. A malformed comment
// goes back to the standard scanner from its opening slash.
func scriptComment(src string, i, line, start int) (int, int, int) {
	block := src[i+1] == '*'
	for i += 2; i < len(src); {
		c := src[i]
		if c >= utf8.RuneSelf {
			_, size := utf8.DecodeRuneInString(src[i:])
			if size == 1 {
				return -1, 0, 0
			}
			start += size - 1
			i += size
			continue
		}
		i++
		switch {
		case c == 0:
			return -1, 0, 0
		case c == '\n':
			line, start = line+1, i
			if !block {
				return i, line, start
			}
		case block && c == '*' && i < len(src) && src[i] == '/':
			return i + 1, line, start
		}
	}
	if block {
		return -1, 0, 0
	}
	return i, line, start
}

// Scan the common file prefix in place. On any nontrivial token, hand
// its entire spelling and the rest of the file to text/scanner. Its
// escape, radix, exponent and diagnostic rules remain authoritative.
func scriptTokens(src string, checked bool, tokens []token) ([]token, bool) {
	line, start, i := 1, 0, 0
	regions := false
scan:
	for i < len(src) && len(tokens) < maxOps*4 {
		c := src[i]
		switch c {
		case ' ', '\t', '\r':
			i++
			continue
		case '\n':
			i++
			line, start = line+1, i
			continue
		case '/':
			if i+1 < len(src) && (src[i+1] == '/' || src[i+1] == '*') {
				j, y, x := scriptComment(src, i, line, start)
				if j < 0 {
					break scan
				}
				i, line, start = j, y, x
				continue
			}
		case '.':
			if i+1 < len(src) && asciiDigit(src[i+1]) {
				break scan
			}
		}
		if c == 0 || c >= 128 {
			// text/scanner only ignores a BOM at the start of a stream.
			if i > 0 && len(src)-i >= 3 && src[i:i+3] == "\ufeff" {
				return scanTokens(src, checked, false, tokens[:0], false, 1, 1)
			}
			break scan
		}
		j, tag := i+1, rune(c)
		switch {
		case asciiLetter(c):
			for j < len(src) && (asciiLetter(src[j]) || asciiDigit(src[j])) {
				j++
			}
			if j < len(src) && src[j] >= 128 {
				break scan // The identifier may continue in Unicode.
			}
			tag = scanner.Ident
			if checked && !regions {
				regions = regionName(src[i:j])
			}
		case asciiDigit(c):
			if c == '0' && j < len(src) {
				switch src[j] | 32 {
				case 'x', 'b', 'o', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
					break scan
				}
			}
			for j < len(src) && asciiDigit(src[j]) {
				j++
			}
			tag = scanner.Int
			if j < len(src) && src[j] == '.' {
				j++
				for j < len(src) && asciiDigit(src[j]) {
					j++
				}
				tag = scanner.Float
			}
			if j < len(src) && (src[j] == '_' || src[j]|32 == 'e' || src[j]|32 == 'p') {
				break scan
			}
			if tag == scanner.Int {
				if checked {
					for end := min(j+3, len(src)); j < end && (src[j]|32 == 'l' || src[j]|32 == 'u'); j++ {
					}
				} else if j < len(src) && src[j]|32 == 'l' {
					if j+1 >= len(src) || src[j+1] != src[j] {
						break scan
					}
					j += 2
				}
			}
		case c == '"' || c == '\'':
			// Plain printable text and newline insertions are common in
			// cout. Leave all other escapes and invalid literals untouched.
			if len(src)-i >= 4 && src[j:j+2] == "\\n" && src[j+2] == c {
				j += 2
			} else {
				for j < len(src) && src[j] != c && src[j] >= ' ' && src[j] < '\x7f' && src[j] != '\\' {
					j++
				}
				if j == len(src) || src[j] != c || c == '\'' && j != i+2 {
					break scan
				}
			}
			tag = scanner.String
			if c == '\'' {
				tag = scanner.Char
			}
			j++
		case j < len(src) && scriptPair(src[i:j+1]):
			j++
			if checked && j < len(src) && (c == '<' || c == '>') && src[i+1] == c && src[j] == '=' {
				j++
			}
		}
		s := src[i:j]
		if tag == scanner.Int && len(s) > 2 && s[len(s)-2:] == "ll" {
			s = s[:len(s)-2] + "LL"
		}
		tokens = append(tokens, token{sourcePosition(line, i-start+1), s, tag})
		i = j
	}
	if len(src) == 0 || len(tokens) >= maxOps*4 {
		return scanTokens(src, checked, false, tokens[:0], false, 1, 1)
	}
	if i == len(src) {
		return append(tokens, token{position: sourcePosition(line, i-start+1), tag: scanner.EOF}), regions
	}
	return scanTokens(src[i:], checked, false, tokens, regions, line, i-start+1)
}
