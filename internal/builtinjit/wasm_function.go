package builtinjit

import (
	"context"
	"encoding/binary"
	"errors"
)

// FunctionLoop 标记完整的 loop … br_if 0 … end 区间，End 不包含下一条指令。
// FunctionLoop covers an entire decoded loop including its latch and end.
type FunctionLoop struct {
	Start, End int
	Kernel     *WasmLoop
}

// WasmFunction 合并数值计算以及整段可验证的数组循环。函数不能访问全局变量或调用其他函数。
// Fuse numeric operations and checked array loops. No global accesses or calls.
type WasmFunction struct {
	params, locals, slots int
	result                kind
	code                  []instruction
	loops                 []numericLoop
	arrays                []*WasmLoop
	tail                  []scalarAccess
	prefix                *loopPrefix
	mix                   *multiplyMix
	seedOp                string
	keyMask               uint8
	xorStep               uint32
	evicted               prefixResults
	evictCursor           int
	wasmExecutable
}

// PlanWasmFunction 只允许空栈合流的前向分支。回跳必须来自先前识别的循环，
// 所以每条循环路径都保留原来的取消检查。此阶段没有可执行页。
// Join forward branches only with an empty stack. Every back edge must belong to a
// previously verified loop and retains its polling budget. No executable pages here.
func PlanWasmFunction(body, locals []byte, params int, result byte, sites []FunctionLoop) *WasmFunction {
	if len(sites) == 0 || len(sites) > 4 || len(body) > 768 || len(locals) > 16 || params < 0 || params > len(locals) || result != 0 && scalarKind(result) == invalid {
		return nil
	}
	for _, typ := range locals {
		if scalarKind(typ) == invalid {
			return nil
		}
	}
	f := &WasmFunction{params: params, locals: len(locals), result: scalarKind(result), slots: max(maxLoopLocals, len(locals))}
	var exits []int
	var blocks [16][]int
	depth := 0
	var values [16]value
	stack := values[:0]
	emit := func(i instruction) value {
		i.dst.slot = f.slots
		f.slots++
		f.code = append(f.code, i)
		return i.dst
	}
	for pc := 0; pc < len(body); {
		op := body[pc]
		pc++
		var v value
		switch op {
		case 2:
			if depth == len(blocks) || len(stack) != 0 || pc == len(body) || body[pc] != 0x40 {
				return nil
			}
			depth++
			pc++
			continue
		case 3:
			if len(stack) != 0 || len(sites) == 0 {
				return nil
			}
			site := sites[0]
			k := site.Kernel
			if site.Start != pc-1 || site.End <= pc || site.End > len(body) || k == nil || (k.stream != nil && k.stream.output >= 0) != (result == 0) {
				return nil
			}
			for j, id := range k.indices {
				if int(id) >= len(locals) || locals[id] != k.types[j] {
					return nil
				}
			}
			if k.stream != nil {
				f.code = append(f.code, instruction{op: "array", target: len(f.arrays)})
				f.arrays = append(f.arrays, k)
			} else {
				if len(locals) > maxLoopLocals {
					return nil
				}
				t := k.bindFunction(locals, f.slots)
				f.slots = t.slots
				f.code = append(f.code, instruction{op: "loop", target: len(f.loops)})
				f.loops = append(f.loops, t)
			}
			pc = site.End
			sites = sites[1:]
			continue
		case 0x0c, 0x0d:
			n, size := binary.Uvarint(body[pc:])
			if size <= 0 || n >= uint64(depth) {
				return nil
			}
			pc += size
			i := instruction{op: "jump"}
			if op == 0x0d {
				if len(stack) != 1 || stack[0].kind != integer {
					return nil
				}
				i.op, i.x = "nonzero", stack[0]
				stack = stack[:0]
			}
			if len(stack) != 0 {
				return nil
			}
			label := depth - 1 - int(n)
			blocks[label] = append(blocks[label], len(f.code))
			f.code = append(f.code, i)
			continue
		case 0x0f:
			if result == 0 || len(stack) != 1 || stack[0].kind != f.result {
				return nil
			}
			f.code = append(f.code, instruction{op: "move", x: stack[0], dst: value{0, f.result}})
			exits = append(exits, len(f.code))
			f.code = append(f.code, instruction{op: "jump"})
			stack = stack[:0]
			continue
		case 0x0b:
			if depth != 0 {
				if len(stack) != 0 {
					return nil
				}
				depth--
				for _, j := range blocks[depth] {
					f.code[j].target = len(f.code)
				}
				blocks[depth] = blocks[depth][:0]
				continue
			}
			if pc != len(body) || len(sites) != 0 {
				return nil
			}
			if result == 0 {
				if len(stack) > 0 || !f.canDeferWrites() {
					return nil
				}
				return f
			}
			if len(stack) != 1 || stack[0].kind != f.result {
				return nil
			}
			f.code = append(f.code, instruction{op: "move", x: stack[0], dst: value{0, f.result}})
			for _, j := range exits {
				f.code[j].target = len(f.code)
			}
			return f
		case 0x20, 0x21, 0x22:
			id, size := binary.Uvarint(body[pc:])
			if size <= 0 || id >= uint64(len(locals)) {
				return nil
			}
			pc += size
			v = value{int(id), scalarKind(locals[id])}
			if op != 0x20 {
				// 不允许旧局部值跨写入留在栈上。No stale local alias may cross a write.
				n := len(stack) - 1
				if n < 0 || stack[n].kind != v.kind {
					return nil
				}
				for _, held := range stack[:n] {
					if held == v {
						return nil
					}
				}
				f.code = append(f.code, instruction{op: "move", x: stack[n], dst: v})
				stack = stack[:n]
				if op == 0x21 {
					continue
				}
			}
		case 0x28, 0x29, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35,
			0x36, 0x37, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			// 只在最后一个写循环之后允许短尾部。标量存储必须是最后的内存访问。
			// Only a small tail after the last writer. A store must end memory access.
			n := len(f.tail)
			if result != 0 || len(sites) != 0 || n >= 4 || n != 0 && f.tail[n-1].store {
				return nil
			}
			spec := memoryTable[op-0x28]
			a, size := memoryArg(body[pc:], spec)
			if size == 0 {
				return nil
			}
			pc += size
			i := instruction{op: "tail", target: n}
			if op >= 0x36 {
				if len(stack) < 2 || stack[len(stack)-1].kind != spec.kind {
					return nil
				}
				i.y = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				a.store, a.slot = true, i.y.slot
			}
			if len(stack) == 0 || stack[len(stack)-1].kind != integer {
				return nil
			}
			i.x = stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			a.addr = i.x.slot
			if a.store {
				f.tail = append(f.tail, a)
				f.code = append(f.code, i)
				continue
			}
			i.dst.kind = spec.kind
			v = emit(i)
			a.slot = v.slot
			f.tail = append(f.tail, a)
		case 0x41, 0x42, 0x44:
			k := integer
			var bits uint64
			if op == 0x44 {
				if len(body)-pc < 8 {
					return nil
				}
				k = real
				bits = binary.LittleEndian.Uint64(body[pc:])
				pc += 8
			} else {
				if op == 0x42 {
					k = wide
				}
				x, n := signedConstant(body[pc:], k)
				if n == 0 {
					return nil
				}
				bits = x
				pc += n
			}
			v = emit(instruction{op: "literal", bits: bits, dst: value{kind: k}})
		default:
			spec := scalarOp(op)
			if spec.op == "" || len(stack) == 0 {
				return nil
			}
			x := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if x.kind != spec.input {
				return nil
			}
			var y value
			if !spec.unary {
				if len(stack) == 0 {
					return nil
				}
				x, y = stack[len(stack)-1], x
				stack = stack[:len(stack)-1]
				if x.kind != spec.input {
					return nil
				}
			}
			v = emit(instruction{op: spec.op, x: x, y: y, dst: value{kind: spec.output}, wrap: true})
		}
		if len(stack) == len(values) {
			return nil
		}
		stack = append(stack, v)
	}
	return nil
}

