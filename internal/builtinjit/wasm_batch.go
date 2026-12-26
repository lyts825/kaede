package builtinjit

import (
	"context"
	"errors"
)

// WasmBatch 每轮只调用一个已编译函数。允许无返回值的写入函数，
// 但调用后的唯一内存读取也必须能在写入前完成地址预检。
// Call one hot function per trip. For a void writer the only subsequent
// memory access may be one load whose address can be checked before writing.
type WasmBatch struct {
	fn       *WasmFunction
	loop     *WasmLoop
	index    uint32
	types    []byte
	args     [16]value
	output   int
	load     scalarAccess
	called   bool
	disabled bool
}

func PlanWasmBatch(body, locals []byte, index uint32, params []byte, fn *WasmFunction) *WasmBatch {
	if fn == nil || len(params) != fn.params || len(params) > 16 {
		return nil
	}
	b := &WasmBatch{index: index, types: params, fn: fn}
	b.loop = parseLoop(body, locals, b)
	if b.loop == nil {
		return nil
	}
	return b
}

func (b *WasmBatch) Close() error { return b.loop.Close() }

// 纯数值函数可直接嵌入调用者。帧的低槽沿用被调函数的编号，外层
// 局部量和临时值整体后移。两级回边共享指令预算，不生成原生 CALL。
// Inline a pure callee in the batch. Keep its frame at zero, relocate caller
// slots above it, and charge both latches to the same budget. No native CALL.
func (b *WasmBatch) inline() []instruction {
	f, l := b.fn, b.loop
	count, zero, one := value{f.slots, wide}, value{f.slots + 1, wide}, value{f.slots + 2, wide}
	base := f.slots + 3
	l.frame = make([]uint64, base+l.slots)
	l.frame[one.slot] = 1
	relocate := func(v value) value {
		if v.kind != invalid {
			v.slot += base
		}
		return v
	}
	body := make([]instruction, 0, len(l.code)+len(f.code)+f.locals+1)
	for _, i := range l.code {
		if i.op == "invoke" {
			for j, arg := range b.args[:len(b.types)] {
				body = append(body, instruction{op: "move", x: relocate(arg), dst: value{j, arg.kind}})
			}
			for j := f.params; j < f.locals; j++ {
				body = append(body, instruction{op: "move", x: zero, dst: value{j, wide}})
			}
			start := len(body)
			for _, op := range f.code {
				if op.op == "jump" || op.op == "nonzero" {
					op.target += start
				}
				body = append(body, op)
			}
			body = append(body, instruction{op: "move", x: value{0, f.result}, dst: relocate(i.dst)}, instruction{op: "+", x: count, y: one, dst: count, wrap: true})
			continue
		}
		i.x, i.y, i.dst = relocate(i.x), relocate(i.y), relocate(i.dst)
		if i.op == "select" {
			i.target += base
		}
		if i.op == "zero" {
			// 跳过紧随其后的外层回跳。Skip the following outer back edge.
			i.target = len(body) + 2
		}
		body = append(body, i)
	}
	return body
}

func (b *WasmBatch) compile() bool {
	l := b.loop
	code := l.code
	if b.fn.UsesMemory() {
		l.frame = make([]uint64, l.slots)
	} else {
		code = b.inline()
	}
	l.native = generateLoops(code, l.frame, b.fn)
	return l.native != nil && l.publish() == nil
}

// Run 不提前预热被调函数。短调用不触发额外编译。仅把最后一次已完成
// 迭代的局部值带回 VM，失败的这次仍由原调用点执行。
// Never heat the callee speculatively. Return just the committed prefix and
// let the original caller resume at the first unsuccessful iteration.
func (b *WasmBatch) Run(ctx context.Context, locals []uint64, read func(uint32, uint32) ([]byte, bool)) (int, bool, error) {
	if b.fn.entry == 0 || b.disabled {
		return 0, false, nil
	}
	l := b.loop
	if l.entry == 0 && !b.compile() {
		b.disabled = true
		return 0, false, nil
	}
	frame := l.frame[len(l.frame)-l.slots:]
	for j, index := range l.indices {
		if uint64(index) >= uint64(len(locals)) {
			return 0, false, errors.New("invalid Wasm batch locals")
		}
		frame[j] = locals[index]
	}
	var calls int
	var done bool
	var err error
	if !b.fn.UsesMemory() {
		l.frame[b.fn.slots] = 0
		done, err = l.execute(ctx, nil, nil)
		calls = int(l.frame[b.fn.slots])
	} else {
		calls, done, err = b.runMemory(ctx, read)
	}
	if err == nil {
		for _, j := range l.abi.Outputs {
			val := frame[j]
			if l.types[j] == 0x7f {
				val = uint64(uint32(val))
			}
			locals[l.indices[j]] = val
		}
	}
	return calls, done, err
}

func (b *WasmBatch) runMemory(ctx context.Context, read func(uint32, uint32) ([]byte, bool)) (int, bool, error) {
	l := b.loop
	entry := l.entry
	var args [16]uint64
	calls := 0
	for {
		if err := ctx.Err(); err != nil {
			return calls, false, err
		}
		id := enterCode(entry, &l.frame[0])
		if id == 0 {
			return calls, true, nil
		}
		if id > uint32(len(l.native.events)) {
			return calls, false, errors.New("invalid batch event")
		}
		e := &l.native.events[id-1]
		switch e.op {
		case "invoke":
			for j, v := range b.args[:len(b.types)] {
				args[j] = l.frame[v.slot]
			}
			// 写入前先借用目标视图。此后没有可回退的操作，也不会扩展客体内存。
			// Borrow before the first write. Nothing after it can deopt or grow memory.
			var view []byte
			if b.load.width != 0 {
				view, _ = b.load.view(l.frame, read)
				if view == nil {
					return calls, false, nil
				}
			}
			result, ok, err := b.fn.Run(ctx, args[:len(b.types)], read)
			if err != nil {
				return calls, false, err
			}
			if !ok {
				return calls, false, nil
			}
			if view != nil {
				result = b.load.load(view)
			}
			l.frame[b.output] = result
			calls++
		case "poll":
		default:
			return calls, false, errors.New("unexpected batch event")
		}
		entry = l.entry + uintptr(e.resume)
	}
}
