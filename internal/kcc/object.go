package kcc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strings"
)

type objectFunction struct {
	symbol
	offset uint32 // from the beginning of .text
}

// Keep source order for reproducibility and for the sorted Windows unwind table.
func object(symbols []symbol, windows bool) ([]byte, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("没有可写入目标文件的函数")
	}
	seen := make(map[string]bool, len(symbols))
	funcs := make([]objectFunction, len(symbols))
	var size, names uint64
	for i, s := range symbols {
		if s.name == "" || strings.IndexByte(s.name, 0) >= 0 || len(s.code) == 0 {
			return nil, fmt.Errorf("函数 %q 的名称或机器码无效", s.name)
		}
		if seen[s.name] {
			return nil, fmt.Errorf("函数 %q 重复定义", s.name)
		}
		seen[s.name] = true
		start := (size + 15) &^ 15
		size = start + uint64(len(s.code))
		names += uint64(len(s.name)) + 1
		// Both formats use 32-bit string offsets. COFF also uses 32-bit file offsets.
		if size > math.MaxUint32 || names+4 > math.MaxUint32 {
			return nil, fmt.Errorf("目标文件的代码段或字符串表过大")
		}
		funcs[i] = objectFunction{s, uint32(start)}
	}
	text := make([]byte, 0, size)
	for _, f := range funcs {
		for len(text) < int(f.offset) {
			text = append(text, 0x90) // nop
		}
		text = append(text, f.code...)
	}
	if windows {
		return coffObject(funcs, text)
	}
	return elfObject(funcs, text)
}

type objectStrings []byte

func (s *objectStrings) add(name string) uint32 {
	at := uint32(len(*s))
	*s = append(*s, name...)
	*s = append(*s, 0)
	return at
}

func encodeObject(parts ...any) ([]byte, error) {
	var out bytes.Buffer
	for _, part := range parts {
		if err := binary.Write(&out, binary.LittleEndian, part); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}