// 局部槽按原函数编号共享，各循环的临时槽互不重叠，避免覆盖已初始化的常量。
// Share original local slots. Give each loop disjoint temporaries so literals survive other loops.
func (l *WasmLoop) bindFunction(locals []byte, base int) numericLoop {
	t := l.numeric()
	rename := func(v value) value {
		if v.kind != invalid {
			if v.slot < maxLoopLocals {
				v.slot = int(l.indices[v.slot])
			} else {
				v.slot += base - maxLoopLocals
			}
		}
		return v
	}
	t.slots += base - maxLoopLocals
	t.cond = rename(t.cond)
	if p := t.repeat; p != nil {
		p.counter = rename(value{p.counter, integer}).slot
		if p.limit >= 0 {
			p.limit = rename(value{p.limit, integer}).slot
		}
		p.acc = rename(value{p.acc, real}).slot
		p.term = rename(value{p.term, real}).slot
	}
	t.body = append([]instruction(nil), t.body...)
	for j := range t.body {
		i := &t.body[j]
		i.x, i.y, i.dst = rename(i.x), rename(i.y), rename(i.dst)
		if i.op == "select" {
			i.target = rename(value{i.target, integer}).slot
		}
	}
	old := t.outputs
	t.inputs = t.inputs[:0]
	for j, typ := range locals {
		in := value{j, scalarKind(typ)}
		t.inputs = append(t.inputs, in)
		t.outputs[j] = in
	}
	for j, id := range l.indices {
		t.outputs[id] = rename(old[j])
	}
	return t
}

