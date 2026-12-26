package wasirun

import (
	"bytes"
	"encoding/binary"
	"strconv"

	"kaede/internal/builtinjit"
)

// 只改写已通过 prepare 和权限检查的单线程模块。所有偏移都相对原始字节，
// 任何未覆盖的段格式都保留原解释器路径。
// Rewrite only single-threaded modules after validation and authorization. Offsets
// refer to the original bytes. Unknown section layouts stay on the interpreter.
const (
	loopModule     = "kaede.internal.loops"
	hotBackEdges   = 32 // positive one-byte signed LEB128
	maxLoopSites   = 32
	maxHybridBytes = 2 << 20
)

type loopSite struct {
	offset int
	kernel *builtinjit.WasmLoop
}

type loopBody struct {
	original section
	locals   int
	ops      section
	sites    []loopSite
}

// 局部变量编号先包含函数参数。按类型节取参数，防止把整数之外的引用值送入 JIT。
// Local indices start with function parameters. Resolve their types before considering a loop.
func parameters(types section) ([][]byte, error) {
	count, err := types.number()
	if err != nil || count > 65536 {
		return nil, malformed
	}
	params := make([][]byte, count)
	for i := range params {
		if len(types) == 0 || types[0] != 0x60 {
			return nil, malformed
		}
		types = types[1:]
		if params[i], err = types.block(); err != nil {
			return nil, err
		}
		if _, err = types.block(); err != nil {
			return nil, err
		}
	}
	return params, nil
}

func (b *loopBody) scan(params []byte, limit int) error {
	s := b.original
	groups, err := s.number()
	if err != nil {
		return err
	}
	// 始终定位首条指令。过大的局部变量表只跳过本函数的优化。
	// Always locate the first opcode, skipping optimization for large local tables.
	var locals []byte
	eligible := limit > 0 && len(params) <= 4096 && bytes.Contains(s, []byte{0x03, 0x40})
	if eligible {
		locals = append(locals, params...)
	}
	for range groups {
		n, err := s.number()
		if err != nil || len(s) == 0 {
			return malformed
		}
		if n > uint32(4096-len(locals)) {
			eligible = false
		}
		if eligible {
			for range n {
				locals = append(locals, s[0])
			}
		}
		s = s[1:]
	}
	b.ops, b.locals = s, len(locals)
	if !eligible {
		return nil
	}
	var candidate section
	for len(s) > 0 {
		before := s
		if _, err := s.instruction(); err != nil {
			return err
		}
		switch before[0] {
		case 0x03: // loop with no parameters or results
			candidate = nil
			if len(before)-len(s) == 2 && before[1] == 0x40 {
				candidate = s
			}
		case 0x0d: // br_if 0 immediately followed by end
			if candidate != nil && len(before)-len(s) == 2 && before[1] == 0 && len(s) > 0 && s[0] == 0x0b {
				span := candidate[:len(candidate)-len(before)]
				if k := builtinjit.PlanWasmLoop(span, locals); k != nil {
					b.sites = append(b.sites, loopSite{len(b.ops) - len(before), k})
					if len(b.sites) == limit {
						return nil
					}
				}
			}
			candidate = nil
		case 0x02, 0x04, 0x05, 0x0b, 0x0c, 0x0e, 0x0f:
			candidate = nil
		}
	}
	return nil
}

// 原 br_if 的条件为真时才计数。达到阈值后，将下一次迭代的局部值传给私有函数。
// 首个返回值为继续解释标志，其余值按相反顺序出栈。成功后同一帧再次进入可直接复用。
// Count only taken back edges. The private function receives the next iteration's
// locals and returns a retry bit below the updated locals. Rearm successful sites.
func appendHotCall(out []byte, site loopSite, counter, index int) []byte {
	local := func(op byte, n int) { out = binary.AppendUvarint(append(out, op), uint64(n)) }
	out = append(out, 0x04, 0x40) // if
	local(0x20, counter)
	out = append(out, 0x41, 1, 0x6a) // i32.const 1; i32.add
	local(0x22, counter)
	out = append(out, 0x41, hotBackEdges, 0x47, 0x0d, 1) // != threshold: br_if loop
	ids := site.kernel.Indices()
	for _, id := range ids {
		local(0x20, int(id))
	}
	local(0x10, index)
	for j := len(ids) - 1; j >= 0; j-- {
		local(0x21, int(ids[j]))
	}
	out = append(out, 0x0d, 1, 0x41, hotBackEdges-1)
	local(0x21, counter)
	return append(out, 0x0b)
}

