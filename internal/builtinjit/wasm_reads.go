package builtinjit

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"unsafe"
)

// 一次最多读取两段连续数组。地址可由基址、下标和静态偏移组成。
// 机器码只能索引帧内副本。内存检查和分块复制始终由 Go 完成。
// Read at most two contiguous arrays. Native loads index a private copy only.
// Go checks each guest range and copies it into the frame before native execution.
const (
	maxReadBytes   = 4096
	maxReadRegions = 2
	maxReadStride  = 256
	maxLoads       = 32
	regionOffset   = maxReadBytes / maxReadRegions
)

type readStream struct {
	regions               []arrayAddress
	stride, block         uint32
	counter, limit, delta int
	signed                bool
}

type loadSpec struct {
	op     string
	result kind
	width  uint32
}

// Wasm opcodes 0x28..0x35. f32 has no corresponding scalar kind.
var loadTable = [...]loadSpec{
	{"load32", integer, 4}, {"load64", wide, 8}, {}, {"loadF64", real, 8},
	{"load8s", integer, 1}, {"load8u", integer, 1}, {"load16s", integer, 2}, {"load16u", integer, 2},
	{"load8s", wide, 1}, {"load8u", wide, 1}, {"load16s", wide, 2}, {"load16u", wide, 2},
	{"load32s", wide, 4}, {"load32", wide, 4},
}

type loadSite struct {
	index int
	width uint32
	addr  arrayAddress
}

// 每个临时槽由对应的单条指令定义。这里还没有生成回边的并行赋值。
// Each temporary has one defining instruction before the latch copies are added.
func (l *WasmLoop) def(v value) instruction {
	if v.slot < maxLoopLocals {
		return instruction{}
	}
	return l.code[v.slot-maxLoopLocals]
}

// increment 仅接受原局部变量加减小常量。
// Accept only an initial i32 local updated by a small constant step.
func (l *WasmLoop) increment(v value) (int, int) {
	i := l.def(v)
	if v.kind != integer || (i.op != "+" && i.op != "-") || i.x.slot >= maxLoopLocals {
		return -1, 0
	}
	d := l.def(i.y)
	if d.op != "literal" {
		return -1, 0
	}
	step := int(int32(d.bits))
	if i.op == "-" {
		step = -step
	}
	if step == 0 || step < -maxReadStride || step > maxReadStride {
		return -1, 0
	}
	return i.x.slot, step
}

// 计数器须按固定步长走向不变的边界。实际执行时还要检查能恰好到达该边界。
// Require a fixed step towards an invariant bound. Check exact reachability at execution time.
func (l *WasmLoop) readCount(cond value, out *[maxLoopLocals]value) *readStream {
	test := l.def(cond)
	next, bound := cond, value{}
	direction := 0
	if test.x.kind == integer {
		switch test.op {
		case "!=":
			next, bound = test.x, test.y
		case "<", "<u":
			next, bound, direction = test.x, test.y, 1
		case ">", ">u":
			next, bound, direction = test.x, test.y, -1
		}
	}
	id, step := l.increment(next)
	if id < 0 && bound.kind != invalid {
		next, bound, direction = bound, next, -direction
		id, step = l.increment(next)
	}
	if id < 0 || out[id] != next || step*direction < 0 {
		return nil
	}
	r := &readStream{counter: id, delta: step, limit: -1, signed: test.op == "<" || test.op == ">"}
	if bound.kind != invalid {
		if bound.slot < maxLoopLocals {
			if out[bound.slot] != bound {
				return nil
			}
		} else if l.def(bound).op != "literal" {
			return nil
		}
		r.limit = bound.slot
	}
	return r
}

type arrayAddress struct {
	base   [2]int
	offset uint64
}

// 只展开有界的加法树，不接受数据相关的下标或间接寻址。
// Bound the addition tree and exclude data-dependent indices and pointer chasing.
func (l *WasmLoop) address(a *arrayAddress, v value, depth int) bool {
	if depth > 3 || v.kind != integer {
		return false
	}
	if v.slot < maxLoopLocals {
		if a.base[0] < 0 {
			a.base[0] = v.slot
			return true
		}
		if a.base[1] >= 0 {
			return false
		}
		a.base[1] = v.slot
		return true
	}
	i := l.def(v)
	switch i.op {
	case "literal":
		a.offset += uint64(uint32(i.bits))
		return a.offset <= 0xffffffff
	case "+":
		return l.address(a, i.x, depth+1) && l.address(a, i.y, depth+1)
	}
	return false
}

// 只接受每轮正向前进相同字节数的连续数组。基址可含一个不变量。
// Each array must advance by the same positive byte count. One term may be invariant.
func (l *WasmLoop) readStride(base [2]int, out *[maxLoopLocals]value) uint32 {
	var stride uint32
	for _, j := range base {
		if j < 0 || out[j].slot == j {
			continue
		}
		id, step := l.increment(out[j])
		if id != j || step < 1 {
			return 0
		}
		stride += uint32(step)
	}
	return stride
}

