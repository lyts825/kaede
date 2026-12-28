package kcc

import (
	"fmt"
	"slices"
)

// Each block ends in an optional conditional edge followed by a single
// successor. next == -1 denotes a return with its value on the stack.
type wasmBlock struct {
	ops      []byte
	to, next int
	zero     bool
}

// Traverse the taken edge first. Reverse postorder normally keeps the
// fallthrough adjacent and places a for-loop update after its body. Preserve
// both successors explicitly, even when the layout changes.
func (w *wasmEmitter) blocks(leaders []bool, blocks []wasmBlock) ([]wasmBlock, error) {
	index := localSlice(len(w.code), make([]int, 64))
	var visit func(int) error
	visit = func(pc int) error {
		if pc == len(w.code) {
			return fmt.Errorf("function %q has an intermediate instruction path with no return value", w.name)
		}
		if index[pc] != 0 {
			return nil
		}
		index[pc] = -1
		end := pc + 1
		for end < len(w.code) && !leaders[end] {
			end++
		}
		b := wasmBlock{ops: w.straight(pc, end), to: -1, next: end}
		i := w.code[end-1]
		switch i.op {
		case opRet:
			b.next = -1
		case opJmp:
			b.next = i.to
		case opJz, opJnz:
			b.to, b.zero = i.to, i.op == opJz
			if w.slots[i.x].wide() {
				b.ops = append(b.ops, 0x50) // i64.eqz
				b.zero = !b.zero
			}
		}
		edges := [2]int{b.to, b.next}
		// In "if (test) break", schedule the exit after the loop body.
		if end < len(w.code) && b.to == end+1 && w.code[end].op == opJmp {
			edges[0], edges[1] = edges[1], edges[0]
		}
		for _, target := range edges {
			if target >= 0 {
				if err := visit(target); err != nil {
					return err
				}
			}
		}
		blocks = append(blocks, b)
		index[pc] = len(blocks) // one-based postorder
		return nil
	}
	if err := visit(0); err != nil {
		return nil, err
	}
	slices.Reverse(blocks)
	for j := range blocks {
		b := &blocks[j]
		if b.to >= 0 {
			b.to = len(blocks) - index[b.to]
		}
		if b.next >= 0 {
			b.next = len(blocks) - index[b.next]
		}
	}
	return blocks, nil
}

// Rotate a pre-tested loop into a guard and a bottom test. The guard handles
// zero iterations. A straight-line body now ends in br_if 0, end, which the
// hybrid VM can recognize without a dispatcher or an extra local.
func wasmRotate(blocks []wasmBlock) {
	lastBranch := -1
	for j := range blocks {
		b := &blocks[j]
		if b.to < 0 && b.next == j+1 {
			continue
		}
		header := lastBranch
		lastBranch = j
		if b.to >= 0 || b.next < 0 || b.next != header {
			continue
		}
		test := blocks[header]
		if test.next != b.next+1 || test.to != j+1 || len(test.ops) > 1024 {
			continue
		}
		b.ops = append(b.ops, test.ops...)
		b.zero, b.to, b.next = !test.zero, test.next, test.to
	}
}

type wasmScope struct {
	start, end int
	loop       bool
	previous   int // one-based link to the next scope at this start
}

// A forward target needs a block ending there. A back edge needs a loop
// starting at its target. Grow crossing forward scopes outwards in end order.
// Moving a loop header would change its meaning, so reject non-nested loops.
func wasmScopes(blocks []wasmBlock, scopes []wasmScope, starts []int) ([]wasmScope, error) {
	first, last := localSlice(len(blocks), make([]int, 8)), localSlice(len(blocks), make([]int, 8))
	for j := range blocks {
		first[j] = j
	}
	for j, b := range blocks {
		for _, t := range []int{b.to, b.next} {
			switch {
			case t < 0:
			case t <= j:
				last[t] = j + 1
			case t == b.to || t != j+1:
				first[t] = min(first[t], j)
			}
		}
	}
	for j := range blocks {
		if last[j] > 0 {
			scopes = append(scopes, wasmScope{start: j, end: last[j], loop: true})
		}
		if first[j] < j {
			scopes = append(scopes, wasmScope{start: first[j], end: j})
		}
	}
	slices.SortFunc(scopes, func(a, b wasmScope) int {
		if a.end != b.end {
			return a.end - b.end
		}
		// Close the loop before the forward block for its exit.
		if a.loop != b.loop {
			if a.loop {
				return -1
			}
			return 1
		}
		return b.start - a.start
	})
	stack := make([]wasmScope, 0, 8)
	for j, s := range scopes {
		for len(stack) != 0 && stack[len(stack)-1].end > s.start {
			inner := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if s.loop && inner.start < s.start {
				return nil, fmt.Errorf("%w: overlapping jumps in a Wasm loop", ErrUnsupported)
			}
			s.start = min(s.start, inner.start)
		}
		// Sharing a start means the outer scope was seen last.
		s.previous = starts[s.start]
		scopes[j], starts[s.start] = s, j+1
		stack = append(stack, s)
	}
	return scopes, nil
}

func wasmControl(out []byte, blocks []wasmBlock) ([]byte, error) {
	if len(blocks) == 1 && blocks[0].next < 0 {
		return append(append(out, blocks[0].ops...), 0x0b), nil
	}
	wasmRotate(blocks)
	starts := localSlice(len(blocks), make([]int, 8))
	scopes, err := wasmScopes(blocks, make([]wasmScope, 0, 8), starts)
	if err != nil {
		return nil, err
	}
	stack := make([]wasmScope, 0, 8)
	for j, b := range blocks {
		for link := starts[j]; link != 0; {
			s := scopes[link-1]
			link = s.previous
			op := byte(2) // block
			if s.loop {
				op = 3
			}
			out = append(out, op, 0x40)
			stack = append(stack, s)
		}
		if len(stack) > 512 {
			return nil, fmt.Errorf("%w: Wasm control-flow nesting is too deep", ErrUnsupported)
		}
		out = append(out, b.ops...)
		branch := func(op byte, target int) error {
			for k, s := range slices.Backward(stack) {
				if s.loop && s.start == target || !s.loop && s.end == target {
					out = wasmUint(append(out, op), len(stack)-1-k)
					return nil
				}
			}
			return fmt.Errorf("%w: Wasm branch target is outside the current scope", ErrUnsupported)
		}
		if b.to >= 0 {
			if b.zero {
				out = append(out, 0x45) // i32.eqz
			}
			if err := branch(0x0d, b.to); err != nil {
				return nil, err
			}
		}
		if b.next < 0 {
			if j != len(blocks)-1 || len(stack) != 0 {
				out = append(out, 0x0f) // return
			}
		} else if b.next != j+1 {
			if err := branch(0x0c, b.next); err != nil {
				return nil, err
			}
		}
		for len(stack) > 0 && stack[len(stack)-1].end == j+1 {
			out = append(out, 0x0b)
			stack = stack[:len(stack)-1]
			if j == len(blocks)-1 && len(stack) == 0 {
				// A non-fallthrough loop still needs a typed function end.
				out = append(out, 0) // unreachable
			}
		}
	}
	return append(out, 0x0b), nil
}
