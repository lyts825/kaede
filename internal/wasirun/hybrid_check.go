package wasirun

import "encoding/binary"

// A runtime-only hybrid copy already goes through the full Wasm validator.
// Share validation of large, structurally identical bodies. All declarations,
// the entry, imports and every other body still go through the original
// module's validator. Never instantiate this description-only module.
func sharedBodies(data []byte, bodies []loopBody, pass *inlinePass, types int, globals uint32) []byte {
	if !pass.hasMix || len(data) < 4096 {
		return nil
	}
	// Duplicate or reordered sections must never mix two views of a
	// declaration. Accept only the standard stripped section order.
	last := byte(0)
	for raw := section(data[8:]); len(raw) > 0; {
		id := raw[0]
		raw = raw[1:]
		if id <= last || id > 11 {
			return nil
		}
		last = id
		if _, err := raw.block(); err != nil {
			return nil
		}
	}
	var raw section = data[8:]
	for len(raw) > 0 {
		id := raw[0]
		head := len(data) - len(raw)
		raw = raw[1:]
		code, err := raw.block()
		if err != nil {
			return nil
		}
		if id != 10 {
			continue
		}
		count, err := code.number()
		if err != nil || int(count) != len(bodies) {
			return nil
		}
		out := binary.AppendUvarint(make([]byte, 0, len(code)/2), uint64(count))
		saved := 0
		for i := range bodies {
			src, e := code.block()
			if e != nil {
				return nil
			}
			b := &bodies[i]
			// Inlining creates its own backing store. A borrowed body still
			// refers to exactly the same bytes in the input.
			if len(src) >= 128 && len(src) == len(b.original) && &src[0] == &b.original[0] && b.batch == nil && b.checkedInCopy(pass, types, globals) {
				saved += len(src) - 3
				out = append(out, 3, 0, 0, 0x0b) // no locals, unreachable, end
			} else {
				out = appendBlock(out, src)
			}
		}
		if saved < 2048 || len(code) != 0 {
			return nil
		}
		buf := make([]byte, 0, len(data)-saved)
		buf = appendBlock(append(buf, data[:head+1]...), out)
		return append(buf, raw...)
	}
	return nil
}

// The additional private locals, globals, imports and types must not make
// any out-of-range source index legal. Only allow scalar instructions whose
// original typing is preserved by relocation and by the ordinary loop guard.
// Rewritten direct calls use a block with the callee's original signature.
// A straight-line loop keeps all its instructions; the latch's br_if 0 and
// the replacement if both consume exactly one i32 from the same stack.
func (b *loopBody) checkedInCopy(pass *inlinePass, types int, globals uint32) bool {
	ops := b.ops
	if len(ops) == 0 {
		return false
	}
	sites := b.sites
	inside := false
	for len(ops) > 0 {
		before := ops
		op := ops[0]
		if len(sites) != 0 {
			off := len(b.ops) - len(ops)
			site := sites[0]
			switch {
			case off == site.start:
				if op != 3 || len(ops) < 2 || ops[1] != 0x40 || inside {
					return false
				}
				inside = true
			case off == site.offset:
				if !inside || len(ops) < 3 || op != 0xd || ops[1] != 0 || ops[2] != 0xb {
					return false
				}
				inside = false
				sites = sites[1:]
			case inside:
				if op < 0x20 && op != 0x1b || op > 0xc4 {
					return false
				}
			}
		}
		if op >= 0x45 && op <= 0xc4 {
			ops = ops[1:]
			continue
		}
		if _, err := ops.instruction(); err != nil {
			return false
		}
		switch op {
		case 2, 3, 4:
			if before[1] != 0x40 && (before[1] < 0x7c || before[1] > 0x7f) {
				return false
			}
		case 0x10, 0x11, 0x20, 0x21, 0x22, 0x23, 0x24:
			idx, _ := binary.Uvarint(before[1:])
			switch op {
			case 0x10:
				if idx >= uint64(pass.first)+uint64(len(pass.funcs)) {
					return false
				}
				if idx >= uint64(pass.first) {
					fn := pass.funcs[uint32(idx)-pass.first]
					if f := fn.target; f != nil && (f.reg == nil || f.typeID != fn.typeID) {
						return false
					}
				}
			case 0x11:
				if idx >= uint64(types) {
					return false
				}
			case 0x20, 0x21, 0x22:
				if idx >= uint64(b.locals) {
					return false
				}
			default:
				if idx >= uint64(globals) {
					return false
				}
			}
		default:
			if op > 0xc4 && (op != 0xfc || before[1] >= 0x80) {
				return false
			}
		}
	}
	return len(sites) == 0 && !inside
}
