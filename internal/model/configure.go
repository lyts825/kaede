// configure.go 定义配置头生成与编译环境探测模型，以及 TOML 规范化、解码和校验逻辑。
// Defines configure-header generation and probe models along with TOML normalization, decoding, and validation.

package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable"
)

// Configure 描述一次配置头生成。探测结果按宏名写入头文件，可按模板排版或向依赖方公开。
//
// Configure describes one generated configuration header. Probe results are written by
// macro name, optionally rendered via a template and exposed to dependents.
type Configure struct {
	// Header 为生成的配置头相对路径（必须为便携式 .h 文件）。
	// Header is the portable relative .h path of the generated configuration header.
	Header string `toml:"header"`
	// Public 为 true 时将生成的配置头暴露给依赖本目标的消费方。
	// Public exposes the generated configuration header to consumers of this target when true.
	Public bool `toml:"public"`
	// Probes 列出写入该配置头的探测项（数量范围 1~128，同一配置头内宏名唯一）。
	// Probes lists the probes written into this header (1 to 128 entries, unique macro names per header).
	Probes []Probe `toml:"probes"`
	// Template 为可选的包内相对模板文件路径；为空时使用默认生成格式。
	// Template is the optional package-relative template file path; empty uses the default format.
	Template string `toml:"template" json:",omitempty"`
}

// Probe 声明一项编译环境探测。Kind 决定允许提供的输入和结果形式，
// Macro 是写入配置头的名称。
//
// Probe declares a single build-environment probe. Kind determines the permitted inputs
// and output form; Macro names the preprocessor macro emitted into the header.
type Probe struct {
	// Macro 为生成头文件中待定义的预处理宏标识符。
	// Macro is the preprocessor macro identifier to define in the generated header.
	Macro string `toml:"macro"`
	// Kind 指定探测类型：header、compile、link、sizeof、endian 或 define。
	// Kind selects the probe kind: header, compile, link, sizeof, endian, or define.
	Kind string `toml:"kind"`
	// Language 指定探测源码语言："c" 或 "c++"；为空时由构建器选用默认语言。
	// Language selects the probe source language ("c" or "c++"); empty lets the builder pick the default.
	Language string `toml:"language"`
	// Header 为 header 探测必需（或 link/define/sizeof 探测可选）的头文件名。
	// Header is the header name required by header probes (and optional for link/define/sizeof probes).
	Header string `toml:"header"`
	// Code 仅用于 compile 探测，存放待编译的代码片段（上限 64 KiB，不含 NUL 字节）。
	// Code is used only by compile probes and holds the snippet to compile (at most 64 KiB, no NUL bytes).
	Code string `toml:"code"`
	// Symbol 仅用于 link 和 define 探测，指定待检查的 C 符号或宏标识符。
	// Symbol is used only by link and define probes, naming the C symbol or macro identifier to check.
	Symbol string `toml:"symbol"`
	// SystemLibraries 仅用于 link 探测，列出探测链接时附加的系统库。
	// SystemLibraries lists extra system libraries linked during link probes.
	SystemLibraries []string `toml:"system-libraries"`
	// Style 控制布尔宏输出风格："01" 或 "undef"；sizeof 探测禁止指定。
	// Style controls boolean macro emission style ("01" or "undef"); forbidden on sizeof probes.
	Style string `toml:"style" json:",omitempty"`
	// Type 仅用于 sizeof 探测，指定待计算字节大小的类型名（上限 64 KiB）。
	// Type is used only by sizeof probes, naming the type whose byte size is measured (at most 64 KiB).
	Type string `toml:"type" json:",omitempty"`
	// ByteOrder 仅用于 endian 探测，指定待核对的字节序："little" 或 "big"。
	// ByteOrder is used only by endian probes, specifying the byte order to test ("little" or "big").
	ByteOrder string `toml:"byte-order" json:",omitempty"`
}

