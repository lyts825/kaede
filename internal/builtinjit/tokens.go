package builtinjit

import (
	"strings"
	"text/scanner"
)

type token struct {
	position
	s   string
	tag rune
}

func tokenize(source string, checked, interactive bool) ([]token, bool) {
	if len(source) > MaxSource {
		position{1, 1}.fail("source exceeds %d bytes", MaxSource)
	}
	// Short expressions are dense. Leave less unused space for files
	// with indentation and comments, keeping the initial size bounded.
	hint := len(source)*3/5 + 4
	if !interactive && len(source) >= 128 {
		hint = len(source)*2/3 + 4
		if strings.IndexByte(source[:128], '\n') >= 0 {
			hint = len(source)/3 + 8
		}
	}
	tokens := make([]token, 0, min(hint, 256))
	if !interactive {
		return scriptTokens(source, checked, tokens)
	}
	return scanTokens(source, checked, true, tokens, false, 1, 1)
}

// The REPL owns its spellings. File inputs can share their immutable
// source with the scanner, including an already tokenized ASCII prefix.
func scanTokens(source string, checked, interactive bool, tokens []token, regions bool, line, column int) ([]token, bool) {
	pos := func(y, x int) position {
		if y == 1 {
			x += column - 1
		}
		return sourcePosition(y+line-1, x)
	}
	var lex scanner.Scanner
	lex.Init(strings.NewReader(source))
	lex.Mode = scanner.ScanIdents | scanner.ScanInts | scanner.ScanFloats | scanner.ScanStrings | scanner.ScanChars | scanner.ScanComments | scanner.SkipComments
	lex.Error = func(s *scanner.Scanner, msg string) {
		p := s.Pos()
		pos(p.Line, p.Column).fail("%s", msg)
	}
	for {
		tag := lex.Scan()
		t := token{position: pos(lex.Line, lex.Column), tag: tag}
		// A script owns its source until execution finishes. REPL names
		// and function bodies may survive for much longer than one input.
		if interactive {
			t.s = lex.TokenText()
		} else if tag != scanner.EOF {
			t.s = source[lex.Offset:lex.Pos().Offset]
		}
		if len(tokens) >= maxOps*4 {
			t.fail("too many tokens")
		}
		if tag == scanner.EOF {
			return append(tokens, t), regions
		}
		if tag > 0 {
			if i := lex.Offset; i+2 <= len(source) {
				if pair := source[i : i+2]; scriptPair(pair) {
					lex.Next()
					t.s = pair
					if checked && (pair == "<<" || pair == ">>") && lex.Peek() == '=' {
						lex.Next()
						t.s = source[i : i+3]
					}
					if interactive {
						t.s = strings.Clone(t.s)
					}
				}
			}
		} else if checked && tag == scanner.Ident && !regions {
			regions = regionName(t.s)
		} else if checked && tag == scanner.Int {
			n := 0
			for n < 3 && strings.ContainsRune("uUlL", lex.Peek()) {
				lex.Next()
				n++
			}
			if n > 0 {
				t.s = source[lex.Offset:lex.Pos().Offset]
				if interactive {
					t.s = strings.Clone(t.s)
				}
			}
			// A shared token stream may later be read by the legacy parser.
			if strings.HasSuffix(t.s, "ll") {
				t.s = t.s[:len(t.s)-2] + "LL"
			}
		} else if tag == scanner.Int && (lex.Peek() == 'l' || lex.Peek() == 'L') {
			suffix := lex.Next()
			if lex.Peek() != suffix {
				t.fail("use the LL suffix for long integer literals")
			}
			lex.Next()
			if interactive || suffix == 'l' {
				t.s += "LL"
			} else {
				t.s = source[lex.Offset:lex.Pos().Offset]
			}
		}
		tokens = append(tokens, t)
	}
}

func (c *compiler) here() token { return c.tokens[0] }
func (c *compiler) pop() token {
	t := c.here()
	if t.tag == scanner.EOF {
		t.fail("unexpected end of source")
	}
	c.tokens = c.tokens[1:]
	return t
}

func (c *compiler) accept(s string) bool {
	if c.here().s != s {
		return false
	}
	c.pop()
	return true
}

func (c *compiler) expect(s string) {
	if !c.accept(s) {
		c.here().fail("expected %q, got %q", s, c.here().s)
	}
}

func (c *compiler) name() token {
	t := c.pop()
	if t.tag != scanner.Ident || isType(t.s) {
		t.fail("expected an identifier, got %q", t.s)
	}
	switch t.s {
	case "true", "false", "if", "else", "while", "for", "return", "break", "continue", "const", "void", "std", "using", "namespace", "static", "unsigned", "float", "char", "short", "switch", "case", "default", "do", "class", "struct", "new", "delete", "nullptr", "this", "sizeof", "template", "enum", "union", "goto", "typedef", "constexpr", "typename", "extern", "inline", "volatile", "signed", "static_cast":
		t.fail("cannot use %q as a variable or function name", t.s)
	}
	return t
}

func (c *compiler) enter() {
	c.depth++
	if c.depth > maxDepth {
		c.here().fail("syntax nesting exceeds %d levels", maxDepth)
	}
}

func (c *compiler) leave() { c.depth-- }