func (f *WasmFunction) UsesMemory() bool { return len(f.arrays) > 0 }

func (f *WasmFunction) precompiled() bool { return f.mix != nil || f.xorStep != 0 }

func (f *WasmFunction) ready() bool { return f.entry != 0 || f.prefix != nil && f.precompiled() }

func (f *WasmFunction) Close() error {
	f.mix, f.prefix, f.evicted, f.evictCursor = nil, nil, nil, 0
	f.seedOp, f.keyMask, f.xorStep = "", 0, 0
	return f.wasmExecutable.Close()
}

func (f *WasmFunction) Compile() error {
	if f.ready() {
		return nil
	}
	// PrefixPlan has already checked the entry, loop and return. The
	// immutable decoded function needs only its instance-local history.
	if m := f.mix; m != nil {
		f.prefix = &loopPrefix{index: int(m.index), state: int(m.state)}
		return nil
	}
	index, state := f.prefixSlots()
	if Supported && state >= 0 {
		f.seedOp = f.separableSeed(state)
		if f.seedOp == "^" {
			f.xorStep = f.xorStride(index, state)
		} else if f.seedOp == "" {
			f.mix = f.planMultiplyMix(index, state)
		}
		if f.mix == nil {
			f.keyMask = f.prefixInputs(state)
		}
		if f.precompiled() {
			f.prefix = &loopPrefix{index: index, state: state}
			return nil
		}
	}
	// 各数组循环仍由原热点持有。Array loops retain their existing owner.
	for _, k := range f.arrays {
		if err := k.Compile(); err != nil {
			return err
		}
	}
	f.frame = make([]uint64, f.slots)
	f.native = generateLoops(f.code, f.frame, f)
	if f.native == nil {
		return errors.New("unsupported numeric function")
	}
	f.prefix = f.planPrefix(index, state)
	f.evicted, f.evictCursor = nil, 0
	return f.publish()
}

// Run 用完整参数重新初始化局部槽。取消检查恢复时直接跳回循环，不重置帧。
// Initialize locals on each call. A poll resumes inside the loop without resetting the frame.
func (f *WasmFunction) Run(ctx context.Context, stack []uint64, read func(uint32, uint32) ([]byte, bool)) (uint64, bool, error) {
	if !f.ready() || len(stack) < f.params {
		return 0, false, errors.New("invalid Wasm function invocation")
	}
	if f.prefix != nil {
		if uint32(stack[0]) != 0 {
			return f.runPrefix(ctx, stack)
		}
		if f.precompiled() {
			if err := ctx.Err(); err != nil {
				return 0, false, err
			}
			if f.xorStep != 0 {
				return f.adjustSeed(stack, 0, false), true, nil
			}
			return f.mix.initial(stack), true, nil
		}
	}
	copy(f.frame[:f.params], stack)
	clear(f.frame[f.params:f.locals])
	if f.result == invalid {
		var pending writeQueue
		if done, err := f.execute(ctx, read, &pending); !done || err != nil {
			return 0, false, err
		}
		if err := pending.commit(ctx); err != nil {
			return 0, false, err
		}
		return 0, true, nil
	}
	if done, err := f.execute(ctx, read, nil); !done || err != nil {
		return 0, false, err
	}
	v := f.frame[0]
	if f.result == integer {
		v = uint64(uint32(v))
	}
	return v, true, nil
}

// 数组地址只在 Go 中校验。只读循环可立即计算，写循环须等整个函数预检通过。
// Only Go checks guest addresses. Reads may execute now. Writes wait for all checks.
func (l *WasmLoop) transfer(ctx context.Context, frame []uint64, read func(uint32, uint32) ([]byte, bool), pending *writeQueue) (bool, error) {
	for _, id := range l.abi.Inputs {
		l.input(int(id), frame[l.indices[id]])
	}
	if l.stream.output >= 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !pending.accept(l, read) {
			return false, nil
		}
		// remaining 已排除回绕和非整步终点。无需先执行写入，就能恢复终止计数器。
		// remaining proved an exact nonwrapping trip count. The counter ends at its bound.
		r := l.stream
		var limit uint64
		if r.limit >= 0 {
			limit = uint64(uint32(l.frame[r.limit]))
		}
		frame[l.indices[r.counter]] = limit
		return true, nil
	}
	done, err := l.runArrays(ctx, read, true)
	if !done || err != nil {
		return false, err
	}
	for _, id := range l.abi.Outputs {
		frame[l.indices[id]] = l.output(int(id))
	}
	return true, nil
}
