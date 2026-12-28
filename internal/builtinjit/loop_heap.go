package builtinjit

import (
	"math"
	"math/bits"
)

// A heap stream is a straight-line unit-step loop over KCC-proved arena
// accesses. There is at most one load and one store, both at the exact same
// index. Aliases therefore cannot introduce a dependence between iterations.
type heapStream struct {
	read, write        value // descriptors, never native addresses
	sum                value // optional accumulator
	element            kind
	term               value // invariant, or the bias in i * factor +/- bias
	factor             value
	sequence, subtract bool
	nonnegative        bool   // Known sign of a wide update term.
	maskBits           byte   // low bits of a nonnegative counter
	update             string // optional read/modify/write operation
	wrap               bool
}

// Strip only copies that preserve all 64 bits of a canonical script slot.
// A loop temporary must have a unique earlier definition, never a value
// carried over from a previous iteration.
type heapBody []instruction

func (b heapBody) source(x value, first int) value {
	for j := len(b) - 1; j >= 0 && x.slot >= first; j-- {
		i := &b[j]
		if i.dst != x || i.op == "writeIndex" {
			continue
		}
		if i.op != "move" {
			return x
		}
		x = i.x
	}
	if x.slot >= first {
		return value{}
	}
	return x
}

func (b heapBody) literal(x value) bool {
	for j := range b {
		if b[j].dst == x && b[j].op == "literal" {
			return true
		}
	}
	return false
}

// Fold only an induction sequence whose intermediate values fit even
// the narrowest signed slot. The proof already bounds i by maxHeapCells.
// A mask of contiguous low bits uses the same code as a power-of-two
// remainder because every accepted index is nonnegative.
func (s *heapStream) sequenceOp(op string, y value, n int64) bool {
	if s.term.kind != invalid || s.maskBits != 0 {
		return false
	}
	switch op {
	case "*":
		if s.factor.kind != invalid || n <= 0 || n > (math.MaxInt32-maxHeapCells)/(maxHeapCells-1) {
			return false
		}
		s.factor = y
	case "+", "-":
		if n < -maxHeapCells || n > maxHeapCells {
			return false
		}
		s.term, s.subtract = y, op == "-"
	case "&":
		if s.factor.kind != invalid || n <= 0 || n >= maxHeapCells || n&(n+1) != 0 {
			return false
		}
		s.maskBits = byte(bits.TrailingZeros64(uint64(n + 1)))
	default:
		return false
	}
	return true
}