// 只排序地址描述，不改变原指令顺序。按地址合并覆盖区间，禁止空洞和跨步读取。
// Sort descriptors, not instructions. Merge covered ranges and reject holes or straddling loads.
func (l *WasmLoop) planReads(loads []loadSite, cond value, out *[maxLoopLocals]value) bool {
	r := l.readCount(cond, out)
	if r == nil {
		return false
	}
	for n := range loads {
		i := l.code[loads[n].index]
		a := arrayAddress{base: [2]int{-1, -1}, offset: i.bits}
		if !l.address(&a, i.x, 0) || a.base[0] < 0 {
			return false
		}
		if a.base[1] >= 0 && a.base[0] > a.base[1] {
			a.base[0], a.base[1] = a.base[1], a.base[0]
		}
		loads[n].addr = a
	}
	slices.SortFunc(loads, func(a, b loadSite) int {
		return cmp.Or(cmp.Compare(a.addr.base[0], b.addr.base[0]),
			cmp.Compare(a.addr.base[1], b.addr.base[1]), cmp.Compare(a.addr.offset, b.addr.offset))
	})
	var region arrayAddress
	var covered uint64
	for _, site := range loads {
		a := site.addr
		if len(r.regions) == 0 || a.base != region.base || a.offset >= region.offset+uint64(r.stride) {
			if len(r.regions) == maxReadRegions || covered != uint64(r.stride) {
				return false
			}
			stride := l.readStride(a.base, out)
			if stride == 0 || stride > maxReadStride || r.stride != 0 && r.stride != stride {
				return false
			}
			r.regions = append(r.regions, a)
			r.stride, region, covered = stride, a, 0
		}
		offset := a.offset - region.offset
		end := offset + uint64(site.width)
		if offset > covered || end > uint64(r.stride) {
			return false
		}
		covered = max(covered, end)
		i := &l.code[site.index]
		i.x = value{}
		i.bits = offset + uint64(len(r.regions)-1)*regionOffset
	}
	if covered != uint64(r.stride) {
		return false
	}
	l.stream = r
	return true
}

// stage 使用 64 位算术验证整个区间，禁止地址回绕或多读。无法证明剩余轮数或
// 读取失败时，解释器从当前状态继续，负责产生原有的越界异常。
// Check the exact remaining trip count and range in 64 bits. On failure resume at the
// next original iteration so the interpreter can preserve any guest bounds trap.
func (r *readStream) stage(frame []uint64, slots int, read func(uint32, uint32) ([]byte, bool)) bool {
	value := func(n int) int64 {
		if r.signed {
			return int64(int32(frame[n]))
		}
		return int64(uint32(frame[n]))
	}
	var limit int64
	if r.limit >= 0 {
		limit = value(r.limit)
	}
	diff := limit - value(r.counter)
	step := int64(r.delta)
	if diff%step != 0 || diff/step <= 0 {
		return false
	}
	size := uint32(min(int64(r.block), diff/step*int64(r.stride)))
	// 两路等分同一缓冲区，全部就绪后才允许进入机器码。
	// Two inputs split one buffer. Do not enter native code until all ranges are ready.
	if read == nil {
		return false
	}
	// 只给帧尾的无指针数组建立字节视图，长度取自 Go 切片。客体数据由 copy 复制，
	// 不把客体地址转为指针，也不让机器码访问客体内存。
	// View only the pointer-free tail of our own frame as bytes, bounded by the Go slice.
	// Copy from the guest slice. Never reinterpret a guest address or retain a guest pointer.
	scratch := frame[slots+1:]
	dst := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(scratch))), len(scratch)*8)
	for n, region := range r.regions {
		offset := region.offset
		for _, j := range region.base {
			if j >= 0 {
				offset += uint64(uint32(frame[j]))
			}
		}
		if offset+uint64(size) > 1<<32 {
			return false
		}
		src, ok := read(uint32(offset), size)
		if !ok || len(src) != int(size) {
			return false
		}
		start := n * regionOffset
		copy(dst[start:start+len(src)], src)
	}
	frame[slots] = uint64(size)
	return true
}

func (l *WasmLoop) runReads(ctx context.Context, read func(uint32, uint32) ([]byte, bool)) (bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !l.stream.stage(l.frame, l.slots, read) {
			return false, nil
		}
		switch enterCode(l.entry, &l.frame[0]) {
		case 0:
			return true, nil
		case 1: // 下一块之前再次检查取消。Check cancellation before staging the next block.
		default:
			return false, errors.New("invalid array loop event")
		}
	}
}
