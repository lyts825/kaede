// C/C++ 预处理词法扫描器：提取宏定义、包含指令、条件表达式、时间宏与原始字符串边界。
// C/C++ preprocessor lexer and scanner extracting macro definitions, include directives, conditions, time macros, and raw string bounds.

package actioncache

import (
	"sort"
	"strings"
)

// ppToken 保存预处理记号和前导空白。空白会影响函数式宏识别和头文件拼写，
// unresolved 标记可能还会由编译器替换的名称。
// ppToken stores a preprocessor token, whether leading whitespace preceded it, and whether the compiler may still substitute it.
type ppToken struct {
	text       string // 记号原始文本；双字符 "%:%:" 会被规范化为 "##"。 / Raw token text; digraph "%:%:" is normalized to "##".
	space      bool   // 该记号前是否存在空白或块注释（决定 #define 后的 "(" 是否为形参表）。 / Preceded by whitespace or block comment (determines function-like macro "(").
	unresolved bool   // 标记可能由编译器驱动预定义、但当前未知取值的名称。 / Marks names possibly predefined by the compiler driver with unknown values.
}

// ppMacro 保留一个可能生效的宏定义。无法可靠拆分参数时标为 opaque，
// 只有不依赖参数内容的特例可以继续分析。
// ppMacro captures a candidate macro definition; opaque is set when parameters cannot be reliably parsed.
type ppMacro struct {
	name     string    // 宏名。 / Macro identifier name.
	params   []string  // 函数式宏的有序形参名列表。 / Ordered parameter names for function-like macros.
	body     []ppToken // 替换体记号序列。 / Replacement-list token sequence.
	function bool      // 是否为函数式宏。 / Whether this macro is function-like.
	opaque   bool      // 形参表不平衡或含非简单标识符（如可变参数 ...）时置为 true。 / True when parameter list is unbalanced or contains non-identifiers (e.g. ...).
}

// ppInclude 记录一次文件查找的原始操作数、所在分支的条件栈和是否使用 include_next。
// ppInclude records an include-like directive's raw operand tokens, enclosing guard stack, and whether it is #include_next.
type ppInclude struct {
	operand []ppToken   // 指令名后的原始操作数记号。 / Raw operand tokens following the directive keyword.
	guards  [][]ppToken // 该指令所在嵌套条件栈的快照（未知条件以 nil 占位）。 / Snapshot of enclosing conditional guards (nil for unknown branches).
	next    bool        // 是否为 #include_next。 / Whether the directive is #include_next.
}

// ppSource 汇总一个文件中可能影响依赖选择和可复现性的词法信息，供不同编译环境分别验证。
// ppSource summarizes lexical preprocessor facts that may affect dependency selection or reproducibility across compilation environments.
type ppSource struct {
	macros      []ppMacro   // 文件中收集到的全部可能生效的 #define 定义。 / All candidate #define definitions collected from the file.
	includes    []ppInclude // 收集到的 #include/#include_next/#import/#embed 指令。 / Collected #include/#include_next/#import/#embed directives.
	conditions  [][]ppToken // #if 与 #elif 的条件表达式记号（用于探测 __has_include 等）。 / #if and #elif condition token slices (scanned for __has_include probes).
	volatile    bool        // 是否出现 __DATE__/__TIME__/__TIMESTAMP__。 / True if __DATE__/__TIME__/__TIMESTAMP__ appeared.
	unsupported bool        // 是否遇到未闭合块注释或非法原始字符串字面量。 / True if an unterminated block comment or invalid raw string was encountered.
}

// scanPreprocessor 只分析依赖验证需要的预处理记号。
// 实际启用了哪些分支和头文件仍由编译器决定，并通过依赖文件记录。扫描器额外检查可能改变查找结果的拼写。
// scanPreprocessor scans only the tokens needed for dependency verification; if "??" appears, it unions trigraph-disabled and trigraph-enabled passes.
func scanPreprocessor(data string) ppSource {
	// 仅剥离 UTF-8 BOM；若含 "??" 则同时按开启和关闭三字符组各扫一遍，取保守并集。
	// Strip only a UTF-8 BOM; if "??" is present, scan with trigraphs off and on and merge conservatively.
	data = strings.TrimPrefix(data, "\ufeff")
	source := scanPreprocessorTokens(data, false)
	if strings.Contains(data, "??") {
		// 三字符组是否生效取决于语言模式。若要跳过预处理并恢复缓存，两种解释下的查找都必须可跟踪。
		// Trigraph interpretation depends on language mode, so lookups under both interpretations must remain trackable.
		old := scanPreprocessorTokens(data, true)
		source.macros = append(source.macros, old.macros...)
		source.includes = append(source.includes, old.includes...)
		source.conditions = append(source.conditions, old.conditions...)
		source.volatile = source.volatile || old.volatile
		source.unsupported = source.unsupported || old.unsupported
	}
	return source
}

