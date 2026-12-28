// sandbox_windows.go 在 Windows 上将原生编译、归档、链接与模块扫描命令放入隔离工具沙箱执行，
// 维护只读工具链与输入镜像、Clang VFS overlay、路径改写、输入完整性复核以及产物/依赖清单的原子写回。
// sandbox_windows.go runs native compile, archive, link, and module-scan commands inside an isolated
// Windows tool sandbox, managing read-only toolchain and input mirrors, Clang VFS overlays, argument
// rebasing, input integrity verification, and atomic restoration of outputs and depfiles.

package build

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
	"kaede/internal/timings"
	"kaede/internal/toolchain"
)

// nativeToolSandbox 管理本次原生构建共用的 Windows 工具沙箱和只读工具目录，
// 各条命令另有独立的输入与输出区域。
// nativeToolSandbox manages the shared Windows tool sandbox and read-only toolchain directory for
// a native build, while each individual command receives isolated input and output directories.
type nativeToolSandbox struct {
	once    sync.Once                    // 确保会话与工具目录只初始化一次 / Ensures session and tool directory initialization runs once
	session *platform.WindowsToolSandbox // 底层 Windows 工具沙箱会话 / Underlying Windows tool sandbox session
	toolDir string                       // 沙箱内只读工具链目录路径 / Read-only toolchain directory path inside the sandbox
	linked  bool                         // 为 true 表示 toolDir 是指向已租约发行树的链接，close 时只删链接本身 / True when toolDir links a leased release tree so close only removes the link
	err     error                        // 首次初始化失败时缓存的错误 / Cached error from the initial open attempt
}

// open 首次使用时建立会话。优先连接已持有租约的发行目录，无法连接时复制所需工具文件。
// open initializes the sandbox session on first use, preferring to link a leased release tree and
// falling back to mirroring the required toolchain files when linking is unavailable.
func (s *nativeToolSandbox) open(ctx context.Context, tools *toolchain.Tools) error {
	s.once.Do(func() {
		s.session, s.err = platform.OpenWindowsToolSandbox(ctx)
		if s.err != nil {
			return
		}
		s.toolDir = filepath.Join(s.session.Root, "tool")
		if tools.LeasedRelease() && s.session.LinkReleaseTree(tools.Root) {
			s.linked = true
			return
		}
		if s.err = s.session.MkdirReadOnly(s.toolDir); s.err != nil {
			return
		}
		var skip func(string) bool
		if tools.HostGNU() {
			// 用户的 MinGW 安装根目录还可能存放其他软件、构建树和个人文件，仅复制原生工具相关目录。
			// A user's MinGW root may also contain unrelated software, build trees, or personal files, so mirror only native toolchain directories.
			skip = func(path string) bool {
				if filepath.Dir(path) == tools.Root {
					switch strings.ToLower(filepath.Base(path)) {
					case "bin", "include", "lib", "lib64", "libexec", "x86_64-w64-mingw32", "x86_64-w64-windows-gnu":
						return false
					}
					return true
				}
				return false
			}
		}
		if err := mirrorWindowsTree(ctx, tools.Root, s.toolDir, skip, nil); err != nil {
			s.err = fmt.Errorf("stage toolchain %s: %w", tools.Root, err)
		}
	})
	return s.err
}

// close 先移除本次创建的工具目录链接，再释放沙箱会话。保留两步中遇到的错误。
// close removes the tool directory link created for this session before closing the sandbox session, joining errors from both steps.
func (s *nativeToolSandbox) close() error {
	if s.session == nil {
		return nil
	}
	var err error
	if s.linked {
		err = platform.Remove(s.toolDir)
		s.linked = false
	}
	err = errors.Join(err, s.session.Close())
	if err == nil {
		s.session = nil
	}
	return err
}

// sandboxFile 记录私有输出到宿主目标的对应关系，依赖文件在写回前需要恢复原始路径。
// sandboxFile maps a private sandbox output file back to its host destination; depfiles require path rebasing before write-back.
type sandboxFile struct {
	from, to string // 沙箱内源文件与宿主目标文件路径 / Source path inside the sandbox and host destination path
	depfile  bool   // 为 true 表示依赖清单（-MF），写回前需执行 RebaseDepfile 且命令失败时也尝试取回 / True for depfiles (-MF), which are rebased via RebaseDepfile and also recovered on command failure
}

