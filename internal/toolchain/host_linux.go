// host_linux.go 在 Linux 宿主上检查运行内核版本与系统 glibc ABI 兼容性。
// host_linux.go checks the running kernel version and system glibc ABI compatibility on Linux hosts.

package toolchain

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

// 指定 Linux x86-64 工具链期望的动态加载器和 glibc 版本符号，
// 宿主检查据此核实系统运行库是否兼容。
// Defines the dynamic loader path and glibc symbol version expected by the Linux x86-64 toolchain;
// host checks use these to verify system runtime compatibility.
const (
	// linuxInterpreter 为 x86-64 Linux 动态加载器的标准路径。
	// linuxInterpreter is the standard path to the x86-64 Linux dynamic loader.
	linuxInterpreter = "/lib64/ld-linux-x86-64.so.2"
	// glibcABI 为工具链要求的最低 glibc 符号版本节点。
	// glibcABI is the minimum glibc symbol version node required by the toolchain.
	glibcABI = "GLIBC_2.17"
)

// checkHost 读取实际运行内核的版本，并在打开工具链前检查宿主 glibc 的最低 ABI。
// checkHost reads the running kernel version and verifies the minimum host glibc ABI before opening the toolchain.
func checkHost(*index) error {
	var host unix.Utsname
	if err := unix.Uname(&host); err != nil {
		return fmt.Errorf("read host Linux kernel version: %w", err)
	}
	// host.Release 是以 NUL 结尾的定长字节数组，截断为字符串后再解析主次版本号。
	// host.Release is a fixed-length NUL-terminated byte array; convert it to a string before parsing major/minor numbers.
	return checkLinuxBaseline(unix.ByteSliceToString(host.Release[:]), checkSystemGlibc)
}

// checkLinuxBaseline 只解析内核版本的主次数字，允许发行版后缀。
// 满足 Linux 3.2 下限后再检查 C 运行库。
// checkLinuxBaseline parses only the kernel major and minor numbers, allowing distro suffixes,
// and invokes checkGlibc only after confirming Linux 3.2 or newer.
func checkLinuxBaseline(release string, checkGlibc func() error) error {
	var major, minor uint64
	if _, err := fmt.Sscanf(release, "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("invalid host Linux kernel version %q", release)
	}
	if major < 3 || major == 3 && minor < 2 {
		return fmt.Errorf("this toolchain requires Linux kernel 3.2 or newer. Host kernel is %s", release)
	}
	return checkGlibc()
}

// checkSystemGlibc 直接解析宿主加载器和 libc 的 ELF 元数据，检查是否提供所需的符号版本，
// 无需执行待验证的程序。
// checkSystemGlibc inspects the ELF metadata of the host dynamic loader and libc directly
// to confirm the required symbol version without executing target binaries.
func checkSystemGlibc() error {
	loaderPath, err := filepath.EvalSymlinks(linuxInterpreter)
	if err != nil {
		return fmt.Errorf("this toolchain requires the x86-64 glibc interpreter %s: %w", linuxInterpreter, err)
	}
	// 先校验动态加载器本身是符合预期的 x86-64 共享对象，再以其所在目录作为 libc 的首选搜索位置。
	// Validate that the dynamic loader itself is the expected x86-64 shared object, then search its directory first for libc.
	loader, err := openSystemELF(loaderPath, filepath.Base(linuxInterpreter))
	if err != nil {
		return err
	}
	defer loader.Close()

	// 多数系统将加载器和 libc 放在同一目录。若二者分开安装，仅在常见系统库目录中继续查找。
	// Most systems place the loader and libc in the same directory; if split, search only standard system library paths.
	dirs := []string{
		filepath.Dir(loaderPath), "/lib/x86_64-linux-gnu", "/lib64", "/usr/lib64",
		"/usr/lib/x86_64-linux-gnu", "/lib", "/usr/lib",
	}
	for _, dir := range dirs {
		name := filepath.Join(dir, "libc.so.6")
		libc, err := openSystemELF(name, "libc.so.6")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		// 除 ErrNotExist 外所有分支都会立即返回，因此循环内的 defer 至多注册一次。
		// Every branch other than ErrNotExist returns immediately, so this defer registers at most once.
		defer libc.Close()
		versions, err := libc.DynamicVersions()
		if err != nil {
			return fmt.Errorf("read glibc ABI versions from %s: %w", name, err)
		}
		if !hasGlibcBaseline(versions) {
			return fmt.Errorf("this toolchain requires glibc 2.17 or newer with the %s ABI. %s does not provide it", glibcABI, name)
		}
		return nil
	}
	return errors.New("this toolchain requires glibc 2.17 or newer. libc.so.6 was not found in the system library directories")
}

// openSystemELF 只打开常规文件，按 SONAME、架构、位数、字节序及 ELF 类型核对系统共享库。
// 成功后的关闭责任交给调用方。
// openSystemELF opens only regular files and validates SONAME, architecture, class, endianness, and ELF type.
// On success, the caller is responsible for closing the returned file.
func openSystemELF(filename, soname string) (*elf.File, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular system library at %s", filename)
	}
	file, err := elf.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("read system library %s: %w", filename, err)
	}
	// 同时核对唯一的 DT_SONAME 以及 x86-64、64 位、小端、共享对象（ET_DYN）头字段，拒绝同名伪造文件。
	// Verify a unique DT_SONAME alongside x86-64, 64-bit, little-endian, and ET_DYN header fields to reject spoofed files.
	names, err := file.DynString(elf.DT_SONAME)
	if err != nil || len(names) != 1 || names[0] != soname || file.Machine != elf.EM_X86_64 ||
		file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB || file.Type != elf.ET_DYN {
		file.Close()
		return nil, fmt.Errorf("%s is not the expected x86-64 system library %s", filename, soname)
	}
	return file, nil
}

// hasGlibcBaseline 查找明确导出的 GLIBC_2.17 版本节点，避免仅凭文件名推测 ABI 兼容性。
// hasGlibcBaseline searches for an explicitly exported GLIBC_2.17 version node rather than inferring ABI compatibility from filenames.
func hasGlibcBaseline(versions []elf.DynamicVersion) bool {
	return slices.ContainsFunc(versions, func(version elf.DynamicVersion) bool {
		return version.Name == glibcABI
	})
}
