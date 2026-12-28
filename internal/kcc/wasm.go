package kcc

import (
	"encoding/binary"
	"fmt"
	"slices"
)

func wasmUint(dst []byte, n int) []byte {
	return binary.AppendUvarint(dst, uint64(n))
}

func wasmBytes(dst, b []byte) []byte {
	return append(wasmUint(dst, len(b)), b...)
}

func wasmType(k kind) byte {
	if k.wide() {
		return 0x7e
	}
	return 0x7f
}

// All definitions are leaf functions. Only the linking v2 symbol table is
// needed: no code instruction references a linker-assigned index or address.
func wasmObject(funcs []function) ([]byte, error) {
	if len(funcs) == 0 {
		return nil, fmt.Errorf("no functions to write to the Wasm object file")
	}
	vector := func(size int) []byte { return wasmUint(make([]byte, 0, 2+size*len(funcs)), len(funcs)) }
	types, decl, code, symbols := vector(8), vector(2), vector(64), vector(24)
	// wasmBytes copies each body before the next function can reuse it.
	w := wasmEmitter{locals: make([]byte, 0, 24)}
	origins := bodyOrigins(funcs)
	var offsets [maxFunctions]int
	for n, f := range funcs {
		offsets[n] = len(code)
		if prior := int(origins[n]); prior != n {
			// Copy the encoded length and body from the code section.
			// The emitter's scratch space may already have been reused.
			code = append(code, code[offsets[prior]:offsets[prior+1]]...)
		} else {
			body, err := w.body(f)
			if err != nil {
				return nil, err
			}
			code = wasmBytes(code, body)
		}
		types = append(types, 0x60, byte(f.params))
		for _, k := range f.slots[:f.params] {
			types = append(types, wasmType(k))
		}
		types = append(types, 1, wasmType(f.result))
		decl = wasmUint(decl, n)
		symbols = wasmUint(append(symbols, 0, 4), n) // function, hidden visibility
		symbols = wasmBytes(symbols, []byte(f.name))
	}

	link := wasmBytes(nil, []byte("linking"))
	link = wasmBytes(append(link, 2, 8), symbols)
	obj := make([]byte, 0, 32+len(types)+len(decl)+len(code)+len(link))
	obj = append(obj, 0, 'a', 's', 'm', 1, 0, 0, 0)
	obj = wasmBytes(append(obj, 1), types)
	obj = wasmBytes(append(obj, 3), decl)
	obj = wasmBytes(append(obj, 10), code)
	return wasmBytes(append(obj, 0), link), nil
}

type wasmEmitter struct {
	function
	refs             []int // reads and writes, including the original definition
	inline           []int // one-based defining PC of each stack expression
	ids              []int // one-based Wasm local indices
	locals, ops, buf []byte
}

func (w *wasmEmitter) body(f function) ([]byte, error) {
	if err := f.validate(); err != nil {
		return nil, err
	}
	n := len(f.slots)
	state := slices.Grow(w.refs[:0], 3*n)[:3*n]
	clear(state)
	w.function = f
	w.refs, w.inline, w.ids = state[:n], state[n:2*n], state[2*n:]
	w.locals = w.locals[:0]
	w.ops = slices.Grow(w.ops[:0], 3*len(f.code))
	for s := range f.params {
		w.local(s)
	}
	for pc := range f.code {
		i := &f.code[pc]
		if i.op.hasX() {
			w.refs[i.x]++
		}
		if i.op.hasY() {
			w.refs[i.y]++
		}
		if i.op == opSelect {
			w.refs[i.to]++
		}
		if i.op.hasDst() {
			w.refs[i.dst]++
		}
	}
	blocks, err := w.blocks(blockStarts(f.code, make([]bool, 65)), make([]wasmBlock, 0, 8))
	if err != nil {
		return nil, err
	}
	if len(w.locals) > 4096 {
		return nil, fmt.Errorf("%w: %s exceeds the limit of 4096 Wasm local variables", ErrUnsupported, f.name)
	}

	groups := make([]byte, 0, 24)
	count := 0
	for rest := w.locals[f.params:]; len(rest) > 0; {
		n := 1
		for n < len(rest) && rest[n] == rest[0] {
			n++
		}
		groups = append(wasmUint(groups, n), rest[0])
		rest = rest[n:]
		count++
	}
	header := slices.Grow(w.buf[:0], len(w.ops)+len(groups)+32)
	header = append(wasmUint(header, count), groups...)
	w.buf, err = wasmControl(header, blocks)
	return w.buf, err
}