// 私有函数排在全部原函数之前。原 call 和 ref.func 按同一数量平移，
// 仅在解码器报告的指令边界操作，避免改动常量、SIMD 数据或跳转表。
// Private functions precede all original functions. Relocate call and ref.func
// only at decoded instruction boundaries, never inside constants, SIMD or tables.
func (b *loopBody) rewrite(shift, first int) ([]byte, error) {
	header := b.original
	groups, err := header.number()
	if err != nil {
		return nil, err
	}
	out := binary.AppendUvarint(nil, uint64(groups)+uint64(len(b.sites)))
	out = append(out, header[:len(header)-len(b.ops)]...)
	for range b.sites {
		out = append(out, 1, 0x7f)
	}
	next := 0
	for s := b.ops; len(s) > 0; {
		before := s
		if _, err := s.instruction(); err != nil {
			return nil, err
		}
		if next < len(b.sites) && b.sites[next].offset == len(b.ops)-len(before) {
			out = appendHotCall(out, b.sites[next], b.locals+next, first+next)
			next++
		} else if before[0] == 0x10 || before[0] == 0xd2 {
			idx, n := binary.Uvarint(before[1:])
			if n <= 0 || n+1 != len(before)-len(s) {
				return nil, malformed
			}
			out = binary.AppendUvarint(append(out, before[0]), idx+uint64(shift))
		} else {
			out = append(out, before[:len(before)-len(s)]...)
		}
	}
	if next != len(b.sites) {
		return nil, malformed
	}
	return out, nil
}

func extendVector(src section, extra int) ([]byte, section, uint32, error) {
	var count uint32
	var err error
	if len(src) > 0 {
		count, err = src.number()
	}
	if err != nil || uint64(count)+uint64(extra) > 65536 {
		return nil, nil, 0, malformed
	}
	return binary.AppendUvarint(nil, uint64(count)+uint64(extra)), src, count, nil
}

// 全局初始化表达式若引用函数，或元素段使用引用表达式，就保留整个原模块。
// Skip modules with function-valued global initializers or expression-based element segments.
func constExpr(s *section) (section, error) {
	start := *s
	if len(start) == 0 || start[0] == 0xd2 {
		return nil, malformed
	}
	if _, err := s.instruction(); err != nil || len(*s) == 0 || (*s)[0] != 0x0b {
		return nil, malformed
	}
	*s = (*s)[1:]
	return start[:len(start)-len(*s)], nil
}

// relocate 更新导出、启动函数和传统元素段中的函数索引。表号、类型号和全局编号不变。
// Relocate exported, start and legacy element function indices, preserving other index spaces.
func relocate(id byte, s section, shift int) ([]byte, error) {
	original := s
	if id == 8 {
		idx, err := s.number()
		if err != nil || len(s) != 0 {
			return nil, malformed
		}
		return binary.AppendUvarint(nil, uint64(idx)+uint64(shift)), nil
	}
	n, err := s.number()
	if err != nil {
		return nil, err
	}
	out := binary.AppendUvarint(nil, uint64(n))
	for range n {
		switch id {
		case 6:
			if _, err := s.take(2); err != nil {
				return nil, err
			}
			if _, err := constExpr(&s); err != nil {
				return nil, err
			}
		case 7:
			name, err := s.block()
			if err != nil || len(s) == 0 {
				return nil, malformed
			}
			kind := s[0]
			s = s[1:]
			idx, err := s.number()
			if err != nil {
				return nil, err
			}
			if kind == 0 {
				idx += uint32(shift)
			}
			out = binary.AppendUvarint(append(appendBlock(out, name), kind), uint64(idx))
		case 9:
			flags, err := s.number()
			if err != nil || flags > 3 {
				return nil, malformed
			}
			out = append(out, byte(flags))
			if flags == 2 {
				table, err := s.number()
				if err != nil {
					return nil, err
				}
				out = binary.AppendUvarint(out, uint64(table))
			}
			if flags == 0 || flags == 2 {
				expr, err := constExpr(&s)
				if err != nil {
					return nil, err
				}
				out = append(out, expr...)
			}
			if flags != 0 {
				if len(s) == 0 || s[0] != 0 {
					return nil, malformed
				}
				s = s[1:]
				out = append(out, 0)
			}
			size, err := s.number()
			if err != nil || uint64(size) > uint64(len(s)) {
				return nil, malformed
			}
			out = binary.AppendUvarint(out, uint64(size))
			for range size {
				idx, err := s.number()
				if err != nil {
					return nil, err
				}
				out = binary.AppendUvarint(out, uint64(idx)+uint64(shift))
			}
		}
	}
	if len(s) != 0 {
		return nil, malformed
	}
	if id == 6 {
		return original, nil
	}
	return out, nil
}