func (s *heapStream) match(body heapBody, cmp instruction, frame []uint64) bool {
	first := cmp.dst.slot + 1
	var load, store, sequence, result, other value
	var op string
	forward := false
	for j := range body {
		i := &body[j]
		if i.when != 0 || i.dst.kind != integer && i.dst.kind != wide {
			return false
		}
		if i.op != "writeIndex" {
			if i.dst.slot < first {
				// The only live scalar assignment is the final sum update.
				if j != len(body)-1 || i.op != "move" || i.dst != other ||
					i.dst.slot >= cmp.dst.slot || i.dst == cmp.x || i.dst == cmp.y ||
					i.x != result || result.kind != i.dst.kind {
					return false
				}
				s.sum = i.dst
				continue
			}
			for k := 0; k < j; k++ {
				if body[k].dst.slot == i.dst.slot {
					return false
				}
			}
		}
		if i.op == "literal" {
			continue
		}
		x := body[:j].source(i.x, first)
		if x.kind == invalid || x.slot == cmp.dst.slot {
			return false
		}
		switch i.op {
		case "move":
			if i.x.kind != i.dst.kind && !(i.x.kind == integer && i.dst.kind == wide) {
				return false
			}
		case "readIndex", "writeIndex":
			if !i.heapProven || i.bits != 0 || i.fixedIndex != 0 || x != cmp.x {
				return false
			}
			desc := i.y
			if i.op == "readIndex" {
				if s.read.kind != invalid {
					return false
				}
				s.read, load = desc, i.dst
				s.element = load.kind
				forward = s.write == desc
			} else {
				if s.write.kind != invalid {
					return false
				}
				desc, s.write = i.dst, i.dst
				store = body[:j].source(i.y, first)
				if store.kind == invalid || store.slot == cmp.dst.slot {
					return false
				}
			}
			if desc.kind != wide || desc.slot+1 >= cmp.dst.slot {
				return false
			}
		case "remConst", "uremConst":
			if x != cmp.x || sequence.kind != invalid || i.bits < 2 || i.bits > maxHeapCells || i.bits&(i.bits-1) != 0 {
				return false
			}
			sequence = i.dst
			s.maskBits = byte(bits.TrailingZeros64(i.bits))
		case "+", "-", "*", "&", "|", "^":
			y := body[:j].source(i.y, first)
			if y.kind == invalid || y.slot == cmp.dst.slot || i.x.kind != i.dst.kind || i.y.kind != i.dst.kind {
				return false
			}
			if i.op != "-" && body[:j].literal(x) {
				x, y = y, x
			}
			if (sequence.kind == invalid && x == cmp.x || x == sequence) && body[:j].literal(y) {
				if !s.sequenceOp(i.op, y, int64(frame[y.slot])) {
					return false
				}
				sequence = i.dst
				continue
			}
			if i.op == "*" || load.kind == invalid || result.kind != invalid || x != load && (y != load || i.op == "-") {
				return false
			}
			other = y
			if y == load {
				other = x
			}
			result, op, s.wrap = i.dst, i.op, i.wrap
		default:
			return false
		}
	}
	if s.sum.kind != invalid && op != "+" {
		return false
	}
	if s.write.kind == invalid {
		return s.sum.kind != invalid && sequence.kind == invalid
	}
	if s.sum.kind != invalid {
		// Forward only the value just written at this index. The
		// fill must not depend on the accumulator. The sequence
		// bound below requires nonnegative terms.
		if !forward || store == s.sum || s.subtract || s.term.kind != invalid && int64(frame[s.term.slot]) < 0 {
			return false
		}
	} else if s.read.kind != invalid {
		if result.kind == invalid {
			return store == load && sequence.kind == invalid
		}
		if store != result || result.kind != s.element {
			return false
		}
		s.update, store = op, other
	}
	if sequence.kind != invalid {
		s.sequence = true
		return store == sequence
	}
	if store == cmp.x {
		s.sequence = true
		return true
	}
	s.term = store
	return store.slot < cmp.dst.slot || body.literal(store)
}

// The entry test has already run, including any checked subtraction in
// an inclusive limit n-1. Only the counter and the sum can change.
func (s *heapStream) invariantLimit(head []instruction, cmp instruction) bool {
	switch len(head) {
	case 0:
		return true
	case 1:
		return head[0].op == "literal" && head[0].dst == cmp.y
	case 2:
		one, sub := &head[0], &head[1]
		return (cmp.op == "<=" || cmp.op == "<=u") && one.op == "literal" && one.bits == 1 &&
			sub.op == "-" && sub.dst == cmp.y && sub.y == one.dst && sub.x.kind == cmp.y.kind && one.dst.kind == cmp.y.kind &&
			sub.x.slot < one.dst.slot && one.dst.slot < cmp.y.slot && sub.x != cmp.x && sub.x != s.sum
	}
	return false
}

// The proved index and its multiplier are nonnegative. Only a
// literal bias can change the sign. Never sample a mutable slot.
func (s *heapStream) nonnegativeTerm(body heapBody, frame []uint64) bool {
	if s.term.kind == invalid {
		return s.sequence
	}
	if !s.sequence && !body.literal(s.term) {
		return false
	}
	bias := int64(frame[s.term.slot])
	if s.subtract {
		return bias <= 0
	}
	return bias >= 0
}