// sandboxRead 保存复制时的文件身份和元数据，供命令完成后检查输入是否已被替换或修改。
// sandboxRead records file identity and metadata captured during mirroring to detect concurrent replacement or modification after execution.
type sandboxRead struct {
	path string      // 原始宿主文件路径 / Original host file path
	info fs.FileInfo // 镜像时采集的文件元数据 / File metadata captured when mirrored
}

// sandboxInvocation 保存单条命令的路径映射、读写记录和驱动模式。与其他命令共享会话，
// 但不共享可写工作目录。
// sandboxInvocation holds path mappings, read/output tracking, and driver mode for a single command.
// It shares the sandbox session with sibling commands but keeps its own writable working directory.
type sandboxInvocation struct {
	ctx             context.Context              // 本次调用的上下文，用于取消遍历与执行 / Invocation context for cancellation
	session         *platform.WindowsToolSandbox // 共用的 Windows 沙箱会话 / Shared Windows sandbox session
	root, directory string                       // root 为本条命令私有可写目录，directory 为宿主工作目录 / Private writable call root and original host working directory
	inputs          string                       // 本条命令专用的只读输入镜像根 / Per-command read-only input mirror root
	shortDirectory  string                       // 当驱动路径达到 CreateProcessW 长度限制时创建的短 cwd 映射 / Short cwd alias created when the drive path hits the CreateProcessW limit
	toolchain       string                       // 宿主工具链根目录 / Host toolchain root directory
	toolDir         string                       // 沙箱内共享只读工具目录 / Shared read-only tool directory inside the sandbox
	volumes         map[string]string            // 卷名摘要前 12 位 -> 原始宿主卷名（如 "C:"） / First 12 chars of volume digest mapped to original host volume (e.g. "C:")
	excluded        []string                     // 遍历镜像时跳过的目录（缓存、沙箱根、暂存区） / Directories skipped while mirroring (cache, sandbox root, staging)
	roots           []string                     // 已成功镜像的宿主根目录，用于生成 Clang VFS overlay / Mirrored host roots used to emit the Clang VFS overlay
	reads           []sandboxRead                // 所有被镜像文件的初始元数据，命令结束后复核未变 / Initial metadata of mirrored files re-verified after execution
	outputs         []sandboxFile                // 已改写为沙箱输出路径并待写回宿主的产物列表 / Redirected sandbox outputs pending write-back to the host
	dependencyLabel string                       // 从 -MT 记录的依赖目标标签，供 RebaseDepfile 使用 / Target label recorded from -MT for RebaseDepfile
	stablePCHPaths  bool                         // 是否启用 PCH/嵌入模块文件模式，需要通过 VFS 保持原始包含路径 / Whether PCH or embedded module mode requires original include paths via VFS
	moduleScan      bool                         // 当前命令是否为 clang-scan-deps / Whether the command invokes clang-scan-deps
}