// scanPreprocessorTokens 按逻辑行识别以井号或其替代拼写开头的指令，普通代码也要检查时间相关宏。
// scanPreprocessorTokens collects directives starting with "#" or "%:" per logical line and flags time-dependent macros anywhere in the file.
func scanPreprocessorTokens(data string, trigraphs bool) ppSource {
	lexer := newPPLexer(data, trigraphs)
	var source ppSource
	var line []ppToken
	var guards [][]ppToken
	atStart, directive := true, false
	for {
		token := lexer.next()
		switch token.text {
		case "", "\n":
			// 逻辑行结束时提交指令并重置行首状态（行注释停在 '\n' 前，确保此处仍能闭合指令）。
			// Commit the directive at logical-line end and reset line-start state (line comments stop before '\n').
			if directive {
				guards = source.directive(line, guards)
			}
			line = nil
			atStart, directive = true, false
		default:
			if atStart {
				// 兼容 C/C++ 双字符 "%:" 作为预处理指令起始符 "#"。
				// Accept the C/C++ digraph "%:" as an alternative spelling for "#".
				directive = token.text == "#" || token.text == "%:"
				atStart = false
				if directive {
					continue
				}
			}
			if directive {
				line = append(line, token)
			}
			// 时间相关宏无论出现在指令还是普通代码中都视为不可复现。
			// Time-dependent macros mark the file volatile whether inside directives or regular code.
			if timeMacro(token.text) {
				source.volatile = true
			}
		}
		if token.text == "" {
			break
		}
	}
	source.unsupported = lexer.invalid
	return source
}

// directive 按条件编译的嵌套深度维护守卫条件，保存包含指令时复制当前栈。
// 不能直接推断真假关系的分支保留空条件，交给后续保守检查。
// directive updates the conditional guard stack, snapshots guards onto include-like directives, and records #if/#elif/#define entries.
func (s *ppSource) directive(tokens []ppToken, guards [][]ppToken) [][]ppToken {
	if len(tokens) == 0 {
		return guards
	}
	switch tokens[0].text {
	case "include", "include_next", "import", "embed":
		// 复制当前条件栈快照，防止后续 #elif/#else/#endif 改写已保存指令的守卫。
		// Clone the guard stack snapshot so later #elif/#else/#endif directives cannot mutate saved guards.
		s.includes = append(s.includes, ppInclude{operand: tokens[1:], guards: append([][]ppToken(nil), guards...), next: tokens[0].text == "include_next"})
	case "if":
		s.conditions = append(s.conditions, tokens[1:])
		guards = append(guards, tokens[1:])
	case "ifdef":
		guards = append(guards, tokens)
	case "ifndef":
		guards = append(guards, nil)
	case "elif", "elifdef", "elifndef", "else":
		if len(guards) == 0 {
			break
		}
		guards[len(guards)-1] = nil
		if tokens[0].text == "elif" {
			s.conditions = append(s.conditions, tokens[1:])
			guards[len(guards)-1] = tokens[1:]
		}
	case "endif":
		if len(guards) > 0 {
			guards = guards[:len(guards)-1]
		}
	case "define":
		if m, ok := readPPMacro(tokens[1:]); ok {
			s.macros = append(s.macros, m)
		}
	}
	return guards
}

// timeMacro 识别随构建时刻或文件时间变化的预定义宏，避免只凭源码摘要推断可复现性。
// timeMacro reports whether s is a build-time or file-timestamp macro (__DATE__, __TIME__, or __TIMESTAMP__).
func timeMacro(s string) bool {
	return s == "__DATE__" || s == "__TIME__" || s == "__TIMESTAMP__"
}

