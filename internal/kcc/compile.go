package kcc

import (
	"errors"
	"fmt"
	"slices"

	"kaede/internal/kcc/jitir"
	"kaede/internal/platform"
)

// ABI forms part of the build cache key. Bump it when lowering, code generation
// or the object format changes in a way that can affect previously built code.
const (
	ABI            = "kcc-int-v8"
	MaxSourceBytes = 1 << 20
)

// ErrUnsupported is the only error a caller may handle by compiling the
// original translation unit with another compiler. Never hide a backend bug.
var ErrUnsupported = jitir.ErrUnsupported

// A violation diagnosed in the checked subset must never trigger native
// fallback. In particular, native C allows aliasing that KCC rules out.
var ErrMemorySafety = errors.New("KCC_MEMORY_SAFETY")

// Compile produces one relocatable object in memory. It neither invokes the
// host toolchain nor loads or executes any of the generated instructions.
func Compile(source []byte, cpp bool, target string) ([]byte, error) {
	return compile(source, cpp, target, false)
}

// CompileUnit leaves Windows startup to the selected toolchain. The driver
// supplies MinGW initialization or the chosen MSVC CRT in its entry object.
func CompileUnit(source []byte, cpp bool, target string) ([]byte, error) {
	return compile(source, cpp, target, true)
}

// Check runs the same front end without requiring a KCC object. This is
// useful for project entry points that require native CRT initialization.
func Check(source []byte, cpp bool, target string) error {
	_, err := checkedFunctions(source, cpp, target)
	return err
}

func checkedFunctions(source []byte, cpp bool, target string) ([]function, error) {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget, platform.LinuxTarget, platform.WASITarget:
	default:
		return nil, fmt.Errorf("%w: 目标 %s", ErrUnsupported, target)
	}
	if len(source) > MaxSourceBytes {
		return nil, fmt.Errorf("%w: 源码超过 1 MiB", ErrUnsupported)
	}
	funcs, err := parse(source, cpp, !cpp && target == platform.MSVCTarget)
	if err != nil && !errors.Is(err, ErrMemorySafety) {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	return funcs, err
}

func compile(source []byte, cpp bool, target string, project bool) ([]byte, error) {
	funcs, err := checkedFunctions(source, cpp, target)
	if err != nil {
		return nil, err
	}
	windows := target == platform.WindowsTarget || target == platform.MSVCTarget
	for j := range funcs {
		reduceSeries(&funcs[j], target == platform.WASITarget)
	}
	if target == platform.WASITarget {
		for _, f := range funcs {
			if f.name == "main" {
				return nil, fmt.Errorf("%w: WASI 入口由 SDK 提供运行库初始化", ErrUnsupported)
			}
		}
		return wasmObject(funcs)
	}
	// Find matches before destructive slot allocation.
	origins := bodyOrigins(funcs)
	symbols := make([]symbol, len(funcs))
	for n, f := range funcs {
		if project && windows && f.name == "main" {
			return nil, fmt.Errorf("%w: Windows 入口由所选工具链初始化运行库", ErrUnsupported)
		}
		if prior := int(origins[n]); prior != n {
			symbols[n] = symbols[prior]
			symbols[n].name = f.name
			continue
		}
		reuseSlots(&f)
		if len(f.slots) > maxFrameSlots {
			return nil, fmt.Errorf("%w: %s 需要超过 %d 个栈槽", ErrUnsupported, f.name, maxFrameSlots)
		}
		symbols[n], err = emit(f, windows)
		if err != nil {
			return nil, err
		}
	}
	return object(symbols, windows)
}

// Leaf functions have no references to named symbols. Reuse the machine
// code for identical typed bodies within this translation unit only. The
// symbols still get separate addresses and unwind entries. The bounded
// index is just a hint. Check all operands, literals, jumps and types.
func bodyOrigins(funcs []function) (origins [maxFunctions]uint8) {
	if len(funcs) < 2 {
		return origins
	}
	// At most 256 functions per unit. Keep all distinct candidates even
	// if several bodies map to the same bucket, without heap allocation.
	var heads, next [maxFunctions]uint16
functions:
	for n := range funcs {
		f := &funcs[n]
		h := uint64(len(f.code)*31 + len(f.slots))
		for pc := range f.code {
			i := &f.code[pc]
			h = h*33 + uint64(i.op) + uint64(i.value)
		}
		key := (h ^ (h >> 32)) % uint64(len(heads))
		for link := heads[key]; link != 0; link = next[link-1] {
			j := link - 1
			prev := &funcs[j]
			if prev.params == f.params && prev.result == f.result && slices.Equal(prev.slots, f.slots) && slices.Equal(prev.code, f.code) {
				origins[n] = uint8(j)
				continue functions
			}
		}
		origins[n] = uint8(n)
		next[n], heads[key] = heads[key], uint16(n+1)
	}
	return origins
}
