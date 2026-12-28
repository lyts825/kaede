// configure_template.go 读取并渲染类 CMake 的配置头模板（@VAR@、#cmakedefine、#cmakedefine01），
// 将模板快照和探测结果绑定为可缓存的渲染动作。
// configure_template.go reads and renders CMake-style configure header templates (@VAR@,
// #cmakedefine, #cmakedefine01) and binds the template snapshot and probe results into a
// cacheable rendering action.

package build

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// maxConfigureTemplateSize 限制配置模板的原始字节数，打开前后均检查文件大小或实际读取量。
// maxConfigureTemplateSize limits the raw byte size of a configure template; both file size
// before opening and bytes actually read after opening are checked.
const maxConfigureTemplateSize = 1 << 20

// 以下正则分别匹配模板变量、CMake 条件宏指令与宏名，保留指令前的缩进和宏名后的替换文本。
// templateDirective 捕获组：1=前导缩进，2=# 后空白，3=指令名（cmakedefine01/cmakedefine），4=其余参数文本。
// templateMacro 捕获组：1=宏标识符，2=可选的替换值部分（含前导空白）。
// These regular expressions match template variables, CMake conditional macro directives, and
// macro identifiers respectively, preserving leading indentation and trailing replacement text.
// templateDirective capture groups: 1=leading indentation, 2=whitespace after #,
// 3=directive name (cmakedefine01/cmakedefine), 4=remaining argument text.
// templateMacro capture groups: 1=macro identifier, 2=optional replacement text with leading whitespace.
var (
	// templateVariable 匹配 @NAME@ 形式的占位变量。
	// templateVariable matches placeholder variables of the form @NAME@.
	templateVariable = regexp.MustCompile(`@[A-Za-z_][A-Za-z0-9_]*@`)
	// templateDirective 匹配单行 #cmakedefine 或 #cmakedefine01 指令。
	// templateDirective matches a single-line #cmakedefine or #cmakedefine01 directive.
	templateDirective = regexp.MustCompile(`^([ \t]*)#([ \t]*)(cmakedefine01|cmakedefine)\b[ \t]*(.*)$`)
	// templateMacro 拆解指令参数中的宏名与可选替换文本。
	// templateMacro splits directive arguments into macro name and optional replacement text.
	templateMacro = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)([ \t].*)?$`)
)

// readConfigureTemplate 限定在包根目录下读取模板，逐级拒绝非目录父项，
// 防止检查与打开之间文件被替换。
// readConfigureTemplate reads a template confined to the package root directory, rejecting
// non-directory parent entries at every level and preventing TOCTOU file replacement between
// inspection and opening.
func readConfigureTemplate(directory, name string) ([]byte, error) {
	if err := model.ValidateConfigureTemplate(name); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	local := filepath.FromSlash(name)
	// 逐级检查父目录本身不是符号链接或其他非目录项。
	// Check each parent directory level to ensure it is not a symlink or other non-directory entry.
	for dir := filepath.Dir(local); dir != "."; dir = filepath.Dir(dir) {
		info, err := root.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("template parent %q must be an ordinary directory", dir)
		}
	}
	info, err := root.Lstat(local)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxConfigureTemplateSize {
		return nil, fmt.Errorf("template must be an ordinary file of at most %d bytes", maxConfigureTemplateSize)
	}
	file, err := root.Open(local)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// 用 os.SameFile 校验打开句柄与 Lstat 看到的是同一底层文件，防止检查与打开之间被替换。
	// Verify via os.SameFile that the opened handle matches the Lstat entry to prevent replacement
	// between checking and opening.
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("template changed while opening")
	}
	// 多读 1 字节以检测打开后文件并发增长超出上限。
	// Read one extra byte to detect concurrent file growth beyond the limit after opening.
	data, err := io.ReadAll(io.LimitReader(file, maxConfigureTemplateSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigureTemplateSize {
		return nil, fmt.Errorf("template exceeds %d bytes", maxConfigureTemplateSize)
	}
	return data, nil
}

// renderConfigureTemplate 统一换行后按行渲染，错误带模板行号。按原有行边界拼回结果，
// 保留末尾换行状态。
// renderConfigureTemplate normalizes CRLF to LF and renders the template line by line,
// annotating errors with template line numbers and preserving original line boundaries and
// trailing newline state.
func renderConfigureTemplate(template string, values map[string]string) (string, error) {
	if strings.ContainsRune(template, 0) {
		return "", fmt.Errorf("template contains a NUL byte")
	}
	lines := strings.Split(strings.ReplaceAll(template, "\r\n", "\n"), "\n")
	for i, line := range lines {
		rendered, err := renderConfigureLine(line, values)
		if err != nil {
			return "", fmt.Errorf("line %d: %w", i+1, err)
		}
		lines[i] = rendered
	}
	return strings.Join(lines, "\n"), nil
}

// renderConfigureLine 先替换 @名称@ 形式的变量，再处理受支持的 CMake 宏定义指令，
// 未提供的探测变量会报错。
// renderConfigureLine substitutes @NAME@ placeholders first and then processes supported
// CMake macro directives, returning an error for any missing probe variable.
func renderConfigureLine(line string, values map[string]string) (string, error) {
	var missing string
	line = templateVariable.ReplaceAllStringFunc(line, func(token string) string {
		name := token[1 : len(token)-1]
		value, ok := values[name]
		if !ok && missing == "" {
			missing = name
		}
		return value
	})
	if missing != "" {
		return "", fmt.Errorf("unknown template variable %q", missing)
	}
	directive := templateDirective.FindStringSubmatch(line)
	if directive == nil {
		return line, nil
	}
	macro := templateMacro.FindStringSubmatch(strings.TrimSpace(directive[4]))
	// cmakedefine01 只产出 0 或 1，不允许携带自定义替换文本。
	// cmakedefine01 only emits 0 or 1 and must not carry custom replacement text.
	if macro == nil || (directive[3] == "cmakedefine01" && macro[2] != "") {
		return "", fmt.Errorf("invalid #%s directive", directive[3])
	}
	value, ok := values[macro[1]]
	if !ok {
		return "", fmt.Errorf("unknown template variable %q", macro[1])
	}
	// cmakedefine01 始终写出零或一。普通 cmakedefine 在假值时只写注释，真值时保留后缀。
	// cmakedefine01 always emits 0 or 1; plain cmakedefine emits a commented #undef for false
	// values and preserves the trailing replacement text for true values.
	if directive[3] == "cmakedefine01" {
		if value != "0" {
			value = "1"
		}
		return directive[1] + "#" + directive[2] + "define " + macro[1] + " " + value, nil
	}
	if value == "0" {
		return directive[1] + "/* #undef " + macro[1] + " */", nil
	}
	return directive[1] + "#" + directive[2] + "define " + macro[1] + macro[2], nil
}

// configureFromTemplate 将模板快照和每项探测结果作为渲染动作输入，
// 返回模板摘要与命中状态供导出和进度统计。
// configureFromTemplate binds the template snapshot and every probe result as inputs to a
// render action, returning the template digest and cache-hit status for export receipts and
// progress reporting.
func (b executor) configureFromTemplate(ctx context.Context, p *plan, u *unit, config model.Configure, probes []model.Probe, values map[string]string) (string, bool, error) {
	data, err := readConfigureTemplate(u.dir, config.Template)
	if err != nil {
		return "", false, fmt.Errorf("read template %q: %w", config.Template, err)
	}
	hash := digest(string(data))
	root := filepath.Join(b.stage, "render", filepath.Base(u.generatedDir), digest(config.Header)[:20])
	snapshot := filepath.Join(root, "template")
	if err := platform.WriteFile(snapshot, data, 0o644); err != nil {
		return "", false, err
	}
	input := filepath.Join(u.dir, filepath.FromSlash(config.Template))
	a := b.action("kaede-configure-render", "configure-render", u.name+"/"+config.Header, p, u, nil)
	a.Environment, a.DeferOutputs, a.RequireTracked = nil, false, true
	a.StagingRoot, a.ImmutableRoots = b.stage, b.compileRoots(u)
	// 以快照为实际输入，保留原模板的逻辑路径，让随机暂存目录不影响动作身份。
	// Use the snapshot as the physical input while retaining the original template's logical path
	// so random staging directories do not affect action identity.
	a.Inputs = []actioncache.Input{{Path: snapshot, LogicalPath: input, Kind: "configure-template"}}
	a.Outputs = []string{u.generatedHeader(config)}
	a.Settings = append(a.Settings,
		actioncache.Setting{Name: "configure.renderer", Value: "v1"},
		actioncache.Setting{Name: "configure.template", Value: config.Template},
		actioncache.Setting{Name: "configure.template-sha256", Value: hash},
		actioncache.Setting{Name: "configure.header", Value: config.Header},
		actioncache.Setting{Name: "configure.public", Value: strconv.FormatBool(config.Public)},
	)
	for _, probe := range probes {
		path := filepath.Join(b.probeRoot(u, config, probe), "result", "value")
		a.Inputs = append(a.Inputs, actioncache.Input{Path: path, Kind: "configure-probe-result"})
		a.Settings = append(a.Settings, actioncache.Setting{Name: "configure.value." + probe.Macro, Value: values[probe.Macro]})
	}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 渲染使用此前读取的内存值。先核对快照与探测结果文件，避免产物与动作记录的输入不一致。
		// Rendering uses the previously loaded in-memory bytes; re-check the snapshot and probe
		// result files first so outputs cannot diverge from recorded action inputs.
		current, err := os.ReadFile(snapshot)
		if err != nil {
			return err
		}
		if digest(string(current)) != hash {
			return fmt.Errorf("template snapshot changed before rendering")
		}
		// a.Inputs[0] 为模板快照，探测结果从下标 1 起与 probes 一一对应。
		// a.Inputs[0] holds the template snapshot; probe results follow starting at index 1 in
		// matching order with probes.
		for i, probe := range probes {
			result, err := os.ReadFile(a.Inputs[i+1].Path)
			if err != nil {
				return err
			}
			if string(result) != values[probe.Macro] {
				return fmt.Errorf("probe %q changed before rendering", probe.Macro)
			}
		}
		rendered, err := renderConfigureTemplate(string(data), values)
		if err != nil {
			return fmt.Errorf("render template %q: %w", config.Template, err)
		}
		return os.WriteFile(outputs[0], []byte(rendered), 0o644)
	}
	result, err := b.runAction(ctx, a)
	return hash, result.Hit, err
}
