// pe.go 静态解析 Windows x64 PE32+ 可执行文件与 DLL 的标志位、即时/延迟导入表及安全目录状态。
// Static parser for Windows x64 PE32+ executables and DLLs covering image flags,
// eager/delay-import tables, and security-directory presence.

package bininspect

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"fmt"
	"io"
)

// inspectPE 核实 Windows x64 映像的 DLL 属性及可执行标志，合并即时与延迟导入，
// 并记录安全目录是否非空。
// inspectPE verifies the Windows x64 PE32+ architecture, DLL/executable flags, collects eager
// and delay imports, and records whether the security directory has non-zero size.
func inspectPE(filename string, executable bool) (Image, error) {
	var result Image
	f, err := pe.Open(filename)
	if err != nil {
		return result, err
	}
	defer f.Close()
	// 仅支持 PE32+（OptionalHeader64）且目标架构为 AMD64。
	// Support only PE32+ (OptionalHeader64) targeting the AMD64 architecture.
	optional, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok || f.Machine != pe.IMAGE_FILE_MACHINE_AMD64 {
		return result, fmt.Errorf("expected a Windows x64 image")
	}
	// DLL 属性必须与调用方声明的 executable 相反，且须标记为可执行映像。
	// The DLL characteristic must be opposite to executable, and IMAGE_FILE_EXECUTABLE_IMAGE must be set.
	isDLL := f.Characteristics&pe.IMAGE_FILE_DLL != 0
	if isDLL == executable || f.Characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 {
		return result, fmt.Errorf("unexpected PE image type")
	}
	// 即时导入表使用 20 字节 IMAGE_IMPORT_DESCRIPTOR（Name RVA 在偏移 12）；
	// 延迟导入表使用 32 字节 ImgDelayDescr（模块名地址在偏移 4）。
	// Eager imports use 20-byte IMAGE_IMPORT_DESCRIPTOR entries (Name RVA at offset 12);
	// delay imports use 32-byte ImgDelayDescr entries (module name address at offset 4).
	tables := []struct {
		index, descriptorSize, nameOffset int
	}{
		{pe.IMAGE_DIRECTORY_ENTRY_IMPORT, 20, 12},
		{pe.IMAGE_DIRECTORY_ENTRY_DELAY_IMPORT, 32, 4},
	}
	for _, table := range tables {
		if optional.NumberOfRvaAndSizes <= uint32(table.index) {
			continue
		}
		directory := optional.DataDirectory[table.index]
		if directory.VirtualAddress == 0 && directory.Size == 0 {
			continue
		}
		imports, err := peImports(f, optional, directory, table.descriptorSize, table.nameOffset)
		if err != nil {
			return result, err
		}
		result.Imports = append(result.Imports, imports...)
	}
	// 仅检查安全目录是否声明了非零长度的数据，不解析或验证数字签名。
	// Only check whether the security directory declares a non-zero size; do not parse or verify signatures.
	if optional.NumberOfRvaAndSizes > pe.IMAGE_DIRECTORY_ENTRY_SECURITY {
		result.Signature = optional.DataDirectory[pe.IMAGE_DIRECTORY_ENTRY_SECURITY].Size != 0
	}
	return result, nil
}

// peImports 按导入表类型指定的描述符长度与名称偏移读取依赖库名，
// 必须遇到全零描述符才正常结束。
// peImports reads imported library names using the table's descriptor size and name offset,
// requiring an all-zero terminator descriptor.
func peImports(f *pe.File, optional *pe.OptionalHeader64, directory pe.DataDirectory, descriptorSize, nameOffset int) ([]string, error) {
	// 目录长度至少须容纳一个终止描述符，上限 1 MiB 防止畸形目录耗尽解析开销。
	// Require room for at least one terminator descriptor and cap directory size at 1 MiB against malformed files.
	if directory.VirtualAddress == 0 || directory.Size < uint32(descriptorSize) || directory.Size > 1<<20 {
		return nil, fmt.Errorf("invalid PE import directory")
	}
	r, err := peRVA(f, directory.VirtualAddress, int64(directory.Size))
	if err != nil {
		return nil, err
	}
	var imports []string
	descriptor := make([]byte, descriptorSize)
	terminator := make([]byte, descriptorSize)
	for {
		if _, err := io.ReadFull(r, descriptor); err != nil {
			return nil, fmt.Errorf("unterminated PE import directory: %w", err)
		}
		if bytes.Equal(descriptor, terminator) {
			return imports, nil
		}
		nameRVA := binary.LittleEndian.Uint32(descriptor[nameOffset:])
		// 旧式延迟导入表可能存放虚拟地址。只有属性表明未使用相对地址时才减去映像基址。
		// Legacy delay-import tables may store virtual addresses; subtract ImageBase only when the RVA attribute bit is clear.
		if descriptorSize == 32 && binary.LittleEndian.Uint32(descriptor)&1 == 0 {
			address := uint64(nameRVA)
			if address <= optional.ImageBase {
				return nil, fmt.Errorf("invalid address in PE delay-import directory")
			}
			nameRVA = uint32(address - optional.ImageBase)
		}
		if nameRVA == 0 {
			return nil, fmt.Errorf("PE import has an empty library name")
		}
		// 单个导入库名最多读取 512 字节，以首个空字节结尾。
		// Read at most 512 bytes for each imported library name, terminated by the first NUL byte.
		nameReader, err := peRVA(f, nameRVA, 512)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(nameReader)
		if err != nil {
			return nil, err
		}
		end := bytes.IndexByte(data, 0)
		if end < 1 {
			return nil, fmt.Errorf("unterminated or empty PE library name")
		}
		imports = append(imports, string(data[:end]))
	}
}

// peRVA 将相对虚拟地址定位到实际存储在文件中的节，读取范围同时受节尾和调用方上限约束。
// peRVA maps a relative virtual address to a file-backed PE section, bounding the returned reader
// by both the section end and the caller's limit.
func peRVA(f *pe.File, rva uint32, limit int64) (io.Reader, error) {
	for _, section := range f.Sections {
		if rva < section.VirtualAddress {
			continue
		}
		offset := rva - section.VirtualAddress
		// Offset 为 0 的节没有文件字节支撑（例如仅占虚拟空间的 .bss），必须跳过。
		// Skip sections with Offset == 0 because they have no file-backed bytes (e.g., virtual-only .bss).
		if offset >= section.Size || section.Offset == 0 {
			continue
		}
		remaining := int64(section.Size - offset)
		return io.NewSectionReader(section, int64(offset), min(remaining, limit)), nil
	}
	return nil, fmt.Errorf("PE import address %#x refers outside backed sections", rva)
}
