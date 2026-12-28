package kcc

import (
	"debug/elf"
	"encoding/binary"
)

func elfObject(obj objectLayout) ([]byte, error) {
	const (
		textIndex = iota + 1 // section zero is reserved
		symtabIndex
		strtabIndex
		shstrtabIndex
		stackIndex
		sectionCount
	)
	// ELF64's file and section headers are 64 bytes each. Align .text to
	// 16 bytes and pad between sections so no symbol includes the padding.
	const headerSize, sectionSize = 64, 64
	const textOff = headerSize + sectionSize*sectionCount
	symOff := (textOff + obj.textSize + 7) &^ 7
	symSize := (uint64(len(obj.symbols)) + 1) * elf.Sym64Size
	strOff := symOff + symSize
	shstrOff := strOff + 1 + obj.nameSize
	sections := [sectionCount]struct {
		name             string
		kind             elf.SectionType
		off, size, align uint64
	}{
		textIndex:     {".text", elf.SHT_PROGBITS, textOff, obj.textSize, 16},
		symtabIndex:   {".symtab", elf.SHT_SYMTAB, symOff, symSize, 8},
		strtabIndex:   {".strtab", elf.SHT_STRTAB, strOff, 1 + obj.nameSize, 1},
		shstrtabIndex: {".shstrtab", elf.SHT_STRTAB, shstrOff, 0, 1},
		stackIndex:    {".note.GNU-stack", elf.SHT_PROGBITS, 0, 0, 1},
	}
	for i := range sections {
		sections[shstrtabIndex].size += uint64(len(sections[i].name)) + 1
	}
	size := shstrOff + sections[shstrtabIndex].size
	sections[stackIndex].off = size

	// Elf64_Ehdr, followed directly by the Elf64_Shdr table.
	out := make([]byte, size)
	le := binary.LittleEndian
	copy(out, elf.ELFMAG)
	out[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	out[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	out[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	le.PutUint16(out[16:], uint16(elf.ET_REL))
	le.PutUint16(out[18:], uint16(elf.EM_X86_64))
	le.PutUint32(out[20:], uint32(elf.EV_CURRENT))
	le.PutUint64(out[40:], headerSize)    // e_shoff
	le.PutUint16(out[52:], headerSize)    // e_ehsize
	le.PutUint16(out[58:], sectionSize)   // e_shentsize
	le.PutUint16(out[60:], sectionCount)  // e_shnum
	le.PutUint16(out[62:], shstrtabIndex) // e_shstrndx

	shNames := objectSection{data: out[shstrOff:]}
	for i, s := range sections {
		h := out[headerSize+i*sectionSize:]
		le.PutUint32(h, shNames.addName(s.name))
		le.PutUint32(h[4:], uint32(s.kind))
		le.PutUint64(h[24:], s.off)
		le.PutUint64(h[32:], s.size)
		le.PutUint64(h[48:], s.align)
		switch i {
		case textIndex:
			le.PutUint64(h[8:], uint64(elf.SHF_ALLOC|elf.SHF_EXECINSTR))
		case symtabIndex:
			le.PutUint32(h[40:], strtabIndex) // sh_link
			le.PutUint32(h[44:], 1)           // first global symbol
			le.PutUint64(h[56:], elf.Sym64Size)
		}
	}

	text := objectSection{data: out[textOff:symOff]}
	names := objectSection{data: out[strOff:shstrOff], pos: 1}
	syms := out[symOff+elf.Sym64Size : strOff] // skip STN_UNDEF
	for _, f := range obj.symbols {
		le.PutUint32(syms, names.addName(f.name))
		syms[4] = elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC)
		le.PutUint16(syms[6:], textIndex)
		le.PutUint64(syms[8:], uint64(text.addCode(f.code)))
		le.PutUint64(syms[16:], uint64(len(f.code)))
		syms = syms[elf.Sym64Size:]
	}
	return out, nil
}
