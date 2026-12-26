package builtinjit

import (
	"context"
	"encoding/binary"
	"errors"
)

// 写循环的地址必须能在第一笔写入前全部确定。只允许无返回值的函数，
// 且后续控制流和实参都不能依赖尚未执行的循环输出。前向分支在合流处
// 取并集，除精确终值已知的计数器外，只有显式赋值才能消除依赖。
// Determine every destination before the first write. In a void function,
// neither control flow nor later inputs may depend on delayed loop results.
// Join forward edges by union. Only an explicit assignment or a proven counter endpoint kills a dependency.
func (f *WasmFunction) canDeferWrites() bool {
	var pending uint32
	joins := make([]uint32, len(f.code)+1)
	for pc, i := range f.code {
		pending |= joins[pc]
		if i.op == "array" {
			k := f.arrays[i.target]
			for _, j := range k.abi.Inputs {
				if pending&(1<<k.indices[j]) != 0 {
					return false
				}
			}
			for _, j := range k.abi.Outputs {
				pending |= 1 << k.indices[j]
			}
			pending &^= 1 << k.indices[k.stream.counter]
			continue
		}
		if i.x.kind != invalid && pending&(1<<i.x.slot) != 0 || i.y.kind != invalid && pending&(1<<i.y.slot) != 0 {
			return false
		}
		if i.dst.kind != invalid {
			pending &^= 1 << i.dst.slot
		}
		if i.op == "jump" || i.op == "nonzero" {
			joins[i.target] |= pending
		}
	}
	return true
}

// 队列仅在一次调用期间借用内存视图。先校验所有区间，再按原顺序逐块复制和写回。
// A queue borrows views only during one call. Check every range before copying and
// committing in original order, including when one loop consumes the preceding output.
type writeQueue struct {
	items [4]struct {
		loop  *WasmLoop
		bytes int64
		views arrayViews
	}
	n    int
	last []byte
	bits uint64
}

func (q *writeQueue) accept(l *WasmLoop, read func(uint32, uint32) ([]byte, bool)) bool {
	if q == nil || q.n == len(q.items) || read == nil {
		return false
	}
	size := l.stream.remaining(l.frame)
	if size <= 0 || size > 0xffffffff {
		return false
	}
	item := &q.items[q.n]
	if !l.stream.borrow(l.frame, uint32(size), read, &item.views) {
		return false
	}
	item.loop, item.bytes = l, size
	q.n++
	return true
}

func (q *writeQueue) commit(ctx context.Context) error {
	for j := range q.n {
		item := &q.items[j]
		done, err := item.loop.runBlocks(ctx, item.bytes, &item.views, nil)
		if err != nil {
			return err
		}
		if !done {
			return errors.New("incomplete prevalidated array write")
		}
	}
	if q.last != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		var data [8]byte
		binary.LittleEndian.PutUint64(data[:], q.bits)
		copy(q.last, data[:])
	}
	return nil
}

// 数组循环结束后，编译器可能为奇数长度单独生成最后一个元素的读写。
// 内存视图只由 Go 获取。读取必须在尚未写回的区域之外，最后一笔标量
// 存储与之前的循环一起按顺序提交。地址计算始终使用更宽的整数。
// Compilers may peel a scalar element after a bulk loop. Only Go borrows
// the memory. A load must not see stale bytes from a pending destination,
// and the final store commits after all earlier loops in program order.
type scalarAccess struct {
	addr, slot    int
	offset        uint64
	width         uint32
	store, signed bool
}

func (a scalarAccess) view(frame []uint64, read func(uint32, uint32) ([]byte, bool)) ([]byte, uint64) {
	addr := uint64(uint32(frame[a.addr])) + a.offset
	if addr+uint64(a.width) > 1<<32 || read == nil {
		return nil, 0
	}
	view, ok := read(uint32(addr), a.width)
	if !ok || len(view) != int(a.width) {
		return nil, 0
	}
	return view, addr
}

func (a scalarAccess) load(data []byte) uint64 {
	switch a.width {
	case 1:
		if a.signed {
			return uint64(int8(data[0]))
		}
		return uint64(data[0])
	case 2:
		x := binary.LittleEndian.Uint16(data)
		if a.signed {
			return uint64(int16(x))
		}
		return uint64(x)
	case 4:
		x := binary.LittleEndian.Uint32(data)
		if a.signed {
			return uint64(int32(x))
		}
		return uint64(x)
	}
	return binary.LittleEndian.Uint64(data)
}

func (q *writeQueue) transfer(a *scalarAccess, frame []uint64, read func(uint32, uint32) ([]byte, bool)) bool {
	if q == nil || q.last != nil {
		return false
	}
	data, addr := a.view(frame, read)
	if data == nil {
		return false
	}
	if a.store {
		q.last, q.bits = data, frame[a.slot]
		return true
	}
	for j := range q.n {
		v := &q.items[j].views
		start := uint64(v.outputAt)
		if start < addr+uint64(a.width) && addr < start+uint64(len(v.output)) {
			return false
		}
	}
	frame[a.slot] = a.load(data)
	return true
}
