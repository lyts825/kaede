package kcc

import (
	"fmt"
	"math"
	"strings"
)

type objectLayout struct {
	symbols            []symbol
	textSize, nameSize uint64 // nameSize excludes inline COFF names and the table prefix
	frames             uint64
}

// Keep source order for reproducibility and for the sorted Windows unwind table.
func object(symbols []symbol, windows bool) ([]byte, error) {
	if len(symbols) == 0 {
		return nil, fmt.Errorf("no functions to write to the object file")
	}
	seen := make(map[string]struct{}, len(symbols))
	obj := objectLayout{symbols: symbols}
	var names uint64
	for i, s := range symbols {
		if s.name == "" || strings.IndexByte(s.name, 0) >= 0 || len(s.code) == 0 {
			return nil, fmt.Errorf("function %q has an invalid name or machine code", s.name)
		}
		seen[s.name] = struct{}{}
		if len(seen) != i+1 { // duplicate insertion did not grow the set
			return nil, fmt.Errorf("duplicate definition of function %q", s.name)
		}
		obj.textSize = (obj.textSize+15)&^15 + uint64(len(s.code))
		n := uint64(len(s.name)) + 1
		names += n
		// Both formats use 32-bit string offsets. COFF also uses 32-bit file offsets.
		if obj.textSize > math.MaxUint32 || names+4 > math.MaxUint32 {
			return nil, fmt.Errorf("the object file's code section or string table is too large")
		}
		if !windows || len(s.name) > coffInlineName {
			obj.nameSize += n
		}
		if s.frame != 0 {
			obj.frames++
		}
	}
	if windows {
		return coffObject(obj)
	}
	return elfObject(obj)
}

// Write directly into each section of the final, zero-initialized object.
type objectSection struct {
	data []byte
	pos  int
}

func (s *objectSection) addCode(code []byte) uint32 {
	for s.pos%16 != 0 {
		s.data[s.pos] = 0x90 // nop
		s.pos++
	}
	start := s.pos
	s.pos += len(code)
	copy(s.data[start:s.pos], code)
	return uint32(start)
}

func (s *objectSection) addName(name string) uint32 {
	start := s.pos
	s.pos += len(name) + 1 // trailing NUL
	copy(s.data[start:s.pos], name)
	return uint32(start)
}
