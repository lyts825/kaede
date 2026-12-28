// pkgconfig.go 在进程内实现兼容环境的 pkg-config 查询、版本比较与 .pc 文件解析。
// pkgconfig.go implements in-process pkg-config queries, version comparisons, and .pc file parsing for environments.

package envshim

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// pcFile 保存单个 .pc 文件中的字段和变量，延迟到查询时再展开变量引用。
// pcFile stores the fields and variables parsed from a single .pc file, deferring variable expansion until queried.
type pcFile struct {
	fields, variables map[string]string // 字段与变量键值表 / Maps of parsed field and variable entries.
}

// pcVariable 识别以美元符号和花括号包围的变量名，供字段及嵌套变量展开。
// pcVariable matches ${name} variable references for expanding fields and nested variables.
var pcVariable = regexp.MustCompile(`\$\{([^}]+)\}`)

// pcRequirement 从剩余文本开头读取一个包名及其可选的版本比较表达式。
// 捕获组依次为：1 包名，2 比较操作符（可空），3 目标版本号（可空）。
//
// pcRequirement matches a package name and optional version constraint at the start of remaining text.
// Capture groups are: 1 package name, 2 comparison operator (optional), 3 target version (optional).
var pcRequirement = regexp.MustCompile(`^\s*([A-Za-z0-9_.+\-]+)\s*(?:(<=|>=|!=|=|<|>)\s*([^\s,]+))?`)

// versionPart 为版本比较分别提取连续数字和英文字母，标点仅分隔各段。
// versionPart extracts contiguous digit and letter runs for version comparison, treating punctuation solely as separators.
var versionPart = regexp.MustCompile(`[0-9]+|[a-zA-Z]+`)

// requirement 表示一次包查询或 Requires 声明中的单项版本约束，操作符为空表示未限制版本。
// requirement represents a single package query or Requires version constraint; an empty operator means no version restriction.
type requirement struct{ name, operator, version string }

// requirements 按逗号或空白分隔连续读取依赖，解析不了的剩余文本作为错误返回。
// requirements sequentially parses comma- or whitespace-separated dependency specs, returning an error for unparseable trailing text.
func requirements(text string) ([]requirement, error) {
	var result []requirement
	for text = strings.Trim(text, " ,\t\r\n"); text != ""; text = strings.Trim(text, " ,\t\r\n") {
		m := pcRequirement.FindStringSubmatch(text)
		if m == nil {
			return nil, fmt.Errorf("invalid pkg-config dependency %q", text)
		}
		result = append(result, requirement{m[1], m[2], m[3]})
		text = text[len(m[0]):]
	}
	return result, nil
}

// compareVersion 依次比较数字段和字母段。两侧都是数字时先去前导零再比较长度，
// 避免大整数解析溢出。
//
// compareVersion compares numeric and alphabetic segments in order. When both segments are numeric,
// leading zeros are stripped and lengths are compared first to avoid integer overflow on large numbers.
func compareVersion(a, b string) int {
	x, y := versionPart.FindAllString(a, -1), versionPart.FindAllString(b, -1)
	for i := range min(len(x), len(y)) {
		left, right := x[i], y[i]
		if left[0] >= '0' && left[0] <= '9' && right[0] >= '0' && right[0] <= '9' {
			left, right = strings.TrimLeft(left, "0"), strings.TrimLeft(right, "0")
			if order := cmp.Compare(len(left), len(right)); order != 0 {
				return order
			}
		}
		if order := cmp.Compare(left, right); order != 0 {
			return order
		}
	}
	return cmp.Compare(len(x), len(y))
}

// meets 将版本比较结果应用到给定约束，未指定约束时直接接受。
// meets evaluates a version comparison against the given constraint operator, accepting unconditionally when the operator is empty.
func meets(version, operator, expected string) bool {
	n := compareVersion(version, expected)
	switch operator {
	case "":
		return true
	case "=":
		return n == 0
	case "!=":
		return n != 0
	case "<":
		return n < 0
	case "<=":
		return n <= 0
	case ">":
		return n > 0
	case ">=":
		return n >= 0
	}
	return false
}

