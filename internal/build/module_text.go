// module_text.go 提供预处理 C++ 文本的轻量词法分析与模块声明解析器，用于回退扫描与 SDK 接口复核。
// module_text.go provides a lightweight lexer and module-declaration parser for preprocessed C++ text, supporting fallback scanning and SDK interface verification.

package build

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// scanPreprocessedModule 从预处理后的有效词法单元中提取模块关系，
// 也处理以文本方式包含的头文件中的声明。
// scanPreprocessedModule extracts module declarations and imports from active tokens in preprocessed output, including textually included headers.
func scanPreprocessedModule(input io.Reader) (moduleUnit, error) {
	reader := bufio.NewReader(input)
	var lexer moduleLexer
	var scan moduleStatements
	for {
		line, err := reader.ReadString('\n')
		if parseErr := lexer.line(line, scan.token); parseErr != nil {
			return moduleUnit{}, parseErr
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return moduleUnit{}, err
		}
	}
	scan.unit.requires = unique(scan.unit.requires)
	return scan.unit, nil
}

// moduleLineMarker 解析预处理器行标记，跳过文件名内的转义引号，
// 区分进入头文件和返回上级文件的标志。
// moduleLineMarker parses a preprocessor line marker while skipping escaped quotes in filenames, returning flags for entering or leaving an included file.
func moduleLineMarker(line string) (enter, leave, marker bool) {
	line = strings.TrimSpace(line)
	value, directive := strings.CutPrefix(line, "#")
	if !directive {
		return false, false, false
	}
	value = strings.TrimSpace(value)
	fields := strings.Fields(value)
	if len(fields) < 2 {
		return false, false, false
	}
	if _, err := strconv.ParseUint(fields[0], 10, 64); err != nil {
		return false, false, false
	}
	value = strings.TrimSpace(value[len(fields[0]):])
	// 行标记格式为 `# <line> "<filename>" [flags...]`；flags 中 1 表示进入包含文件，2 表示返回上级文件。
	// Line markers follow `# <line> "<filename>" [flags...]`, where flag 1 enters an include and flag 2 leaves back to the parent file.
	if value[0] != '"' {
		return false, false, false
	}
	pos := 1
	for pos < len(value) {
		switch value[pos] {
		case '"':
			for _, flag := range strings.Fields(value[pos+1:]) {
				enter = enter || flag == "1"
				leave = leave || flag == "2"
			}
			return enter, leave, true
		case '\\':
			// 跳过文件名里的转义字符（如 \" 或 \\），防止提前结束引号扫描。
			// Skip escaped characters inside the filename (such as \" or \\) so scanning does not stop early.
			pos++
		}
		pos++
	}
	return false, false, false
}

// moduleLexer 保存跨行的原始字符串结束符和块注释状态，避免在文字内容中误认模块声明。
// moduleLexer tracks multi-line raw-string delimiters and block comments so module-like text inside literals or comments is ignored.
type moduleLexer struct {
	rawEnd  string // 非空表示正处于原始字符串内，保存期望的闭分隔符 `)<delim>"` / Closing raw-string delimiter `)<delim>"` when inside a raw string
	comment bool   // 为 true 表示正处于跨行 /* ... */ 块注释内 / True when inside a multi-line /* ... */ block comment
}

// moduleLiteral 用单一标记代替完整字面量，
// 保留其语法位置并避免解析跨行原始字符串里的关键词。
// moduleLiteral substitutes a single placeholder token for string/char literals, preserving syntactic position without parsing keywords inside them.
const moduleLiteral = "\x00literal"

