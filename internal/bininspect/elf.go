// elf.go 静态解析 Linux x86-64 ELF64 可执行文件与共享库的程序头、解释器、动态段和 glibc 符号版本需求。
// Static parser for Linux x86-64 ELF64 executables and shared libraries covering program headers,
// interpreter path, dynamic entries, and required glibc symbol versions.

package bininspect

import (
	"bytes"
	"debug/elf"
	"fmt"
	"io"
	"strings"
)

// inspectELF 从 ELF 程序头判断目标架构和映像类别，检查解释器与动态段的唯一性，
// 再解析装载依赖。
// inspectELF validates the ELF architecture, image type, and uniqueness of the interpreter
// and dynamic segments from program headers, then parses runtime loading dependencies.
func inspectELF(filename string, executable bool) (Image, error) {
	var result Image
	f, err := elf.Open(filename)
	if err != nil {
		return result, err
	}
	defer f.Close()
	// 仅接受小端 ELF64 x86-64 映像；OSABI 允许 NONE（System V 默认值）和 LINUX。
	// Accept only little-endian ELF64 x86-64 images with OSABI NONE (System V default) or LINUX.
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_X86_64 ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) {
		return result, fmt.Errorf("expected a Linux x86-64 ELF image")
	}
	// ET_DYN 既可能是共享库也可能是 PIE 可执行文件，非 ET_DYN 时仅接受可执行文件的 ET_EXEC。
	// ET_DYN may be either a shared library or a PIE executable; otherwise only ET_EXEC executables are allowed.
	if f.Type != elf.ET_DYN && (!executable || f.Type != elf.ET_EXEC) {
		return result, fmt.Errorf("unexpected ELF image type %s", f.Type)
	}
	var dynamic *elf.Prog
	hasInterpreter := false
	// 收集唯一的动态解释器段和动态段；共享库不允许携带 PT_INTERP。
	// Collect the unique interpreter and dynamic segments; shared libraries must not carry PT_INTERP.
	for _, program := range f.Progs {
		switch program.Type {
		case elf.PT_INTERP:
			if !executable || hasInterpreter {
				return result, fmt.Errorf("unexpected ELF interpreter segment")
			}
			if err := checkInterpreter(program); err != nil {
				return result, err
			}
			hasInterpreter = true
		case elf.PT_DYNAMIC:
			if dynamic != nil {
				return result, fmt.Errorf("multiple ELF dynamic segments")
			}
			dynamic = program
		}
	}
	// 没有动态段时，只接受有入口且不声明动态解释器的静态可执行文件。
	// Without a dynamic segment, allow only static executables with a non-zero entry point and no interpreter.
	if dynamic == nil {
		if !executable || hasInterpreter || f.Entry == 0 {
			return result, fmt.Errorf("invalid static ELF image")
		}
		return result, nil
	}
	return readELFDynamic(f, dynamic, executable, hasInterpreter)
}

// checkInterpreter 校验解释器段的长度和完整路径，包括结尾的空字节，
// 使其符合支持的 glibc 部署基线。
// checkInterpreter verifies the length and exact path (including trailing NUL byte) of the
// PT_INTERP segment so it matches the supported glibc deployment baseline.
func checkInterpreter(program *elf.Prog) error {
	// 标准 Linux x86-64 glibc 动态加载器路径（含结尾 NUL）。
	// Standard Linux x86-64 glibc dynamic loader path including the terminating NUL byte.
	const interpreter = "/lib64/ld-linux-x86-64.so.2\x00"
	// 1024 字节上限防止异常段导致大内存分配；整段字节须与标准路径及末尾空字节完全一致，排除尾部填充或替代解释器。
	// Cap size at 1024 bytes to prevent large allocations from malformed segments, and require an exact
	// byte match including the trailing NUL to reject padding or alternate interpreters.
	if program.Filesz == 0 || program.Filesz > 1024 {
		return fmt.Errorf("invalid ELF interpreter segment")
	}
	data := make([]byte, int(program.Filesz))
	if _, err := io.ReadFull(program.Open(), data); err != nil {
		return err
	}
	if string(data) != interpreter {
		return fmt.Errorf("ELF interpreter %q is outside the Linux glibc baseline", bytes.TrimRight(data, "\x00"))
	}
	return nil
}

