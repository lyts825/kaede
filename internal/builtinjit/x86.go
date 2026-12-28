package builtinjit

import (
	"encoding/binary"
	"math"
)

// 机器码仅以 RDI 为基址访问槽，用 R8D 计量循环工作量。跳转目标只由编译器生成。
// Use RDI for slots and R8D for loop budgets. All targets are compiler-owned instruction boundaries.
type event struct {
	array     *WasmLoop
	repeat    *floatRepeat
	tail      *scalarAccess
	resume    int
	at        position
	op        string
	x         value
	text      string
	unsigned  bool
	pair      bool   // Two consecutive allocations of the same element count.
	stream    bool   // Output inside a loop may repeat without a flush.
	nextPrint bool   // Fall through to the very next output event.
	dst       uint16 // Private heap descriptors are below maxSlots.
	previous  uint16
}

type image struct {
	code   []byte
	events []event
}

func (a *image) emit(b ...byte) { a.code = append(a.code, b...) }

// Keep the four-byte growth path out of the many x86 encoding sites.
//
//go:noinline
func (a *image) imm(n int)     { a.code = binary.LittleEndian.AppendUint32(a.code, uint32(n)) }
func (a *image) load(v value)  { a.emit(0x48, 0x8b, 0x87); a.imm(v.slot * 8) } // mov rax,[rdi+disp32]
func (a *image) store(v value) { a.emit(0x48, 0x89, 0x87); a.imm(v.slot * 8) }
func (a *image) entry()        { a.emit(0xf3, 0x0f, 0x1e, 0xfa) } // endbr64

// 返回事件序号而非地址。只有 Go 端的表能指定下一个入口。0 表示执行完毕。
// Return an event index, never an address. Only the Go table selects resume points. Zero means done.
//
//go:noinline
func (a *image) signal(e event) {
	id := len(a.events) + 1
	a.emit(0xb8, byte(id), byte(id>>8), byte(id>>16), byte(id>>24), 0xc3) // mov eax,id; ret
	e.resume = len(a.code)
	a.events = append(a.events, e)
	if e.op != "trap" {
		a.entry()
	}
}

func (a *image) guard(ok byte, at position, reason string) {
	branch := a.skip(ok)
	a.signal(event{op: "trap", at: at, text: reason})
	a.bind(branch)
}

func (a *image) skip(op byte) int {
	a.emit(op, 0)
	return len(a.code) - 1
}

func (a *image) bind(index int) {
	n := len(a.code) - index - 1
	if n > 127 {
		panic("builtinjit: short branch out of range")
	}
	a.code[index] = byte(n)
}

// 为可能超过短跳转范围的分支预留 32 位相对位移。
// Reserve a 32-bit displacement when the target can exceed a short branch.
func (a *image) skipNear(op ...byte) int {
	a.emit(op...)
	j := len(a.code)
	a.imm(0)
	return j
}

func (a *image) bindNear(j int) {
	binary.LittleEndian.PutUint32(a.code[j:], uint32(len(a.code)-j-4))
}

func generate(code []instruction, slots []uint64) *image {
	return generateNative(code, slots, nil, packedWidth())
}

func generateLoops(code []instruction, slots []uint64, fn *WasmFunction) *image {
	return generateNative(code, slots, fn, 0)
}

// Keep short scripts' code and events in the same object as the image.
// The estimates cover a simple output, an expression or a small loop.
// Both slices may grow, including for traps discovered during emission.
func newImage(hint, events int, script bool) *image {
	if script && hint <= 80 && events > 0 && events <= 2 {
		buf := new(struct {
			image
			text [80]byte
			list [2]event
		})
		buf.code, buf.events = buf.text[:0], buf.list[:0]
		return &buf.image
	}
	if script && hint <= 176 && events > 0 && events <= 3 {
		buf := new(struct {
			image
			text [176]byte
			list [3]event
		})
		buf.code, buf.events = buf.text[:0], buf.list[:0]
		return &buf.image
	}
	if script && hint <= 424 && events >= 4 && events <= 7 {
		buf := new(struct {
			image
			text [424]byte
			list [7]event
		})
		buf.code, buf.events = buf.text[:0], buf.list[:0]
		return &buf.image
	}
	a := &image{code: make([]byte, 0, min(hint, 4096))}
	if events > 1 {
		a.events = make([]event, 0, events)
	}
	return a
}