// includeSpelling 限定可写入探测代码的头文件名，按 "/" 分隔的相对路径逐段匹配（首字符不得为点或连字符），
// 避免将引号、换行或上级目录带入 include 指令。
// includeSpelling restricts probe header names to safe slash-separated segments to keep quotes, newlines, and parent paths out of #include directives.
var includeSpelling = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*(/[A-Za-z0-9_][A-Za-z0-9_.+-]*)*$`)

// sizeofType 只允许由可选全局 "::" 前缀、标识符、作用域限定、空格/制表符分隔的修饰词和 "*" 指针标记组成的类型拼写，
// 具体类型是否存在由编译探测确认。
// sizeofType permits only qualified identifier spellings, whitespace-separated qualifiers, and "*" pointer markers; actual existence is verified by compilation.
var sizeofType = regexp.MustCompile(`^(?:::)?[A-Za-z_][A-Za-z0-9_]*(?:[ \t]*::[ \t]*[A-Za-z_][A-Za-z0-9_]*|[ \t]+[A-Za-z_][A-Za-z0-9_]*|[ \t]*\*)*$`)

// configureDocument 把可缺省的模板路径保留为指针，以区分沿用默认行为与显式指定空路径。
//
// configureDocument keeps the optional template path as a pointer to distinguish default
// behavior from an explicitly empty string, and captures raw probe documents before decoding.
type configureDocument struct {
	// Configure 为内嵌的基础配置头声明字段。
	// Configure embeds the base configuration header fields.
	Configure
	// RawTemplate 保留 template 的显式存在性以便拦截空字符串。
	// RawTemplate preserves whether template was explicitly provided so empty strings are rejected.
	RawTemplate *string `toml:"template"`
	// RawProbes 保留每个探测项的原始指针字段以区分缺省与显式空值。
	// RawProbes preserves raw pointer fields per probe to distinguish omitted keys from explicit empty values.
	RawProbes []probeDocument `toml:"probes"`
}

// probeDocument 暂存显式给出的可选值，确保不属于当前探测种类的字段不会被零值掩盖。
//
// probeDocument captures explicitly supplied optional fields so attributes belonging to
// a different probe kind cannot be hidden by Go zero values.
type probeDocument struct {
	// Probe 为内嵌的基础探测声明字段。
	// Probe embeds the base probe fields.
	Probe
	// RawStyle 暂存显式声明的 style 值。
	// RawStyle holds an explicitly declared style value.
	RawStyle *string `toml:"style"`
	// RawType 暂存显式声明的 type 值。
	// RawType holds an explicitly declared type value.
	RawType *string `toml:"type"`
	// RawByteOrder 暂存显式声明的 byte-order 值。
	// RawByteOrder holds an explicitly declared byte-order value.
	RawByteOrder *string `toml:"byte-order"`
}

// configureArrayField 是解码器内部使用的数组表名，用户清单不能直接声明此键。
// configureArrayField is the internal array-table key used by the decoder; user manifests may not declare it directly.
const configureArrayField = "kaede-internal-configure-array"

// normalizeConfigureTables 按 TOML 语法节点区分单表和数组表，把数组形式的键改写到内部字段。
// 类型解码器需要两个独立字段才能处理嵌套表数组，直接替换文本还会误改注释和字符串。
//
// normalizeConfigureTables inspects TOML AST nodes to separate single-table and array-table
// forms of targets.configure, rewriting array keys to an internal field. Typed decoding
// needs distinct fields for nested arrays of tables, while raw text replacement would corrupt comments and strings.
func normalizeConfigureTables(data []byte) ([]byte, error) {
	var parser unstable.Parser
	parser.Reset(data)
	var normalized []byte
	var last uint32
	// 只拼接需要改写的键及相邻的原始字节。没有改写时可以直接复用输入。
	// Splice only rewritten keys and intervening raw bytes; reuse input when nothing changes.
	replace := func(key *unstable.Node) {
		raw := key.Raw
		normalized = append(normalized, data[last:raw.Offset]...)
		normalized = append(normalized, configureArrayField...)
		last = raw.Offset + raw.Length
	}
	// 状态机跟踪当前所处的 TOML 上下文：
	// inTarget 表示位于 [[targets]] 数组表内；inConfigure 表示位于 targets.configure 及其子表（如 probes）内；
	// array 表示当前 targets.configure 采用了数组表或数组值形式，需要改写到 configureArrayField。
	// State machine tracking the active TOML scope: inTarget marks [[targets]],
	// inConfigure marks targets.configure and its subtables (e.g. probes), and array
	// tracks whether configure uses array-table or inline-array syntax requiring rewriting.
	var array, inTarget, inConfigure bool
	for parser.NextExpression() {
		expression := parser.Expression()
		keys := expression.Key()
		keys.Next()
		first := keys.Node()
		var rewrite *unstable.Node
		// 处于 configure 作用域内的键值对默认启用严格小写键名检查。
		// Key-value pairs inside a configure scope enforce strict lowercase key checks by default.
		strict := inConfigure
		switch expression.Kind {
		case unstable.Table, unstable.ArrayTable:
			// 每次遇到新的表头先重置作用域状态，再按路径前缀重新判定。
			// Reset scope state at every new table header, then re-evaluate from its key prefix.
			inTarget, inConfigure, strict = false, false, false
			if strings.EqualFold(string(first.Data), "targets") {
				if !keys.Next() {
					// 顶层 [targets] 或 [[targets]] 表头：仅 [[targets]] 可携带目标级 configure。
					// Top-level [targets] or [[targets]] header: only [[targets]] supports target-level configure.
					inTarget = expression.Kind == unstable.ArrayTable
					array = false
				} else {
					key := keys.Node()
					switch strings.ToLower(string(key.Data)) {
					case configureArrayField:
						// 禁止用户清单直接引用内部保留字段名，防止绕过表形式区分。
						// Reject direct use of the internal field name so users cannot bypass form separation.
						return nil, fmt.Errorf("unsupported TOML field %q", key.Data)
					case "configure":
						inConfigure, strict = true, true
						// 进入新的 configure 表时才更新数组状态，其下的 probes 表沿用所属表的形式。
						// Update array state only when entering a configure header; child probes inherit the parent form.
						if keys.IsLast() {
							array = expression.Kind == unstable.ArrayTable
						}
						if array {
							rewrite = key
						}
					}
				}
			}
		case unstable.KeyValue:
			if inTarget {
				switch strings.ToLower(string(first.Data)) {
				case configureArrayField:
					return nil, fmt.Errorf("unsupported TOML field %q", first.Data)
				case "configure":
					strict = true
					// 在目标表内使用 configure = [...] 内联数组写法时同样改写到内部数组字段。
					// Inline configure = [...] arrays inside a target table are likewise rewritten to the internal array field.
					if keys.IsLast() && expression.Value().Kind == unstable.Array {
						array = true
						rewrite = first
					}
				}
			} else if strings.EqualFold(string(first.Data), "targets") && expression.Value().Kind == unstable.Array {
				// 内联 targets 数组没有独立的表头，需要到每个内联表内部寻找 configure 键，
				// 并就地检查键名大小写与按需改写 configure 数组键。
				// Inline targets arrays lack separate headers, so inspect each inline table for configure
				// keys, check casing in place, and rewrite array-valued configure keys as needed.
				items := expression.Value().Children()
				for items.Next() {
					fields := items.Node().Children()
					for items.Node().Kind == unstable.InlineTable && fields.Next() {
						field := fields.Node()
						key := field.Key()
						key.Next()
						switch strings.ToLower(string(key.Node().Data)) {
						case configureArrayField:
							return nil, fmt.Errorf("unsupported TOML field %q", key.Node().Data)
						case "configure":
							if err := checkConfigureKeys(field); err != nil {
								return nil, err
							}
							if key.IsLast() && field.Value().Kind == unstable.Array {
								replace(key.Node())
							}
						}
					}
				}
			}
		}
		if strict {
			if err := checkConfigureKeys(expression); err != nil {
				return nil, err
			}
		}
		if rewrite != nil {
			replace(rewrite)
		}
	}
	if err := parser.Error(); err != nil {
		return nil, fmt.Errorf("invalid TOML: %w", err)
	}
	// 无任何键被改写时直接返回原切片，避免不必要的拷贝。
	// Return the original slice unchanged when no keys were rewritten.
	if normalized == nil {
		return data, nil
	}
	return append(normalized, data[last:]...), nil
}

// checkConfigureKeys 递归检查配置区域内的键名，
// 避免解码器把大小写不同的字段当成同一个选项。
//
// checkConfigureKeys recursively validates that keys inside configure blocks are strictly
// lowercase so the decoder never treats differently cased fields as aliases.
func checkConfigureKeys(node *unstable.Node) error {
	if node.Kind == unstable.Key {
		key := string(node.Data)
		if key != strings.ToLower(key) {
			return fmt.Errorf("unsupported TOML field %q", key)
		}
	}
	children := node.Children()
	for children.Next() {
		if err := checkConfigureKeys(children.Node()); err != nil {
			return err
		}
	}
	return nil
}

// decodeConfigure 将旧单表包装为一个元素的列表，拒绝在同一目标混用两种形式。
// 在丢弃原始指针前检查显式空值和探测类型的限制。
//
// decodeConfigure wraps a legacy single table into a one-element slice and rejects mixing
// both forms on the same target. Explicit empty values and probe-kind restrictions are
// enforced before discarding raw pointer fields.
func decodeConfigure(legacy *configureDocument, tables []configureDocument) ([]Configure, error) {
	if legacy != nil {
		if tables != nil {
			return nil, fmt.Errorf("configure must use either a table or an array of tables")
		}
		tables = []configureDocument{*legacy}
	}
	if tables == nil {
		return nil, nil
	}
	configs := make([]Configure, len(tables))
	for i, table := range tables {
		config := table.Configure
		if table.RawTemplate != nil {
			if err := ValidateConfigureTemplate(*table.RawTemplate); err != nil {
				return nil, fmt.Errorf("configure[%d]: %w", i, err)
			}
			config.Template = *table.RawTemplate
		}
		// 逐项检查原始指针字段，以区分"未填写"与"显式填写空值或跨种类非法字段"。
		// Inspect raw pointer fields per probe to separate omitted keys from explicit empty or cross-kind values.
		config.Probes = make([]Probe, len(table.RawProbes))
		for j, doc := range table.RawProbes {
			probe := doc.Probe
			if doc.RawStyle != nil {
				if *doc.RawStyle == "" {
					return nil, fmt.Errorf("configure[%d].probes[%d]: style must be 01 or undef", i, j)
				}
				probe.Style = *doc.RawStyle
			}
			if doc.RawType != nil {
				if *doc.RawType == "" || probe.Kind != "sizeof" {
					return nil, fmt.Errorf("configure[%d].probes[%d]: type requires a sizeof probe and a nonempty value", i, j)
				}
				probe.Type = *doc.RawType
			}
			if doc.RawByteOrder != nil {
				if probe.Kind != "endian" || (*doc.RawByteOrder != "little" && *doc.RawByteOrder != "big") {
					return nil, fmt.Errorf("configure[%d].probes[%d]: byte-order requires an endian probe and must be little or big", i, j)
				}
				probe.ByteOrder = *doc.RawByteOrder
			}
			config.Probes[j] = probe
		}
		configs[i] = config
	}
	return configs, nil
}

// validateConfigurations 先登记所有输出名，再检查父目录是否已被别的头文件占用。
// 分两遍检查可让冲突检测与声明顺序无关。
//
// validateConfigurations registers all output names before checking whether any parent
// directory collides with another header. Two passes make conflict detection order-independent.
func validateConfigurations(configs []Configure) error {
	// 第一遍：校验每个配置头并按小写路径登记，提前拦截大小写不敏感的同名冲突。
	// Pass 1: Validate each header and register lowercased paths to catch case-insensitive duplicate names.
	headers := make(map[string]string, len(configs))
	for i, config := range configs {
		if err := validateConfigure(config); err != nil {
			return fmt.Errorf("configure[%d]: %w", i, err)
		}
		key := strings.ToLower(config.Header)
		if previous, ok := headers[key]; ok {
			return fmt.Errorf("configure[%d]: header %q conflicts with %q", i, config.Header, previous)
		}
		headers[key] = config.Header
	}
	// 第二遍：沿每个配置头的各级父目录向上回溯，防止某个生成文件路径同时被用作另一文件的目录。
	// Pass 2: Walk each header's parent directories to ensure no generated file doubles as another header's directory.
	for i, config := range configs {
		for dir := path.Dir(strings.ToLower(config.Header)); dir != "."; dir = path.Dir(dir) {
			if previous, ok := headers[dir]; ok {
				return fmt.Errorf("configure[%d]: header %q needs a directory at generated header %q", i, config.Header, previous)
			}
		}
	}
	return nil
}

// validateConfigure 要求每个配置头使用可移植路径并包含 1 至 128 项探测，
// 同一头中的每个宏只能有一个来源。
//
// validateConfigure requires each configure header to use a portable path and contain
// 1 to 128 probes with unique macro names.
func validateConfigure(config Configure) error {
	if !includeSpelling.MatchString(config.Header) || !strings.HasSuffix(config.Header, ".h") {
		return fmt.Errorf("header %q must be a portable relative .h path", config.Header)
	}
	if err := validatePath(config.Header, false, false); err != nil {
		return fmt.Errorf("header: %w", err)
	}
	if config.Template != "" {
		if err := ValidateConfigureTemplate(config.Template); err != nil {
			return err
		}
	}
	if len(config.Probes) == 0 || len(config.Probes) > 128 {
		return fmt.Errorf("probes must contain 1 to 128 entries")
	}
	macros := make(map[string]bool, len(config.Probes))
	for i, probe := range config.Probes {
		if err := validateProbe(probe); err != nil {
			return fmt.Errorf("probes[%d]: %w", i, err)
		}
		if macros[probe.Macro] {
			return fmt.Errorf("probes[%d]: duplicate macro %q", i, probe.Macro)
		}
		macros[probe.Macro] = true
	}
	return nil
}

// ValidateConfigureTemplate 在访问生效源码树之前检查模板名称，要求使用包内相对文件路径。
//
// ValidateConfigureTemplate checks template paths before accessing the effective source
// tree, requiring a portable package-relative file path.
func ValidateConfigureTemplate(name string) error {
	if !includeSpelling.MatchString(name) || validatePath(name, false, false) != nil {
		return fmt.Errorf("template %q must be a portable relative file path", name)
	}
	return nil
}

// validateProbe 按探测种类限制输入。编译探测允许代码片段，链接探测接受符号和系统库，
// 类型大小等数值探测还要排除仅适用于布尔宏的输出样式。
//
// validateProbe restricts probe inputs according to kind. Compile probes accept code
// snippets, link probes accept symbols and system libraries, and numeric probes such as
// sizeof reject output styles reserved for boolean macros.
func validateProbe(probe Probe) error {
	if !macroName.MatchString(probe.Macro) {
		return fmt.Errorf("invalid macro %q", probe.Macro)
	}
	if probe.Language != "" && probe.Language != "c" && probe.Language != "c++" {
		return fmt.Errorf("language %q must be c or c++", probe.Language)
	}
	switch probe.Style {
	case "", "01", "undef":
	default:
		return fmt.Errorf("style %q must be 01 or undef", probe.Style)
	}
	if probe.Header != "" && (!includeSpelling.MatchString(probe.Header) || validatePath(probe.Header, false, false) != nil) {
		return fmt.Errorf("invalid probe header %q", probe.Header)
	}
	if probe.Kind != "sizeof" && probe.Type != "" {
		return fmt.Errorf("type is only valid for a sizeof probe")
	}
	if probe.Kind != "endian" && probe.ByteOrder != "" {
		return fmt.Errorf("byte-order is only valid for an endian probe")
	}
	// 按探测种类校验专属必填项与互斥字段，并限制代码或类型拼写长度不超过 64 KiB。
	// Validate kind-specific required and mutually exclusive fields, capping code and type spellings at 64 KiB.
	switch probe.Kind {
	case "header":
		if probe.Header == "" || probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a header probe requires header and accepts no code, symbol or system-libraries")
		}
	case "compile":
		if strings.TrimSpace(probe.Code) == "" || len(probe.Code) > 64<<10 || strings.ContainsRune(probe.Code, 0) || probe.Header != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a compile probe requires code of at most 64 KiB and accepts no header, symbol or system-libraries")
		}
	case "link":
		if !macroName.MatchString(probe.Symbol) || probe.Code != "" {
			return fmt.Errorf("a link probe requires a C identifier for symbol and accepts no code")
		}
		return validateIncludesAndFlags(nil, nil, nil, probe.SystemLibraries)
	case "sizeof":
		if len(probe.Type) > 64<<10 || !sizeofType.MatchString(strings.TrimSpace(probe.Type)) ||
			probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 || probe.Style != "" {
			return fmt.Errorf("a sizeof probe requires a type name and accepts no code, symbol, system-libraries or style")
		}
	case "endian":
		if (probe.ByteOrder != "little" && probe.ByteOrder != "big") || probe.Header != "" ||
			probe.Code != "" || probe.Symbol != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("an endian probe requires byte-order = little or big and accepts no header, code, symbol or system-libraries")
		}
	case "define":
		if !macroName.MatchString(probe.Symbol) || probe.Code != "" || len(probe.SystemLibraries) != 0 {
			return fmt.Errorf("a define probe requires a macro identifier for symbol and accepts no code or system-libraries")
		}
	default:
		return fmt.Errorf("unsupported kind %q", probe.Kind)
	}
	return nil
}
