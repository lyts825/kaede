//go:build linux && (amd64 || arm64)

// 文件 generator_command_linux.go 在 Linux (amd64/arm64) 上通过 Landlock ABI 3+、
// no_new_privs、能力清零、RLIMIT_FSIZE 和元数据系统调用过滤来约束原生生成器执行。
// File generator_command_linux.go confines native generators on Linux (amd64/arm64) using
// Landlock ABI 3+, no_new_privs, capability dropping, RLIMIT_FSIZE, and metadata syscall filtering.

package platform

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// offlineGeneratorArgument 区分原生生成器启动和普通工具启动，前者还要传入三个受限目录。
// offlineGeneratorArgument distinguishes native generator re-exec from ordinary tool launches;
// the former also passes the three confined directories.
const offlineGeneratorArgument = "--kaede-internal-offline-generator"

// runConfinedGenerator 按工具、输入、输出的固定顺序传递目录，
// 供重新启动的内部进程安装文件系统规则。
// runConfinedGenerator passes directories in the fixed order (tools, input, output)
// so the re-exec'd internal process can install filesystem rules.
func runConfinedGenerator(ctx context.Context, cmd *exec.Cmd, tools, input, output string) error {
	return runLinuxToolCommand(ctx, cmd, []string{tools, input, output})
}

// generatorRuntimeEnvironment 将暂存的运行库目录加入动态加载器搜索路径，
// 不继承宿主已有的 LD_LIBRARY_PATH。
// generatorRuntimeEnvironment sets the dynamic loader search path to the staged runtime directory
// without inheriting the host's LD_LIBRARY_PATH.
func generatorRuntimeEnvironment(tools string) []string { return []string{"LD_LIBRARY_PATH=" + tools} }

// linuxGeneratorMetadataSyscalls 列出需要在 Landlock 之外单独过滤的系统调用，
// 涵盖权限、所有者、时间戳和扩展属性等生成器无需更改的元数据。
// linuxGeneratorMetadataSyscalls lists metadata syscalls (permissions, ownership, timestamps, xattrs)
// to filter in addition to Landlock because generators do not need to modify them.
func linuxGeneratorMetadataSyscalls() []uint32 {
	calls := []uint32{
		unix.SYS_FCHMOD, unix.SYS_FCHMODAT, unix.SYS_FCHMODAT2,
		unix.SYS_FCHOWN, unix.SYS_FCHOWNAT, unix.SYS_UTIMENSAT,
		unix.SYS_SETXATTR, unix.SYS_LSETXATTR, unix.SYS_FSETXATTR, unix.SYS_SETXATTRAT,
		unix.SYS_GETXATTR, unix.SYS_LGETXATTR, unix.SYS_FGETXATTR, unix.SYS_GETXATTRAT,
		unix.SYS_LISTXATTR, unix.SYS_LLISTXATTR, unix.SYS_FLISTXATTR, unix.SYS_LISTXATTRAT,
		unix.SYS_REMOVEXATTR, unix.SYS_LREMOVEXATTR, unix.SYS_FREMOVEXATTR, unix.SYS_REMOVEXATTRAT,
	}
	if runtime.GOARCH == "amd64" {
		// 这些旧版 x86-64 系统调用在 arm64 的调用表中不存在。
		// These legacy x86-64 syscalls do not exist in the arm64 syscall table.
		const chmod, chown, lchown, utime, utimes, futimesat = 90, 92, 94, 132, 235, 261
		calls = append(calls, chmod, chown, lchown, utime, utimes, futimesat)
	}
	return calls
}