// line 从一行预处理结果中发出标识符和标点。跳过注释与指令，按实际分隔符恢复跨行状态。
// line emits identifiers and punctuation from one preprocessed line, skipping comments and directives while updating multi-line lexer state.
func (l *moduleLexer) line(line string, emit func(string) error) error {
	for line != "" {
		// 先延续上一行未闭合的原始字符串或块注释状态，闭合后再继续正常切分。
		// Continue any unclosed raw string or block comment from previous lines before normal tokenization.
		if l.rawEnd != "" {
			at := strings.Index(line, l.rawEnd)
			if at < 0 {
				return nil
			}
			line, l.rawEnd = line[at+len(l.rawEnd):], ""
			continue
		}
		if l.comment {
			at := strings.Index(line, "*/")
			if at < 0 {
				return nil
			}
			line, l.comment = line[at+2:], false
			continue
		}
		line = strings.TrimLeftFunc(line, unicode.IsSpace)
		switch {
		case line == "", strings.HasPrefix(line, "//"), line[0] == '#':
			return nil
		case strings.HasPrefix(line, "/*"):
			line, l.comment = line[2:], true
			continue
		}
		if prefix, raw := moduleQuote(line); prefix != 0 {
			if err := emit(moduleLiteral); err != nil {
				return err
			}
			if raw {
				// 从起始引号后提取自定义分隔符直至 "("，拼出对应的结束标记。
				// Extract the custom raw-string delimiter up to "(" and construct its matching closing token.
				line = line[prefix:]
				delimiter, rest, ok := strings.Cut(line, "(")
				if !ok {
					return nil
				}
				line, l.rawEnd = rest, ")"+delimiter+"\""
			} else {
				line = moduleQuotedRest(line, prefix)
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(line)
		if moduleIdentStart(r) {
			for size < len(line) {
				next, width := utf8.DecodeRuneInString(line[size:])
				if !moduleIdentContinue(next) {
					break
				}
				size += width
			}
		} else if unicode.IsDigit(r) {
			// C++ 数字中的单引号是数位分隔符，需随数字一起消费，不能当作字符字面量起点。
			// Single quotes inside C++ numeric literals are digit separators and must be consumed as part of the number.
			for size < len(line) {
				next, width := utf8.DecodeRuneInString(line[size:])
				if !moduleIdentContinue(next) && next != '\'' && next != '.' {
					break
				}
				size += width
			}
		}
		if err := emit(line[:size]); err != nil {
			return err
		}
		line = line[size:]
	}
	return nil
}

// moduleQuote 识别带编码前缀的字符串和字符字面量，
// 返回含起始引号的字节数及是否为原始字符串。
// moduleQuote recognizes encoded string and character literal prefixes, returning the prefix length including the opening quote and whether it is a raw string.
func moduleQuote(line string) (prefix int, raw bool) {
	for _, start := range []string{`R"`, `u8R"`, `uR"`, `UR"`, `LR"`} {
		if strings.HasPrefix(line, start) {
			return len(start), true
		}
	}
	for _, start := range []string{`"`, `u8"`, `u"`, `U"`, `L"`, `'`, `u8'`, `u'`, `U'`, `L'`} {
		if strings.HasPrefix(line, start) {
			return len(start), false
		}
	}
	return 0, false
}

// moduleQuotedRest 跳过普通字面量和其中的转义字符，返回闭引号之后的文本。
// moduleQuotedRest skips a regular quoted literal including backslash escapes and returns the remaining text after the closing quote.
func moduleQuotedRest(line string, prefix int) string {
	quote := line[prefix-1]
	for pos := prefix; pos < len(line); pos++ {
		if line[pos] == quote {
			return line[pos+1:]
		}
		if line[pos] == '\\' {
			pos++
		}
	}
	return ""
}

// moduleStatements 只为可能的顶层模块声明暂存词法单元。
// member 记录所属模块以解析相对分区名。
// moduleStatements buffers tokens only for potential top-level module declarations; member tracks the owning module to resolve relative partition names.
type moduleStatements struct {
	unit     moduleUnit // 汇总出的模块提供与导入信息 / Accumulated module provides/requires record
	member   string     // 当前翻译单元通过 module 声明所属的完整模块名（可含分区）/ Full module name (possibly partitioned) declared by this unit
	depth    int        // 当前花括号嵌套深度，仅 depth == 0 才解析顶层模块声明 / Current brace nesting depth; only depth 0 is parsed
	ordinary bool       // 当前语句首词已排除 module/import/export，后续直跳过到分号或右花括号 / True once a statement cannot start a module declaration
	tokens   []string   // 当前候选语句已收集的词法单元 / Buffered tokens for the current candidate statement
}

// token 跟踪花括号深度，在顶层分号处提交一条候选声明，其他普通语句不累积内容。
// token tracks brace nesting and commits candidate declarations at top-level semicolons while ignoring ordinary statements.
func (s *moduleStatements) token(token string) error {
	// Clang 23 使用保留字保存预处理后的模块语义。将其还原成旧版 Clang 和 Zig 使用的关键词。
	// Clang 23 preserves preprocessed module semantics with reserved keywords; normalize them back to standard module/import tokens.
	switch token {
	case "__preprocessed_module":
		token = "module"
	case "__preprocessed_import":
		token = "import"
	}
	switch token {
	case "{":
		s.depth++
		s.tokens = s.tokens[:0]
	case "}":
		if s.depth > 0 {
			s.depth--
		}
		s.ordinary = false
	case ";":
		if s.depth == 0 {
			err := s.statement()
			s.tokens = s.tokens[:0]
			s.ordinary = false
			return err
		}
	default:
		if s.depth != 0 || s.ordinary {
			return nil
		}
		if len(s.tokens) == 0 && token != "module" && token != "import" && token != "export" {
			s.ordinary = true
			return nil
		}
		s.tokens = append(s.tokens, token)
	}
	return nil
}

// statement 解析可选的 export 和属性，区分提供模块、导入模块及分区引用，
// 拒绝不支持的头文件单元。
// statement parses optional export and C++ attributes, classifies module declarations/imports/partitions, and rejects unsupported header-unit imports.
func (s *moduleStatements) statement() error {
	tokens := s.tokens
	exported := len(tokens) != 0 && tokens[0] == "export"
	if exported {
		tokens = tokens[1:]
	}
	if len(tokens) < 2 {
		return nil
	}
	// 截断末尾的 C++ 属性 [[...]]，避免属性内容干扰模块名解析。
	// Strip trailing C++ [[...]] attributes so they do not interfere with module name parsing.
	for i := 1; i < len(tokens)-1; i++ {
		if tokens[i] == "[" && tokens[i+1] == "[" {
			tokens = tokens[:i]
			break
		}
	}
	directive := tokens[0]
	if directive != "module" && directive != "import" || len(tokens) < 2 {
		return nil
	}
	// import <header> 与 import "header" 均属于头文件单元导入，当前不支持。
	// Both import <header> and import "header" are header-unit imports, which are unsupported.
	if directive == "import" && (tokens[1] == "<" || tokens[1] == moduleLiteral) {
		return fmt.Errorf("MODULE_UNSUPPORTED: header-unit imports are unsupported")
	}
	name, relative := moduleNameTokens(tokens[1:])
	if name == "" {
		return nil
	}
	if directive == "import" {
		if relative {
			// 相对分区导入（如 import :part;）继承当前所属模块的主模块名。
			// Relative partition imports (e.g., import :part;) inherit the primary module name of s.member.
			primary, _, _ := strings.Cut(s.member, ":")
			if primary == "" {
				return fmt.Errorf("relative module partition :%s requires a containing module", name)
			}
			name = primary + ":" + name
		}
		s.unit.requires = append(s.unit.requires, name)
		return nil
	}
	// module :private 标记当前接口的私有片段。具名分区声明必须显式给出主模块名。
	// module :private marks the private module fragment; named partition declarations must spell the primary module name explicitly.
	if relative {
		return nil
	}
	if s.member != "" {
		return fmt.Errorf("multiple named module declarations %q and %q", s.member, name)
	}
	s.member = name
	if exported || strings.Contains(name, ":") {
		s.unit.provides, s.unit.exported = name, exported
	} else {
		// 非分区实现单元隐式导入主接口，即使源码中没有单独的 import 声明也要记录这条边。
		// Non-partition implementation units implicitly import the primary interface even without an explicit import statement.
		s.unit.requires = append(s.unit.requires, name)
	}
	return nil
}

// moduleNameTokens 按标识符与分隔符交替的规则重组模块名。最多允许一个分区分隔符，
// 并单独标识相对分区。
// moduleNameTokens reconstructs a module name from alternating identifiers and separators, allowing at most one partition colon and flagging relative partitions.
func moduleNameTokens(tokens []string) (name string, relative bool) {
	if len(tokens) == 0 {
		return "", false
	}
	if tokens[0] == ":" {
		relative, tokens = true, tokens[1:]
	}
	partition := relative
	// 去掉可选的前导 ":" 后，偶数位必须是标识符，奇数位必须是 "." 或至多一次 ":"；
	// 最终长度为偶数说明以分隔符结尾，视为非法。
	// After any leading ":", even positions must be identifiers and odd positions "." or at most one ":"; an even final length means a trailing separator.
	for i, token := range tokens {
		if i%2 == 0 {
			if !validModuleIdentifier(token) {
				return "", false
			}
			continue
		}
		if token == ":" && !partition {
			partition = true
		} else if token != "." {
			return "", false
		}
	}
	if len(tokens)%2 == 0 {
		return "", false
	}
	return strings.Join(tokens, ""), relative
}

// validModuleName 分别检查主模块和可选分区中以点分隔的每一段，不接受空段。
// validModuleName validates each dot-separated identifier segment of the primary module name and optional partition, rejecting empty segments.
func validModuleName(name string) bool {
	primary, partition, qualified := strings.Cut(name, ":")
	valid := func(value string) bool {
		for _, component := range strings.Split(value, ".") {
			if !validModuleIdentifier(component) {
				return false
			}
		}
		return true
	}
	return valid(primary) && (!qualified || valid(partition))
}

// validModuleIdentifier 逐个 Unicode 码点检查模块名的单段标识符，
// 对首字符施加更严格的限制。
// validModuleIdentifier checks a single module identifier rune by rune, enforcing stricter rules for the leading code point.
func validModuleIdentifier(value string) bool {
	first, size := utf8.DecodeRuneInString(value)
	if !moduleIdentStart(first) {
		return false
	}
	for _, next := range value[size:] {
		if !moduleIdentContinue(next) {
			return false
		}
	}
	return true
}

// moduleIdentStart 允许下划线和 Unicode 字母作为标识符首字符。
// moduleIdentStart allows underscores and Unicode letters as the initial character of a module identifier.
func moduleIdentStart(r rune) bool {
	return r == '_' || unicode.IsLetter(r)
}

// moduleIdentContinue 在首字符集合之外允许数字和组合标记出现在标识符后部。
// moduleIdentContinue extends moduleIdentStart with digits and combining marks for subsequent characters of a module identifier.
func moduleIdentContinue(r rune) bool {
	return moduleIdentStart(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}