// dynamicEntry 表示一个 ELF64 动态段条目。Value 的含义由标签决定，
// 可能是地址、长度、标志或字符串偏移。
// dynamicEntry represents a single ELF64 dynamic segment entry; Value's meaning depends on Tag
// (address, size, flags, or string-table offset).
type dynamicEntry struct {
	// 动态条目标签（d_tag）。 / Dynamic entry tag (d_tag).
	Tag elf.DynTag
	// 动态条目值或地址（d_val / d_ptr）。 / Dynamic entry value or pointer (d_val / d_ptr).
	Value uint64
}

// readELFDynamic 逐项读取到 DT_NULL，收集依赖名、装载名、搜索路径与符号版本，
// 拒绝超出分发策略的装载选项。
// readELFDynamic reads dynamic entries until DT_NULL, collecting imports, SONAME, search paths,
// and symbol versions while rejecting loader options outside the distribution policy.
func readELFDynamic(f *elf.File, dynamic *elf.Prog, executable, hasInterpreter bool) (Image, error) {
	var result Image
	// ELF64 每个动态段条目（Elf64_Dyn）固定占 16 字节，上限 1 MiB 避免畸形段耗尽解析开销。
	// Each Elf64_Dyn entry is fixed at 16 bytes; cap the segment at 1 MiB to avoid excessive parsing work.
	if dynamic.Filesz < 16 || dynamic.Filesz%16 != 0 || dynamic.Filesz > 1<<20 {
		return result, fmt.Errorf("invalid ELF dynamic segment size")
	}
	var strAddress, strSize, flags, versionAddress, versionCount uint64
	var stringsToRead []dynamicEntry
	reader := dynamic.Open()
	// 逐条读取 {d_tag, d_val}，必须遇到 DT_NULL 才算正常结束。
	// Read {d_tag, d_val} pairs sequentially; the segment must terminate with DT_NULL.
	for i := uint64(0); ; i++ {
		if i == dynamic.Filesz/16 {
			return result, fmt.Errorf("unterminated ELF dynamic segment")
		}
		var data [16]byte
		if _, err := io.ReadFull(reader, data[:]); err != nil {
			return result, err
		}
		entry := dynamicEntry{Tag: elf.DynTag(f.ByteOrder.Uint64(data[:8])), Value: f.ByteOrder.Uint64(data[8:])}
		if entry.Tag == elf.DT_NULL {
			break
		}
		switch entry.Tag {
		case elf.DT_STRTAB:
			strAddress = entry.Value
		case elf.DT_STRSZ:
			strSize = entry.Value
		case elf.DT_FLAGS_1:
			flags = entry.Value
		case elf.DT_VERNEED:
			versionAddress = entry.Value
		case elf.DT_VERNEEDNUM:
			versionCount = entry.Value
		// 标签的排列顺序没有保证，先保留字符串偏移，等字符串表地址和长度都确定后再读取。
		// Tag ordering is not guaranteed, so defer string resolution until DT_STRTAB and DT_STRSZ are known.
		case elf.DT_NEEDED, elf.DT_FILTER, elf.DT_AUXILIARY, elf.DT_SONAME, elf.DT_RPATH, elf.DT_RUNPATH:
			stringsToRead = append(stringsToRead, entry)
		// DT_AUDIT/DT_DEPAUDIT 会引入审计共享库，超出分发装载器的允许范围。
		// DT_AUDIT/DT_DEPAUDIT inject audit shared libraries beyond the allowed distribution loader policy.
		case elf.DT_AUDIT, elf.DT_DEPAUDIT:
			return result, fmt.Errorf("ELF audit libraries fall outside the distribution loader policy")
		}
	}
	const (
		df1NoDefaultLib = 0x800      // DF_1_NODEFLIB：禁用默认系统库搜索路径。 / Disables default system library search paths.
		df1PIE          = 0x08000000 // DF_1_PIE：标记位置无关可执行文件，以区分普通共享库。 / Marks a position-independent executable distinct from a shared library.
	)
	if flags&df1NoDefaultLib != 0 {
		return result, fmt.Errorf("ELF image disables system library lookup")
	}
	// ET_DYN 也可能是位置无关的可执行文件，需结合入口、解释器与 PIE 标志判断其用途；
	// 共享库则不得携带 DF_1_PIE。
	// ET_DYN may represent a PIE executable, so verify entry point, interpreter, and DF_1_PIE;
	// shared libraries must not set DF_1_PIE.
	if executable {
		if f.Entry == 0 || f.Type == elf.ET_DYN && !hasInterpreter && flags&df1PIE == 0 {
			return result, fmt.Errorf("ELF image does not identify an executable entry point")
		}
	} else if flags&df1PIE != 0 {
		return result, fmt.Errorf("ELF runtime is a position-independent executable")
	}
	if len(stringsToRead) == 0 && versionCount == 0 {
		return result, nil
	}
	// 动态字符串表上限 64 MiB，且必须完全落在有文件内容支撑的 PT_LOAD 段内。
	// Cap the dynamic string table at 64 MiB and require it to sit wholly inside a file-backed PT_LOAD segment.
	if strSize == 0 || strSize > 1<<26 {
		return result, fmt.Errorf("invalid ELF dynamic string table size")
	}
	data := elfLoadSegment(f, strAddress)
	if data == nil || strSize > uint64(data.Size()) {
		return result, fmt.Errorf("ELF dynamic string table is outside backed load segments")
	}
	table := io.NewSectionReader(data, 0, int64(strSize))
	var rpath, runpath []string
	for _, entry := range stringsToRead {
		value, err := elfDynamicString(table, entry.Value)
		if err != nil {
			return result, fmt.Errorf("%s: %w", entry.Tag, err)
		}
		switch entry.Tag {
		case elf.DT_NEEDED, elf.DT_FILTER, elf.DT_AUXILIARY:
			result.Imports = append(result.Imports, value)
		case elf.DT_SONAME:
			result.Identity = value
		case elf.DT_RPATH:
			rpath = append(rpath, strings.Split(value, ":")...)
		case elf.DT_RUNPATH:
			runpath = append(runpath, strings.Split(value, ":")...)
		}
	}
	// 与 glibc 动态加载器语义一致：RUNPATH 存在时优先使用它，只有缺失时才回退到 RPATH。
	// 因前面已拒绝空字符串，非空 DT_RUNPATH 拆分后必然非空。
	// Match glibc dynamic loader precedence: prefer RUNPATH when present and fall back to RPATH otherwise.
	// Because empty strings were already rejected, splitting a non-empty DT_RUNPATH is always non-empty.
	result.Search = runpath
	if len(runpath) == 0 {
		result.Search = rpath
	}
	if versionCount != 0 {
		var err error
		result.GLIBC, err = elfGLIBC(f, elfLoadSegment(f, versionAddress), table, versionCount)
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

// elfLoadSegment 从虚拟地址定位 PT_LOAD 中实际存储的字节，仅返回到文件段结尾的受限读取器。
// elfLoadSegment maps a virtual address to file-backed bytes in a PT_LOAD segment, returning a reader
// bounded to the end of that segment's file contents.
func elfLoadSegment(f *elf.File, address uint64) *io.SectionReader {
	for _, program := range f.Progs {
		// 限制 Filesz 不超过 int64 最大值以防转换溢出；offset < Filesz 确保地址不落在零填充虚拟空间。
		// Bound Filesz to fit in int64 against conversion overflow; offset < Filesz excludes zero-filled BSS space.
		if program.Type != elf.PT_LOAD || address < program.Vaddr || program.Filesz > 1<<63-1 {
			continue
		}
		offset := address - program.Vaddr
		if offset < program.Filesz {
			return io.NewSectionReader(program, int64(offset), int64(program.Filesz-offset))
		}
	}
	return nil
}

// elfDynamicString 在动态字符串表内按偏移限量读取，以首个空字节为界，
// 拒绝越界、空串和未终止字符串。
// elfDynamicString reads a bounded NUL-terminated string from the dynamic string table at offset,
// rejecting out-of-bounds offsets, empty strings, and unterminated entries.
func elfDynamicString(table *io.SectionReader, offset uint64) (string, error) {
	if offset >= uint64(table.Size()) {
		return "", fmt.Errorf("ELF dynamic string offset is outside the table")
	}
	// 单个动态字符串最多读取 4096 字节，避免无终止符的大表引起过多内存分配。
	// Cap each dynamic string read at 4096 bytes to avoid excessive allocation on unterminated tables.
	length := min(table.Size()-int64(offset), 4096)
	data, err := io.ReadAll(io.NewSectionReader(table, int64(offset), length))
	if err != nil {
		return "", err
	}
	// end < 1 同时排除空串（end == 0）与截断/未终止字符串（end == -1）。
	// Checking end < 1 rejects both empty strings (end == 0) and truncated/unterminated strings (end == -1).
	end := bytes.IndexByte(data, 0)
	if end < 1 {
		return "", fmt.Errorf("empty or unterminated ELF dynamic string")
	}
	return string(data[:end]), nil
}

// elfGLIBC 遍历版本依赖表及其辅助记录，按数值选择所有 GLIBC_ 符号需求中最高的版本。
// elfGLIBC walks the version-need table and its auxiliary records, returning the numerically highest
// required GLIBC_ symbol version.
func elfGLIBC(f *elf.File, needs, stringsTable *io.SectionReader, count uint64) (string, error) {
	// count 上限 4096 防止畸形版本依赖表触发超长遍历。
	// Cap count at 4096 to prevent malformed version-need tables from triggering excessive iteration.
	if needs == nil || count > 4096 {
		return "", fmt.Errorf("invalid ELF symbol version table")
	}
	largest, label := version{}, ""
	var offset int64
	var data [16]byte
	// 每条 Elf64_Verneed 固定 16 字节：[0:2]=vn_version，[2:4]=vn_cnt，[8:12]=vn_aux，[12:16]=vn_next。
	// Each Elf64_Verneed record is 16 bytes: [0:2]=vn_version, [2:4]=vn_cnt, [8:12]=vn_aux, [12:16]=vn_next.
	for i := uint64(0); i < count; i++ {
		if _, err := needs.ReadAt(data[:], offset); err != nil {
			return "", fmt.Errorf("ELF version dependency %d: %w", i, err)
		}
		format := f.ByteOrder.Uint16(data[0:2])
		versions := f.ByteOrder.Uint16(data[2:4])
		aux := f.ByteOrder.Uint32(data[8:12])
		next := f.ByteOrder.Uint32(data[12:16])
		// 非末项的步长和 aux 偏移至少为 16 字节，防止零步长死循环或记录重叠。
		// Require aux offset and non-final next stride to be at least 16 bytes to avoid zero-step loops or overlaps.
		if format != 1 || versions == 0 || aux < 16 || (i+1 < count && next < 16) {
			return "", fmt.Errorf("invalid ELF version dependency %d", i)
		}
		// 首条辅助记录相对主记录定位，后续项相对当前辅助记录推进。非末项的步长必须覆盖完整记录。
		// 每条 Elf64_Vernaux 固定 16 字节：[8:12]=vna_name（字符串表偏移），[12:16]=vna_next。
		// The first auxiliary record is relative to the parent Verneed; subsequent entries advance relative to
		// the current Vernaux, and non-final strides must cover the full 16-byte record.
		// Each Elf64_Vernaux is 16 bytes: [8:12]=vna_name (string-table offset), [12:16]=vna_next.
		entry := offset + int64(aux)
		for j := uint16(0); j < versions; j++ {
			if _, err := needs.ReadAt(data[:], entry); err != nil {
				return "", fmt.Errorf("ELF symbol version %d: %w", j, err)
			}
			name, err := elfDynamicString(stringsTable, uint64(f.ByteOrder.Uint32(data[8:12])))
			if err != nil {
				return "", err
			}
			// 仅比较 GLIBC_ 命名空间的符号版本，忽略其他库自定义的版本标签。
			// Compare only symbol versions in the GLIBC_ namespace and ignore other library version labels.
			if suffix, ok := strings.CutPrefix(name, "GLIBC_"); ok {
				value, err := parseVersion(suffix)
				if err != nil {
					return "", fmt.Errorf("unsupported glibc version dependency %q", name)
				}
				if value.newerThan(largest) {
					largest, label = value, suffix
				}
			}
			step := f.ByteOrder.Uint32(data[12:16])
			if j+1 < versions && step < 16 {
				return "", fmt.Errorf("invalid ELF version auxiliary record")
			}
			entry += int64(step)
		}
		offset += int64(next)
	}
	return label, nil
}