func generateNative(code []instruction, slots []uint64, fn *WasmFunction, heapWidth int) *image {
	// A script has at most maxOps instructions and Wasm kernels are
	// smaller. Counts and code offsets fit the 32-bit branch format.
	n := len(code) + 1
	need := n*2 + len(slots)
	var small [96]int32
	work := small[:]
	if need > len(work) {
		work = make([]int32, need)
	}
	offsets, targets, uses := work[:n:n], work[n:2*n:2*n], work[2*n:need:need]
	type fixup struct{ disp, target int }
	var local [4]fixup
	branches := local[:0]
	events, guards, streams := 0, 0, 0
	for pc := range code {
		i := &code[pc]
		if i.x.kind != invalid {
			uses[i.x.slot]++
		}
		if i.y.kind != invalid {
			uses[i.y.slot]++
		}
		switch i.op {
		case "jump", "zero", "nonzero":
			targets[i.target]++
			if i.loopGuard {
				guards++
			}
		case "readIndex", "writeIndex":
			if i.heapProven && i.bits == 0 && i.fixedIndex == 0 {
				streams++
			}
		case "alloc", "tryAlloc", "resize", "dispose", "print", "echo", "endl":
			events++
		case "literal":
			// 字面量只初始化一次，包括将被合并进寄存器循环的指令。
			// Initialize constants once, including those inside fused loops.
			slots[i.dst.slot] = i.bits
		}
	}
	// A stream keeps its scalar tail. Budget for the vector prefix in
	// the first allocation without enlarging ordinary numeric scripts.
	hint := 16 + len(code)*8
	if fn == nil {
		hint = 8 + len(code)*16 // entry and final return, plus script instructions
		if heapWidth != 0 {
			hint += min(guards, streams) * 96
		}
	}
	if events != 0 && len(code) >= 6 {
		// Include a small allowance for arithmetic traps and loop polls.
		events += min(12, len(code)/5)
	}
	a := newImage(hint, events, fn == nil)
	a.entry()
	streamEnd := 0
	for index := 0; index < len(code); index++ {
		i := &code[index]
		offsets[index] = int32(len(a.code))
		// 只被下一条分支使用、且外部不能跳入分支的比较可直接消费条件码。
		// Consume flags directly when the next branch is the comparison's sole user
		// and no other edge can enter between them.
		var cc byte
		if i.dst.kind == boolean && index+1 < len(code) && uses[i.dst.slot] == 1 && targets[index+1] == 0 {
			next := &code[index+1]
			if next.x == i.dst && (next.op == "zero" || next.op == "nonzero") && integerCC[i.op] != 0 {
				cc = a.regCompare(*i, slotAt(i.x.slot), slotAt(i.y.slot))
				if cc != 0 {
					index++
					i = next
				}
			}
		}
		switch i.op {
		case "jump", "zero", "nonzero":
			if i.op == "jump" {
				if i.target <= index {
					// 回边按循环体长度扣减预算，让长循环定期返回并检查取消信号。
					// Charge back edges by body length so long loops periodically poll cancellation.
					a.emit(0x41, 0x81, 0xe8) // sub r8d,cost
					a.imm(index - i.target + 1)
					ok := a.skip(0x77) // ja
					a.signal(event{op: "poll"})
					a.bind(ok)
				}
				a.emit(0xe9)
			} else if cc != 0 {
				if i.op == "zero" {
					cc ^= 1
				}
				a.emit(0x0f, cc-0x10)
			} else {
				a.regTest(i.x.kind, slotAt(i.x.slot))
				if i.op == "zero" {
					a.emit(0x0f, 0x84)
				} else {
					a.emit(0x0f, 0x85)
				}
			}
			branches = append(branches, fixup{len(a.code), i.target})
			a.imm(0)
			if i.loopGuard && index > 0 {
				// A stream requires a fresh, single-use comparison. No edge
				// may skip it or observe a stale boolean in the scalar tail.
				width := heapWidth
				if cc == 0 {
					width = 0
				}
				if a.scriptLoop(code, targets, index, slots, int(offsets[index-1]), width) {
					index = i.target - 1
				} else {
					streamEnd = max(streamEnd, i.target)
				}
			}
		case "invoke":
			a.signal(event{op: "invoke"})
		case "tail":
			a.signal(event{op: "tail", tail: &fn.tail[i.target]})
		case "array":
			a.signal(event{op: "array", array: fn.arrays[i.target]})
		case "loop":
			if !fn.loops[i.target].emit(a, slots) {
				return nil
			}
		case "literal":
		case "readIndex", "writeIndex":
			a.indexed(*i)
		case "alloc", "tryAlloc", "resize", "dispose":
			pair := i.op == "alloc" && index+1 < len(code) && code[index+1].op == "alloc" && code[index+1].x == i.x
			a.signal(event{op: i.op, at: i.at, x: i.x, dst: uint16(i.dst.slot), previous: uint16(i.y.slot), pair: pair})
		case "print", "echo", "endl":
			// Adjacent outputs have no intervening native work. Keep both
			// entry points because a branch may target the second one.
			next := index+1 < len(code) && (code[index+1].op == "print" || code[index+1].op == "endl")
			a.signal(event{op: i.op, x: i.x, text: i.text, at: i.at, unsigned: i.wrap, stream: index < streamEnd, nextPrint: next})
		case "missing":
			a.signal(event{op: "trap", at: i.at, text: "function did not return a value"})
		default:
			if fn != nil {
				// Wasm 局部槽的高 32 位未指定。按声明位宽读取，避免错误扩展。
				// Read Wasm slots at their declared width. High bits of an i32 are unspecified.
				if i.op == "select" {
					a.regSelect(i.dst.kind, 0, slotAt(i.x.slot), slotAt(i.y.slot), slotAt(i.target))
				} else if !a.regCompute(*i, 0, slotAt(i.x.slot), slotAt(i.y.slot), false, slots) {
					return nil
				}
				a.regStore(i.dst.kind, 0, slotAt(i.dst.slot))
			} else if streams != 0 && i.op == "move" &&
				(i.x.kind == i.dst.kind || i.x.kind == integer && i.dst.kind == wide) {
				// Script slots are canonical. Use the short frame displacement
				// for copies around an arena loop, including signed widening.
				a.regMove(wide, 0, slotAt(i.x.slot))
				a.regStore(wide, 0, slotAt(i.dst.slot))
			} else if streams != 0 && a.heapBinary(i, slotAt(i.x.slot), slotAt(i.y.slot), false, slots) {
				a.regStore(wide, 0, slotAt(i.dst.slot))
			} else {
				a.compute(*i)
				a.store(i.dst)
			}
		}
	}
	offsets[len(code)] = int32(len(a.code))
	a.emit(0x31, 0xc0, 0xc3) // xor eax,eax; ret
	for _, j := range branches {
		rel := int(offsets[j.target]) - (j.disp + 4)
		binary.LittleEndian.PutUint32(a.code[j.disp:], uint32(rel))
	}
	return a
}

