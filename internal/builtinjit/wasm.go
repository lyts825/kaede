package builtinjit

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"

	"golang.org/x/sys/cpu"
)

// 每个循环有独立的局部槽和机器码，不持有 Wasm 线性内存、模块指针或宿主能力。
// Each loop owns its slots and code. Never retain guest memory, module pointers or host capabilities.
const maxLoopLocals = 8

type WasmLoop struct {
	indices []uint32
	types   []byte
	abi     LoopABI
	code    []instruction
	stream  *arrayStream
	slots   int
	wasmExecutable
}

type wasmExecutable struct {
	frame   []uint64
	native  *image
	entry   uintptr
	release func() error
}

// LoopABI 只传入首次赋值前会读取的局部值，只返回可能改变的局部值。
// Results 的首项是回退标志。Inputs 和 Outputs 保存局部值在帧内的槽号。
// Pass only live-ins and return only modified locals, preceded by the retry flag.
// Inputs and Outputs index the loop frame in the corresponding signature order.
type LoopABI struct {
	Params, Results []byte
	Inputs, Outputs []byte
}

func (l *WasmLoop) ABI() *LoopABI { return &l.abi }

func (l *WasmLoop) Indices() []uint32 { return l.indices }
func (l *WasmLoop) Types() []byte     { return l.types }

func (l *WasmLoop) ReadsArray() bool { return l.stream != nil }

func scalarKind(t byte) kind {
	switch t {
	case 0x7f:
		return integer
	case 0x7e:
		return wide
	case 0x7c:
		return real
	}
	return invalid
}

// wasmOp 按原始数值类型区分比较与移位。整数运算遵守 Wasm 的模算术。
// wasmOp distinguishes comparison and shift widths. Wasm integer arithmetic wraps.
type wasmOp struct {
	op            string
	input, output kind
	unary         bool
}

func scalarOp(b byte) wasmOp {
	switch {
	case b == 0x45 || b == 0x50:
		k := integer
		if b == 0x50 {
			k = wide
		}
		return wasmOp{"eqz", k, integer, true}
	case b >= 0x46 && b <= 0x4f || b >= 0x51 && b <= 0x5a:
		k := integer
		if b >= 0x51 {
			b -= 0x51 - 0x46
			k = wide
		}
		return wasmOp{[...]string{"==", "!=", "<", "<u", ">", ">u", "<=", "<=u", ">=", ">=u"}[b-0x46], k, integer, false}
	case b >= 0x67 && b <= 0x69 || b >= 0x79 && b <= 0x7b:
		k := integer
		if b >= 0x79 {
			b -= 0x79 - 0x67
			k = wide
		}
		if b == 0x69 && !cpu.X86.HasPOPCNT {
			return wasmOp{}
		}
		return wasmOp{[...]string{"clz", "ctz", "popcnt"}[b-0x67], k, k, true}
	case b >= 0x6a && b <= 0x78 || b >= 0x7c && b <= 0x8a:
		k := integer
		if b >= 0x7c {
			b -= 0x7c - 0x6a
			k = wide
		}
		// 常量除法另行处理，其余可能触发异常的操作留给 VM。
		// Handle safe constants separately. Leave potentially trapping division to the VM.
		ops := [...]string{"+", "-", "*", "", "", "", "", "&", "|", "^", "shl", "shr_s", "shr_u", "rotl", "rotr"}
		return wasmOp{ops[b-0x6a], k, k, false}
	case b >= 0x61 && b <= 0x66:
		return wasmOp{[...]string{"==", "!=", "<", ">", "<=", ">="}[b-0x61], real, integer, false}
	case b >= 0xa0 && b <= 0xa3:
		return wasmOp{[...]string{"+", "-", "*", "/"}[b-0xa0], real, real, false}
	case b == 0x99 || b == 0x9a:
		return wasmOp{[...]string{"abs", "neg"}[b-0x99], real, real, true}
	case b == 0x9f:
		return wasmOp{"sqrt", real, real, true}
	case b == 0xa7:
		return wasmOp{"move", wide, integer, true}
	case b == 0xac:
		return wasmOp{"move", integer, wide, true}
	case b == 0xad:
		return wasmOp{"extend_u", integer, wide, true}
	case b == 0xb7:
		return wasmOp{"move", integer, real, true}
	case b >= 0xc0 && b <= 0xc4:
		k := integer
		if b >= 0xc2 {
			b -= 2
			k = wide
		}
		return wasmOp{[...]string{"extend8_s", "extend16_s", "extend32_s"}[b-0xc0], k, k, true}
	case b == 0xb9:
		return wasmOp{"move", wide, real, true}
	}
	return wasmOp{}
}