// sandboxCommand 将命令放入 Windows 工具沙箱，并在核实输入后写回产物。
// 一旦进入沙箱路径，即使准备失败也返回已处理，防止上层在沙箱外重试。
// sandboxCommand runs a command inside the Windows tool sandbox and writes outputs back only after
// verifying inputs remained unchanged. Once entered, it returns handled=true even on staging errors
// so callers never retry outside the sandbox.
func (b executor) sandboxCommand(ctx context.Context, dir, tool string, args []string, stdout, stderr io.Writer) (handled bool, resultErr error) {
	if b.scratch == nil || b.opt.Tools.Root == "" {
		return false, nil
	}
	staged := timings.Start(ctx, timings.Sandbox)
	defer func() {
		if staged != nil {
			staged()
		}
	}()
	sandbox := &b.scratch.sandbox
	if err := sandbox.open(ctx, b.opt.Tools); err != nil {
		return true, err
	}
	if !sandboxWithin(b.opt.Tools.Root, tool) {
		return true, fmt.Errorf("OFFLINE_TOOL_UNSUPPORTED: tool %q is outside its verified root", tool)
	}
	callDir, err := os.MkdirTemp(filepath.Join(sandbox.session.Root, "work"), "call-")
	if err != nil {
		return true, fmt.Errorf("create native command staging: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(callDir)) }()
	// 工作目录可供工具写入，输入树单独置于只读目录。两者都在本条命令结束后清理。
	// Keep the working directory writable and place the input tree in a separate read-only directory; both are removed after the command finishes.
	inputDir := filepath.Join(sandbox.session.Root, filepath.Base(callDir))
	if err := sandbox.session.MkdirReadOnly(inputDir); err != nil {
		return true, fmt.Errorf("create native input staging: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(inputDir)) }()
	call := sandboxInvocation{ctx: ctx, session: sandbox.session, root: callDir, directory: dir, inputs: inputDir,
		toolchain: b.opt.Tools.Root, toolDir: sandbox.toolDir, volumes: make(map[string]string),
		excluded: []string{b.opt.CacheDir, sandbox.session.Root, b.stage}, moduleScan: moduleScannerExecutable(tool),
		stablePCHPaths: slices.Contains(args, "-include-pch") || slices.Contains(args, "-fmodules-embed-all-files")}
	if b.objectOnly {
		// 单文件编译仍需同目录的引号头文件。跳过 Kaede 的本地验证树、
		// 工具链归档和发行目录，避免把它们复制到每次编译的临时输入区。
		for _, name := range []string{".qa", ".bootstrap", "dist"} {
			call.excluded = append(call.excluded, filepath.Join(dir, name))
		}
	}
	if err := call.readTree(b.opt.Root); err != nil {
		return true, fmt.Errorf("stage workspace: %w", err)
	}
	if err := call.readTree(dir); err != nil {
		return true, fmt.Errorf("stage package directory: %w", err)
	}
	args, err = call.arguments(args, strings.EqualFold(tool, b.opt.Tools.AR))
	if err != nil {
		return true, fmt.Errorf("stage native command arguments: %w", err)
	}
	mappedTool := call.drivePath(call.shadow(tool))
	if !b.opt.Tools.GCC() && !b.opt.Tools.CL() && !strings.EqualFold(tool, b.opt.Tools.AR) && !strings.EqualFold(tool, b.opt.Tools.Linker) {
		overlay, err := call.overlay()
		if err != nil {
			return true, err
		}
		// 模块扫描器会把 -- 之后的部分转给编译驱动，文件系统映射参数应放在驱动名之后。
		// The module scanner forwards arguments after -- to the compiler driver, so insert -vfsoverlay right after the driver name.
		if call.moduleScan {
			driver := slices.Index(args, "--") + 2
			args = slices.Insert(args, driver, "-vfsoverlay", overlay)
		} else {
			args = append([]string{"-vfsoverlay", overlay}, args...)
		}
	}
	// 响应文件需落在当前命令的私有可写目录内，并将 @file 改写为沙箱盘符路径。
	// Write response files inside this command's private writable directory and rewrite @file arguments to sandbox drive paths.
	responses := b
	responses.stage = callDir
	args, _, err = responses.responseArguments(mappedTool, args)
	if err != nil {
		return true, err
	}
	for i, value := range args {
		if filename, ok := strings.CutPrefix(value, "@"); ok && sandboxWithin(callDir, filename) {
			args[i] = "@" + call.drivePath(filename)
		}
	}
	cmd := exec.CommandContext(ctx, mappedTool, args...)
	physicalDirectory := call.shadow(dir)
	cmd.Dir = call.drivePath(physicalDirectory)
	// CreateProcessW 对当前目录长度另有限制，即使编译器能够用绝对路径打开相同目录中的文件。
	// CreateProcessW enforces a shorter limit on the current directory even when the compiler can open files there by absolute path.
	if len(utf16.Encode([]rune(cmd.Dir))) >= 248 {
		cmd.Dir, err = sandbox.session.ShortDirectory(physicalDirectory, filepath.Join(callDir, "cwd"))
		if err != nil {
			return true, err
		}
		call.shortDirectory = cmd.Dir
	}
	cmd.Env = call.environment(b.env)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	staged()
	staged = nil
	// 命令结束后先检查上下文取消，再校验所有镜像输入未被并发改动，最后才写回产物。
	// After execution, check context cancellation and verify no mirrored input changed before restoring outputs.
	runErr := sandbox.session.Run(ctx, cmd)
	if err := ctx.Err(); err != nil {
		return true, errors.Join(runErr, err)
	}
	if err := call.verify(); err != nil {
		return true, err
	}
	return true, errors.Join(runErr, call.restoreOutputs(runErr == nil))
}

// sandboxWithin 用相对路径的本地性判断词法包含关系，排除跨卷路径和越过根目录的路径。
// sandboxWithin checks lexical containment using relative-path locality, rejecting cross-volume paths and parent traversal.
func sandboxWithin(root, name string) bool {
	if root == "" || name == "" {
		return false
	}
	rel, err := filepath.Rel(root, name)
	return err == nil && filepath.IsLocal(rel)
}

// drivePath 将会话物理目录换成工具进程可见的短盘符路径。
// drivePath translates a physical path under the session root to the short mapped drive path visible to tool processes.
func (s *sandboxInvocation) drivePath(physical string) string {
	rel, _ := filepath.Rel(s.session.Root, physical)
	return filepath.Join(s.session.Drive, rel)
}

// shadow 工具链使用共享的只读目录，其他输入按宿主卷名摘要分区，
// 避免不同盘符的同名路径相互覆盖。
// shadow maps toolchain paths into the shared read-only tool directory and partitions other inputs
// by host volume digest so identical paths on different drives cannot collide.
func (s *sandboxInvocation) shadow(path string) string {
	path = filepath.Clean(path)
	if sandboxWithin(s.toolchain, path) {
		rel, _ := filepath.Rel(s.toolchain, path)
		return filepath.Join(s.toolDir, rel)
	}
	volume := filepath.VolumeName(path)
	id := digest(strings.ToLower(volume))[:12]
	s.volumes[id] = volume
	return filepath.Join(s.inputs, id, strings.TrimLeft(path[len(volume):], `\/`))
}

// original 将编译器返回的依赖路径还原到宿主。处理短工作目录、原始名称和沙箱盘符，
// 拒绝未知来源。
// original maps a dependency path reported by the compiler back to the host, handling short working
// directories, preserved original names, and sandbox drive paths while rejecting unknown origins.
func (s *sandboxInvocation) original(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return path, nil
	}
	// 短工作目录映射到原始包目录，并核对原文件与沙箱副本内容一致。
	// Map short working-directory paths back to the original package directory and verify content matches the shadow copy.
	if sandboxWithin(s.shortDirectory, path) {
		rel, _ := filepath.Rel(s.shortDirectory, path)
		original := filepath.Join(s.directory, rel)
		return original, compareSandboxRead(original, s.shadow(original))
	}
	if !sandboxWithin(s.session.Drive, path) {
		// 源码中的绝对包含路径可通过虚拟文件系统保持原名，与盘符别名一样需要核对。
		// Absolute include paths may keep their original names via the VFS overlay and must be content-checked just like drive aliases.
		for _, root := range s.roots {
			if sandboxWithin(root, path) {
				return path, compareSandboxRead(path, s.shadow(path))
			}
		}
		return "", fmt.Errorf("compiler returned dependency outside its sandbox %q", path)
	}
	// 沙箱盘符下的路径分别归属共享工具目录或按卷名摘要分区的输入镜像目录。
	// Paths under the sandbox drive belong either to the shared tool directory or to a volume-hashed input mirror.
	rel, _ := filepath.Rel(s.session.Drive, path)
	physical := filepath.Join(s.session.Root, rel)
	if sandboxWithin(s.toolDir, physical) {
		rel, _ := filepath.Rel(s.toolDir, physical)
		return filepath.Join(s.toolchain, rel), nil
	}
	rel, err := filepath.Rel(s.inputs, physical)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("compiler returned unknown dependency %q", path)
	}
	id, leaf, _ := strings.Cut(rel, string(filepath.Separator))
	volume, ok := s.volumes[id]
	if !ok || leaf == "" {
		return "", fmt.Errorf("compiler returned unknown dependency %q", path)
	}
	original := filepath.Join(volume+string(filepath.Separator), leaf)
	// 核对工具实际读取的副本与原文件，防止依赖清单记录与编译输入不相符的内容。
	// Compare the shadow copy read by the tool against the original file so depfiles never record mismatched inputs.
	if err := compareSandboxRead(original, physical); err != nil {
		return "", err
	}
	return original, nil
}

// readTree 镜像尚未覆盖的目录，跳过仓库元数据、构建状态及缓存等排除路径。
// 成功后才登记可用根目录。
// readTree mirrors a directory not yet covered by existing roots, skipping VCS metadata, build state,
// and excluded paths, and records the root only after mirroring succeeds.
func (s *sandboxInvocation) readTree(path string) error {
	if path == "" || sandboxWithin(s.toolchain, path) || slices.ContainsFunc(s.roots, func(root string) bool { return sandboxWithin(root, path) }) && fileExists(s.shadow(path)) {
		return nil
	}
	err := mirrorWindowsTree(s.ctx, path, s.shadow(path), func(candidate string) bool {
		if strings.EqualFold(filepath.Base(candidate), ".git") || strings.EqualFold(filepath.Base(candidate), ".kaede") {
			return true
		}
		return slices.ContainsFunc(s.excluded, func(excluded string) bool {
			return strings.EqualFold(filepath.Clean(excluded), filepath.Clean(candidate))
		})
	}, &s.reads)
	if err == nil {
		s.roots = append(s.roots, path)
	}
	return err
}

// fileExists 用于判断对应的沙箱副本是否已可访问，决定是否需要再复制一次。
// fileExists reports whether a corresponding sandbox shadow path is already accessible without recopying.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// readPath 从命令工作目录解析相对输入。复用已有副本，按需补齐显式指定的文件或目录。
// readPath resolves relative inputs against the command working directory, reusing existing shadow copies
// and mirroring explicitly named files or directories on demand.
func (s *sandboxInvocation) readPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(s.directory, path)
	}
	physical := s.shadow(path)
	if sandboxWithin(s.toolchain, path) || fileExists(physical) {
		return s.drivePath(physical), nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		// 保留缺失目录的映射，由 Clang 按正常的包含查找规则决定是否报错。
		// Keep the mapped path for missing directories so Clang reports errors according to normal include search rules.
		return s.drivePath(physical), nil
	}
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		err = s.readTree(path)
	} else {
		err = mirrorWindowsFile(path, physical, info)
		s.reads = append(s.reads, sandboxRead{path: path, info: info})
	}
	return s.drivePath(physical), err
}