// 整数槽以符号扩展后的 64 位形式存储。int 的运算和溢出检查仍用 32 位指令。
// Integer slots are sign-extended to 64 bits. int arithmetic and overflow checks stay 32-bit.
func (a *image) compute(i instruction) {
	switch i.op {
	case "move":
		a.load(i.x)
		switch {
		case i.x.kind == i.dst.kind:
		case i.dst.kind == real:
			a.emit(0xf2, 0x48, 0x0f, 0x2a, 0xc0) // cvtsi2sd xmm0,rax
			a.floatBits()
		case i.dst.kind == boolean:
			if i.x.kind == real {
				a.emit(0x48, 0x01, 0xc0)
			} // discard sign, including negative zero
			a.emit(0x48, 0x85, 0xc0) // test rax,rax
			a.set(0x95)
		case i.dst.kind == integer:
			a.emit(0x48, 0x63, 0xc0) // movsxd rax,eax
		}
		return
	}
	if i.x.kind == real {
		a.floating(i)
		return
	}
	a.load(i.x)
	if i.y.kind != invalid {
		a.emit(0x48, 0x8b, 0x8f) // mov rcx,[rdi+disp32]
		a.imm(i.y.slot * 8)
	}
	if cc, ok := integerCC[i.op]; ok {
		a.emit(0x48, 0x39, 0xc8) // cmp rax,rcx
		a.set(cc)
		return
	}
	switch i.op {
	case "+", "-", "*":
		a.width(i.x.kind)
		switch i.op {
		case "+":
			a.emit(0x01, 0xc8)
		case "-":
			a.emit(0x29, 0xc8)
		case "*":
			a.emit(0x0f, 0xaf, 0xc1)
		}
		// Wasm 的整数按位宽回绕，C++ 脚本仍需检查有符号溢出。
		// Wasm wraps at the operand width. Keep overflow guards for C++ scripts.
		if !i.wrap {
			a.guard(0x71, i.at, "signed integer overflow") // jno
		}
	case "shlChecked", "shr_sChecked", "shr_uChecked":
		// The script must reject negative and out-of-range shift counts
		// before the processor can mask them, including wide counts.
		width := byte(32)
		if i.x.kind == wide {
			width = 64
		}
		a.emit(0x48, 0x83, 0xf9, width)
		a.guard(0x72, i.at, "integer shift count is out of range")
		a.width(i.x.kind)
		a.emit(0xd3, shiftCode[i.op[:len(i.op)-len("Checked")]])
	case "shl", "shr_s", "shr_u", "rotl", "rotr":
		// x86 和 Wasm 都按操作数宽度对移位量取模。
		// x86 masks the count to the operand width as Wasm requires.
		a.width(i.x.kind)
		a.emit(0xd3, shiftCode[i.op])
	case "eqz":
		a.emit(0x48, 0x85, 0xc0)
		a.set(0x94)
	case "clz", "ctz", "popcnt", "extend8_s", "extend16_s", "extend32_s":
		a.bitOp(i, 0, 0)
	case "extend_u":
		a.emit(0x89, 0xc0) // mov eax,eax
	case "divConst", "remConst", "udivConst", "uremConst":
		a.divideConstant(i, 0, 0)
	case "/", "%":
		a.divide(i)
	case "/u", "%u":
		a.width(i.x.kind)
		a.emit(0x85, 0xc9) // test (r)cx,(r)cx
		a.guard(0x75, i.at, "integer division by zero")
		a.emit(0x31, 0xd2) // xor edx,edx
		a.width(i.x.kind)
		a.emit(0xf7, 0xf1) // div (r)cx
		if i.op == "%u" {
			a.emit(0x48, 0x89, 0xd0)
		}
	case "abs", "neg":
		var done int
		if i.op == "abs" {
			a.emit(0x48, 0x85, 0xc0)
			done = a.skip(0x79)
		} // jns
		a.width(i.x.kind)
		a.emit(0xf7, 0xd8)
		if !i.wrap {
			a.guard(0x71, i.at, "signed integer overflow")
		}
		if i.op == "abs" {
			a.bind(done)
		}
	case "!":
		a.emit(0x83, 0xf0, 0x01)
	case "~":
		a.emit(0x48, 0xf7, 0xd0)
	case "&":
		a.emit(0x48, 0x21, 0xc8)
	case "|":
		a.emit(0x48, 0x09, 0xc8)
	case "^":
		a.emit(0x48, 0x31, 0xc8)
	default:
		panic("builtinjit: invalid integer operation")
	}
	if i.dst.kind == integer {
		a.emit(0x48, 0x63, 0xc0)
	}
}

