package kcc

import (
	"debug/pe"
	"encoding/binary"
	"fmt"
	"math"
)

const coffInlineName = 8

func coffObject(obj objectLayout) ([]byte, error) {
	const headerSize, sectionSize, relocSize = 20, 40, 10
	const textIndex, xdataIndex, pdataIndex = 1, 2, 3
	const (
		codeFlags = pe.IMAGE_SCN_CNT_CODE | pe.IMAGE_SCN_MEM_READ | pe.IMAGE_SCN_MEM_EXECUTE | 0x00500000 // align 16
		dataFlags = pe.IMAGE_SCN_CNT_INITIALIZED_DATA | pe.IMAGE_SCN_MEM_READ | 0x00300000                // align 4
	)
	nsections := uint64(1)
	if obj.frames != 0 {
		nsections = 3 // .text, .xdata, .pdata
	}
	nreloc := obj.frames * 3
	extended := nreloc >= math.MaxUint16
	if extended {
		nreloc++ // include the leading count record
	}
	textOff := headerSize + sectionSize*nsections
	xdataOff := textOff + obj.textSize
	pdataOff := xdataOff + obj.frames*8
	relocOff := pdataOff + obj.frames*12
	symOff := relocOff + nreloc*relocSize
	nsyms := 2*nsections + uint64(len(obj.symbols))
	strOff := symOff + nsyms*pe.COFFSymbolSize
	size := strOff + 4 + obj.nameSize
	if size > math.MaxUint32 {
		return nil, fmt.Errorf("COFF object file is too large")
	}
	out := make([]byte, size)
	le := binary.LittleEndian
	le.PutUint16(out, pe.IMAGE_FILE_MACHINE_AMD64)
	le.PutUint16(out[2:], uint16(nsections))
	le.PutUint32(out[8:], uint32(symOff))
	le.PutUint32(out[12:], uint32(nsyms))

	// Pair each section header with its static symbol and auxiliary record.
	syms := out[symOff:strOff]
	section := func(index int, name string, flags uint32, start, end uint64) {
		h := out[headerSize+(index-1)*sectionSize:]
		copy(h[:8], name)
		le.PutUint32(h[16:], uint32(end-start))
		le.PutUint32(h[20:], uint32(start))
		var count uint16
		if index == pdataIndex { // only .pdata contains relocations
			count = uint16(min(nreloc, math.MaxUint16))
			le.PutUint32(h[24:], uint32(relocOff))
			le.PutUint16(h[32:], count)
			if extended {
				flags |= 0x01000000 // IMAGE_SCN_LNK_NRELOC_OVFL
			}
		}
		le.PutUint32(h[36:], flags)
		copy(syms[:8], name)
		le.PutUint16(syms[12:], uint16(index))
		syms[16], syms[17] = 3, 1 // static, one auxiliary record
		aux := syms[pe.COFFSymbolSize:]
		le.PutUint32(aux, uint32(end-start))
		le.PutUint16(aux[4:], count)
		syms = aux[pe.COFFSymbolSize:]
	}
	section(textIndex, ".text", codeFlags, textOff, xdataOff)
	if obj.frames != 0 {
		section(xdataIndex, ".xdata", dataFlags, xdataOff, pdataOff)
		section(pdataIndex, ".pdata", dataFlags, pdataOff, relocOff)
	}

	text := objectSection{data: out[textOff:xdataOff]}
	xdata, pdata := out[xdataOff:pdataOff], out[pdataOff:relocOff]
	relocs := out[relocOff:symOff]
	if extended {
		le.PutUint32(relocs, uint32(nreloc))
		relocs = relocs[relocSize:]
	}
	names := objectSection{data: out[strOff:], pos: 4}
	le.PutUint32(names.data, uint32(len(names.data)))
	var frame uint32
	for _, f := range obj.symbols {
		offset := text.addCode(f.code)
		if len(f.name) <= coffInlineName {
			copy(syms[:coffInlineName], f.name)
		} else {
			le.PutUint32(syms[4:], names.addName(f.name))
		}
		le.PutUint32(syms[8:], offset)
		le.PutUint16(syms[12:], textIndex)
		le.PutUint16(syms[14:], 0x20) // function
		syms[16] = 2                  // external
		syms = syms[pe.COFFSymbolSize:]

		if f.frame == 0 {
			continue
		}
		info, err := coffUnwind(f)
		if err != nil {
			return nil, err
		}
		// RUNTIME_FUNCTION stores start RVA, exclusive end RVA, unwind info RVA.
		le.PutUint32(pdata, offset)
		le.PutUint32(pdata[4:], offset+uint32(len(f.code)))
		le.PutUint32(pdata[8:], frame*8)
		copy(xdata, info[:])
		xdata = xdata[8:]
		pdata = pdata[12:]
		// Three IMAGE_REL_AMD64_ADDR32NB relocations refer to .text, .text, .xdata.
		for i, target := range [...]uint32{0, 0, 2} {
			le.PutUint32(relocs, frame*12+uint32(i)*4)
			le.PutUint32(relocs[4:], target)
			le.PutUint16(relocs[8:], 3)
			relocs = relocs[relocSize:]
		}
		frame++
	}
	return out, nil
}

// Version 1 UNWIND_INFO. The sole prologue instruction is sub rsp, imm32.
// The code array is padded to an even slot count, so both forms fit in 8 bytes.
func coffUnwind(s symbol) ([8]byte, error) {
	if s.frame%16 != 8 || s.frame >= 4096 || len(s.code) < 7 ||
		string(s.code[:3]) != "\x48\x81\xec" || binary.LittleEndian.Uint32(s.code[3:]) != uint32(s.frame) {
		return [8]byte{}, fmt.Errorf("function %q has an invalid Windows stack frame or prologue", s.name)
	}
	if s.frame <= 128 {
		return [8]byte{1, 7, 1, 0, 7, byte(s.frame/8-1)<<4 | 2}, nil // UWOP_ALLOC_SMALL
	}
	info := [8]byte{1, 7, 2, 0, 7, 1} // UWOP_ALLOC_LARGE, scaled size in slot two
	binary.LittleEndian.PutUint16(info[6:], uint16(s.frame/8))
	return info, nil
}