// readPC 按路径顺序读取首个存在的 .pc 文件，合并续行并区分变量与字段，
// 最后应用命令行变量覆盖项。
//
// readPC reads the first matching .pc file across dirs, joins backslash line continuations,
// separates variable definitions from fields, and applies command-line variable overrides.
func readPC(dirs []string, name string, overrides map[string]string) (pcFile, error) {
	for _, dir := range dirs {
		file := filepath.Join(dir, name+".pc")
		data, err := readLimit(file, 1<<20)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return pcFile{}, err
		}
		p := pcFile{fields: make(map[string]string), variables: map[string]string{"pcfiledir": filepath.ToSlash(filepath.Dir(file))}}
		// 先统一换行符并拼接反斜杠续行，再逐行解析。
		// Normalize newlines and splice backslash continuations before parsing line by line.
		text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\\\n", "")
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			// 等号先于冒号出现时按变量定义处理（兼容值中含冒号的 URL）；否则按字段声明处理。
			// Treat a line as a variable assignment if '=' precedes ':' (handling URLs containing colons); otherwise parse it as a field.
			colon, equal := strings.IndexByte(line, ':'), strings.IndexByte(line, '=')
			if equal >= 0 && (colon < 0 || equal < colon) {
				p.variables[strings.TrimSpace(line[:equal])] = strings.TrimSpace(line[equal+1:])
			} else if colon >= 0 {
				p.fields[strings.TrimSpace(line[:colon])] = strings.TrimSpace(line[colon+1:])
			}
		}
		// 命令行 --define-variable 覆盖优先级高于文件内定义。
		// Command-line --define-variable overrides take precedence over in-file definitions.
		maps.Copy(p.variables, overrides)
		return p, nil
	}
	return pcFile{}, fmt.Errorf("pkg-config package %q not found", name)
}

// expand 迭代展开嵌套变量（未定义变量替换为空串），结果稳定就提前结束，
// 限制最多 32 轮且下一轮输入不超过 1 MiB 以约束循环或指数膨胀引用。
//
// expand iteratively expands nested variables (replacing undefined names with empty strings),
// stopping early once stable and capping iterations at 32 and length at 1 MiB to guard against cycles or exponential blowup.
func (p pcFile) expand(text string) string {
	for i := 0; i < 32 && len(text) <= 1<<20; i++ {
		next := pcVariable.ReplaceAllStringFunc(text, func(s string) string { return p.variables[s[2:len(s)-1]] })
		if text == next {
			break
		}
		text = next
	}
	return text
}

// pcWords 按引号、空白与受支持的转义拆分参数，保留被引用的路径内空格，不调用外部 Shell。
// pcWords tokenizes arguments according to quotes, whitespace, and supported escapes, preserving spaces inside quoted paths without invoking a shell.
func pcWords(s string) []string {
	var words []string
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' && i+1 < len(s) && strings.ContainsRune(" \\\"'\t", rune(s[i+1])) {
			i++
			b.WriteByte(s[i])
		} else if quote != 0 {
			if c == quote {
				quote = 0
			} else {
				b.WriteByte(c)
			}
		} else if c == '\'' || c == '"' {
			quote = c
		} else if c == ' ' || c == '\t' {
			if b.Len() != 0 {
				words = append(words, b.String())
				b.Reset()
			}
		} else {
			b.WriteByte(c)
		}
	}
	if b.Len() != 0 {
		words = append(words, b.String())
	}
	return words
}

// pcFlags 根据查询类型筛选编译或链接参数。静态查询还要合并 Libs.private，
// 带独立值的选项成组处理。
//
// pcFlags filters compile or link flags according to the query selector. Static queries also
// append Libs.private, and options with separate value tokens are grouped as a single unit.
func pcFlags(files []pcFile, flag string, static bool, selection string) []string {
	var result []string
	seen := make(map[string]bool)
	for _, file := range files {
		words := pcWords(file.expand(file.fields[flag]))
		if static && flag == "Libs" {
			words = append(words, pcWords(file.expand(file.fields["Libs.private"]))...)
		}
		for i := 0; i < len(words); i++ {
			word := words[i]
			group := "other"
			switch {
			case flag == "Cflags" && (strings.HasPrefix(word, "-I") || word == "-isystem"):
				group = "I"
			case flag == "Libs" && strings.HasPrefix(word, "-L"):
				group = "L"
			case flag == "Libs" && strings.HasPrefix(word, "-l"):
				group = "l"
			}
			tokens := []string{word}
			// -I/-isystem/-L/-l 与下一词分离书写时合并成单个去重单元，避免拆分破坏选项语义。
			// Combine -I/-isystem/-L/-l with their following argument into one deduplication unit to preserve option semantics.
			if (word == "-I" || word == "-isystem" || word == "-L" || word == "-l") && i+1 < len(words) {
				i++
				tokens = append(tokens, words[i])
			}
			// 用 NUL 分隔拼接 token 生成无歧义去重键。
			// Join tokens with NUL to form an unambiguous deduplication key.
			key := strings.Join(tokens, "\x00")
			if (selection == "" || selection == group) && !seen[key] {
				result = append(result, tokens...)
				// 编译参数和库目录只保留首次出现的位置，重复的链接库可能影响解析顺序，需要保留。
				// Deduplicate compile flags and library search directories by first occurrence, while retaining repeated -l libraries because order matters for symbol resolution.
				if flag == "Cflags" || group == "L" {
					seen[key] = true
				}
			}
		}
	}
	return result
}

