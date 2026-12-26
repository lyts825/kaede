package builtinjit

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"slices"
)

// 只接受单条回边上的纯数值指令。每个循环有独立的局部槽和机器码，
// 不持有 Wasm 线性内存、模块指针或任何宿主能力。
// Accept only scalar instructions on a single back edge. Every loop owns its
// slots and code, with no reference to guest memory, modules or host capabilities.
const maxLoopLocals = 8

type WasmLoop struct {
	indices []uint32
	types   []byte
	code    []instruction
	slots   int
	frame   []uint64
	native  *image
	entry   uintptr
	release func() error
}

func (l *WasmLoop) Indices() []uint32 { return l.indices }
func (l *WasmLoop) Types() []byte     { return l.types }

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
	case b >= 0x6a && b <= 0x78 || b >= 0x7c && b <= 0x8a:
		k := integer
		if b >= 0x7c {
			b -= 0x7c - 0x6a
			k = wide
		}
		// 除法和取余可能陷阱退出，留给 VM 处理。
		// Keep trapping division and remainder in the VM.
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

// PlanWasmLoop 接收已校验的 loop 与末尾 br_if 0 之间的指令。
// 局部变量按当前值重命名，保留 local.tee 和较早压栈值的语义。此阶段不分配可执行页。
// PlanWasmLoop lowers the validated span between loop and its final br_if 0.
// Rename local values so earlier stack entries survive local.tee. No executable allocation yet.
func PlanWasmLoop(body, locals []byte) *WasmLoop {
	if len(body) == 0 || len(body) > 1024 {
		return nil
	}
	l := &WasmLoop{slots: maxLoopLocals}
	var current [maxLoopLocals]value
	var stack []value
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
				if j == maxLoopLocals || k == invalid {
					return nil
				}
				l.indices = append(l.indices, uint32(idx))
				l.types = append(l.types, locals[idx])
				current[j] = value{j, k}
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
		if len(stack) >= 64 {
			return nil
		}
		stack = append(stack, v)
	}
	if len(l.indices) == 0 || len(stack) != 1 || stack[0].kind != integer {
		return nil
	}
	// 回边是并行赋值。先保存引用入口槽的旧值，再一次性写回每个被修改的局部变量。
	// Snapshot aliases before parallel assignment of new locals at the loop latch.
	snapshot := func(v value) value {
		if v.slot >= maxLoopLocals {
			return v
		}
		return emit(instruction{op: "move", dst: value{kind: v.kind}, x: v})
	}
	cond := snapshot(stack[0])
	for j := range l.indices {
		if current[j].slot != j {
			current[j] = snapshot(current[j])
		}
	}
	for j := range l.indices {
		if current[j].slot != j {
			l.code = append(l.code, instruction{op: "move", dst: value{j, current[j].kind}, x: current[j]})
		}
	}
	l.code = append(l.code, instruction{op: "zero", x: cond, target: len(l.code) + 2}, instruction{op: "jump", target: 0})
	return l
}

// Compile 只在真实回边达到阈值后调用。同一实例的后续调用复用只读执行页。
// Compile only after the back-edge counter fires. Reuse RX pages within this one instance.
func (l *WasmLoop) Compile() error {
	if l.entry != 0 {
		return nil
	}
	l.frame = make([]uint64, l.slots)
	l.native = generate(l.code, l.frame)
	addr, release, err := mapCode(l.native.code)
	if err != nil {
		return err
	}
	l.entry, l.release = addr, release
	return nil
}

// Run 使用独立帧，成功后才把局部变量交还 VM。i32 进出时分别做符号扩展和截断。
// Run in a private frame. Commit locals only on success. Sign-extend i32 on input and truncate on output.
func (l *WasmLoop) Run(ctx context.Context, values []uint64) error {
	if l.entry == 0 || len(values) != len(l.indices) {
		return errors.New("invalid Wasm loop invocation")
	}
	for j, v := range values {
		if l.types[j] == 0x7f {
			v = uint64(int64(int32(v)))
		}
		l.frame[j] = v
	}
	if err := l.native.execute(ctx, l.entry, l.frame, io.Discard); err != nil {
		return err
	}
	for j := range values {
		v := l.frame[j]
		if l.types[j] == 0x7f {
			v = uint64(uint32(v))
		}
		values[j] = v
	}
	return nil
}

func (l *WasmLoop) Close() error {
	if l.release == nil {
		return nil
	}
	release := l.release
	l.entry, l.release = 0, nil
	return release()
}
