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
	fresh bool  // The entire unused tail of the last allocation is zero.
	// A fill needs one live descriptor, a copy usually needs two.
	// Keep both with the arena created on the first heap event.
	initial [2]int
}

func (h *heapArena) apply(slots []uint64, e event) ([]uint64, error) {
	fresh := h.fresh
	h.fresh = false // never reuse this fact across a free, resize or failure
	dst := int(e.dst)
	if e.op != "dispose" && slots[dst] != 0 && slots[dst] != retiredOffset {
		return nil, errors.New("heap object must be freed before reallocating")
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
			return nil, errors.New("cannot free or resize an already freed heap object")
		}
		for index--; index >= 0 && h.live[index] != old; index-- {
		}
		if index < 0 {
			return nil, errors.New("invalid heap object")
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
				return nil, fmt.Errorf("heap allocation exceeds the limit of %d elements", maxHeapCells)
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
		switch {
		case fresh && delta <= cap(slots)-end:
			slots = slots[:end+delta]
		case e.pair && end+delta > cap(slots) && 2*delta <= maxHeapCells-(end-len(h.frame)):
			// Allocate backing storage only. The second object remains
			// outside len(slots) until its own event passes every check.
			buf := make([]uint64, end+delta, end+2*delta)
			copy(buf, slots)
			slots, h.fresh = buf, true
		case delta >= 4096 && end == len(h.frame) && delta > cap(slots) && end&7 != 0:
			// Large allocations usually start on a page boundary. Offset
			// the frame to put the array at a multiple of 64 bytes. SIMD
			// still uses unaligned accesses and descriptors stay relative
			// to the same frame. Keep append's spare capacity for growth.
			pad := -end & 7
			buf := append([]uint64(nil), make([]uint64, pad+end+delta)...)[pad:]
			copy(buf, slots)
			slots = buf
		default:
			slots = append(slots, make([]uint64, delta)...)
		}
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
		if h.live == nil {
			h.live = h.initial[:0]
		}
		h.live = append(h.live, dst)
	default:
		h.live[index] = dst
	}
	if size != 0 {
		slots[dst], slots[dst+1] = uint64(start), uint64(n)
	}
	return slots, nil
}
