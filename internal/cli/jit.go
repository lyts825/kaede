// 单文件和交互会话共用可选的 Clang 增量编译后端。
// Single-file and interactive sessions share an optional incremental Clang backend.
package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/build"
	"kaede/internal/platform"
	"kaede/internal/resolve"
)

// JIT 没有原生链接或跨平台构建阶段，不能悄悄忽略这些阶段的选项。
// Reject options for native linking or cross-compilation instead of silently ignoring them.
func validateJITOptions(o options) error {
	file := o.values["script"]
	if file == "" && len(o.positional) != 0 {
		file = o.positional[0]
	}
	if !isScriptPath(file) || scriptUsesC(file) {
		return usageError("--jit supports a single C++ source file, for example kaede run hello.cpp --jit")
	}
	if inProcessJIT(o) {
		return validateBuiltinOptions(o)
	}
	for _, key := range slices.Sorted(maps.Keys(o.values)) {
		switch key {
		case "jit", "with", "script", "edition", "cache-dir", "registry-dir", "locked", "frozen", "offline", "fetch", "quiet":
		default:
			return usageError("--jit does not support --%s. Omit --jit to build natively", key)
		}
	}
	return nil
}

func replCommand(ctx context.Context, executable string, o options, out, errOut io.Writer) error {
	if len(o.positional) != 0 {
		return usageError("repl does not accept filenames. Use kaede run FILE.cpp --jit")
	}
	if inProcessJIT(o) {
		if err := validateBuiltinOptions(o); err != nil {
			return err
		}
	} else if o.timeout > 0 {
		return usageError("repl --timeout requires --jit=auto, --jit=kcc, --jit=builtin, or --jit=hybrid")
	}
	// 只用当前目录区分会话锁，绝不读取同名脚本。
	// Use the caller's directory to scope the lock without reading a namesake file.
	path, err := filepath.Abs("repl.cpp")
	if err != nil {
		return err
	}
	return runScriptWorkspace(ctx, scriptInput{path: path, repl: true}, nil, executable, o, out, errOut, nil)
}

// 显式配置优先。无效配置立即报错，避免调用另一个工具链或执行第二遍程序。
// An invalid explicit override is final. Never switch tools or replay a program after an error.
func clangREPL(executable string) (string, error) {
	if name, ok := os.LookupEnv("KAEDE_CLANG_REPL"); ok {
		if !filepath.IsAbs(name) {
			return "", usageError("KAEDE_CLANG_REPL requires an absolute path to clang-repl")
		}
		path, err := exec.LookPath(name)
		if err != nil {
			return "", withHint(phase("TOOLCHAIN_MISSING", fmt.Errorf("KAEDE_CLANG_REPL: %w", err)), "set KAEDE_CLANG_REPL to the absolute path of an executable clang-repl, or unset the variable")
		}
		return path, nil
	}
	if filepath.IsAbs(executable) {
		name := "clang-repl"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if path, err := exec.LookPath(filepath.Join(filepath.Dir(executable), "jit", "bin", name)); err == nil {
			return path, nil
		}
	}
	for _, name := range []string{"clang-repl", "clang-repl-23", "clang-repl-22", "clang-repl-21", "clang-repl-20"} {
		if path, err := exec.LookPath(name); err == nil && filepath.IsAbs(path) {
			return path, nil
		}
	}
	return "", withHint(phase("TOOLCHAIN_MISSING", fmt.Errorf("clang-repl not found")), "install the optional Clang REPL and set KAEDE_CLANG_REPL, or omit --jit to compile natively")
}