// PkgConfig 处理环境中的 pkg-config 查询，
// 支持按指定搜索范围读取包、递归核对版本并输出所需字段或参数。
//
// PkgConfig handles pkg-config queries inside an environment, loading packages across the
// configured search path, recursively checking version constraints, and printing requested fields or flags.
func PkgConfig(root, isolation string, args []string, out, errOut io.Writer) int {
	var requested []string
	var cflags, libs, static, versions, list, silent, errorsToStdout bool
	var csel, lsel, variable, operator, version string
	overrides := make(map[string]string)
	// 第一阶段：解析命令行参数，兼容 --opt=value 和 --opt value 两种写法。
	// Phase 1: Parse command-line arguments, supporting both --opt=value and --opt value forms.
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, assigned := strings.Cut(arg, "=")
		switch key {
		case "--version":
			// 声明兼容的 pkg-config 协议版本号。
			// Report the compatible pkg-config protocol version.
			fmt.Fprintln(out, "0.29.2")
			return 0
		case "--cflags", "--cflags-only-I", "--cflags-only-other":
			cflags = true
			csel = strings.TrimPrefix(strings.TrimPrefix(key, "--cflags"), "-only-")
		case "--libs", "--libs-only-L", "--libs-only-l", "--libs-only-other":
			libs = true
			lsel = strings.TrimPrefix(strings.TrimPrefix(key, "--libs"), "-only-")
		case "--static":
			static = true
		case "--modversion":
			versions = true
		case "--list-all":
			list = true
		case "--silence-errors", "--exists":
			silent = true
		case "--print-errors", "--short-errors":
			silent = false
		case "--errors-to-stdout":
			errorsToStdout = true
		case "--variable", "--define-variable", "--atleast-version", "--exact-version", "--max-version", "--atleast-pkgconfig-version":
			if !assigned && i+1 < len(args) {
				i++
				value = args[i]
			}
			switch key {
			case "--variable":
				variable = value
			case "--define-variable":
				name, value, ok := strings.Cut(value, "=")
				if !ok || name == "" {
					return 1
				}
				overrides[name] = value
			case "--atleast-pkgconfig-version":
				if meets("0.29.2", ">=", value) {
					return 0
				}
				return 1
			default:
				operator = map[string]string{"--atleast-version": ">=", "--exact-version": "=", "--max-version": "<="}[key]
				version = value
			}
		case "--define-prefix", "--dont-define-prefix", "--msvc-syntax", "--uninstalled", "--validate", "--keep-system-cflags", "--keep-system-libs":
			// 为兼容构建系统调用保留的无副作用选项。
			// No-op flags accepted for compatibility with build-system invocations.
		default:
			if strings.HasPrefix(key, "-") {
				fmt.Fprintf(errOut, "pkg-config: unknown option %s\n", arg)
				return 1
			}
			requested = append(requested, arg)
		}
	}
	fail := func(err error) int {
		if !silent {
			if errorsToStdout {
				fmt.Fprintln(out, err)
			} else {
				fmt.Fprintln(errOut, err)
			}
		}
		return 1
	}
	// 显式设置的 PKG_CONFIG_LIBDIR 替换默认搜索列表。否则仅在继承模式下前置宿主的额外路径。
	// An explicit PKG_CONFIG_LIBDIR replaces the default search list; otherwise prepend host PKG_CONFIG_PATH only in inherit mode.
	dirs := []string{filepath.Join(root, "lib", "pkgconfig")}
	if value, present := os.LookupEnv("PKG_CONFIG_LIBDIR"); present {
		dirs = filepath.SplitList(value)
	} else if isolation == "inherit" {
		dirs = append(filepath.SplitList(os.Getenv("PKG_CONFIG_PATH")), dirs...)
	}
	if list {
		names := make(map[string]bool)
		for _, dir := range dirs {
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if name, ok := strings.CutSuffix(entry.Name(), ".pc"); ok && !entry.IsDir() {
					names[name] = true
				}
			}
		}
		// 按包名排序输出，跳过无法读取或损坏的单个 .pc 文件。
		// Output packages sorted by name, skipping any individual unreadable or malformed .pc file.
		for _, name := range slices.Sorted(maps.Keys(names)) {
			if p, err := readPC(dirs, name, overrides); err == nil {
				fmt.Fprintf(out, "%s %s\n", name, p.expand(p.fields["Description"]))
			}
		}
		return 0
	}
	roots, err := requirements(strings.Join(requested, " "))
	if err != nil || len(roots) == 0 {
		if err == nil {
			err = fmt.Errorf("pkg-config: no package specified")
		}
		return fail(err)
	}
	// 第二阶段：递归加载包及其 Requires（静态模式下附加 Requires.private）并检测依赖环。
	// Phase 2: Recursively load packages and their Requires (plus Requires.private in static mode) while detecting cycles.
	files := make(map[string]pcFile)
	active := make(map[string]bool)
	var ordered []pcFile
	var load func(requirement) error
	load = func(r requirement) error {
		p, seen := files[r.name]
		if !seen {
			var err error
			p, err = readPC(dirs, r.name, overrides)
			if err != nil {
				return err
			}
		}
		// 同一个包可能经不同依赖边获得不同约束。即使已读过文件，也要逐次核对本条边的版本要求。
		// A package may receive different constraints via distinct edges, so verify this edge's version requirement even if already loaded.
		if !meets(p.expand(p.fields["Version"]), r.operator, r.version) {
			return fmt.Errorf("pkg-config: %s does not satisfy %s %s", r.name, r.operator, r.version)
		}
		if active[r.name] {
			return fmt.Errorf("pkg-config: dependency cycle involving %s", r.name)
		}
		if seen {
			return nil
		}
		files[r.name], active[r.name] = p, true
		query := p.fields["Requires"]
		if static {
			query += " " + p.fields["Requires.private"]
		}
		deps, err := requirements(p.expand(query))
		if err != nil {
			return err
		}
		for i := len(deps) - 1; i >= 0; i-- {
			if err := load(deps[i]); err != nil {
				return err
			}
		}
		ordered = append(ordered, p)
		delete(active, r.name)
		return nil
	}
	for i := len(roots) - 1; i >= 0; i-- {
		r := roots[i]
		if err := load(r); err != nil {
			return fail(err)
		}
		p := files[r.name]
		if !meets(p.expand(p.fields["Version"]), operator, version) {
			return 1
		}
	}
	for _, r := range roots {
		p := files[r.name]
		if versions {
			fmt.Fprintln(out, p.expand(p.fields["Version"]))
		}
		if variable != "" {
			fmt.Fprintln(out, p.expand(p.variables[variable]))
		}
	}
	// 逆序递归得到的是依赖优先的后序列表。反转后引用方排在库之前，便于链接器按顺序解析符号。
	// Reverse recursion produces a dependency-first post-order list; reversing puts dependents before libraries for linker symbol resolution.
	slices.Reverse(ordered)
	var flags []string
	if cflags {
		flags = pcFlags(ordered, "Cflags", static, csel)
	}
	if libs {
		flags = append(flags, pcFlags(ordered, "Libs", static, lsel)...)
	}
	if cflags || libs {
		// 对输出参数中的空格做反斜杠转义，与标准 pkg-config 输出格式保持一致。
		// Backslash-escape spaces in emitted flags to match standard pkg-config output formatting.
		for i := range flags {
			flags[i] = strings.ReplaceAll(flags[i], " ", "\\ ")
		}
		fmt.Fprintln(out, strings.Join(flags, " "))
	}
	return 0
}