// A successful alloc supplies zeroed cells. Require a straight-line
// path from that allocation to the first test, with only the loop's own
// back edge entering the header. A poll resumes at the next untouched
// index because the loop has unit stride and same-index accesses.
func (s *heapStream) zeroInput(code []instruction, targets []int32, start, test int) bool {
	if s.read != s.write || targets[start] != 1 {
		return false
	}
	for j := start + 1; j <= test; j++ {
		if targets[j] != 0 {
			return false
		}
	}
	// Look through counter initialization and argument copies only.
	for j := start - 1; j >= max(0, start-8); j-- {
		i := &code[j]
		if i.op == "alloc" {
			return i.dst == s.read
		}
		if targets[j] != 0 || i.op != "literal" && i.op != "move" ||
			i.dst.slot == s.read.slot || i.dst.slot == s.read.slot+1 {
			return false
		}
	}
	return false
}

func (a *image) heapLoop(code []instruction, targets []int32, test, end, header, width int, frame []uint64) bool {
	if code[test].op != "zero" || end-test < 6 || end-test > 21 {
		return false
	}
	cmp := code[test-1]
	start := code[end-1].target
	step, inc, save := code[end-4], code[end-3], code[end-2]
	if cmp.x.kind != integer && cmp.x.kind != wide || cmp.y.kind != cmp.x.kind ||
		cmp.x.slot >= cmp.dst.slot || cmp.y.slot >= cmp.dst.slot || cmp.x == cmp.y || start < 0 || start >= test {
		return false
	}
	// Put the increasing counter on the left for batching and the scalar tail.
	reversed := cmp.y == save.dst
	if reversed {
		switch cmp.op {
		case ">":
			cmp.op = "<"
		case ">u":
			cmp.op = "<u"
		case ">=":
			cmp.op = "<="
		case ">=u":
			cmp.op = "<=u"
		case "!=":
		default:
			return false
		}
		cmp.x, cmp.y = cmp.y, cmp.x
	} else {
		switch cmp.op {
		case "<", "<u", "<=", "<=u", "!=":
		default:
			return false
		}
	}
	if step.op != "literal" || step.bits != 1 || step.dst.slot <= cmp.dst.slot || step.dst.kind != cmp.x.kind ||
		inc.op != "+" || inc.x != cmp.x || inc.y != step.dst || inc.dst.kind != cmp.x.kind ||
		inc.dst.slot <= cmp.dst.slot || inc.dst == step.dst || save.op != "move" || save.dst != cmp.x || save.x != inc.dst {
		return false
	}
	var s heapStream
	body := heapBody(code[test+1 : end-4])
	if !s.match(body, cmp, frame) || !s.invariantLimit(code[start:test-1], cmp) {
		return false
	}
	// The term already fits the element width. Adding it to a
	// freshly allocated zero leaves it unchanged and cannot overflow.
	// Keep the original checked body for the scalar tail and polls.
	if !s.wrap && s.update == "+" && s.zeroInput(code, targets, start, test) {
		s.read, s.update = value{}, ""
	} else if width == 32 && s.element == wide && s.checkedUpdate() {
		s.nonnegative = s.nonnegativeTerm(body, frame)
	}
	s.emit(packed{image: a, bytes: width}, cmp, end-start, reversed)

	// At least one scalar trip restores every temporary. A speculative
	// overflow also lands here, with the offending group still untouched.
	scalar := len(a.code)
	a.heapScalar(body, &inc, frame)
	a.emit(0x41, 0x83, 0xe8, byte(end-start)) // sub r8d,cost
	ok := a.skip(0x77)
	a.signal(event{op: "poll"})
	a.emit(0xe9)
	a.imm(header - len(a.code) - 4)
	a.bind(ok)
	cc := a.regCompare(cmp, 0, slotAt(cmp.y.slot))
	a.backEdge(cc-0x20, scalar)
	return true
}
