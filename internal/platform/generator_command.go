// 文件 generator_command.go 编排受沙箱约束的原生生成器执行流程，
// 负责参数校验、暂存输入与运行时、占位符展开、输出核验与日志截断。
// File generator_command.go orchestrates sandboxed native generator execution,
// covering validation, staging of inputs and runtimes, placeholder expansion,
// output verification, and bounded diagnostic logging.

package platform

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 原生生成器受运行时长和输出总量两项限制。即使进程成功退出，
// 也要核对所有结果大小后才能交给后续动作。
// Native generators are bounded by both runtime duration and total output size.
// Even after a zero exit status, all output sizes are verified before downstream actions consume them.
const (
	generatorTimeout    = time.Minute // 单次生成器调用的墙钟超时上限。 / Wall-clock timeout for a single generator invocation.
	maxGeneratorOutputs = 64 << 20    // 单个及全部声明输出文件的总量上限（64 MiB）。 / Size limit for each and all declared output files combined (64 MiB).
)

// GeneratorCommand 描述一次原生生成器调用。
// 输入和输出都用沙箱内的相对名称映射到宿主绝对路径，
// 只有声明的结果会被复制到调用方的暂存区。
// GeneratorCommand describes a single native generator invocation.
// Inputs and outputs map sandbox-relative names to absolute host paths;
// only declared outputs are copied back to the caller's staging area.
type GeneratorCommand struct {
	Executable   string            // 宿主上的生成器可执行文件绝对路径。 / Absolute host path to the generator executable.
	RuntimeFiles []string          // 需要与可执行文件同目录暂存的动态库等运行时文件绝对路径。 / Absolute host paths of runtime files (e.g. shared libraries) staged beside the executable.
	Inputs       map[string]string // 沙箱内规范相对名 -> 宿主输入文件绝对路径。 / Canonical sandbox-relative name -> absolute host input file path.
	Outputs      map[string]string // 沙箱内规范相对名 -> 宿主目标输出文件绝对路径。 / Canonical sandbox-relative name -> absolute host destination output path.
	Arguments    []string          // 命令行参数，允许使用 ${input:<name>} 和 ${output:<name>} 占位符。 / Command-line arguments; may contain ${input:<name>} and ${output:<name>} placeholders.
}

// generatorSandbox 将工具、只读输入和可写输出分区存放。
// 各平台负责把宿主路径转换为进程可见路径，并提供受限启动和清理操作。
// generatorSandbox partitions tools, read-only inputs, and writable outputs.
// Each platform translates host paths to process-visible paths and provides confined execution and cleanup.
type generatorSandbox struct {
	tools, input, output string                                 // 暂存工具、只读输入和可写输出的宿主目录路径。 / Host directories for staged tools, read-only inputs, and writable outputs.
	argument             func(string) string                    // 将宿主暂存路径转换为沙箱进程可见路径。 / Converts a host staging path into the path visible inside the sandbox.
	run                  func(context.Context, *exec.Cmd) error // 在平台隔离机制下运行命令。 / Executes the command under platform confinement.
	close                func() error                           // 销毁沙箱并释放临时目录/盘符/配置等资源。 / Tears down the sandbox and releases temp dirs, drives, or profiles.
}

// RunGeneratorCommand 在文件系统和网络隔离下运行原生构建产物，设置总超时并限制诊断输出。
// 调用方提供独立的结果暂存区，隔离能力不可用时直接报错。
// RunGeneratorCommand executes a native build artifact under filesystem and network confinement
// with an overall timeout and bounded diagnostic output. Callers supply an isolated output staging
// area; if confinement is unavailable, an error is returned immediately.
func RunGeneratorCommand(ctx context.Context, request GeneratorCommand) (resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, generatorTimeout)
	defer cancel()
	if err := validateGeneratorCommand(request); err != nil {
		return err
	}
	sandbox, err := openGeneratorSandbox(ctx)
	if err != nil {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: cannot confine native generator: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, sandbox.close()) }()
	program, err := stageGeneratorCommand(ctx, request, sandbox)
	if err != nil {
		return err
	}
	args, err := generatorCommandArgs(request, sandbox)
	if err != nil {
		return err
	}
	cwd := sandbox.argument(sandbox.output)
	cmd := exec.CommandContext(ctx, sandbox.argument(program), args...)
	cmd.Dir = cwd
	// 从固定环境开始，将主目录和临时目录指向输出区，避免继承调用者的搜索路径与用户配置。
	// Start from a minimal fixed environment pointing HOME and temp dirs at the output directory,
	// avoiding inheriting the caller's PATH or user configuration.
	cmd.Env = []string{"PATH=", "LC_ALL=C", "LANG=C", "TZ=UTC", "HOME=" + cwd, "TMPDIR=" + cwd, "TEMP=" + cwd, "TMP=" + cwd}
	cmd.Env = append(cmd.Env, generatorRuntimeEnvironment(sandbox.argument(sandbox.tools))...)
	var diagnostics generatorLog
	cmd.Stdout, cmd.Stderr = &diagnostics, &diagnostics
	if err := sandbox.run(ctx, cmd); err != nil {
		if diagnostic := diagnostics.text(); diagnostic != "" {
			return fmt.Errorf("%w\n%s", err, diagnostic)
		}
		return err
	}
	return collectGeneratorOutputs(ctx, sandbox.output, request.Outputs)
}