// runJIT 只解析当前宿主的依赖。源目录租约覆盖整个会话，脚本锁在启动前释放。
// runJIT resolves host dependencies only. Hold source leases for the session, releasing the script lock before launch.
func runJIT(ctx context.Context, backend string, in scriptInput, root, executable, edition string, o options, opt resolve.Options, out, errOut io.Writer) (resultErr error) {
	var leases []func() error
	opt.HoldSource = func(close func() error) { leases = append(leases, close) }
	defer func() {
		for i := len(leases) - 1; i >= 0; i-- {
			releaseAfter(&resultErr, leases[i])
		}
	}()
	opt.Prebuilt = "never"
	opt.SelectTarget = buildTargetFilter("run", "")
	graphs, err := resolve.Project(root, opt)
	if err != nil {
		return err
	}
	if len(graphs) != 1 {
		return usageError("JIT requires an executable target")
	}
	flags, err := build.JITFlags(graphs[0], edition)
	if err != nil {
		return err
	}
	args := make([]string, 0, len(flags)+1)
	for _, f := range flags {
		args = append(args, "--Xcc="+f)
	}
	if in.repl {
		args = append(args, "--Xcc=-I.", "--Xcc=-Wno-unused-result")
	} else {
		// 让用户程序独占标准输入。整个入口作为同一个编译单元交给后端。
		// Leave stdin to the program and submit a single transaction containing the complete entry point.
		entry, err := jitEntry(in.path, o.forward)
		if err != nil {
			return err
		}
		defer releaseAfter(&resultErr, func() error { return os.Remove(entry) })
		include, err := jitInclude(entry)
		if err != nil {
			return err
		}
		args = append(args, include)
	}
	if err := o.releaseScript(); err != nil {
		return err
	}
	child := exec.CommandContext(ctx, backend, args...)
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, out, errOut
	if executable != "" {
		child.Env = append(child.Environ(), "KAEDE_EXECUTABLE="+executable)
	}
	if err := platform.RunCommand(ctx, child); err != nil {
		return phase("RUN_FAILED", fmt.Errorf("clang-repl: %w", err))
	}
	return nil
}

// include 的文件名按预处理器规则解释，不能用普通 C++ 字符串转义。
// Header names follow preprocessor rules, not C++ string-literal escaping.
func jitInclude(path string) (string, error) {
	path = filepath.ToSlash(path)
	if strings.ContainsAny(path, "\\\"\r\n") {
		return "", usageError("JIT cannot reference path %q", path)
	}
	return "#include \"" + path + "\"\n", nil
}

// jitEntry 让编译器选择 main 的签名。每个参数都存为可写的字节数组，
// 引号、换行和非 ASCII 字节只作为数据传递，不拼成用户代码。
// jitEntry lets Clang select the main signature. Mutable byte arrays keep quotes,
// newlines and non-ASCII bytes out of the generated code syntax.
func jitEntry(script string, args []string) (string, error) {
	include, err := jitInclude(script)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	// MinGW 自动插入对 __main 的调用。ORC 已负责本单元静态初始化。
	// MinGW inserts a call to __main. ORC already initializes this translation unit.
	b.WriteString("#ifdef __MINGW32__\nextern \"C\" void __main() {}\n#endif\n")
	b.WriteString(include)
	b.WriteString("#include <cstdlib>\nnamespace kaede_jit_detail {\nint invoke(int (*f)()) { return f(); }\nint invoke(int (*f)(int,char**)) {\n")
	for i, arg := range append([]string{script}, args...) {
		fmt.Fprintf(&b, "static char a%d[] = \"", i)
		for j := 0; j < len(arg); j++ {
			fmt.Fprintf(&b, "\\%03o", arg[j])
		}
		b.WriteString("\";\n")
	}
	b.WriteString("static char* av[] = {")
	for i := 0; i <= len(args); i++ {
		fmt.Fprintf(&b, "a%d,", i)
	}
	fmt.Fprintf(&b, "0}; return f(%d,av);\n}\n}\nstd::exit(kaede_jit_detail::invoke(&main));\n", len(args)+1)
	f, err := os.CreateTemp("", "kaede-jit-*.hpp")
	if err != nil {
		return "", err
	}
	_, err = io.WriteString(f, b.String())
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
