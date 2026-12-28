// 本文件解析原生 ar 静态归档成员并核对 C ABI 合约声明的导出函数集合。
// This file parses native ar static archive members and verifies the declared C ABI export set.

package build

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
)

// checkCABIArchive 比对静态归档实际定义的完整符号集合，
// 要求每个声明的导出都是强定义的 C 函数。
// checkCABIArchive compares the full symbol set defined in a static archive against the contract,
// requiring every declared export to be a strong C function definition.
func checkCABIArchive(target string, u *unit, file string) error {
	definitions, err := readCABIArchive(model.OSForTarget(target), file)
	if err != nil {
		return cABIConflict(u, "read static C ABI archive: %v", err)
	}
	names := make([]string, 0, len(definitions))
	for name := range definitions {
		names = append(names, name)
	}
	slices.Sort(names)
	if !slices.Equal(u.cABI.exports, names) {
		return cABIConflict(u, "declared exports %q differ from archive definitions %q", u.cABI.exports, names)
	}
	for _, name := range u.cABI.exports {
		if !definitions[name] {
			return cABIConflict(u, "archive definition %q is not a strong C function", name)
		}
	}
	return nil
}

// readCABIArchive 逐个分析归档成员，汇总符号与函数属性。即使两份定义类型相同，
// 同名定义仍会造成歧义。
// readCABIArchive inspects every archive member and aggregates symbols and function flags,
// rejecting duplicate definitions even when types match.
func readCABIArchive(system, file string) (map[string]bool, error) {
	definitions := make(map[string]bool)
	err := walkNativeArchive(file, func(_ string, member io.ReaderAt) error {
		image, err := readCABISymbols(system, member, true)
		if err != nil {
			return err
		}
		for symbol, function := range image.functions {
			if _, exists := definitions[symbol]; exists {
				return fmt.Errorf("archive provides multiple definitions of %q", symbol)
			}
			definitions[symbol] = function
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return definitions, nil
}

// walkNativeArchive 以受限的分段读取器向回调提供普通归档成员，跳过索引和名称表，
// 避免解析越过成员边界。
// walkNativeArchive yields regular archive members via bounded SectionReaders, skipping symbol/name tables
// so parsers cannot read past member boundaries.
func walkNativeArchive(file string, visit func(string, io.ReaderAt) error) error {
	archive, err := os.Open(file)
	if err != nil {
		return err
	}
	defer archive.Close()
	info, err := archive.Stat()
	if err != nil {
		return err
	}
	length := info.Size()
	var magic [8]byte
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular native archive")
	}
	if _, err := archive.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "!<arch>\n" {
		return fmt.Errorf("expected a regular native archive")
	}
	// Unix ar 成员头固定 60 字节：[0:16] 名称，[48:58] 十进制大小，[58:60] 结束标记 "`\n"。
	// Unix ar member headers are 60 bytes: [0:16] name, [48:58] decimal size, [58:60] trailer "`\n".
	var header [60]byte
	for offset := int64(len(magic)); offset < length; {
		if length-offset < int64(len(header)) {
			return fmt.Errorf("incomplete archive header at offset %d", offset)
		}
		if _, err := archive.ReadAt(header[:], offset); err != nil || string(header[58:]) != "`\n" {
			return fmt.Errorf("invalid archive header at offset %d", offset)
		}
		name := strings.TrimSpace(string(header[:16]))
		size, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
		data := offset + int64(len(header))
		remaining := length - data
		// 除成员数据外还需为奇数字节长度保留一个对齐字节，用减法核对剩余空间避免溢出。
		// Account for the odd-size padding byte using subtraction to avoid integer overflow.
		if name == "" || err != nil || size < 0 || size > remaining || size%2 > remaining-size {
			return fmt.Errorf("invalid archive member %q at offset %d", name, offset)
		}
		offset = data + size + size%2
		// BSD 归档把长文件名放在成员数据开头（上限 4096 字节并带 NUL 填充）。取出名称后再把余下内容作为对象文件。
		// BSD archives prepend NUL-padded extended names (capped at 4096 bytes) before the member payload.
		if length, ok := strings.CutPrefix(name, "#1/"); ok {
			nameSize, err := strconv.ParseInt(length, 10, 64)
			if err != nil || nameSize <= 0 || nameSize > size || nameSize > 4096 {
				return fmt.Errorf("invalid extended archive member name %q", name)
			}
			encoded := make([]byte, nameSize)
			if _, err := archive.ReadAt(encoded, data); err != nil {
				return err
			}
			name = strings.TrimRight(string(encoded), "\x00")
			data, size = data+nameSize, size-nameSize
		}
		switch name {
		case "/", "//", "/SYM64/", "__.SYMDEF", "__.SYMDEF SORTED", "__.SYMDEF_64", "__.SYMDEF_64 SORTED":
			// 跳过 GNU、COFF 或 BSD 使用的符号表和长名称表。
			// Skip symbol indices and extended name tables used by GNU, COFF, and BSD archives.
			continue
		}
		if err := visit(name, io.NewSectionReader(archive, data, size)); err != nil {
			return fmt.Errorf("member %q: %w", name, err)
		}
	}
	return nil
}