// validateGeneratorCommand 要求显式指定可执行文件和输出。
// 沙箱名称必须是规范、可在本地解析的相对路径，映射到的宿主路径必须为绝对路径。
// validateGeneratorCommand requires an explicit executable and at least one declared output.
// Sandbox names must be clean, local relative paths mapped to absolute host paths.
func validateGeneratorCommand(request GeneratorCommand) error {
	if !filepath.IsAbs(request.Executable) || len(request.Outputs) == 0 {
		return fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: native generator needs an absolute executable and declared outputs")
	}
	for _, paths := range []map[string]string{request.Inputs, request.Outputs} {
		for _, name := range slices.Sorted(maps.Keys(paths)) {
			// 拒绝 "."、非规范路径、逃出沙箱的路径以及含反斜杠、冒号（盘符/ADS）或 NUL 字符的名称。
			// Reject ".", non-canonical paths, paths escaping the sandbox, and names containing backslashes, colons (drives/ADS), or NUL bytes.
			if name == "." || filepath.ToSlash(filepath.Clean(name)) != name || !filepath.IsLocal(name) || strings.ContainsAny(name, "\\:\x00") || !filepath.IsAbs(paths[name]) {
				return fmt.Errorf("invalid native generator file %q", name)
			}
		}
	}
	return nil
}

// stageGeneratorCommand 分别复制程序、运行库和输入，并预建声明输出的父目录。
// 只给主程序添加执行位，工具和输入使用不同的单文件上限。
// stageGeneratorCommand copies the executable, runtime files, and inputs separately,
// and pre-creates parent directories for declared outputs. Only the main executable receives execute bits,
// and tools and inputs use different per-file size limits.
func stageGeneratorCommand(ctx context.Context, request GeneratorCommand, sandbox *generatorSandbox) (string, error) {
	program := filepath.Join(sandbox.tools, filepath.Base(request.Executable))
	// 工具与运行库上限为 2 GiB，仅索引 0（主程序）赋予执行位。
	// Tools and runtimes are capped at 2 GiB; only index 0 (the main executable) gets execute permissions.
	for i, file := range append([]string{request.Executable}, request.RuntimeFiles...) {
		mode := fs.FileMode(0o444)
		if i == 0 {
			mode = 0o555
		}
		if err := copyGeneratorFile(ctx, file, filepath.Join(sandbox.tools, filepath.Base(file)), mode, 2<<30); err != nil {
			return "", fmt.Errorf("stage native generator runtime: %w", err)
		}
	}
	// 单个输入文件上限为 64 MiB，且以只读权限写入隔离输入区。
	// Each input file is capped at 64 MiB and staged read-only inside the input area.
	for _, name := range slices.Sorted(maps.Keys(request.Inputs)) {
		dest := filepath.Join(sandbox.input, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return "", err
		}
		if err := copyGeneratorFile(ctx, request.Inputs[name], dest, 0o444, 64<<20); err != nil {
			return "", err
		}
	}
	// 沙箱内禁止生成器新建目录，提前创建所有声明输出文件所需的父目录。
	// The sandbox forbids creating directories, so pre-create all parent directories needed by declared outputs.
	for _, name := range slices.Sorted(maps.Keys(request.Outputs)) {
		if err := os.MkdirAll(filepath.Join(sandbox.output, filepath.Dir(filepath.FromSlash(name))), 0o700); err != nil {
			return "", err
		}
	}
	return program, nil
}

// generatorCommandArgs 在参数副本中解析声明过的输入和输出占位符。
// 以输出目录为工作目录计算相对路径，避免把宿主暂存根写入参数。
// generatorCommandArgs expands declared input and output placeholders in a cloned argument slice.
// Paths are computed relative to the output directory so host staging roots are never leaked into arguments.
func generatorCommandArgs(request GeneratorCommand, sandbox *generatorSandbox) ([]string, error) {
	args := slices.Clone(request.Arguments)
	for i, arg := range args {
		for _, slot := range []struct {
			prefix, root string
			files        map[string]string
		}{{"${input:", sandbox.input, request.Inputs}, {"${output:", sandbox.output, request.Outputs}} {
			name, found := strings.CutPrefix(arg, slot.prefix)
			if !found {
				continue
			}
			name, closed := strings.CutSuffix(name, "}")
			if !closed || slot.files[name] == "" {
				return nil, fmt.Errorf("undeclared native generator argument %q", arg)
			}
			relative, err := filepath.Rel(sandbox.output, filepath.Join(slot.root, filepath.FromSlash(name)))
			if err != nil {
				return nil, err
			}
			args[i] = relative
		}
	}
	return args, nil
}

