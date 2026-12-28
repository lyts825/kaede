package builtinjit

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"unsafe"
)

// 原生代码只访问帧内副本。每块至多有两个输入区和一个输出区，可原地更新。
// Native code sees private copies of up to two inputs and one output. An input may be updated in place.
const (
	maxArrayBytes  = 4096
	maxRegions     = 3
	maxArrayStride = 256
	maxAccesses    = 32
)

type loopCount struct {
	counter, limit, delta int
	signed                bool
}

type arrayStream struct {
	loopCount
	regions             []arrayAddress
	output              int // -1 为只读。-1 for read-only loops.
	span, stride, block uint32
}

type memorySpec struct {
	op    string
	kind  kind
	width uint32
}

// Wasm opcodes 0x28..0x3e. f32 has no corresponding scalar kind.
var memoryTable = [...]memorySpec{
	{"load32", integer, 4}, {"load64", wide, 8}, {}, {"loadF64", real, 8},
	{"load8s", integer, 1}, {"load8u", integer, 1}, {"load16s", integer, 2}, {"load16u", integer, 2},
	{"load8s", wide, 1}, {"load8u", wide, 1}, {"load16s", wide, 2}, {"load16u", wide, 2},
	{"load32s", wide, 4}, {"load32", wide, 4},
	{"store32", integer, 4}, {"store64", wide, 8}, {}, {"storeF64", real, 8},
	{"store8", integer, 1}, {"store16", integer, 2}, {"store8", wide, 1}, {"store16", wide, 2}, {"store32", wide, 4},
}

type arraySite struct {
	index, region int
	width         uint32
	addr          arrayAddress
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
	if step == 0 || step < -maxArrayStride || step > maxArrayStride {
		return -1, 0
	}
	return i.x.slot, step
}

// 计数器须按固定步长走向不变的边界。实际执行时还要检查能恰好到达该边界。
// Require a fixed step towards an invariant bound. Check exact reachability at execution time.
func (l *WasmLoop) counted(cond value, out *[maxLoopLocals]value) *loopCount {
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
	r := &loopCount{counter: id, delta: step, limit: -1, signed: test.op == "<" || test.op == ">"}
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
	input  bool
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
func (l *WasmLoop) arrayStride(base [2]int, out *[maxLoopLocals]value) uint32 {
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

// 只排序地址描述，不改变原指令顺序。按地址合并覆盖区间，禁止空洞和跨步访问。
// Sort descriptors, not instructions. Merge covered ranges and reject holes or straddling accesses.
func (l *WasmLoop) planArrays(accesses []arraySite, cond value, out *[maxLoopLocals]value) *arrayStream {
	count := l.counted(cond, out)
	if count == nil {
		return nil
	}
	r := &arrayStream{loopCount: *count, output: -1}
	for n := range accesses {
		i := l.code[accesses[n].index]
		a := arrayAddress{base: [2]int{-1, -1}, offset: i.bits}
		if !l.address(&a, i.x, 0) || a.base[0] < 0 {
			return nil
		}
		if a.base[1] >= 0 && a.base[0] > a.base[1] {
			a.base[0], a.base[1] = a.base[1], a.base[0]
		}
		accesses[n].addr = a
	}
	slices.SortFunc(accesses, func(a, b arraySite) int {
		return cmp.Or(cmp.Compare(a.addr.base[0], b.addr.base[0]),
			cmp.Compare(a.addr.base[1], b.addr.base[1]), cmp.Compare(a.addr.offset, b.addr.offset))
	})
	var region arrayAddress
	var covered, written uint64
	inputs := 0
	for n := range accesses {
		site := &accesses[n]
		a := site.addr
		if len(r.regions) == 0 || a.base != region.base || a.offset >= region.offset+uint64(r.stride) {
			if len(r.regions) == maxRegions || covered != uint64(r.stride) {
				return nil
			}
			stride := l.arrayStride(a.base, out)
			if stride == 0 || stride > maxArrayStride || r.stride != 0 && r.stride != stride {
				return nil
			}
			r.regions = append(r.regions, a)
			r.stride, region, covered = stride, a, 0
		}
		offset := a.offset - region.offset
		end := offset + uint64(site.width)
		if offset > covered || end > uint64(r.stride) {
			return nil
		}
		covered = max(covered, end)
		site.region = len(r.regions) - 1
		i := &l.code[site.index]
		if i.dst.kind == invalid {
			if r.output >= 0 && r.output != site.region || offset > written {
				return nil
			}
			r.output, written = site.region, max(written, end)
		} else if !r.regions[site.region].input {
			inputs++
			r.regions[site.region].input = true
		}
		i.x, i.bits = value{}, offset
	}
	if inputs > 2 || covered != uint64(r.stride) || r.output >= 0 && written != uint64(r.stride) {
		return nil
	}
	// 纯输出必须逐字节覆盖整步，才可以省去其初始拷贝。
	// Full write coverage lets pure outputs skip the initial copy.
	r.span = maxArrayBytes / uint32(len(r.regions)) &^ 15
	for _, site := range accesses {
		l.code[site.index].bits += uint64(site.region) * uint64(r.span)
	}
	return r
}

// 步长和边界在循环内不变。不接受回绕或无法整步到达的终点。
// Count trips to an invariant bound, rejecting wraparound and fractional trips.
func (r *loopCount) trips(frame []uint64) int64 {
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
		return 0
	}
	return diff / step
}

func (r *arrayStream) remaining(frame []uint64) int64 {
	return r.trips(frame) * int64(r.stride)
}

// 不同区的读写重叠时不能分开复制。跨块依赖由按序写回保证。
// Distinct overlapping inputs and outputs cannot use separate copies. Commit blocks in order.
func (r *arrayStream) addresses(frame []uint64, size uint32, offsets *[maxRegions]uint64) bool {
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
		offsets[n] = offset
	}
	if r.output >= 0 {
		dst := offsets[r.output]
		for n, src := range offsets[:len(r.regions)] {
			if n != r.output && src < dst+uint64(size) && dst < src+uint64(size) {
				return false
			}
		}
	}
	return true
}