// Wasm 整数常量使用有符号 LEB128。允许补齐编码，但拒绝超过目标宽度的高位。
// Decode signed LEB128 including padded encodings, rejecting excess high bits.
func signedConstant(data []byte, k kind) (uint64, int) {
	width := 32
	if k == wide {
		width = 64
	}
	var bits uint64
	for i, b := range data {
		shift := i * 7
		if shift >= width {
			return 0, 0
		}
		bits |= uint64(b&127) << shift
		if b&128 == 0 {
			if shift+7 > width {
				high := b >> (width - shift - 1)
				if high != 0 && high != (1<<(8+shift-width))-1 {
					return 0, 0
				}
			}
			if b&64 != 0 {
				bits |= ^uint64(0) << (shift + 7)
			}
			return bits, i + 1
		}
	}
	return 0, 0
}

// PlanWasmLoop 接收 loop 与末尾 br_if 0 之间的指令。
// 局部变量按当前值重命名，保留 local.tee 和较早压栈值的语义。此阶段不分配可执行页。
// PlanWasmLoop lowers the span between loop and its final br_if 0.
// Rename local values so earlier stack entries survive local.tee. No executable allocation yet.
func PlanWasmLoop(body, locals []byte) *WasmLoop {
	return parseLoop(body, locals, nil)
}

func memoryArg(data []byte, spec memorySpec) (scalarAccess, int) {
	align, n := binary.Uvarint(data)
	if n <= 0 || n > 5 || align > 3 || 1<<align > spec.width {
		return scalarAccess{}, 0
	}
	offset, m := binary.Uvarint(data[n:])
	if m <= 0 || m > 5 || offset > 0xffffffff {
		return scalarAccess{}, 0
	}
	return scalarAccess{offset: offset, width: spec.width, signed: spec.op == "load8s" || spec.op == "load16s" || spec.op == "load32s"}, n + m
}

