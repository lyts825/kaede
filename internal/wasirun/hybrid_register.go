package wasirun

import "encoding/binary"

// 将短小的 i32 辅助函数转换为寄存器指令，省去大部分局部读写和操作数栈操作。
// 同一实例一次只执行一个调用。不能向外部传递寄存器或内存视图。
// Lower small i32 helpers into register operations. No mutable state is shared
// between instances. No register or memory view escapes a call.
type registerFunc struct {
	code           []regOp
	regs           [256]uint32
	params, locals int
	global         bool
}

type regOp struct {
	op, x, y, d byte
	imm         uint32
}

func registerCandidate(body section, sig funcSignature) *registerFunc {
	if len(body) < 36 || len(body) > 640 || len(sig.params) > 6 || len(sig.results) > 1 || len(sig.results) != 0 && sig.results[0] != 0x7f {
		return nil
	}
	for _, t := range sig.params {
		if t != 0x7f {
			return nil
		}
	}
	n, e := body.number()
	if e != nil || n > 16 {
		return nil
	}
	locals := len(sig.params)
	for range n {
		count, e := body.number()
		if e != nil || len(body) == 0 || body[0] != 0x7f || count > uint32(16-locals) {
			return nil
		}
		locals += int(count)
		body = body[1:]
	}
	type label struct {
		first int
		loop  bool
		head  uint32
	}
	var labels [24]label
	var stack [32]byte
	depth, sp, slots := 0, 0, locals+1
	// 只为选中的函数保留寄存器和指令。Rejected candidates need no heap-resident state.
	var code [128]regOp
	f := registerFunc{locals: locals, params: len(sig.params), code: code[:0]}
	active, exit, memory := true, false, false
	for len(body) != 0 {
		before := body
		op := before[0]
		if _, err := body.instruction(); err != nil {
			return nil
		}
		data := before[1 : len(before)-len(body)]
		if op >= 2 && op <= 4 {
			if depth == len(labels) {
				return nil
			}
			if active && (op == 4 || sp != 0 || len(data) != 1 || data[0] != 0x40) {
				f.code = append(f.code, regOp{})
				active = false
			}
			labels[depth] = label{first: len(f.code), loop: op == 3}
			depth++
			continue
		}
		if op == 0xb && depth > 0 {
			depth--
			b := labels[depth]
			if active && sp != 0 {
				return nil
			}
			sp = 0
			// 前向分支在合流前用目标字段串接，不单独分配修补列表。
			// Link pending forward branches through the as-yet unused target field.
			for j := b.head; j != 0; {
				i := &f.code[j-1]
				j, i.imm = i.imm, uint32(len(f.code))
			}
			active = active || b.head != 0
			continue
		}
		if op == 0xb && len(body) != 0 {
			return nil
		}
		if !active {
			continue
		}
		if slots >= 255 || sp >= len(stack) {
			return nil
		}
		i := regOp{op: op}
		switch op {
		case 0xb, 0xf:
			if sp != len(sig.results) {
				return nil
			}
			f.code = append(f.code, regOp{op: 0xf, x: stack[0]})
			active, exit = false, true
			continue
		case 0xc, 0xd:
			lvl, err := data.number()
			if err != nil || lvl >= uint32(depth) {
				return nil
			}
			if op == 0xd {
				if sp == 0 {
					return nil
				}
				sp--
				i.x = stack[sp]
				if len(f.code) > 0 && int(i.x) > locals {
					j := len(f.code) - 1
					if c := f.code[j]; c.op >= 0x45 && c.op <= 0x4f && c.d == i.x {
						f.code = f.code[:j]
						i = c
						i.d = 255
					}
				}
			} else {
				active = false
			}
			b := &labels[depth-1-int(lvl)]
			if b.loop {
				i.imm = uint32(b.first)
			} else {
				i.imm, b.head = b.head, uint32(len(f.code)+1)
			}
			f.code = append(f.code, i)
			continue
		case 0x20, 0x21, 0x22, 0x23, 0x24:
			j, err := data.number()
			if op == 0x23 || op == 0x24 {
				if err != nil || j != 0 {
					return nil
				}
				f.global = true
				j = uint32(locals)
				op -= 3
			} else if err != nil || j >= uint32(locals) {
				return nil
			}
			if op != 0x20 {
				if sp == 0 {
					return nil
				}
				sp--
				// 栈上的 local.get 借用寄存器。仍有别名时不能覆盖旧值。
				// A borrowed local on the stack must survive until its last use.
				for _, v := range stack[:sp] {
					if v == byte(j) {
						return nil
					}
				}
				x := stack[sp]
				last := len(f.code) - 1
				if int(x) > locals && last >= 0 && f.code[last].d == x {
					f.code[last].d = byte(j)
				} else {
					f.code = append(f.code, regOp{op: 0x20, x: x, d: byte(j)})
				}
				if op == 0x21 {
					continue
				}
			}
			stack[sp] = byte(j)
			sp++
			continue
		case 0x1a:
			if sp == 0 {
				return nil
			}
			sp--
			continue
		case 0x1b:
			if sp < 3 {
				return nil
			}
			sp -= 3
			i.x, i.y, i.imm = stack[sp], stack[sp+1], uint32(stack[sp+2])
		case 0xfc:
			if len(data) != 3 || data[0] != 10 || data[1] != 0 || data[2] != 0 {
				f.code = append(f.code, regOp{})
				active = false
				continue
			}
			if sp < 3 {
				return nil
			}
			memory = true
			sp -= 3
			i.x, i.y, i.imm = stack[sp], stack[sp+1], uint32(stack[sp+2])
			f.code = append(f.code, i)
			continue
		case 0x41:
			var x uint32
			if len(data) > 5 {
				return nil
			}
			for j, b := range data {
				x |= uint32(b&127) << (7 * j)
			}
			if data[len(data)-1]&64 != 0 {
				x |= 0xffffffff << (7 * len(data))
			}
			f.regs[slots] = x
			stack[sp] = byte(slots)
			sp++
			slots++
			continue
		case 0x28, 0x2c, 0x2d, 0x2e, 0x2f, 0x36, 0x3a, 0x3b:
			_, err := data.number()
			off, e := data.number()
			if err != nil || e != nil || sp == 0 {
				return nil
			}
			i.imm = off
			memory = true
			if op >= 0x36 {
				if sp < 2 {
					return nil
				}
				sp -= 2
				i.x, i.y = stack[sp], stack[sp+1]
				f.code = append(f.code, i)
				continue
			}
			sp--
			i.x = stack[sp]
		case 0x45:
			if sp == 0 {
				return nil
			}
			sp--
			i.x = stack[sp]
		case 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f, 0x6a, 0x6b, 0x6c, 0x71, 0x72, 0x73, 0x74, 0x75, 0x76:
			if sp < 2 {
				return nil
			}
			sp -= 2
			i.x, i.y = stack[sp], stack[sp+1]
		default:
			f.code = append(f.code, regOp{})
			active = false
			continue
		}
		i.d = byte(slots)
		stack[sp] = i.d
		sp++
		slots++
		f.code = append(f.code, i)
	}
	if !memory || !exit || depth != 0 || len(f.code) < 7 {
		return nil
	}
	return &registerFunc{
		code: append([]regOp(nil), f.code...),
		regs: f.regs, locals: locals, params: f.params, global: f.global,
	}
}

