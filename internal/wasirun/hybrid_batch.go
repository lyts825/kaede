package wasirun

import (
	"encoding/binary"

	"kaede/internal/builtinjit"
)

// 每个调用者最多选择一个外层循环。遇到由不变局部值选择的 br_table，
// 各分支独立验证。无法处理的分支始终沿用客体指令。
// Consider one outer loop per caller. Flatten a switch only if its selector
// is an invariant local. Unrecognized arms continue to run in the guest.
type callBatch struct {
	offset, index int
	params        section
	key           int
	last          int
	paths         [17]*builtinjit.WasmBatch
	targets       [17]*functionSite
}

func (p *inlinePass) planBatches(code *hybridCode, bodies []loopBody, types []funcSignature) {
	capacity := 256 - int(p.first) - len(code.loops) - len(code.functions)
	budget := 32 << 10
	for j := range bodies {
		b := &bodies[j]
		if capacity <= 0 || budget <= 0 || len(code.batches) >= 8 {
			return
		}
		if b.repeatEnd == 0 || b.locals == 0 || b.locals > 24 {
			continue
		}
		raw := b.ops[b.repeatStart:b.repeatEnd]
		if !closedLoop(raw) {
			continue
		}
		locals := b.localTypes(types[p.funcs[j].typeID].params)
		valid := true
		for _, typ := range locals {
			if typ != 0x7f && typ != 0x7e && typ != 0x7c {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		c := &callBatch{offset: b.repeatEnd, params: locals, key: -1}
		found := false
		for k := 0; k <= c.last && len(raw) <= budget; k++ {
			budget -= len(raw)
			c.paths[k] = c.planPath(raw, k, p)
			found = found || c.paths[k] != nil
		}
		if !found {
			continue
		}
		b.batch = c
		code.batches = append(code.batches, c)
		capacity--
	}
}

// 只展开空块和向前跳转。用 nop 标记应为空栈的合流点，交给数值解码器核实。
// Discard only empty blocks and forward branches. Mark joins with a nop so
// the numeric decoder can require an empty stack at each flattened boundary.
func (c *callBatch) planPath(s section, choice int, p *inlinePass) *builtinjit.WasmBatch {
	var buf [1024]byte
	path := buf[:0]
	depth, skip := 0, -1
	var call *functionSite
	var index, written uint32
	var prev section
	table := false
	for len(s) > 0 {
		before := s
		if _, err := s.instruction(); err != nil {
			return nil
		}
		ins := before[:len(before)-len(s)]
		op := ins[0]
		arg := ins[1:]
		if op == 2 {
			if len(ins) != 2 || ins[1] != 0x40 || depth >= 24 {
				return nil
			}
			depth++
			if skip < 0 {
				path = append(path, 1)
			}
			prev = nil
			continue
		}
		if op == 0xb {
			if depth == 0 {
				return nil
			}
			depth--
			if skip == depth {
				skip = -1
			}
			if skip < 0 {
				path = append(path, 1)
			}
			prev = nil
			continue
		}
		if op == 3 || op == 4 || op == 5 {
			return nil
		}
		if skip >= 0 {
			continue
		}
		switch op {
		case 0xc, 0xe:
			if op == 0xe {
				if table || len(prev) != 2 || prev[0] != 0x20 || int(prev[1]) >= len(c.params) || c.params[prev[1]] != 0x7f {
					return nil
				}
				n, err := arg.number()
				if err != nil || n >= uint32(len(c.paths)) {
					return nil
				}
				key := int(prev[1])
				if written&(1<<key) != 0 || c.key != -1 && (key != c.key || int(n) != c.last) {
					return nil
				}
				c.key, c.last, table = key, int(n), true
				path = path[:len(path)-len(prev)]
				for range choice {
					if _, err := arg.number(); err != nil {
						return nil
					}
				}
			}
			label, err := arg.number()
			if err != nil || int(label) >= depth {
				return nil
			}
			skip = depth - 1 - int(label)
			path = append(path, 1)
		case 0x10:
			idx, err := arg.number()
			if err != nil || call != nil || idx < p.first || idx-p.first >= uint32(len(p.funcs)) {
				return nil
			}
			index, call = idx, p.funcs[idx-p.first].target
			if call == nil || call.kernel == nil {
				return nil
			}
			path = append(path, ins...)
		case 0x21, 0x22:
			k, err := arg.number()
			if err != nil || k >= uint32(len(c.params)) || int(k) == c.key {
				return nil
			}
			written |= 1 << k
			path = append(path, ins...)
		default:
			path = append(path, ins...)
		}
		prev = ins
	}
	if call == nil || depth != 0 || skip != -1 || (c.key >= 0) != table {
		return nil
	}
	c.targets[choice] = call
	return builtinjit.PlanWasmBatch(path, c.params, index, call.sig.params, call.kernel)
}

// 回退分支复制原循环，所有显式跳转都必须指向循环内的标签。
// The slow path duplicates the loop. Reject any branch that could escape it.
func closedLoop(s section) bool {
	var depth uint32
	for len(s) > 0 {
		ins := s
		if _, err := s.instruction(); err != nil {
			return false
		}
		data := ins[1 : len(ins)-len(s)]
		switch ins[0] {
		case 2:
			depth++
		case 0xb:
			if depth == 0 {
				return false
			}
			depth--
		case 3, 4, 5, 0xd:
			return false
		case 0xc, 0xe:
			var n uint32
			if ins[0] == 0xe {
				var err error
				n, err = data.number()
				if err != nil || n >= 17 {
					return false
				}
			}
			for i := uint32(0); i <= n; i++ {
				label, err := data.number()
				if err != nil || label >= depth {
					return false
				}
			}
		}
	}
	return depth == 0
}

// 只在第 32 次回跳试一次。未命中时从已提交的局部值进入没有探测开销的循环副本。
// Try once at the 32nd taken edge. A miss resumes the committed state in an
// uninstrumented copy of this outer loop, retaining its inner calls and polls.
func (c *callBatch) latch(out []byte, counter int, body []byte) []byte {
	out = append(out, 4, 0x40, 0x20, byte(counter), 0x41, 1, 0x6a, 0x22, byte(counter), 0x41, hotBackEdges, 0x49, 0xd, 1)
	for j := range c.params {
		out = append(out, 0x20, byte(j))
	}
	out = binary.AppendUvarint(append(out, 0x10), uint64(c.index))
	for j := len(c.params) - 1; j >= 0; j-- {
		out = append(out, 0x21, byte(j))
	}
	out = append(out, 4, 0x40, 3, 0x40)
	out = append(out, body...)
	return append(out, 0xd, 0, 0xb, 0xb, 0xb)
}
