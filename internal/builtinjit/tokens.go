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

// 复用标准库的注释、字符串和位置处理。只合并源码中相邻的运算符。
// Reuse comment, literal and position handling. Combine operators only when contiguous.
func tokenize(source string, checked, interactive bool) ([]token, bool) {
	if len(source) > MaxSource {
		position{1, 1}.fail("源码超过 %d 字节", MaxSource)
	}
	var lex scanner.Scanner
	lex.Init(strings.NewReader(source))
	lex.Mode = scanner.ScanIdents | scanner.ScanInts | scanner.ScanFloats | scanner.ScanStrings | scanner.ScanChars | scanner.ScanComments | scanner.SkipComments
	lex.Error = func(s *scanner.Scanner, msg string) {
		p := s.Pos()
		sourcePosition(p.Line, p.Column).fail("%s", msg)
	}
	// Dense expressions often have about three tokens per five bytes. Bound the
	// initial reservation so a long comment cannot inflate a REPL input.
	tokens := make([]token, 0, min(len(source)*3/5+4, 256))
	regions := false
	for {
		tag := lex.Scan()
		t := token{position: sourcePosition(lex.Line, lex.Column), tag: tag}
		// A script owns its source until execution finishes. REPL names
		// and function bodies may survive for much longer than one input.
		if interactive {
			t.s = lex.TokenText()
		} else if tag != scanner.EOF {
			t.s = source[lex.Offset:lex.Pos().Offset]
		}
		if len(tokens) >= maxOps*4 {
			t.fail("词法单元过多")
		}
		if tag == scanner.EOF {
			return append(tokens, t), regions
		}
		if tag > 0 {
			if i := lex.Offset; i+2 <= len(source) {
				switch pair := source[i : i+2]; pair {
				case "++", "--", "+=", "-=", "*=", "/=", "%=", "<=", ">=", "==", "!=", "&&", "||", "::", "<<", ">>", "&=", "|=", "^=":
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
			switch t.s {
			case "void", "new", "delete", "malloc", "calloc", "realloc", "free", "make_unique", "make_unique_for_overwrite", "unique_ptr":
				regions = true
			}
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
				t.fail("长整数请使用 LL 后缀")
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
		t.fail("源码意外结束")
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
		c.here().fail("需要 %q，读到 %q", s, c.here().s)
	}
}

func (c *compiler) name() token {
	t := c.pop()
	if t.tag != scanner.Ident || isType(t.s) {
		t.fail("需要标识符，读到 %q", t.s)
	}
	switch t.s {
	case "true", "false", "if", "else", "while", "for", "return", "break", "continue", "const", "void", "std", "using", "namespace", "static", "unsigned", "float", "char", "short", "switch", "case", "default", "do", "class", "struct", "new", "delete", "nullptr", "this", "sizeof", "template", "enum", "union", "goto", "typedef", "constexpr", "typename", "extern", "inline", "volatile", "signed", "static_cast":
		t.fail("不能将 %q 用作变量或函数名", t.s)
	}
	return t
}

func (c *compiler) enter() {
	c.depth++
	if c.depth > maxDepth {
		c.here().fail("语法嵌套超过 %d 层", maxDepth)
	}
}

func (c *compiler) leave() { c.depth-- }