type pendingStore struct {
	off, end int
	v        uint32
	bulk     bool
}

// 只有正常返回并恢复了全局槽 0，才能按顺序提交暂存的写操作。
// 后续标量读取若与待写区重叠，就交回原函数。memory.copy 在提交时按原顺序读取。
// 每次最多解释 1024 条指令，即使客体存在无限回跳也能及时交回 VM。
// Commit in order only after a normal return with global 0 restored. Reject a
// scalar read after an overlapping pending write. A deferred copy reads its source
// at commit time, in order. Bound every trial, including cyclic control flow.
func (f *registerFunc) run(stack []uint64, mem []byte) (uint32, bool) {
	r := &f.regs
	for j := range f.params {
		r[j] = uint32(stack[j])
	}
	clear(r[f.params:f.locals])
	if f.global {
		r[f.locals] = uint32(stack[f.params])
	}
	var writes [8]pendingStore
	n := 0
	pc := uint32(0)
	for range 1024 {
		if pc >= uint32(len(f.code)) {
			return 0, false
		}
		i := f.code[pc]
		pc++
		x, y := r[i.x], r[i.y]
		var v uint32
		switch i.op {
		case 0x0c:
			pc = i.imm
			continue
		case 0x0d:
			if x != 0 {
				pc = i.imm
			}
			continue
		case 0x0f:
			if f.global && r[f.locals] != uint32(stack[f.params]) {
				return 0, false
			}
			for _, w := range writes[:n] {
				if w.bulk {
					copy(mem[w.off:w.end], mem[w.v:])
					continue
				}
				switch w.end - w.off {
				case 1:
					mem[w.off] = byte(w.v)
				case 2:
					binary.LittleEndian.PutUint16(mem[w.off:], uint16(w.v))
				case 4:
					binary.LittleEndian.PutUint32(mem[w.off:], w.v)
				}
			}
			return x, true
		case 0x1b:
			v = x
			if r[i.imm] == 0 {
				v = y
			}
		case 0x20:
			v = x
		case 0xfc:
			size := r[i.imm]
			if n == len(writes) || size > 4096 || uint64(x)+uint64(size) > uint64(len(mem)) || uint64(y)+uint64(size) > uint64(len(mem)) {
				return 0, false
			}
			writes[n] = pendingStore{int(x), int(x) + int(size), y, true}
			n++
			continue
		case 0x28, 0x2c, 0x2d, 0x2e, 0x2f, 0x36, 0x3a, 0x3b:
			addr := uint64(x) + uint64(i.imm)
			size := 4
			switch i.op {
			case 0x2c, 0x2d, 0x3a:
				size = 1
			case 0x2e, 0x2f, 0x3b:
				size = 2
			}
			if addr+uint64(size) > uint64(len(mem)) {
				return 0, false
			}
			off, end := int(addr), int(addr)+size
			if i.op >= 0x36 {
				if n == len(writes) {
					return 0, false
				}
				writes[n] = pendingStore{off, end, y, false}
				n++
				continue
			}
			for _, w := range writes[:n] {
				if w.off < end && off < w.end {
					return 0, false
				}
			}
			switch i.op {
			case 0x28:
				v = binary.LittleEndian.Uint32(mem[off:])
			case 0x2c:
				v = uint32(int8(mem[off]))
			case 0x2d:
				v = uint32(mem[off])
			case 0x2e:
				v = uint32(int16(binary.LittleEndian.Uint16(mem[off:])))
			case 0x2f:
				v = uint32(binary.LittleEndian.Uint16(mem[off:]))
			}
		case 0x45, 0x46, 0x47, 0x48, 0x49, 0x4a, 0x4b, 0x4c, 0x4d, 0x4e, 0x4f:
			var yes bool
			switch i.op {
			case 0x45:
				yes = x == 0
			case 0x46:
				yes = x == y
			case 0x47:
				yes = x != y
			case 0x48:
				yes = int32(x) < int32(y)
			case 0x49:
				yes = x < y
			case 0x4a:
				yes = int32(x) > int32(y)
			case 0x4b:
				yes = x > y
			case 0x4c:
				yes = int32(x) <= int32(y)
			case 0x4d:
				yes = x <= y
			case 0x4e:
				yes = int32(x) >= int32(y)
			case 0x4f:
				yes = x >= y
			}
			if i.d == 255 {
				if yes {
					pc = i.imm
				}
				continue
			}
			if yes {
				v = 1
			}
		case 0x6a:
			v = x + y
		case 0x6b:
			v = x - y
		case 0x6c:
			v = x * y
		case 0x71:
			v = x & y
		case 0x72:
			v = x | y
		case 0x73:
			v = x ^ y
		case 0x74:
			v = x << (y & 31)
		case 0x75:
			v = uint32(int32(x) >> (y & 31))
		case 0x76:
			v = x >> (y & 31)
		default:
			return 0, false
		}
		r[i.d] = v
	}
	return 0, false
}