func (a *image) width(k kind) {
	if k == wide {
		a.emit(0x48)
	}
}
func (a *image) set(cc byte) { a.emit(0x0f, cc, 0xc0, 0x0f, 0xb6, 0xc0) } // setcc al; movzx eax,al

var integerCC = map[string]byte{
	"==": 0x94, "!=": 0x95, "<": 0x9c, "<=": 0x9e, ">": 0x9f, ">=": 0x9d,
	"<u": 0x92, "<=u": 0x96, ">u": 0x97, ">=u": 0x93,
}
var shiftCode = map[string]byte{"shl": 0xe0, "shr_s": 0xf8, "shr_u": 0xe8, "rotl": 0xc0, "rotr": 0xc8}

// idiv 的两个硬件异常必须在执行前排除。余数也遵守相同的溢出规则。
// Exclude both hardware division faults before idiv, including the remainder case.
func (a *image) divide(i instruction) {
	a.emit(0x48, 0x85, 0xc9) // test rcx,rcx
	a.guard(0x75, i.at, "integer division by zero")
	a.emit(0x48, 0x83, 0xf9, 0xff) // cmp rcx,-1
	ok := a.skip(0x75)
	minInt := int64(math.MinInt32)
	if i.x.kind == wide {
		minInt = math.MinInt64
	}
	a.emit(0x48, 0xba)
	a.code = binary.LittleEndian.AppendUint64(a.code, uint64(minInt))
	a.emit(0x48, 0x39, 0xd0) // cmp rax,rdx
	a.guard(0x75, i.at, "signed integer division overflow")
	a.bind(ok)
	a.emit(0x48, 0x99, 0x48, 0xf7, 0xf9) // cqo; idiv rcx
	if i.op == "%" {
		a.emit(0x48, 0x89, 0xd0)
	}
}

