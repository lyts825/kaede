package kcc

import (
	"debug/elf"
	"encoding/binary"
)

func elfObject(funcs []objectFunction, text []byte) ([]byte, error) {
	const (
		textIndex = iota + 1 // section zero is reserved
		symtabIndex
		strtabIndex
		shstrtabIndex
		stackIndex
		sectionCount
	)
	header := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:  uint16(elf.ET_REL), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Ehsize: uint16(binary.Size(elf.Header64{})), Shentsize: uint16(binary.Size(elf.Section64{})),
		Shnum: sectionCount, Shstrndx: shstrtabIndex,
	}
	header.Shoff = uint64(header.Ehsize)
	names := objectStrings{0}
	syms := make([]elf.Sym64, len(funcs)+1) // STN_UNDEF, then global definitions
	for i, f := range funcs {
		syms[i+1] = elf.Sym64{
			Name: names.add(f.name), Info: elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC),
			Shndx: textIndex, Value: uint64(f.offset), Size: uint64(len(f.code)),
		}
	}

	// Header and section headers are 64 bytes each. Keep .text aligned to
	// 16 bytes and pad *between* sections so no symbol includes padding.
	textOff := header.Shoff + uint64(header.Shentsize)*sectionCount
	end := textOff + uint64(len(text))
	pad := make([]byte, -end&7)
	symOff := end + uint64(len(pad))
	symSize := uint64(len(syms)) * elf.Sym64Size
	strOff := symOff + symSize
	shstrOff := strOff + uint64(len(names))
	sectionNames := objectStrings{0}
	sections := [sectionCount]elf.Section64{
		textIndex: {
			Name: sectionNames.add(".text"), Type: uint32(elf.SHT_PROGBITS),
			Flags: uint64(elf.SHF_ALLOC | elf.SHF_EXECINSTR), Off: textOff, Size: uint64(len(text)), Addralign: 16,
		},
		symtabIndex: {
			Name: sectionNames.add(".symtab"), Type: uint32(elf.SHT_SYMTAB), Off: symOff, Size: symSize,
			Link: strtabIndex, Info: 1, Addralign: 8, Entsize: elf.Sym64Size,
		},
		strtabIndex: {
			Name: sectionNames.add(".strtab"), Type: uint32(elf.SHT_STRTAB), Off: strOff, Size: uint64(len(names)), Addralign: 1,
		},
		shstrtabIndex: {
			Name: sectionNames.add(".shstrtab"), Type: uint32(elf.SHT_STRTAB), Off: shstrOff, Addralign: 1,
		},
		stackIndex: {
			Name: sectionNames.add(".note.GNU-stack"), Type: uint32(elf.SHT_PROGBITS), Addralign: 1,
		},
	}
	sections[shstrtabIndex].Size = uint64(len(sectionNames))
	sections[stackIndex].Off = shstrOff + uint64(len(sectionNames))
	return encodeObject(header, sections, text, pad, syms, []byte(names), []byte(sectionNames))
}