// readPPMacro 区分对象式和函数式宏。只有紧随名称、前面没有空白的左括号才引入形参表。
// readPPMacro parses object-like and function-like #define directives; only a "(" with no leading whitespace introduces parameters.
func readPPMacro(tokens []ppToken) (ppMacro, bool) {
	if len(tokens) == 0 || !ppName(tokens[0].text) {
		return ppMacro{}, false
	}
	m := ppMacro{name: tokens[0].text, body: tokens[1:]}
	if len(m.body) == 0 || m.body[0].text != "(" || m.body[0].space {
		return m, true
	}
	params, end, ok := ppArguments(m.body)
	m.function = true
	m.opaque = !ok
	if ok {
		m.body = m.body[end:]
		for _, param := range params {
			if len(param) != 1 || !ppName(param[0].text) {
				m.opaque = true
				continue
			}
			m.params = append(m.params, param[0].text)
		}
	}
	return m, true
}

// ppArguments 在配对的括号内按最外层逗号拆分参数，返回右括号后的索引。
// 嵌套调用中的逗号属于内层表达式，括号不平衡时放弃解析。
// ppArguments splits a balanced parenthesized argument list on top-level commas and returns the index right after ")".
func ppArguments(tokens []ppToken) ([][]ppToken, int, bool) {
	if len(tokens) == 0 || tokens[0].text != "(" {
		return nil, 0, false
	}
	var args [][]ppToken
	start, depth := 1, 0
	for i, token := range tokens[1:] {
		i++
		switch token.text {
		case "(":
			depth++
		case ")":
			if depth == 0 {
				// 空参数列表 "()" 返回零个参数；"(,)" 或 "(a,)" 等仍保留末尾空参数项。
				// Empty "()" yields zero arguments; "(,)" or "(a,)" preserves trailing empty arguments.
				if i != start || len(args) != 0 {
					args = append(args, tokens[start:i])
				}
				return args, i + 1, true
			}
			depth--
		case ",":
			if depth == 0 {
				args = append(args, tokens[start:i])
				start = i + 1
			}
		}
	}
	return nil, 0, false
}

// ppLexer 同时保留原始源码和处理过续行的文本。普通记号从后者读取，原始字符串需回到前者寻找边界。
// ppLexer holds both raw source and trigraph/line-splice-normalized text so raw string literals can be bounded against the original source.
type ppLexer struct {
	source, text string       // source 为原始文本；text 为按需替换三字符组并移除续行后的逻辑文本。 / Original source and logical text after optional trigraphs and splice removal.
	positions    []ppPosition // text→source 偏移差值的稀疏变化点（按单调递增排列）。 / Sparse monotonic offset-delta anchors mapping text offsets back to source.
	pos          int          // 当前在 text 中的读取游标。 / Current read cursor inside text.
	invalid      bool         // 遇到无法可靠定界的语法构造（如未闭合注释/原始字符串）时置为 true。 / True after an unterminated comment or invalid raw string literal.
}

// ppPosition 仅在续行删除或三字符组转换改变偏移量时记录坐标，避免为每个普通字节保存位置。
// ppPosition records an offset anchor only where splice removal or trigraph conversion shifts text vs. source positions.
type ppPosition struct{ text, source int }

// newPPLexer 先按需解释三字符组，再移除反斜杠续行。没有转换时直接复用原始文本。
// newPPLexer optionally translates trigraphs and removes backslash-newline splices, reusing data directly when no transform applies.
func newPPLexer(data string, trigraphs bool) ppLexer {
	lexer := ppLexer{source: data, text: data}
	// 无三字符组且无续行时零拷贝复用原字符串，positions 保持为空。
	// Zero-copy fast path when neither trigraphs nor line splices are present.
	if !trigraphs && !hasPPSplice(data) {
		return lexer
	}
	var text strings.Builder
	text.Grow(len(data))
	delta := 0
	for i := 0; i < len(data); {
		start := i
		c := data[i]
		i++
		// 先于续行检查转换三字符组，使 "??/" 先还原为反斜杠再参与逻辑行拼接。
		// Decode trigraphs before splice detection so "??/" becomes "\" and splices logical lines.
		if trigraphs && c == '?' && i+1 < len(data) && data[i] == '?' {
			if j := strings.IndexByte("=/'()!<>-", data[i+1]); j >= 0 {
				c = "#\\^[]|{}~"[j]
				i += 2
			}
		}
		if c == '\\' {
			if end := ppSpliceEnd(data, i); end != 0 {
				i = end
				continue
			}
		}
		// 仅当 source-text 偏移差值发生变化时登记映射锚点。
		// Record an anchor only when the source-to-text offset delta changes.
		if offset := start - text.Len(); offset != delta {
			lexer.positions = append(lexer.positions, ppPosition{text.Len(), start})
			delta = offset
		}
		text.WriteByte(c)
	}
	lexer.text = text.String()
	return lexer
}