func (a *image) floatBits() { a.emit(0x66, 0x48, 0x0f, 0x7e, 0xc0) } // movq rax,xmm0

// SSE2 的有序比较在 NaN 上返回假，!= 使用无序比较。交换操作数实现 > 和 >=。
// Ordered SSE2 comparisons reject NaN, while != includes unordered pairs. Swap operands for > and >=.
func (a *image) floating(i instruction) {
	if i.op == "neg" || i.op == "abs" {
		a.load(i.x)
		if i.op == "neg" {
			a.emit(0x48, 0x0f, 0xba, 0xf8, 63)
		} else {
			a.emit(0x48, 0x0f, 0xba, 0xf0, 63)
		}
		return
	}
	x, y := i.x, i.y
	if i.op == ">" || i.op == ">=" {
		x, y = y, x
	}
	a.emit(0xf2, 0x0f, 0x10, 0x87) // movsd xmm0,[rdi+disp32]
	a.imm(x.slot * 8)
	if i.op == "sqrt" {
		a.emit(0xf2, 0x0f, 0x51, 0xc0)
		a.floatBits()
		return
	}
	a.emit(0xf2, 0x0f, 0x10, 0x8f)
	a.imm(y.slot * 8)
	switch i.op {
	case "+":
		a.emit(0xf2, 0x0f, 0x58, 0xc1)
	case "-":
		a.emit(0xf2, 0x0f, 0x5c, 0xc1)
	case "*":
		a.emit(0xf2, 0x0f, 0x59, 0xc1)
	case "/":
		a.emit(0xf2, 0x0f, 0x5e, 0xc1)
	default:
		pred, ok := floatCC[i.op]
		if !ok {
			panic("builtinjit: invalid float operation")
		}
		a.emit(0xf2, 0x0f, 0xc2, 0xc1, pred)
		a.floatBits()
		a.emit(0x83, 0xe0, 1) // and eax,1
		return
	}
	a.floatBits()
}

var floatCC = map[string]byte{"==": 0, "!=": 4, "<": 1, ">": 1, "<=": 2, ">=": 2}