// outputPath 为每个绝对输出路径分配独立子目录并记录回写目标，允许多份产物具有相同文件名。
// outputPath allocates an isolated subdirectory for each absolute output path and records its host destination,
// allowing multiple outputs to share the same basename.
func (s *sandboxInvocation) outputPath(path string, depfile bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("native output %q is not absolute", path)
	}
	path = filepath.Clean(path)
	physical := filepath.Join(s.root, "outputs", fmt.Sprintf("%d", len(s.outputs)), filepath.Base(path))
	if err := os.MkdirAll(filepath.Dir(physical), 0o755); err != nil {
		return "", err
	}
	s.outputs = append(s.outputs, sandboxFile{from: physical, to: path, depfile: depfile})
	return s.drivePath(physical), nil
}

// arguments 按驱动选项识别读路径、写路径和纯标签，分别改写，
// 保留原始参数供其他操作和缓存使用。
// arguments classifies driver arguments as read paths, write paths, or pure labels and rewrites a clone,
// leaving the caller's original slice intact for caching and other steps.
func (s *sandboxInvocation) arguments(args []string, archiver bool) ([]string, error) {
	args = slices.Clone(args)
	preprocessedAssembly := !archiver && slices.Contains(args, "assembler-with-cpp")
	for i := range args {
		arg := args[i]
		var err error
		switch {
		case i > 0 && args[i-1] == "-MT":
			s.dependencyLabel = arg
		case s.moduleScan && i > 0 && args[i-1] == "-o":
			// P1689 仅记录主输出标签，不会创建对应文件。
			// P1689 scanning only records the primary output label and does not create the file.
		case i > 0 && (args[i-1] == "-o" || args[i-1] == "-MF" || args[i-1] == "--out-implib" || archiver && args[i-1] == "rcsD") || i > 1 && args[i-2] == "--out-implib" && args[i-1] == "-Xlinker":
			if arg != "-Xlinker" {
				args[i], err = s.outputPath(arg, args[i-1] == "-MF")
			}
		case strings.HasPrefix(arg, "/Fo") && filepath.IsAbs(strings.TrimPrefix(arg, "/Fo")):
			var mapped string
			mapped, err = s.outputPath(strings.TrimPrefix(arg, "/Fo"), false)
			args[i] = "/Fo" + mapped
		case strings.HasPrefix(arg, "/out:") || strings.HasPrefix(arg, "/implib:"):
			flag, name, _ := strings.Cut(arg, ":")
			var mapped string
			mapped, err = s.outputPath(name, false)
			args[i] = flag + ":" + mapped
		case filepath.IsAbs(arg) || i > 0 && (args[i-1] == "-I" || args[i-1] == "-iquote" || args[i-1] == "-isystem" || args[i-1] == "-include" || args[i-1] == "-isysroot" || args[i-1] == "-T"):
			args[i], err = s.readPath(arg)
			if s.stablePCHPaths && filepath.IsAbs(arg) && !sandboxWithin(s.toolchain, arg) && i > 0 &&
				slices.Contains([]string{"-I", "-iquote", "-isystem", "-include", "-isysroot"}, args[i-1]) {
				// 通过虚拟文件系统以原路径访问已校验的副本。重新打开序列化语法树时，
				// Clang 需要相同名称才能识别先前受 pragma once 保护的文件。
				// Keep the original path via VFS overlay so Clang matches previously pragma-once-guarded files when reloading serialized ASTs.
				args[i] = filepath.ToSlash(arg)
			}
			if preprocessedAssembly {
				args[i] = filepath.ToSlash(args[i])
			}
		default:
			args[i], err = s.rebaseFlag(arg)
			if strings.HasPrefix(arg, "-ffile-prefix-map=") && args[i] != arg {
				// 同一源码可通过沙箱盘符或文件映射中的原始名称访问，两种拼写都需要路径映射。
				// Keep both the rebased and original prefix mappings because sources may be referenced via either the sandbox drive or VFS name.
				args = append(args, arg)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if preprocessedAssembly {
		args = assemblyDebugMaps(args)
	}
	return args, nil
}

// assemblyDebugMaps 为预处理汇编行标记中的反斜杠和非 ASCII 字节补充转义后的调试路径映射。
// assemblyDebugMaps adds escaped -fdebug-prefix-map entries matching backslashes and non-ASCII bytes in preprocessed assembly line markers.
func assemblyDebugMaps(args []string) []string {
	// Clang 的集成汇编器会在 DWARF 中保留行标记里经过转义的路径。
	// Clang's integrated assembler preserves the escaped path spelling from line markers in DWARF output.
	for _, flag := range args {
		mapping, ok := strings.CutPrefix(flag, "-ffile-prefix-map=")
		if !ok {
			continue
		}
		from, to, ok := strings.Cut(mapping, "=")
		if !ok {
			continue
		}
		var escaped strings.Builder
		// 将反斜杠加倍、非 ASCII 字节（> '~'）转为八进制转义，以匹配行标记里的字面形式。
		// Double backslashes and octal-escape non-ASCII bytes (> '~') to match the literal form in line markers.
		for i := range len(from) {
			c := from[i]
			switch {
			case c == '\\':
				escaped.WriteString(`\\`)
			case c > '~':
				fmt.Fprintf(&escaped, `\%03o`, c)
			default:
				escaped.WriteByte(c)
			}
		}
		if escaped.String() != from {
			args = append(args, "-fdebug-prefix-map="+escaped.String()+"="+to)
		}
	}
	return args
}

// rebaseFlag 处理路径直接嵌在选项值中的情形。模块名、映射目标和路径分隔符形式保持不变。
// rebaseFlag rewrites flags whose values embed filesystem paths while preserving module names,
// remap targets, and path separator style.
func (s *sandboxInvocation) rebaseFlag(arg string) (string, error) {
	if mapping, ok := strings.CutPrefix(arg, "-fmodule-file="); ok {
		name, file, found := strings.Cut(mapping, "=")
		if found && filepath.IsAbs(file) {
			mapped, err := s.readPath(file)
			return "-fmodule-file=" + name + "=" + mapped, err
		}
	}
	for _, flag := range []string{"--ld-path=", "--sysroot=", "-resource-dir=", "-B", "-L", "/libpath:", "/wholearchive:"} {
		if path, ok := strings.CutPrefix(arg, flag); ok && filepath.IsAbs(path) {
			mapped, err := s.readPath(path)
			return flag + mapped, err
		}
	}
	if mapping, ok := strings.CutPrefix(arg, "-ffile-prefix-map="); ok {
		from, to, found := strings.Cut(mapping, "=")
		if found && filepath.IsAbs(from) {
			mapped := s.drivePath(s.shadow(from))
			separator := string(filepath.Separator)
			if strings.HasSuffix(from, "/") {
				mapped = filepath.ToSlash(mapped)
				separator = "/"
			}
			return "-ffile-prefix-map=" + strings.TrimRight(mapped, `\/`) + separator + "=" + to, nil
		}
	}
	return arg, nil
}

// environment 重建沙箱内的 PATH 与临时目录变量，保留上层已筛选的其他环境项。
// environment rebuilds PATH and temporary-directory variables for the sandbox while preserving all other filtered environment entries.
func (s *sandboxInvocation) environment(env []string) []string {
	result := make([]string, 0, len(env)+4)
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "PATH", "TEMP", "TMP", "TMPDIR":
		default:
			result = append(result, item)
		}
	}
	temp := s.drivePath(s.root)
	return append(result, "PATH="+s.drivePath(filepath.Join(s.toolDir, "bin")), "TEMP="+temp, "TMP="+temp, "TMPDIR="+temp)
}

// overlay 为 Clang 生成目录映射，只保留未被父目录覆盖的根，
// 使工具按原路径读取隔离后的文件。
// overlay emits a Clang VFS directory-remap JSON file keeping only roots not covered by a parent root,
// so tools read isolated shadow copies under their original host paths.
func (s *sandboxInvocation) overlay() (string, error) {
	// directoryMapping 描述 Clang VFS overlay 中的一条目录重定向规则。
	// directoryMapping describes a single directory-remap entry in a Clang VFS overlay.
	type directoryMapping struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		External string `json:"external-contents"`
	}
	var roots []directoryMapping
	for i, root := range s.roots {
		covered := false
		// 若某目录已被另一父目录覆盖（大小写不敏感重复项保留较早出现者），跳过以避免冗余映射。
		// Skip directories already covered by another parent root (keeping the earlier entry on case-insensitive duplicates).
		for j, parent := range s.roots {
			if i != j && sandboxWithin(parent, root) && (!strings.EqualFold(parent, root) || j < i) {
				covered = true
				break
			}
		}
		if !covered {
			roots = append(roots, directoryMapping{"directory-remap", filepath.ToSlash(root), filepath.ToSlash(s.drivePath(s.shadow(root)))})
		}
	}
	// UseExternalNames 保持 false，使 Clang 对外仍报告原始宿主路径，同时从沙箱副本读取内容。
	// Keep UseExternalNames false so Clang still reports original host paths while reading from sandbox shadow copies.
	overlay := struct {
		Version          int                `json:"version"`
		UseExternalNames bool               `json:"use-external-names"`
		Roots            []directoryMapping `json:"roots"`
	}{Roots: roots}
	data, err := json.Marshal(overlay)
	if err != nil {
		return "", err
	}
	path := filepath.Join(s.root, "files.json")
	return s.drivePath(path), os.WriteFile(path, data, 0o600)
}