// hasPPSplice 快速检查是否需要拼接逻辑行，普通路径或字符串中的单个反斜杠不会触发转换。
// hasPPSplice quickly checks whether data contains any backslash-newline splice.
func hasPPSplice(data string) bool {
	for {
		_, rest, found := strings.Cut(data, "\\")
		if !found {
			return false
		}
		if ppSpliceEnd(rest, 0) != 0 {
			return true
		}
		data = rest
	}
}

// ppSpliceEnd 从反斜杠后跳过允许的空白，遇到换行时返回续行后的首字节位置，否则返回 0。
// ppSpliceEnd skips horizontal/CR whitespace after a backslash and returns the byte index after "\n", or 0 if not a splice.
func ppSpliceEnd(data string, start int) int {
	for start < len(data) {
		switch data[start] {
		case ' ', '\t', '\r':
			start++
		case '\n':
			return start + 1
		default:
			return 0
		}
	}
	return 0
}

// next 读取下一个记号。注释按空白处理，换行仍用于划分指令。
// 字面量整体跳过，防止把字符串或注释里的井号解释成预处理指令。
// next returns the next token; comments act as whitespace while newlines delimit directives and literals are skipped as single tokens.
func (l *ppLexer) next() ppToken {
	space := false
	for l.pos < len(l.text) {
		start := l.pos
		rest := l.text[start:]
		c := rest[0]
		l.pos++
		switch {
		case c == ' ' || c == '\t' || c == '\v' || c == '\f' || c == '\r':
			space = true
			continue
		case strings.HasPrefix(rest, "//"):
			// 行注释停在换行符之前，保留 '\n' 以便上层正确结束预处理指令。
			// Stop line comments before '\n' so the caller still closes the directive.
			l.pos = len(l.text)
			if end := strings.IndexByte(rest, '\n'); end >= 0 {
				l.pos = start + end
			}
			continue
		case strings.HasPrefix(rest, "/*"):
			// 块注释按单个空白分隔记号；未闭合时标记 invalid 以阻止跳过依赖检查。
			// Treat block comments as whitespace; unterminated comments mark the lexer invalid.
			space = true
			if end := strings.Index(rest[2:], "*/"); end >= 0 {
				l.pos = start + end + 4
				continue
			}
			l.invalid, l.pos = true, len(l.text)
			continue
		case c == '"' || c == '\'':
			l.readQuote(c)
		case '0' <= c && c <= '9' || c == '.' && len(rest) > 1 && '0' <= rest[1] && rest[1] <= '9':
			l.readNumber()
		case isPPWord(c):
			for l.pos < len(l.text) && isPPWord(l.text[l.pos]) {
				l.pos++
			}
			word := l.text[start:l.pos]
			if l.pos < len(l.text) && l.text[l.pos] == '"' && rawPrefix(word) {
				l.readRawQuote()
			}
		case strings.HasPrefix(rest, "%:%:"):
			// 双字符拼接符统一归并到 "##"，简化后续宏展开与拼接判断。
			// Normalize the digraph paste operator "%:%:" to "##" for downstream macro expansion.
			l.pos += 3
			return ppToken{text: "##", space: space}
		case strings.HasPrefix(rest, "##") || strings.HasPrefix(rest, "%:"):
			l.pos++
		}
		return ppToken{text: l.text[start:l.pos], space: space}
	}
	return ppToken{}
}

// readQuote 跳过普通字符或字符串字面量中的转义字符。遇到未闭合的行时保留换行，避免吞掉后续指令。
// readQuote consumes a character or string literal respecting escapes and stopping before '\n' if unterminated.
func (l *ppLexer) readQuote(quote byte) {
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		l.pos++
		if c == quote {
			return
		}
		if c == '\\' && l.pos < len(l.text) {
			l.pos++
		} else if c == '\n' {
			l.pos--
			break
		}
	}
	// 字面量的语法错误留给编译器报告。
	// Leave malformed-literal diagnostics to the compiler.
}

