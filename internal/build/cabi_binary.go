// 本文件检查 ELF 与 COFF/PE 对象文件及共享库的符号导出和运行时导入，确保 C ABI 库满足原生 C 合约。
// This file inspects ELF and COFF/PE objects and shared libraries to verify exported symbols and runtime imports against C ABI contracts.

package build

import (
	"bytes"
	"debug/elf"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
)

// cABIImage 记录可见定义及其是否符合函数要求，同时保留共享库导入的运行时依赖。
// cABIImage records visible symbol definitions (whether each is a strong function) and dynamic runtime library imports.
type cABIImage struct {
	functions map[string]bool // 符号名到是否为强函数定义的映射 / Map from symbol name to whether it is a strong function definition
	imports   []string        // 共享库直接声明依赖（或延迟导入）的动态库名列表 / Direct and delayed dynamic library imports
}

// checkCABIBinary 比对共享库导出与合约，逐项确认符号由本库自己的 C 对象定义，
// 并检查导入的运行库。
// checkCABIBinary verifies shared library exports against the contract, confirms each symbol originates from the library's own C objects,
// and rejects prohibited C++ runtime imports.
func checkCABIBinary(target string, u *unit, objects []actioncache.Input, library string) error {
	system := model.OSForTarget(target)
	image, err := readCABIImage(system, library, false)
	if err != nil {
		return cABIConflict(u, "read linked C ABI library: %v", err)
	}
	names := make([]string, 0, len(image.functions))
	for name := range image.functions {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(u.cABI.exports, names) {
		return cABIConflict(u, "declared exports %q differ from linked exports %q", u.cABI.exports, names)
	}
	for _, name := range u.cABI.exports {
		if !image.functions[name] {
			return cABIConflict(u, "linked export %q is not a local function", name)
		}
	}
	// 导出表能说明对外暴露了什么，却无法判定实现归属。再核对本单元各对象文件的定义。
	// The export table proves what is exposed, not who implemented it; cross-check definitions in this unit's own objects.
	defined := make(map[string]bool, len(names))
	for _, object := range objects {
		definitions, err := readCABIImage(system, object.Path, true)
		if err != nil {
			return cABIConflict(u, "read compiled C definitions: %v", err)
		}
		for _, name := range names {
			defined[name] = defined[name] || definitions.functions[name]
		}
	}
	for _, name := range names {
		if !defined[name] {
			return cABIConflict(u, "export %q must be defined by this library's own C sources", name)
		}
	}
	for _, imported := range image.imports {
		if cXXRuntimeImport(imported) {
			return cABIConflict(u, "C ABI library imports C++ runtime component %q", imported)
		}
	}
	return nil
}

// cXXRuntimeImport 统一路径分隔符与大小写后，按库文件名前缀识别受限制的 C++ 运行时组件。
// cXXRuntimeImport normalizes separators and case, then matches library filename prefixes identifying restricted C++ runtime components.
func cXXRuntimeImport(imported string) bool {
	name := strings.ToLower(path.Base(strings.ReplaceAll(imported, `\`, "/")))
	return slices.ContainsFunc([]string{"libc++", "libstdc++", "libcpx-cxx", "libunwind", "libgcc_s", "msvcp", "vcruntime"},
		func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// readCABIImage 打开目标文件并在句柄有效期内解析其符号，object 区分可重定位对象与共享库。
// readCABIImage opens a binary file and parses its symbols; object distinguishes relocatable objects from shared libraries.
func readCABIImage(system, file string, object bool) (cABIImage, error) {
	input, err := os.Open(file)
	if err != nil {
		return cABIImage{}, err
	}
	defer input.Close()
	return readCABISymbols(system, input, object)
}

// readCABISymbols 在文件或归档成员上统一解析符号。先排除不能按原生符号验证的位码，
// 再按目标平台分派。
// readCABISymbols parses symbols from a file or archive member, rejecting LTO bitcode that lacks native symbols before dispatching by OS.
func readCABISymbols(system string, input io.ReaderAt, object bool) (cABIImage, error) {
	if object {
		var magic [4]byte
		// 拒绝 LLVM 原始 bitcode（'BC\xc0\xde'）与 bitcode wrapper（\xde\xc0\x17\x0b）文件。
		// Reject raw LLVM bitcode ('BC\xc0\xde') and bitcode wrapper (\xde\xc0\x17\x0b) objects.
		if _, err := input.ReadAt(magic[:], 0); err == nil &&
			(magic == [4]byte{'B', 'C', 0xc0, 0xde} || magic == [4]byte{0xde, 0xc0, 0x17, 0x0b}) {
			return cABIImage{}, fmt.Errorf("C ABI requires native objects without LTO bitcode")
		}
	}
	switch system {
	case "windows":
		return readCABICOFF(input, object)
	case "linux":
		return readCABILinux(input, object)
	default:
		return cABIImage{}, fmt.Errorf("unsupported C ABI image format for %s", system)
	}
}

// readCABILinux 对 ELF 对象使用完整符号表，对共享库只读取动态可见定义和所依赖的库。
// 弱定义不算强函数。
// readCABILinux reads the full symbol table for ELF objects or dynamic visible symbols and imports for shared libraries.
// Weak definitions do not qualify as strong functions.
func readCABILinux(input io.ReaderAt, object bool) (cABIImage, error) {
	result := cABIImage{functions: make(map[string]bool)}
	f, err := elf.NewFile(input)
	if err != nil {
		return result, err
	}
	var symbols []elf.Symbol
	if object {
		if f.Type != elf.ET_REL || f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 {
			return result, fmt.Errorf("expected a native ELF x86-64 object")
		}
		for _, section := range f.Sections {
			if strings.HasPrefix(section.Name, ".gnu.lto_") || section.Name == ".llvmbc" {
				return result, fmt.Errorf("C ABI requires native objects without LTO bitcode")
			}
		}
		symbols, err = f.Symbols()
	} else {
		if f.Type != elf.ET_DYN {
			return result, fmt.Errorf("expected an ELF shared library")
		}
		result.imports, err = f.ImportedLibraries()
		if err != nil {
			return result, err
		}
		symbols, err = f.DynamicSymbols()
	}
	if err != nil {
		return result, err
	}
	for _, symbol := range symbols {
		binding, visibility := elf.ST_BIND(symbol.Info), elf.ST_VISIBILITY(symbol.Other)
		// 共享库仅统计对外可见的 DEFAULT/PROTECTED 定义；对象文件还需检查所有非局部强弱定义。
		// Count only DEFAULT/PROTECTED symbols for shared libraries; for objects inspect all non-local strong or weak definitions.
		if symbol.Section != elf.SHN_UNDEF && binding != elf.STB_LOCAL && (object || visibility == elf.STV_DEFAULT || visibility == elf.STV_PROTECTED) {
			result.functions[symbol.Name] = elf.ST_TYPE(symbol.Info) == elf.STT_FUNC && binding == elf.STB_GLOBAL
		}
	}
	return result, nil
}

// readCABICOFF 分别解析 COFF 对象与 PE 动态库。对象依据节号、存储类别和类型，
// 动态库依据导出表与可执行节。
// readCABICOFF parses COFF objects (using section number, storage class, and symbol type) and PE DLLs (using export tables and executable sections).
func readCABICOFF(input io.ReaderAt, object bool) (cABIImage, error) {
	result := cABIImage{functions: make(map[string]bool)}
	f, err := pe.NewFile(input)
	if err != nil {
		return result, err
	}
	if object {
		if f.OptionalHeader != nil || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
			return result, fmt.Errorf("expected a native COFF x64 object")
		}
		for _, section := range f.Sections {
			if section.Name == ".llvmbc" {
				return result, fmt.Errorf("C ABI requires native objects without LTO bitcode")
			}
		}
		for _, symbol := range f.Symbols {
			// COFF 存储类别与节号：2=IMAGE_SYM_CLASS_EXTERNAL，105=WEAK_EXTERNAL，-1=IMAGE_SYM_ABSOLUTE。
			// SectionNumber==0 且 Value!=0 表示未初始化的 COMMON 定义；Type&0x20 表示函数类型（MSCOFF DT_FCN）。
			// COFF constants: 2=IMAGE_SYM_CLASS_EXTERNAL, 105=WEAK_EXTERNAL, -1=IMAGE_SYM_ABSOLUTE.
			// SectionNumber==0 with Value!=0 denotes a COMMON symbol; Type&0x20 marks a function (MSCOFF DT_FCN).
			const external, weakExternal, absolute = 2, 105, -1
			defined := symbol.SectionNumber > 0 || symbol.SectionNumber == absolute || symbol.SectionNumber == 0 && symbol.Value != 0
			if defined && (symbol.StorageClass == external || symbol.StorageClass == weakExternal) {
				result.functions[symbol.Name] = symbol.SectionNumber > 0 && symbol.StorageClass == external && symbol.Type&0x20 != 0
			}
		}
		return result, nil
	}
	opt, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || f.Characteristics&pe.IMAGE_FILE_DLL == 0 || opt.NumberOfRvaAndSizes < 1 {
		return result, fmt.Errorf("expected a Windows x64 DLL with an export table")
	}
	exports := opt.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_EXPORT]
	// PE IMAGE_EXPORT_DIRECTORY 固定 40 字节：偏移 20/24 分别为函数地址数/名称数，28/32/36 分别为地址/名称/序号表 RVA。
	// PE IMAGE_EXPORT_DIRECTORY is 40 bytes: offsets 20/24 hold function/name counts; 28/32/36 hold address/name/ordinal table RVAs.
	head, err := cABIPERange(f, exports.VirtualAddress, 40, false)
	if err != nil || exports.Size < 40 {
		return result, fmt.Errorf("invalid PE export table")
	}
	u32 := binary.LittleEndian.Uint32
	// 要求每个导出都有名称，限制表项数（<= 1<<20）后再计算三张表的字节数防溢出。
	// Require named exports and cap counts (<= 1<<20) before computing table byte sizes to prevent overflow.
	count := u32(head[24:])
	if count == 0 || count > 1<<20 || count != u32(head[20:]) {
		return result, fmt.Errorf("invalid PE export counts or ordinal-only exports")
	}
	addresses, err := cABIPERange(f, u32(head[28:]), int(count)*4, false)
	if err != nil {
		return result, err
	}
	names, err := cABIPERange(f, u32(head[32:]), int(count)*4, false)
	if err != nil {
		return result, err
	}
	ordinals, err := cABIPERange(f, u32(head[36:]), int(count)*2, false)
	if err != nil {
		return result, err
	}
	seen := make(map[uint16]bool, count)
	for i := range int(count) {
		ordinal := binary.LittleEndian.Uint16(ordinals[i*2:])
		if uint32(ordinal) >= count || seen[ordinal] {
			return result, fmt.Errorf("invalid or repeated PE export ordinal")
		}
		seen[ordinal] = true
		name, err := cABIPEString(f, u32(names[i*4:]))
		if err != nil {
			return result, err
		}
		if _, exists := result.functions[name]; exists {
			return result, fmt.Errorf("repeated PE export %q", name)
		}
		rva := u32(addresses[int(ordinal)*4:])
		// 地址落在导出目录内表示转发到别处。只有本映像中可执行节里的地址才能作为本地函数。
		// RVAs inside the export directory are forwarders; only addresses inside an executable section count as local functions.
		forwarded := uint64(rva) >= uint64(exports.VirtualAddress) && uint64(rva) < uint64(exports.VirtualAddress)+uint64(exports.Size)
		section, _ := cABIPESection(f, rva)
		result.functions[name] = !forwarded && section != nil && section.Characteristics&pe.IMAGE_SCN_MEM_EXECUTE != 0
	}
	result.imports, err = cABIPEImports(f, opt)
	return result, err
}

// cABIPEImports 遍历普通导入（20 字节描述符，库名 RVA 在偏移 12）和延迟导入（32 字节描述符，库名 RVA 在偏移 4）目录，
// 限制目录上限 1 MiB，并要求以全零记录结束。
// cABIPEImports walks regular (20-byte descriptor, name RVA at offset 12) and delay (32-byte descriptor, name RVA at offset 4) import directories,
// capping size at 1 MiB and requiring an all-zero terminator entry.
func cABIPEImports(f *pe.File, opt *pe.OptionalHeader64) ([]string, error) {
	var names []string
	for _, table := range []struct{ index, size, nameOffset int }{
		{pe.IMAGE_DIRECTORY_ENTRY_IMPORT, 20, 12}, {pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT, 32, 4},
	} {
		if int(opt.NumberOfRvaAndSizes) <= table.index {
			continue
		}
		directory := opt.DataDirectory[table.index]
		if directory.VirtualAddress == 0 && directory.Size == 0 {
			continue
		}
		if directory.Size < uint32(table.size) || directory.Size > 1<<20 {
			return nil, fmt.Errorf("invalid PE import directory")
		}
		data, err := cABIPERange(f, directory.VirtualAddress, int(directory.Size), false)
		if err != nil {
			return nil, err
		}
		zero := make([]byte, table.size)
		for {
			if len(data) < table.size {
				return nil, fmt.Errorf("unterminated PE import table")
			}
			if bytes.Equal(data[:table.size], zero) {
				break
			}
			rva := binary.LittleEndian.Uint32(data[table.nameOffset:])
			// 旧式延迟导入记录可能保存绝对虚拟地址，先减去映像基址再定位文件内容。
			// Legacy delay-import descriptors may store absolute VAs; subtract ImageBase before locating file content.
			if table.index == pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT && binary.LittleEndian.Uint32(data)&1 == 0 {
				if uint64(rva) <= opt.ImageBase {
					return nil, fmt.Errorf("invalid PE delayed import address")
				}
				rva = uint32(uint64(rva) - opt.ImageBase)
			}
			name, err := cABIPEString(f, rva)
			if err != nil {
				return nil, err
			}
			names = append(names, name)
			data = data[table.size:]
		}
	}
	return names, nil
}

// cABIPESection 将相对虚拟地址映射到有文件数据的节和节内偏移。
// section.Offset != 0 用于排除仅在装载后分配内存（未落盘）的区域。
// cABIPESection maps an RVA to a file-backed section and in-section offset; section.Offset != 0 excludes virtual-only regions.
func cABIPESection(f *pe.File, rva uint32) (*pe.Section, int64) {
	if rva != 0 {
		for _, section := range f.Sections {
			if rva >= section.VirtualAddress && rva-section.VirtualAddress < section.Size && section.Offset != 0 {
				return section, int64(rva - section.VirtualAddress)
			}
		}
	}
	return nil, 0
}

// cABIPERange 从同一节内读取目标区间。固定结构必须完整，
// 允许截断的字符串最多读取到该节末尾。
// cABIPERange reads a byte range within a single section; fixed structs must fit completely, while partial reads stop at section end for strings.
func cABIPERange(f *pe.File, rva uint32, size int, partial bool) ([]byte, error) {
	section, offset := cABIPESection(f, rva)
	if section == nil || !partial && int64(size) > int64(section.Size)-offset {
		return nil, fmt.Errorf("PE address %#x refers outside backed sections", rva)
	}
	data := make([]byte, min(int64(size), int64(section.Size)-offset))
	_, err := section.ReadAt(data, offset)
	return data, err
}

// cABIPEString 在有限的节数据（最多 512 字节）中寻找首个零字节，拒绝空名称和未终止的符号或库名。
// cABIPEString reads a NUL-terminated string capped at 512 bytes from section data, rejecting empty or unterminated names.
func cABIPEString(f *pe.File, rva uint32) (string, error) {
	data, err := cABIPERange(f, rva, 512, true)
	if err != nil {
		return "", err
	}
	end := bytes.IndexByte(data, 0)
	if end <= 0 {
		return "", fmt.Errorf("unterminated or empty PE symbol/library name")
	}
	return string(data[:end]), nil
}