// verify 在写回输出前检查镜像时记录的文件身份、大小与修改时间，发现输入变化即中止。
// verify checks each mirrored file's identity, size, and modification time before restoring outputs, aborting if any input changed.
func (s *sandboxInvocation) verify() error {
	for _, read := range s.reads {
		info, err := os.Stat(read.path)
		if err != nil || !os.SameFile(read.info, info) || info.Size() != read.info.Size() || !info.ModTime().Equal(read.info.ModTime()) {
			return fmt.Errorf("WORKSPACE_CHANGED: native input changed during the command: %s", read.path)
		}
	}
	return nil
}

// restoreOutputs 只从会话根内打开普通输出文件，依赖清单先还原路径再原子写回。
// 失败时仅尝试取回依赖清单，便于配置探测识别缺失输入。
// restoreOutputs reads regular output files scoped under the session root, rebasing depfiles before
// atomically writing them back. On failure it only attempts to recover depfiles so configure probes can inspect missing inputs.
func (s *sandboxInvocation) restoreOutputs(succeeded bool) error {
	root, err := os.OpenRoot(s.session.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, output := range s.outputs {
		// 先以 OpenRoot 约束只从会话根内读取；命令失败时允许 depfile 尚不存在并跳过其余产物。
		// Confine reads to the session root via OpenRoot; when the command fails, tolerate missing depfiles and skip all other outputs.
		if !succeeded && !output.depfile {
			continue
		}
		rel, _ := filepath.Rel(s.session.Root, output.from)
		file, err := root.Open(rel)
		if errors.Is(err, fs.ErrNotExist) && !succeeded {
			continue
		}
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			file.Close()
			return fmt.Errorf("native output %s is not a regular file", output.to)
		}
		err = platform.AtomicWrite(output.to, 0o644, func(w io.Writer) error {
			if !output.depfile {
				_, err := io.Copy(w, file)
				return err
			}
			data, err := io.ReadAll(file)
			if err != nil {
				return err
			}
			dataString, err := actioncache.RebaseDepfile(string(data), s.dependencyLabel, s.original)
			if err != nil {
				return err
			}
			_, err = io.WriteString(w, dataString)
			return err
		})
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	return nil
}

// mirrorWindowsTree 规范化显式根目录后遍历并复制，调用方可以裁剪子树，
// 并选择是否记录各项的初始文件信息。
// mirrorWindowsTree canonicalizes the explicit root directory, walks and mirrors its contents,
// supports caller-provided subtree pruning, and optionally records initial metadata for each entry.
func mirrorWindowsTree(ctx context.Context, source, destination string, skip func(string) bool, reads *[]sandboxRead) error {
	resolved, err := platform.CanonicalPath(source)
	if err != nil {
		return fmt.Errorf("resolve filesystem input %s: %w", source, err)
	}
	return filepath.WalkDir(resolved, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(resolved, path)
		original := filepath.Join(source, rel)
		if rel != "." && skip != nil && skip(original) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) && !entry.IsDir() && entry.Type()&fs.ModeType != 0 {
			// 无关的悬空链接不作为输入复制，若源码显式引用缺失文件，仍由编译器报告。
			// Ignore unrelated dangling symlinks; if source code explicitly references a missing file, the compiler reports it.
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() && !entry.IsDir() {
			// 只解析显式指定为输入根的目录链接，不沿遍历途中发现的目录链接继续进入其他目录。
			// Resolve directory links only when given as explicit input roots; do not traverse nested directory links during the walk.
			return nil
		}
		out := filepath.Join(destination, rel)
		if reads != nil {
			*reads = append(*reads, sandboxRead{path: original, info: info})
		}
		if info.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		return mirrorWindowsFile(path, out, info)
	})
}