// 长连续区只向 VM 借一次。若整段不能预先确认，仍逐块验证，保留已经完成的写入。
// Borrow a long contiguous range once. If a whole-span check fails, keep per-block
// validation so completed writes and the first fault occur in the original order.
type arrayViews struct {
	sources  [maxRegions][]byte
	output   []byte
	outputAt uint32
}

func (r *arrayStream) borrow(frame []uint64, size uint32, read func(uint32, uint32) ([]byte, bool), v *arrayViews) bool {
	var offsets [maxRegions]uint64
	if !r.addresses(frame, size, &offsets) {
		return false
	}
	for n, region := range r.regions {
		view, ok := read(uint32(offsets[n]), size)
		if !ok || len(view) != int(size) {
			return false
		}
		if region.input {
			v.sources[n] = view
		}
		if n == r.output {
			v.output = view
			v.outputAt = uint32(offsets[n])
		}
	}
	return true
}

func (v *arrayViews) stage(scratch []byte, span, off, size uint32) []byte {
	for n, src := range v.sources {
		if src != nil {
			start := uint32(n) * span
			copy(scratch[start:start+size], src[off:off+size])
		}
	}
	if v.output != nil {
		return v.output[off : off+size]
	}
	return nil
}

func (r *arrayStream) stage(frame []uint64, scratch []byte, size uint32, read func(uint32, uint32) ([]byte, bool)) ([]byte, bool) {
	var offsets [maxRegions]uint64
	if !r.addresses(frame, size, &offsets) {
		return nil, false
	}
	var output []byte
	for n, region := range r.regions {
		view, ok := read(uint32(offsets[n]), size)
		if !ok || len(view) != int(size) {
			return nil, false
		}
		if region.input {
			start := uint32(n) * r.span
			copy(scratch[start:start+size], view)
		}
		if n == r.output {
			output = view
		}
	}
	return output, true
}

// 暂借单线程实例的内存视图，完成一块后才写回。原生代码不接触客体地址，
// 失败时解释器从未执行的第一轮继续，保留原来的越界异常和写入顺序。
// Borrow write-through views only while the single-threaded guest is stopped.
// Native code never sees a guest pointer. Resume uncommitted iterations in the interpreter.
func (l *WasmLoop) runArrays(ctx context.Context, read func(uint32, uint32) ([]byte, bool), stable bool) (bool, error) {
	r := l.stream
	remaining := r.remaining(l.frame)
	if remaining == 0 || read == nil {
		return false, ctx.Err()
	}
	var views arrayViews
	if stable && remaining > int64(r.block) && remaining <= 0xffffffff && ctx.Err() == nil && r.borrow(l.frame, uint32(remaining), read, &views) {
		return l.runBlocks(ctx, remaining, &views, nil)
	}
	return l.runBlocks(ctx, remaining, nil, read)
}

func (l *WasmLoop) runBlocks(ctx context.Context, remaining int64, views *arrayViews, read func(uint32, uint32) ([]byte, bool)) (bool, error) {
	r := l.stream
	tail := l.frame[l.slots+1 : l.slots+1+maxArrayBytes/8]
	scratch := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(tail))), len(tail)*8)
	var off uint32
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		size := uint32(min(int64(r.block), remaining))
		var output []byte
		if views != nil {
			output = views.stage(scratch, r.span, off, size)
			off += size
		} else {
			var ok bool
			if output, ok = r.stage(l.frame, scratch, size, read); !ok {
				return false, nil
			}
		}
		if output != nil {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		l.frame[l.slots] = uint64(size)
		if enterCode(l.entry, &l.frame[0]) != 0 {
			return false, errors.New("invalid array loop event")
		}
		if output != nil {
			start := uint32(r.output) * r.span
			copy(output, scratch[start:start+size])
		}
		remaining -= int64(size)
	}
	return true, nil
}