// confineLinuxGenerator 在执行生成器前设置 Landlock 访问范围、清除进程能力并限制单个输出文件大小。
// 任一步不受支持或失败都应终止启动。
// confineLinuxGenerator applies Landlock access rules, drops process capabilities, and limits per-file output size
// before executing the generator. Any unsupported or failed step aborts launch.
func confineLinuxGenerator(program, tools, input, output string) error {
	// LANDLOCK_CREATE_RULESET_VERSION(1) 查询内核支持的最高 ABI；
	// ABI 3 引入了 LANDLOCK_ACCESS_FS_TRUNCATE，用于精确约束输出文件截断。
	// LANDLOCK_CREATE_RULESET_VERSION (1) queries the highest kernel-supported ABI;
	// ABI 3 introduced LANDLOCK_ACCESS_FS_TRUNCATE to precisely confine output file truncation.
	const queryABI = 1
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, queryABI)
	if errno != 0 {
		return fmt.Errorf("native generator needs Linux Landlock ABI 3 or newer: %w", errno)
	}
	if abi < 3 {
		return fmt.Errorf("native generator needs Linux Landlock ABI 3 or newer (found %d)", abi)
	}
	const read = unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	const execute = unix.LANDLOCK_ACCESS_FS_EXECUTE
	const write = unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE
	const unavailable = unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER
	// 将禁止的操作也纳入规则集的管控范围，随后只为各路径授予确实需要的权限。
	// Include disallowed operations in the handled access mask, then grant only the permissions each path needs.
	var ruleset = unix.LandlockRulesetAttr{Access_fs: read | write | execute | unavailable}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&ruleset)), unsafe.Sizeof(ruleset.Access_fs), 0)
	if errno != 0 {
		return fmt.Errorf("create native generator Landlock rules: %w", errno)
	}
	defer unix.Close(int(fd))
	for _, rule := range []struct {
		path   string
		access uint64
	}{{program, execute | unix.LANDLOCK_ACCESS_FS_READ_FILE}, {tools, read}, {input, read}, {output, read | write}} {
		if err := addLinuxGeneratorRule(fd, rule.path, rule.access); err != nil {
			return err
		}
	}
	loader, err := linuxGeneratorLoader(program)
	if err != nil {
		return err
	}
	// 只有动态链接的 ELF 才需要读取宿主系统库和加载器缓存，
	// 额外的执行权限仅授予已验证的解释器路径。
	// Only dynamically linked ELFs need read access to host system libraries and the loader cache;
	// execute permission is granted solely to the validated interpreter path.
	if loader != "" {
		for _, path := range linuxLoaderDirectories {
			if err := addLinuxGeneratorRule(fd, path, read); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := addLinuxGeneratorRule(fd, "/etc/ld.so.cache", unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := addLinuxGeneratorRule(fd, loader, execute|unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil {
			return err
		}
	}
	// 先设置 no_new_privs（非特权安装 Landlock 的前提并禁止提权），再清空全部 64 位能力集
	// （LINUX_CAPABILITY_VERSION_3 对应两个 CapUserData），最后启用 Landlock 规则。
	// Set no_new_privs first (required for unprivileged Landlock and blocks privilege escalation),
	// then clear all 64 capability bits (two CapUserData entries for LINUX_CAPABILITY_VERSION_3),
	// and finally enforce the Landlock ruleset.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set native generator no_new_privs: %w", err)
	}
	credentials := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var noCapabilities [2]unix.CapUserData
	if err := unix.Capset(&credentials, &noCapabilities[0]); err != nil {
		return fmt.Errorf("drop native generator capabilities: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("apply native generator Landlock rules: %w", errno)
	}
	// 内核限制单个文件长度，所有输出合计的上限还要在收集结果时验证。
	// The kernel caps each individual file; the combined limit across all outputs is checked during collection.
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: maxGeneratorOutputs, Max: maxGeneratorOutputs}); err != nil {
		return fmt.Errorf("limit native generator output size: %w", err)
	}
	return nil
}

// addLinuxGeneratorRule 通过 O_PATH 句柄把访问权限关联到实际文件或目录，
// 规则添加完即可关闭临时句柄。
// addLinuxGeneratorRule attaches allowed access rights to a file or directory via an O_PATH descriptor
// and closes the temporary descriptor once the rule is installed.
func addLinuxGeneratorRule(fd uintptr, path string, access uint64) error {
	parent, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open native generator sandbox path %q: %w", path, err)
	}
	defer unix.Close(parent)
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(parent)}
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("add native generator sandbox path %q: %w", path, errno)
	}
	return nil
}

// linuxLoaderDirectories 限定动态加载器的来源范围，
// 并用于配置动态链接程序可读取的系统库目录。
// linuxLoaderDirectories restricts allowed dynamic loader locations
// and defines the system library directories readable by dynamically linked executables.
var linuxLoaderDirectories = []string{"/usr/lib", "/usr/lib64", "/lib", "/lib64"}

// linuxGeneratorLoader 从 ELF 的 PT_INTERP 段读取有长度上限的解释器路径。
// 解析链接后仍须位于允许的系统库目录内，无解释器段时返回空串。
// linuxGeneratorLoader reads a bounded interpreter path from the ELF PT_INTERP segment.
// After resolving symlinks it must remain inside an allowed system library directory;
// returns an empty string if no PT_INTERP segment is present.
func linuxGeneratorLoader(program string) (string, error) {
	binary, err := elf.Open(program)
	if err != nil {
		return "", fmt.Errorf("native generator is not a supported ELF executable: %w", err)
	}
	defer binary.Close()
	for _, header := range binary.Progs {
		if header.Type != elf.PT_INTERP {
			continue
		}
		// 多读 1 字节以识别超过 4096 字节的异常解释器段，并要求以 NUL 结尾。
		// Read 1 extra byte to detect oversized (>4096-byte) interpreter segments and require a trailing NUL.
		data, err := io.ReadAll(io.LimitReader(header.Open(), 4097))
		if err != nil || len(data) < 2 || len(data) > 4096 || data[len(data)-1] != 0 {
			return "", fmt.Errorf("native generator has an invalid ELF interpreter")
		}
		loader := string(data[:len(data)-1])
		if !filepath.IsAbs(loader) || strings.ContainsRune(loader, 0) {
			return "", fmt.Errorf("native generator needs a system ELF interpreter")
		}
		canonical, err := filepath.EvalSymlinks(loader)
		if err != nil {
			return "", err
		}
		// 解析符号链接后仍须严格位于允许的系统库目录之内（不能等于目录本身或经 ".." 逃逸）。
		// After symlink resolution, the path must lie strictly inside an allowed system library directory (not equal to it or escaping via "..").
		for _, dir := range linuxLoaderDirectories {
			relative, err := filepath.Rel(dir, canonical)
			if err == nil && relative != "." && filepath.IsLocal(relative) {
				return canonical, nil
			}
		}
		return "", fmt.Errorf("native generator needs an ELF interpreter in the host system library directories")
	}
	return "", nil
}
