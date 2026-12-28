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
	ABI            = "kcc-int-v9"
	MaxSourceBytes = 1 << 20
)

// ErrUnsupported is the only error a caller may handle by compiling the
// original translation unit with another compiler. Never hide a backend bug.
var ErrUnsupported = jitir.ErrUnsupported

// A violation diagnosed in the checked subset must never trigger native
// fallback. In particular, native C allows aliasing that KCC rules out.
var ErrMemorySafety = errors.New("KCC_MEMORY_SAFETY")

// ErrNeedsNative means the proof succeeded but native addresses or calls
// are needed for code generation. A strict driver can use the same bytes.
var ErrNeedsNative = fmt.Errorf("%w: KCC memory check passed. This translation unit requires the native backend to generate an object file", ErrUnsupported)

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

// Check also verifies supported native-memory operations without requiring
// the integer object emitter to represent their addresses.
func Check(source []byte, cpp bool, target string) error {
	return CheckProgram([]Source{{Data: source, CPP: cpp}}, target)
}

func supportedTarget(target string) bool {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget, platform.LinuxTarget, platform.WASITarget:
		return true
	}
	return false
}

func checkedFunctions(source []byte, cpp bool, target string) ([]function, error) {
	if !supportedTarget(target) {
		return nil, fmt.Errorf("%w: target %s", ErrUnsupported, target)
	}
	if len(source) > MaxSourceBytes {
		return nil, fmt.Errorf("%w: source exceeds 1 MiB", ErrUnsupported)
	}
	funcs, err := parse(source, cpp, !cpp && target == platform.MSVCTarget)
	if err != nil && !errors.Is(err, ErrMemorySafety) {
		return nil, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}
	return funcs, err
}

func compile(source []byte, cpp bool, target string, project bool) ([]byte, error) {
	funcs, err := checkedFunctions(source, cpp, target)
	dynamic := errors.Is(err, errDynamicIndex)
	if dynamic || errors.Is(err, errNullable) || !project && errors.Is(err, ErrUnsupported) && len(source) <= MaxSourceBytes && supportedTarget(target) {
		// Project drivers check the entire link plan together. For a single
		// unit diagnose definite violations even if a native backend is needed.
		proof := checkExtended([]Source{{Data: source, CPP: cpp}}, target)
		if proof != nil {
			if dynamic || errors.Is(proof, ErrMemorySafety) {
				return nil, proof
			}
			return nil, err
		}
		if !dynamic {
			return nil, ErrNeedsNative
		}
		// A proved small subscript can be lowered to scalar slots.
		funcs, err = parseUnit(source, cpp, !cpp && target == platform.MSVCTarget, true)
		if err != nil && !errors.Is(err, ErrMemorySafety) {
			return nil, ErrNeedsNative
		}
	}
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
				return nil, fmt.Errorf("%w: the WASI entry point requires runtime initialization from the SDK", ErrUnsupported)
			}
		}
		return wasmObject(funcs)
	}
	// Find matches before destructive slot allocation.
	origins := bodyOrigins(funcs)
	symbols := make([]symbol, len(funcs))
	for n, f := range funcs {
		if project && windows && f.name == "main" {
			return nil, fmt.Errorf("%w: the Windows entry point requires runtime initialization from the selected toolchain", ErrUnsupported)
		}
		if prior := int(origins[n]); prior != n {
			symbols[n] = symbols[prior]
			symbols[n].name = f.name
			continue
		}
		reuseSlots(&f)
		if len(f.slots) > maxFrameSlots {
			return nil, fmt.Errorf("%w: %s needs more than %d stack slots", ErrUnsupported, f.name, maxFrameSlots)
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