func parseLoop(body, locals []byte, batch *WasmBatch) *WasmLoop {
	if len(body) == 0 || len(body) > 1024 {
		return nil
	}
	// 批处理只用槽生成器，外层局部数不受内层寄存器分配器的 8 槽限制。
	// Batch callers use the slot emitter. Only register-allocated inner loops need the eight-slot limit.
	const maxBatchLocals = 16
	base := maxLoopLocals
	if batch != nil {
		base = maxBatchLocals
	}
	// 先用短缓冲区解析。只复制通过局部类型、栈和地址检查的指令。
	// Keep rejected candidates in scratch storage and retain only verified instructions.
	var ops [32]instruction
	var indices [maxBatchLocals]uint32
	var types [maxBatchLocals]byte
	l := WasmLoop{slots: base, code: ops[:0], indices: indices[:0], types: types[:0]}
	var incoming [maxBatchLocals]bool
	var current [maxBatchLocals]value
	var values [64]value
	stack := values[:0]
	var memory [maxAccesses]arraySite
	accesses := memory[:0]
	emit := func(i instruction) value {
		i.dst.slot = l.slots
		l.slots++
		l.code = append(l.code, i)
		return i.dst
	}
	for len(body) > 0 {
		op := body[0]
		body = body[1:]
		var v value
		switch op {
		case 1: // 合流点不能留有栈值。Flattened block boundary.
			if batch == nil || len(stack) != 0 {
				return nil
			}
			continue
		case 0xb8: // f64.convert_i32_u
			if len(stack) == 0 || stack[len(stack)-1].kind != integer {
				return nil
			}
			u := emit(instruction{op: "extend_u", dst: value{kind: wide}, x: stack[len(stack)-1], wrap: true})
			v = emit(instruction{op: "move", dst: value{kind: real}, x: u, wrap: true})
			stack = stack[:len(stack)-1]
		case 0xfc:
			if batch == nil || len(body) == 0 || body[0] != 7 || len(stack) == 0 || stack[len(stack)-1].kind != real {
				return nil
			}
			body = body[1:]
			v = emit(instruction{op: "truncSatU64", x: stack[len(stack)-1], dst: value{kind: wide}})
			stack = stack[:len(stack)-1]
		case 0x10:
			idx, n := binary.Uvarint(body)
			if batch == nil || n <= 0 || idx != uint64(batch.index) || batch.called || len(stack) < len(batch.types) {
				return nil
			}
			body = body[n:]
			start := len(stack) - len(batch.types)
			for j, typ := range batch.types {
				arg := stack[start+j]
				if arg.kind != scalarKind(typ) {
					return nil
				}
				batch.args[j] = arg
			}
			stack = stack[:start]
			batch.called = true
			if batch.fn.result == invalid {
				continue
			}
			v = emit(instruction{op: "invoke", dst: value{kind: batch.fn.result}})
			batch.output = v.slot
		case 0x20, 0x21, 0x22: // local.get, local.set, local.tee
			idx, n := binary.Uvarint(body)
			if n <= 0 || n > 5 || idx >= uint64(len(locals)) {
				return nil
			}
			body = body[n:]
			j := slices.Index(l.indices, uint32(idx))
			if j < 0 {
				j = len(l.indices)
				k := scalarKind(locals[idx])
				if j == base || k == invalid {
					return nil
				}
				l.indices = append(l.indices, uint32(idx))
				l.types = append(l.types, locals[idx])
				current[j] = value{j, k}
				incoming[j] = op == 0x20
			}
			if op != 0x20 {
				if len(stack) == 0 || stack[len(stack)-1].kind != current[j].kind {
					return nil
				}
				current[j] = stack[len(stack)-1]
				if op == 0x21 {
					stack = stack[:len(stack)-1]
				}
				continue
			}
			v = current[j]
		case 0x6d, 0x6e, 0x6f, 0x70, 0x7f, 0x80, 0x81, 0x82:
			k := integer
			if op >= 0x7f {
				k = wide
				op -= 0x7f - 0x6d
			}
			if len(stack) < 2 || stack[len(stack)-1].kind != k || stack[len(stack)-2].kind != k {
				return nil
			}
			den := stack[len(stack)-1]
			if den.slot < base {
				return nil
			}
			x, divisor := stack[len(stack)-2], l.code[den.slot-base]
			stack = stack[:len(stack)-2]
			name := constantDivision(k, divisor.bits, op == 0x6e || op == 0x70, op >= 0x6f)
			if divisor.op != "literal" || name == "" {
				return nil
			}
			v = emit(instruction{op: name, x: x, bits: divisor.bits, dst: value{kind: k}, wrap: true})
		case 0x1b: // select
			if len(stack) < 3 {
				return nil
			}
			n := len(stack) - 3
			x, y, cond := stack[n], stack[n+1], stack[n+2]
			if x.kind != y.kind || x.kind == real || cond.kind != integer {
				return nil
			}
			stack = stack[:n]
			v = emit(instruction{op: "select", x: x, y: y, target: cond.slot, dst: value{kind: x.kind}})
		case 0x28, 0x29, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35,
			0x36, 0x37, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e:
			spec := memoryTable[op-0x28]
			var data value
			if op >= 0x36 {
				if len(stack) < 2 || stack[len(stack)-1].kind != spec.kind {
					return nil
				}
				data = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
			if len(stack) == 0 || stack[len(stack)-1].kind != integer || len(accesses) >= maxAccesses {
				return nil
			}
			access, n := memoryArg(body, spec)
			if n == 0 {
				return nil
			}
			body = body[n:]
			offset := access.offset
			addr := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if batch != nil {
				if !batch.called || batch.output != 0 || data.kind != invalid {
					return nil
				}
				v = emit(instruction{op: "invoke", dst: value{kind: spec.kind}})
				access.addr = addr.slot
				batch.output, batch.load = v.slot, access
			} else {
				accesses = append(accesses, arraySite{index: len(l.code), width: spec.width})
				if data.kind != invalid {
					emit(instruction{op: spec.op, x: addr, y: data, bits: offset})
					continue
				}
				v = emit(instruction{op: spec.op, x: addr, bits: offset, dst: value{kind: spec.kind}})
			}
		case 0x41, 0x42, 0x44:
			k := integer
			if op == 0x42 {
				k = wide
			}
			var bits uint64
			if op == 0x44 {
				if len(body) < 8 {
					return nil
				}
				k = real
				bits = binary.LittleEndian.Uint64(body)
				body = body[8:]
			} else {
				x, n := signedConstant(body, k)
				if n == 0 {
					return nil
				}
				bits = x
				body = body[n:]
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
				y, x = x, stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if x.kind != spec.input {
					return nil
				}
			}
			v = emit(instruction{op: spec.op, dst: value{kind: spec.output}, x: x, y: y, wrap: spec.input != real})
		}
		if len(stack) >= len(values) {
			return nil
		}
		stack = append(stack, v)
	}
	if len(l.indices) == 0 || len(stack) != 1 || stack[0].kind != integer {
		return nil
	}
	if batch != nil {
		if !batch.called {
			return nil
		}
		if batch.output == 0 {
			batch.output = emit(instruction{op: "invoke", dst: value{kind: integer}}).slot
		}
	}
	var stream *arrayStream
	if len(accesses) != 0 {
		stream = l.planArrays(accesses, stack[0], (*[maxLoopLocals]value)(current[:]))
		if stream == nil {
			return nil
		}
	}
	// 回边是并行赋值。先保存引用入口槽的旧值，再一次性写回每个被修改的局部变量。
	// Snapshot aliases before parallel assignment of new locals at the loop latch.
	snapshot := func(v value) value {
		if v.slot >= base {
			return v
		}
		return emit(instruction{op: "move", dst: value{kind: v.kind}, x: v})
	}
	cond := snapshot(stack[0])
	var abi LoopABI
	var sig struct {
		indices                        [maxBatchLocals]uint32
		types, params, inputs, outputs [maxBatchLocals]byte
		results                        [maxBatchLocals + 1]byte
	}
	abi.Params, abi.Results = sig.params[:0], sig.results[:1]
	abi.Results[0] = 0x7f
	abi.Inputs, abi.Outputs = sig.inputs[:0], sig.outputs[:0]
	for j, typ := range l.types {
		if incoming[j] {
			abi.Inputs = append(abi.Inputs, byte(j))
			abi.Params = append(abi.Params, typ)
		}
		if current[j].slot != j {
			abi.Outputs = append(abi.Outputs, byte(j))
			abi.Results = append(abi.Results, typ)
			current[j] = snapshot(current[j])
		}
	}
	for j := range l.indices {
		if current[j].slot != j {
			l.code = append(l.code, instruction{op: "move", dst: value{j, current[j].kind}, x: current[j]})
		}
	}
	l.code = append(l.code, instruction{op: "zero", x: cond, target: len(l.code) + 2}, instruction{op: "jump", target: 0})
	return &WasmLoop{
		indices: append(sig.indices[:0], l.indices...),
		types:   append(sig.types[:0], l.types...),
		abi:     abi,
		slots:   l.slots,
		stream:  stream,
		code:    slices.Clone(l.code),
	}
}

// Compile 只在真实回边达到阈值后调用。同一实例的后续调用复用只读执行页。
// Compile only after the back-edge counter fires. Reuse RX pages within this one instance.
func (l *WasmLoop) Compile() error {
	if l.entry != 0 {
		return nil
	}
	n := l.slots
	if r := l.stream; r != nil {
		// 单块同时受副本容量和原有取消预算限制。The block respects both copy and polling limits.
		r.block = min(r.span/r.stride, uint32(65536/len(l.code))) * r.stride
		// 块长度、固定容量的副本和一个私有的浮点重试槽。
		// Length, bounded copy, and one private slot for floating-point retries.
		n += 2 + maxArrayBytes/8
	}
	l.frame = make([]uint64, n)
	l.native = l.registerLoop()
	if l.native == nil {
		if l.stream != nil {
			return errors.New("unsupported array loop")
		}
		l.native = generate(l.code, l.frame)
	}
	return l.publish()
}

func (l *wasmExecutable) publish() error {
	addr, release, err := mapCode(l.native.code)
	if err != nil {
		return err
	}
	l.entry, l.release = addr, release
	return nil
}

func (l *WasmLoop) input(j int, v uint64) {
	if l.types[j] == 0x7f {
		v = uint64(int64(int32(v)))
	}
	l.frame[j] = v
}

func (l *WasmLoop) output(j int) uint64 {
	v := l.frame[j]
	if l.types[j] == 0x7f {
		v = uint64(uint32(v))
	}
	return v
}

func (l *WasmLoop) run(ctx context.Context, read func(uint32, uint32) ([]byte, bool), stable bool) (bool, error) {
	if l.stream != nil {
		return l.runArrays(ctx, read, stable)
	}
	return l.execute(ctx, nil, nil)
}

// Run 只回写已完成的迭代。回调按块读取，不假设不同调用的内存视图可以共存。
// Commit completed iterations only. The generic reader need not provide stable views across blocks.
func (l *WasmLoop) Run(ctx context.Context, values []uint64, read func(uint32, uint32) ([]byte, bool)) (bool, error) {
	if l.entry == 0 || len(values) != len(l.indices) {
		return false, errors.New("invalid Wasm loop invocation")
	}
	for j, v := range values {
		l.input(j, v)
	}
	done, err := l.run(ctx, read, false)
	if err == nil {
		for j := range values {
			values[j] = l.output(j)
		}
	}
	return done, err
}

// Invoke 在 VM 暂停执行时直接读写调用栈。read 是该单线程实例的稳定内存视图。
// 编译失败时仍将输入值交还解释器，不执行任何迭代。
// Transfer live slots directly to and from the VM stack. The suspended single-threaded
// guest provides stable views. A failed compilation hands control back without running a trip.
func (l *WasmLoop) Invoke(ctx context.Context, stack []uint64, read func(uint32, uint32) ([]byte, bool)) (bool, error) {
	abi := &l.abi
	if len(stack) < max(len(abi.Params), len(abi.Results)) || len(l.frame) < len(l.types) {
		return false, errors.New("invalid Wasm loop stack")
	}
	for p, j := range abi.Inputs {
		l.input(int(j), stack[p])
	}
	done := false
	if l.entry != 0 {
		var err error
		if done, err = l.run(ctx, read, true); err != nil {
			return false, err
		}
	}
	for p, j := range abi.Outputs {
		stack[p+1] = l.output(int(j))
	}
	stack[0] = 0
	if !done {
		stack[0] = 1
	}
	return done, nil
}

// 只接受编译器生成的轮询和数组事件。恢复地址必须来自本次编译的入口表。
// Only the compiler's poll and array events can select a resume point.
func (l *wasmExecutable) execute(ctx context.Context, read func(uint32, uint32) ([]byte, bool), pending *writeQueue) (bool, error) {
	return l.executeFrom(ctx, read, pending, nil, nil)
}

func (l *wasmExecutable) executeFrom(ctx context.Context, read func(uint32, uint32) ([]byte, bool), pending *writeQueue, resume *event, prefix *loopPrefix) (bool, error) {
	entry := l.entry
	if resume != nil {
		entry += uintptr(resume.resume)
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		id := enterCode(entry, &l.frame[0])
		if id == 0 {
			return true, nil
		}
		if id > uint32(len(l.native.events)) {
			return false, errors.New("invalid Wasm loop event")
		}
		e := &l.native.events[id-1]
		if e.array != nil {
			if done, err := e.array.transfer(ctx, l.frame, read, pending); !done || err != nil {
				return false, err
			}
		} else if e.tail != nil {
			if !pending.transfer(e.tail, l.frame, read) {
				return false, nil
			}
		} else if e.op != "poll" {
			return false, errors.New("invalid Wasm event type")
		} else if e.repeat != nil {
			e.repeat.advance(l.frame)
		} else if prefix != nil {
			prefix.sample(l.frame)
		}
		entry = l.entry + uintptr(e.resume)
	}
}

func (l *wasmExecutable) Close() error {
	if l.release == nil {
		return nil
	}
	release := l.release
	l.entry, l.release = 0, nil
	return release()
}