// readNumber 扫描预处理数字，接受数字分隔符和指数符号，避免将它们拆成引号或独立运算符。
// readNumber scans a preprocessing number including C++14 digit separators and exponent signs.
func (l *ppLexer) readNumber() {
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		previous := l.text[l.pos-1]
		// 接受 C++14 单引号数字分隔符（仅当其后紧跟单词字符）以及十进制/十六进制指数正负号（Ee/Pp）。
		// Accept C++14 "'" digit separators (followed by a word char) and decimal/hex exponent signs (Ee/Pp).
		if !isPPWord(c) && c != '.' &&
			!(c == '\'' && l.pos+1 < len(l.text) && isPPWord(l.text[l.pos+1])) &&
			!((c == '+' || c == '-') && strings.ContainsRune("EePp", rune(previous))) {
			return
		}
		l.pos++
	}
}

// rawPrefix 识别 C++ 原始字符串前缀，包括显式指定字符编码的形式。
// rawPrefix reports whether word is a C++ raw string literal prefix (R, u8R, uR, UR, or LR).
func rawPrefix(word string) bool {
	return word == "R" || word == "u8R" || word == "uR" || word == "UR" || word == "LR"
}

// readRawQuote 在未经续行转换的源码中按自定义分隔符定位原始字符串末尾，
// 再映射回词法扫描位置。分隔符非法或未闭合时标记输入无法验证。
// readRawQuote bounds a C++ raw string literal in the unspliced source and maps the end offset back to text.
func (l *ppLexer) readRawQuote() {
	// 原始字符串字面量不受反斜杠续行影响，必须在原始 source 中校验分隔符（最长 16 字节，禁用空白、'\'、')'）。
	// Raw string literals ignore line splices, so validate the delimiter (<=16 bytes, no whitespace/'\\' /')') in raw source.
	start := l.sourcePosition(l.pos) + 1
	rest := l.source[start:]
	open := strings.IndexByte(rest, '(')
	if open < 0 || open > 16 || strings.ContainsAny(rest[:open], " \\)\t\r\n\v\f") {
		l.invalid, l.pos = true, len(l.text)
		return
	}
	closing := ")" + rest[:open] + "\""
	end := strings.Index(rest[open+1:], closing)
	if end < 0 {
		l.invalid, l.pos = true, len(l.text)
		return
	}
	end += start + open + 1 + len(closing)
	l.pos = l.textPosition(end)
}

// sourcePosition 查找不晚于当前位置的最近一次偏移变化，将逻辑文本坐标换回原始源码坐标。
// sourcePosition maps a logical text byte offset back to the corresponding original source offset.
func (l *ppLexer) sourcePosition(pos int) int {
	// 二分查找首个 text > pos 的锚点，取其前一项的累积差值还原为原始源码偏移。
	// Binary-search the first anchor with text > pos and apply the previous anchor's cumulative delta.
	i := sort.Search(len(l.positions), func(i int) bool { return l.positions[i].text > pos })
	if i > 0 {
		previous := l.positions[i-1]
		pos += previous.source - previous.text
	}
	return pos
}

// textPosition 把源码偏移转换为逻辑文本偏移，若位置落在已移除的区域，限制到下一个有效边界。
// textPosition maps an original source byte offset to logical text, clamping removed splice regions to the next valid boundary.
func (l *ppLexer) textPosition(pos int) int {
	// 二分查找首个 source >= pos 的锚点，若落入被删续行区间则钳制到下一有效边界 l.positions[i].text。
	// Binary-search the first anchor with source >= pos and clamp positions inside deleted splices to l.positions[i].text.
	i := sort.Search(len(l.positions), func(i int) bool { return l.positions[i].source >= pos })
	if i > 0 {
		previous := l.positions[i-1]
		pos -= previous.source - previous.text
	}
	if i < len(l.positions) {
		pos = min(pos, l.positions[i].text)
	}
	return min(pos, len(l.text))
}

// isPPWord 识别可构成预处理单词的字节，非 ASCII 字节连续保留，避免截断多字节名称。
// isPPWord reports whether c is an ASCII identifier/digit/$/_ byte or a non-ASCII UTF-8 byte kept intact.
func isPPWord(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '$' || c >= 128
}

// ppName 检查记号能否作为宏名称处理，数字起始的预处理数不能参与标识符替换。
// ppName reports whether s is a valid macro identifier (non-empty word tokens not starting with an ASCII digit).
func ppName(s string) bool {
	if s == "" || '0' <= s[0] && s[0] <= '9' {
		return false
	}
	for i := range len(s) {
		if !isPPWord(s[i]) {
			return false
		}
	}
	return true
}
