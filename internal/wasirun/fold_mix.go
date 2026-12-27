package wasirun

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"os"
	"runtime"
	"slices"

	"kaede/internal/builtinjit"
)

// FoldLinkedMix works only on a private, stripped KCC link output. It never
// changes a module supplied to the VM or a cached artifact. The build will
// validate and hash the final contents when it creates the manifest.
func FoldLinkedMix(ctx context.Context, path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxHybridBytes {
		return nil, nil
	}
	data, err := readFile(path, maxHybridBytes)
	if err != nil {
		return nil, err
	}
	if _, err := foldLinkedMix(ctx, data); err != nil {
		return nil, err
	}
	// The cache hashes and stores this exact snapshot, including when the
	// pass found no candidates. Do not reread or rewrite the linker's file.
	return data, nil
}

type mixInput struct {
	fn   *builtinjit.WasmFunction
	seed uint64
	n    uint32
}

type mixPatch struct {
	input mixInput
	site  section
}

// Keep link time bounded even for code with many distinct constant calls.
// Repeated identical calls are charged once. If the whole set won't fit,
// leave it intact for the VM's interleaved kernel.
func foldLinkedMix(ctx context.Context, data []byte) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	sections, ok := loopSections(data)
	if !ok {
		return false, nil
	}
	var shape moduleShape
	if checkSections(data, &shape) != nil || shape.shared.Maximum != 0 {
		return false, nil
	}
	types, err := signatures(sections[1])
	if err != nil {
		return false, nil
	}
	decl, code := sections[3], sections[10]
	count, err := decl.number()
	size, e := code.number()
	if err != nil || e != nil || count != size || count > 65536 {
		return false, nil
	}
	kernels := make(map[uint32]*builtinjit.WasmFunction)
	bodies := code
	for j := range count {
		idx, err := decl.number()
		body, e := bodies.block()
		if err != nil || e != nil || idx >= uint32(len(types)) {
			return false, nil
		}
		sig := types[idx]
		if len(body) > 768 || !bytes.Equal(sig.params, []byte{0x7f, 0x7e}) ||
			!bytes.Equal(sig.results, []byte{0x7e}) || !bytes.Contains(body, []byte{3, 0x40}) {
			continue
		}
		b := loopBody{original: body}
		if b.scan(sig.params, 2) != nil {
			return false, nil
		}
		if f := b.planFunction(sig); f != nil && f.mix {
			kernels[shape.functionImports+j] = f.kernel
		}
	}
	if len(kernels) == 0 || len(decl) != 0 || len(bodies) != 0 {
		return false, nil
	}
	var patches []mixPatch
	values := make(map[mixInput]uint64)
	budget := uint32(4 << 20)
	for range count {
		body, _ := code.block()
		if !possibleMixCall(body, kernels) {
			continue
		}
		groups, err := body.number()
		if err != nil {
			return false, nil
		}
		for range groups {
			if _, err := body.number(); err != nil || len(body) == 0 {
				return false, nil
			}
			body = body[1:]
		}
		var prev, last section
		for len(body) > 0 {
			src := body
			if _, err := body.instruction(); err != nil {
				return false, nil
			}
			ins := src[:len(src)-len(body)]
			if ins[0] == 0x10 && len(prev) > 0 && prev[0] == 0x41 && last[0] == 0x42 {
				idx, _ := binary.Uvarint(ins[1:])
				fn := kernels[uint32(idx)]
				width := len(prev) + len(last) + len(ins)
				// Reserve a full signed i64 LEB. Keep all section, function and
				// instruction offsets outside the call fixed, even in custom sections.
				if fn != nil && width >= 11 {
					arg := mixInput{fn, mixLiteral(last), mixBound(prev)}
					if _, seen := values[arg]; !seen {
						if arg.n > budget || len(values) >= 256 {
							return false, nil
						}
						budget -= arg.n
						values[arg] = 0
					}
					if len(patches) >= 4096 {
						return false, nil
					}
					patches = append(patches, mixPatch{arg, prev[:width]})
				}
			}
			prev, last = last, ins
		}
	}
	if len(patches) == 0 {
		return false, nil
	}
	if err := computeMixConstants(ctx, data, values, (4<<20)-budget); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, patch := range patches {
		putMixLiteral(patch.site, values[patch.input])
	}
	return true, nil
}

// The cheap filter can only rule out a possible i64.const immediately
// before a call. Confirm the boundaries with the decoder before patching.
func possibleMixCall(body section, kernels map[uint32]*builtinjit.WasmFunction) bool {
	for len(body) >= 4 {
		i := bytes.IndexByte(body, 0x42)
		if i < 0 {
			return false
		}
		body = body[i+1:]
		for j, b := range body[:min(10, len(body))] {
			if b&0x80 == 0 {
				if j+2 < len(body) && body[j+1] == 0x10 {
					idx, n := binary.Uvarint(body[j+2:])
					if n > 0 && n <= 5 && kernels[uint32(idx)] != nil {
						return true
					}
				}
				break
			}
		}
	}
	return false
}

// Only the typed arithmetic plan is evaluated. The operation has no access
// to guest memory or imports. Wait for validation before touching any bytes.
func computeMixConstants(ctx context.Context, data []byte, values map[mixInput]uint64, rounds uint32) error {
	if runtime.GOMAXPROCS(0) < 2 || rounds < 65536 || len(data) < 4096 {
		if _, err := DescribeBytes(ctx, data); err != nil {
			return err
		}
		return evalMixInputs(ctx, values)
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- evalMixInputs(work, values) }()
	_, err := DescribeBytes(ctx, data)
	if err != nil {
		cancel()
	}
	foldErr := <-done
	if err != nil {
		return err
	}
	return foldErr
}

func evalMixInputs(ctx context.Context, values map[mixInput]uint64) error {
	if len(values) == 1 {
		for arg := range values {
			v, err := arg.fn.EvaluateMix(ctx, arg.n, arg.seed)
			if err != nil {
				return err
			}
			values[arg] = v
		}
		return nil
	}
	byKernel := make(map[*builtinjit.WasmFunction][]mixInput)
	for arg := range values {
		byKernel[arg.fn] = append(byKernel[arg.fn], arg)
	}
	for f, args := range byKernel {
		slices.SortFunc(args, func(a, b mixInput) int {
			return cmp.Or(cmp.Compare(a.n, b.n), cmp.Compare(a.seed, b.seed))
		})
		// Bind only the existing integer plan, without code generation.
		if err := f.Compile(); err != nil {
			return err
		}
		for i, arg := range args {
			stack := [2]uint64{uint64(arg.n), arg.seed}
			var next [3]uint64
			count := 0
			for _, later := range args[i+1:] {
				if later.seed != arg.seed && !slices.Contains(next[:count], later.seed) {
					next[count] = later.seed
					count++
					if count == len(next) {
						break
					}
				}
			}
			v, ok, err := f.RunMixGroup(ctx, stack[:], next[:count])
			if err != nil {
				return err
			}
			if !ok {
				return malformed
			}
			values[arg] = v
		}
	}
	return nil
}

// Write i64.const and pad only the replaced instructions with Wasm nops.
func putMixLiteral(site section, value uint64) {
	site[0] = 0x42
	x := int64(value)
	for j := 1; j < len(site); j++ {
		b := byte(x) & 127
		x >>= 7
		if x == 0 && b&64 == 0 || x == -1 && b&64 != 0 {
			site[j] = b
			for k := j + 1; k < len(site); k++ {
				site[k] = 1
			}
			return
		}
		site[j] = b | 128
	}
}
