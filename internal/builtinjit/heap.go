package builtinjit

import (
	"errors"
	"fmt"
	"slices"
)

// The frame is a stable prefix. Only offsets relative to its current base
// cross the Go/native boundary. Every borrow shares its owner's descriptor,
// so neither growing the backing array nor packing a hole leaves stale pointers.
const (
	maxHeapCells = 1 << 20
	// Zero is a null result. A retired descriptor has a distinct offset
	// and zero length so the native bounds check rejects every access.
	retiredOffset = ^uint64(0)
)

type heapArena struct {
	frame []uint64
	live  []int // descriptor slots, sorted by allocation offset
}

func (h *heapArena) apply(slots []uint64, e event) ([]uint64, error) {
	dst := int(e.dst)
	if e.op != "dispose" && slots[dst] != 0 && slots[dst] != retiredOffset {
		return nil, errors.New("堆对象在再次分配前尚未释放")
	}
	old := -1
	if e.op == "dispose" {
		old = e.x.slot
	} else if e.op == "resize" {
		old = int(e.previous)
	}
	start, index, extent := len(slots), len(h.live), 0
	if old >= 0 && slots[old] != 0 {
		if slots[old] == retiredOffset {
			return nil, errors.New("不能再次释放或调整已释放的堆对象")
		}
		for index--; index >= 0 && h.live[index] != old; index-- {
		}
		if index < 0 {
			return nil, errors.New("无效的堆对象")
		}
		start = int(slots[old])
		extent = max(1, int(slots[old+1]))
	}
	n, size := 0, 0
	if e.op != "dispose" {
		count := slots[e.x.slot]
		// Check before narrowing or adding. A non-null empty array still
		// has an identity, but no legal subscript.
		if max(count, 1) > uint64(maxHeapCells-(len(slots)-len(h.frame)-extent)) {
			if e.op == "alloc" {
				return nil, fmt.Errorf("堆分配超过 %d 个元素的上限", maxHeapCells)
			}
			// Failed C allocation returns null. In particular, the old
			// descriptor and its contents survive a failed realloc.
			slots[dst], slots[dst+1] = 0, 0
			return slots, nil
		}
		n, size = int(count), max(1, int(count))
	} else if extent == 0 {
		return slots, nil // free(nullptr)
	}
	delta, end := size-extent, len(slots)
	if delta > 0 && start+extent == end {
		// Allocation and growth at the tail need only a zeroed append.
		slots = append(slots, make([]uint64, delta)...)
	} else if delta != 0 {
		if delta > 0 {
			slots = slices.Grow(slots, delta)[:end+delta]
		}
		if start+extent < end {
			copy(slots[start+size:], slots[start+extent:end])
			for _, id := range h.live[index+1:] {
				slots[id] = uint64(int(slots[id]) + delta)
			}
		}
		if delta > 0 {
			clear(slots[start+extent : start+size])
		}
		slots = slots[:end+delta]
	}
	if extent != 0 {
		slots[old], slots[old+1] = retiredOffset, 0
	}
	switch {
	case size == 0:
		h.live = slices.Delete(h.live, index, index+1)
	case extent == 0:
		h.live = append(h.live, dst)
	default:
		h.live[index] = dst
	}
	if size != 0 {
		slots[dst], slots[dst+1] = uint64(start), uint64(n)
	}
	return slots, nil
}