func (w *wasmEmitter) local(s int) int {
	if w.ids[s] == 0 {
		w.locals = append(w.locals, wasmType(w.slots[s]))
		w.ids[s] = len(w.locals)
	}
	return w.ids[s] - 1
}

// Fold contiguous single-use expression trees onto the Wasm operand stack.
// Never move a read across another statement, jump target or local write.
// The original, unallocated IR keeps each temporary distinct.
func (w *wasmEmitter) straight(start, end int) []byte {
	roots := make([]int, 0, 8)
	fold := func(s int) {
		if len(roots) == 0 || s < w.params || w.refs[s] != 2 {
			return
		}
		pc := roots[len(roots)-1]
		if w.code[pc].dst == s {
			w.inline[s] = pc + 1
			roots = roots[:len(roots)-1]
		}
	}
	for pc := start; pc < end; pc++ {
		i := w.code[pc]
		if i.op == opConst && w.refs[i.dst] == 1 {
			continue // Unused after literal propagation.
		}
		if i.op == opSelect {
			fold(i.to)
		}
		if i.op.hasY() {
			fold(i.y)
		}
		if i.op.hasX() {
			fold(i.x)
		}
		if i.op.hasDst() {
			roots = append(roots, pc)
		}
	}
	base := len(w.ops)
	for _, pc := range roots {
		i := w.code[pc]
		w.compute(i)
		w.ops = wasmUint(append(w.ops, 0x21), w.local(i.dst))
	}
	if term := w.code[end-1]; term.op >= opJz {
		w.get(term.x)
	}
	// Each block owns its slice. Appending a rotated test must not overwrite its neighbor.
	return w.ops[base:len(w.ops):len(w.ops)]
}

func (w *wasmEmitter) get(s int) {
	if n := w.inline[s]; n != 0 {
		w.compute(w.code[n-1])
		return
	}
	w.ops = wasmUint(append(w.ops, 0x20), w.local(s))
}

func (w *wasmEmitter) convert(src, dst kind) {
	switch {
	case src.wide() && !dst.wide():
		w.ops = append(w.ops, 0xa7) // i32.wrap_i64
	case src == i32 && dst.wide():
		w.ops = append(w.ops, 0xac) // i64.extend_i32_s
	case src == u32 && dst.wide():
		w.ops = append(w.ops, 0xad) // i64.extend_i32_u
	}
}

func (w *wasmEmitter) constant(k kind, v int64) {
	if k.wide() {
		w.ops = append(w.ops, 0x42)
	} else {
		w.ops = append(w.ops, 0x41)
		v = int64(int32(v))
	}
	// Integer immediates use signed LEB128, including unsigned C constants.
	for v < -64 || v > 63 {
		w.ops = append(w.ops, byte(v)|0x80)
		v >>= 7
	}
	w.ops = append(w.ops, byte(v)&0x7f)
}

func (w *wasmEmitter) compute(i inst) {
	dst := w.slots[i.dst]
	if i.op == opConst {
		w.constant(dst, i.value)
		return
	}
	k := w.slots[i.x]
	if i.op == opNeg {
		w.constant(k, 0)
	}
	w.get(i.x)
	switch i.op {
	case opSelect:
		w.get(i.y)
		w.get(i.to)
		if w.slots[i.to].wide() {
			w.ops = append(w.ops, 0x50, 0x45) // i64.eqz, i32.eqz
		}
		w.ops = append(w.ops, 0x1b) // select
		return
	case opMov:
		w.convert(k, dst)
		return
	case opNot:
		w.constant(k, -1)
		i.op = opXor
	case opNeg:
		i.op = opSub
	default:
		w.get(i.y)
		// Unlike C, Wasm requires shift counts to match the input width.
		if i.op == opShl || i.op == opShr {
			w.convert(w.slots[i.y], k)
		}
	}
	// The i64 numeric and comparison families mirror the i32 encodings.
	ops := [...]byte{
		opAdd: 0x6a, opSub: 0x6b, opMul: 0x6c, opDiv: 0x6d, opRem: 0x6f,
		opAnd: 0x71, opOr: 0x72, opXor: 0x73, opShl: 0x74, opShr: 0x75,
		opEQ: 0x46, opNE: 0x47, opLT: 0x48, opLE: 0x4c, opGT: 0x4a, opGE: 0x4e,
	}
	op := ops[i.op]
	if k.unsigned() && (i.op == opDiv || i.op == opRem || i.op == opShr || i.op >= opLT) {
		op++
	}
	if k.wide() {
		if i.op >= opEQ {
			op += 0x51 - 0x46
		} else {
			op += 0x7c - 0x6a
		}
	}
	w.ops = append(w.ops, op)
}