// copyGeneratorFile 仅复制大小受限的常规文件，并以排他创建防止覆盖。打开后复核文件身份，
// 复制时额外尝试读取一个字节，以发现长度变化。
// copyGeneratorFile copies only size-bounded regular files using exclusive creation to avoid overwrites.
// It rechecks file identity after opening and reads up to one extra byte to detect concurrent size changes.
func copyGeneratorFile(ctx context.Context, source, target string, mode fs.FileMode, limit int64) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	// 在打开前用 Lstat 拒绝符号链接/非常规文件并校验上限；打开后通过 SameFile 确认未被并发替换。
	// Use Lstat before opening to reject symlinks/irregular files and enforce the limit; recheck with SameFile after open against concurrent replacement.
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return fmt.Errorf("native generator file %q must be regular and no larger than %d bytes", source, limit)
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return fmt.Errorf("native generator file %q changed while opening", source)
	}
	// O_CREATE|O_EXCL 防止覆盖既有文件或经目标处符号链接写入。
	// O_CREATE|O_EXCL prevents overwriting existing files or writing through a symlink at target.
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, out.Close()) }()
	// 多读 1 字节以检测复制期间源文件变大；复制字节数不等说明源文件变大或缩短。
	// Read 1 extra byte to catch file growth during copying; any mismatch indicates the source grew or shrank.
	size, err := io.Copy(out, io.LimitReader(generatorReader{ctx, in}, info.Size()+1))
	if err == nil && size != info.Size() {
		err = fmt.Errorf("native generator file %q changed while reading", source)
	}
	return err
}

// generatorReader 让长文件复制能在两次读取之间响应命令取消。
// generatorReader lets long file copies observe context cancellation between Read calls.
type generatorReader struct {
	ctx context.Context
	in  io.Reader
}

// Read 读取下一块之前检查上下文。已进入的底层读取仍由原始读取器完成。
// Read checks the context before fetching the next chunk; an in-flight underlying read still runs to completion.
func (r generatorReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.in.Read(data)
}

// collectGeneratorOutputs 先核对整个输出树的名称、类型、合计大小和完整性，
// 再按名称顺序复制。额外目录也必须是已声明文件的祖先。
// collectGeneratorOutputs verifies names, entry types, total size, and completeness across the output tree
// before copying outputs in sorted order. Extra directories must be ancestors of declared outputs.
func collectGeneratorOutputs(ctx context.Context, root string, outputs map[string]string) error {
	// 构建声明输出文件的合法祖先目录集合，禁止输出区出现未声明的子目录。
	// Build the set of permitted ancestor directories for declared outputs to forbid undeclared subdirectories.
	parent := map[string]bool{".": true}
	for name := range outputs {
		for dir := filepath.Dir(filepath.FromSlash(name)); dir != "."; dir = filepath.Dir(dir) {
			parent[dir] = true
		}
	}
	var total int64
	present := make(map[string]bool, len(outputs))
	err := filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		if entry.IsDir() && parent[r] {
			return nil
		}
		name := filepath.ToSlash(r)
		// 只允许已声明且为常规文件的输出，拒绝未声明文件、额外目录、符号链接或特殊设备。
		// Permit only declared regular files; reject undeclared files, extra directories, symlinks, and special devices.
		if outputs[name] == "" || !entry.Type().IsRegular() {
			return fmt.Errorf("native generator created undeclared or unsafe output %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > maxGeneratorOutputs {
			return fmt.Errorf("native generator outputs exceed %d bytes", maxGeneratorOutputs)
		}
		present[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	// 把缺失检查和复制分成两轮，避免到复制后半程才发现生成器漏写了某个必需输出。
	// Separate missing-file validation from copying so a missing required output is caught before partial copies occur.
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		if !present[name] {
			return fmt.Errorf("native generator did not create output %q", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(outputs)) {
		if err := copyGeneratorFile(ctx, filepath.Join(root, filepath.FromSlash(name)), outputs[name], 0o644, maxGeneratorOutputs); err != nil {
			return err
		}
	}
	return nil
}

// generatorLog 合并并发写入的标准输出和标准错误，只为失败诊断保留有限前缀。
// generatorLog merges concurrent stdout and stderr writes, retaining only a bounded prefix for failure diagnostics.
type generatorLog struct {
	mu   sync.Mutex
	data []byte
}

// Write 最多保存前 32 KiB，超出部分直接丢弃并报告消费完整输入，避免日志截断干扰子进程。
// Write stores at most the first 32 KiB, discarding excess bytes while reporting full consumption
// so log truncation does not disrupt the child process.
func (l *generatorLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	const limit = 32 << 10
	l.data = append(l.data, data[:min(len(data), limit-len(l.data))]...)
	return len(data), nil
}

// text 去除不适合直接显示的控制字符和首尾空白，保留换行及制表符以维持诊断的可读性。
// text strips non-printable control characters and outer whitespace while preserving newlines and tabs for readable diagnostics.
func (l *generatorLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' && r != '\r' && r != '\n' && r != '\t' || r == 127 {
			return -1
		}
		return r
	}, string(l.data)))
}