// instrumentLoops 只构造运行期副本。原始字节、清单摘要、权限和磁盘缓存均不改变。
// instrumentLoops produces a runtime-only copy. Original bytes, digest, grants and caches remain unchanged.
func instrumentLoops(data []byte) ([]byte, []*builtinjit.WasmLoop) {
	if len(data) < 8 || len(data) > maxHybridBytes {
		return nil, nil
	}
	var sections [13]section
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		payload, err := s.block()
		if err != nil || int(id) >= len(sections) {
			return nil, nil
		}
		if id != 0 {
			sections[id] = payload
		}
	}
	if !bytes.Contains(sections[10], []byte{0x03, 0x40}) {
		return nil, nil
	}
	params, err := parameters(sections[1])
	if err != nil {
		return nil, nil
	}
	decl, code := sections[3], sections[10]
	count, err := decl.number()
	actual, e := code.number()
	if err != nil || e != nil || actual != count || count > 65536 {
		return nil, nil
	}
	bodies := make([]loopBody, count)
	var loops []*builtinjit.WasmLoop
	for i := range bodies {
		idx, err := decl.number()
		if err != nil || uint64(idx) >= uint64(len(params)) {
			return nil, nil
		}
		b := &bodies[i]
		if b.original, err = code.block(); err != nil {
			return nil, nil
		}
		if b.scan(params[idx], maxLoopSites-len(loops)) != nil {
			return nil, nil
		}
		for _, site := range b.sites {
			loops = append(loops, site.kernel)
		}
	}
	shift := len(loops)
	if shift == 0 || len(decl) != 0 || len(code) != 0 {
		return nil, nil
	}
	types, existing, typeBase, err := extendVector(sections[1], shift)
	if err != nil {
		return nil, nil
	}
	types = append(types, existing...)
	imports, original, importCount, err := extendVector(sections[2], shift)
	if err != nil || int(importCount)+shift > 256 {
		return nil, nil
	}
	for i, k := range loops {
		sig := k.Types()
		types = appendBlock(append(types, 0x60), sig)
		types = append(types, byte(len(sig)+1), 0x7f)
		types = append(types, sig...)
		imports = appendBlock(imports, []byte(loopModule))
		imports = appendBlock(imports, []byte(strconv.Itoa(i)))
		imports = binary.AppendUvarint(append(imports, 0), uint64(typeBase)+uint64(i))
	}
	sections[1], sections[2] = types, append(imports, original...)
	for _, id := range []byte{6, 7, 8, 9} {
		if sections[id] == nil {
			continue
		}
		sections[id], err = relocate(id, sections[id], shift)
		if err != nil {
			return nil, nil
		}
	}
	rewritten := binary.AppendUvarint(nil, uint64(count))
	first := 0
	for i := range bodies {
		body, err := bodies[i].rewrite(shift, first)
		if err != nil {
			return nil, nil
		}
		rewritten = appendBlock(rewritten, body)
		first += len(bodies[i].sites)
	}
	sections[10] = rewritten
	// 数据计数节在代码节之前。自定义调试节含原始偏移，不带入执行副本。
	// Data-count precedes code. Drop custom debugging metadata tied to the old offsets.
	out := append([]byte(nil), data[:8]...)
	for _, id := range []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 12, 10, 11} {
		if payload := sections[id]; payload != nil {
			out = appendBlock(append(out, id), payload)
		}
	}
	if err := checkSections(out, &moduleShape{}); err != nil {
		return nil, nil
	}
	return out, loops
}
