package kcc

import (
	"debug/pe"
	"encoding/binary"
	"fmt"
	"math"
)

// A section definition occupies two consecutive symbol records. The .pdata
// relocations below target these local definitions, not public function names.
type coffSectionDef struct {
	Symbol pe.COFFSymbol
	Aux    pe.COFFSymbolAuxFormat5
}

func coffSection(name string, size, flags uint32) pe.SectionHeader32 {
	s := pe.SectionHeader32{SizeOfRawData: size, Characteristics: flags}
	copy(s.Name[:], name)
	return s
}

func coffObject(funcs []objectFunction, text []byte) ([]byte, error) {
	const (
		codeFlags = pe.IMAGE_SCN_CNT_CODE | pe.IMAGE_SCN_MEM_READ | pe.IMAGE_SCN_MEM_EXECUTE | 0x00500000 // align 16
		dataFlags = pe.IMAGE_SCN_CNT_INITIALIZED_DATA | pe.IMAGE_SCN_MEM_READ | 0x00300000                // align 4
	)
	var xdata []byte
	var pdata []uint32
	names := objectStrings{0, 0, 0, 0} // COFF string table includes its 4-byte length
	syms := make([]pe.COFFSymbol, len(funcs))
	for i, f := range funcs {
		s := pe.COFFSymbol{Value: f.offset, SectionNumber: 1, Type: 0x20, StorageClass: 2} // external function
		if len(f.name) <= len(s.Name) {
			copy(s.Name[:], f.name)
		} else {
			binary.LittleEndian.PutUint32(s.Name[4:], names.add(f.name))
		}
		syms[i] = s
		if f.frame != 0 {
			info, err := coffUnwind(f.symbol)
			if err != nil {
				return nil, err
			}
			// RUNTIME_FUNCTION stores start RVA, exclusive end RVA, unwind info RVA.
			pdata = append(pdata, f.offset, f.offset+uint32(len(f.code)), uint32(len(xdata)))
			xdata = append(xdata, info[:]...)
		}
	}
	binary.LittleEndian.PutUint32(names, uint32(len(names)))

	sections := []pe.SectionHeader32{coffSection(".text", uint32(len(text)), codeFlags)}
	var relocs []pe.Reloc
	if len(pdata) != 0 {
		p := coffSection(".pdata", uint32(len(pdata)*4), dataFlags)
		p.NumberOfRelocations = uint16(len(pdata))
		if len(pdata) >= math.MaxUint16 {
			// Extended count includes the leading count record itself.
			p.Characteristics |= 0x01000000 // IMAGE_SCN_LNK_NRELOC_OVFL
			p.NumberOfRelocations = math.MaxUint16
			relocs = append(relocs, pe.Reloc{VirtualAddress: uint32(len(pdata) + 1)})
		}
		sections = append(sections, coffSection(".xdata", uint32(len(xdata)), dataFlags), p)
		for i := range pdata {
			target := uint32(0) // .text
			if i%3 == 2 {
				target = 2 // .xdata
			}
			relocs = append(relocs, pe.Reloc{
				VirtualAddress: uint32(i * 4), SymbolTableIndex: target, Type: 3, // IMAGE_REL_AMD64_ADDR32NB
			})
		}
	}

	h := pe.FileHeader{Machine: pe.IMAGE_FILE_MACHINE_AMD64, NumberOfSections: uint16(len(sections))}
	pos := uint64(binary.Size(h) + binary.Size(sections))
	defs := make([]coffSectionDef, len(sections))
	for i := range sections {
		s := &sections[i]
		s.PointerToRawData = uint32(pos)
		pos += uint64(s.SizeOfRawData)
		if s.NumberOfRelocations != 0 {
			s.PointerToRelocations = uint32(pos)
			pos += uint64(binary.Size(relocs))
		}
		defs[i] = coffSectionDef{
			Symbol: pe.COFFSymbol{Name: s.Name, SectionNumber: int16(i + 1), StorageClass: 3, NumberOfAuxSymbols: 1},
			Aux:    pe.COFFSymbolAuxFormat5{Size: s.SizeOfRawData, NumRelocs: s.NumberOfRelocations},
		}
	}
	if pos+uint64(binary.Size(defs))+uint64(binary.Size(syms))+uint64(len(names)) > math.MaxUint32 {
		return nil, fmt.Errorf("COFF 目标文件过大")
	}
	h.PointerToSymbolTable = uint32(pos)
	h.NumberOfSymbols = uint32(2*len(defs) + len(syms))
	return encodeObject(h, sections, text, xdata, pdata, relocs, defs, syms, []byte(names))
}

// Version 1 UNWIND_INFO. The sole prologue instruction is sub rsp, imm32.
// The code array is padded to an even slot count, so both forms fit in 8 bytes.
func coffUnwind(s symbol) ([8]byte, error) {
	if s.frame%16 != 8 || s.frame >= 4096 || len(s.code) < 7 ||
		string(s.code[:3]) != "\x48\x81\xec" || binary.LittleEndian.Uint32(s.code[3:]) != uint32(s.frame) {
		return [8]byte{}, fmt.Errorf("函数 %q 的 Windows 栈帧或序言无效", s.name)
	}
	if s.frame <= 128 {
		return [8]byte{1, 7, 1, 0, 7, byte(s.frame/8-1)<<4 | 2}, nil // UWOP_ALLOC_SMALL
	}
	info := [8]byte{1, 7, 2, 0, 7, 1} // UWOP_ALLOC_LARGE, scaled size in slot two
	binary.LittleEndian.PutUint16(info[6:], uint16(s.frame/8))
	return info, nil
}