// mirrorWindowsFile 只复制普通文件，打开后核对文件身份和元数据，复制完成后同步修改时间。
// mirrorWindowsFile copies only regular files, re-checks file identity and metadata after opening,
// and synchronizes the destination modification time once copied.
func mirrorWindowsFile(source, destination string, before fs.FileInfo) error {
	if !before.Mode().IsRegular() {
		return fmt.Errorf("native input %s is not a regular file", source)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(before, opened) || before.Size() != opened.Size() || !before.ModTime().Equal(opened.ModTime()) {
		return fmt.Errorf("WORKSPACE_CHANGED: native input changed while opening %s", source)
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	return os.Chtimes(destination, before.ModTime(), before.ModTime())
}

// compareSandboxRead 比较原文件与工具所见副本的 SHA-256 摘要，
// 避免仅凭路径或时间戳认定两者相同。
// compareSandboxRead compares SHA-256 digests of the original file and its shadow copy instead of
// trusting paths or timestamps alone.
func compareSandboxRead(original, shadow string) error {
	read := func(path string) ([sha256.Size]byte, error) {
		var result [sha256.Size]byte
		input, err := os.Open(path)
		if err != nil {
			return result, err
		}
		defer input.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, input); err != nil {
			return result, err
		}
		copy(result[:], hash.Sum(nil))
		return result, nil
	}
	a, err := read(original)
	if err != nil {
		return err
	}
	b, err := read(shadow)
	if err != nil {
		return err
	}
	if a != b {
		return fmt.Errorf("WORKSPACE_CHANGED: native dependency changed during the command: %s", original)
	}
	return nil
}
