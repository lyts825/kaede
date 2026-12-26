package wasirun

import (
	"bytes"
	"encoding/binary"
	"strconv"

	"kaede/internal/builtinjit"
)

// 按原始字节偏移改写单线程模块，跳过未覆盖的段格式。只生成待校验的内存副本。
// Rewrite single-threaded modules at original byte offsets. Skip unknown layouts.
// This pass only produces an in-memory copy for validation.
const (
	loopModule     = "kaede.internal.loops"
	hotBackEdges   = 32 // -hotBackEdges fits in one signed LEB128 byte
	maxLoopSites   = 32
	maxHybridBytes = 2 << 20
)

type loopSite struct {
	start, offset, heat int
	kernel              *builtinjit.WasmLoop
}

type loopBody struct {
	original section
	locals   int
	ops      section
	sites    []loopSite
	refs     []uint32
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
	eligible := limit > 0 && len(params) <= 4096 && bytes.Contains(s, []byte{3, 0x40}) && bytes.Contains(s, []byte{0x0d, 0, 0x0b})
	// 快速排除既没有候选循环也没有函数引用的函数体。命中后仍逐条解码。
	// A byte search only rules out work. Always decode instructions on a possible hit.
	if !eligible && bytes.IndexByte(s, 0x10) < 0 && bytes.IndexByte(s, 0xd2) < 0 {
		return nil
	}
	groups, err := s.number()
	if err != nil {
		return err
	}
	var buf [64]byte
	locals := buf[:0]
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
	var candidate section
	for len(s) > 0 {
		before := s
		op := s[0]
		// 高频数值指令没有立即数，短局部编号和小常量只占一个额外字节。
		// Numeric operations have no immediates. Handle one-byte locals and constants inline.
		switch {
		case op >= 0x45 && op <= 0xc4:
			s = s[1:]
			continue
		case (op >= 0x20 && op <= 0x22 || op == 0x41 || op == 0x42) && len(s) > 1 && s[1] < 0x80:
			s = s[2:]
			continue
		case op >= 0x28 && op <= 0x3e && len(s) > 2 && s[1]|s[2] < 0x80:
			s = s[3:]
			continue
		}
		if _, err := s.instruction(); err != nil {
			return err
		}
		switch op {
		case 0x10, 0xd2:
			b.refs = append(b.refs, uint32(len(b.ops)-len(before)))
			candidate = nil
		case 3:
			candidate = nil
			if eligible && len(before)-len(s) == 2 && before[1] == 0x40 {
				candidate = s
			}
		case 0x0d:
			if candidate != nil && len(before)-len(s) == 2 && before[1] == 0 && len(s) > 0 && s[0] == 0x0b {
				span := candidate[:len(candidate)-len(before)]
				if k := builtinjit.PlanWasmLoop(span, locals); k != nil {
					b.sites = append(b.sites, loopSite{
						start: len(b.ops) - len(candidate) - 2, offset: len(b.ops) - len(before), kernel: k,
					})
					eligible = len(b.sites) < limit
				}
			}
			candidate = nil
		default:
			// 控制流、全局访问和内存扩展不能进数值循环，仍须处理后续函数引用。
			// Reject control, global and memory size operations early, but keep recording references.
			if op < 0x20 && op != 0x1b || op >= 0x23 && op <= 0x27 || op >= 0x3f && op <= 0x40 || op >= 0xd0 {
				candidate = nil
			}
		}
	}
	return nil
}

// 在实例内按循环保存热度。负数表示还差几次回跳，零表示下次直接进入 JIT。
// 回退标志只在当前循环中有效，下一次调用仍可使用不同的参数尝试加速。
// Persist taken edges across calls within one instance. A negative countdown is
// cold, zero enters native code, and a retry stays local to the current loop.
func appendHotLoop(out, body []byte, site loopSite, counter, index int) []byte {
	emit := func(op byte, n int) { out = binary.AppendUvarint(append(out, op), uint64(n)) }
	emit(0x23, site.heat) // global.get
	emit(0x21, counter)
	out = append(out, 3, 0x40) // loop $dispatch
	emit(0x20, counter)
	out = append(out, 4, 0x40) // if cold or retry
	out = append(out, body...) // loop $original and its straight-line body
	out = append(out, 4, 0x40) // original br_if condition
	emit(0x20, counter)
	out = append(out, 0x41, 1, 0x6a)
	emit(0x22, counter)
	out = append(out, 0x0d, 1, 0x41, 0) // br_if $original, otherwise mark hot
	emit(0x24, site.heat)
	out = append(out, 0x0c, 3, 0x0b, 0x0b) // br $dispatch, end if, end $original
	emit(0x23, site.heat)
	out = append(out, 4, 0x40) // persist partial warmup only
	emit(0x20, counter)
	emit(0x24, site.heat)
	out = append(out, 0x0b, 0x05) // end, else hot
	ids := site.kernel.Indices()
	abi := site.kernel.ABI()
	for _, j := range abi.Inputs {
		emit(0x20, int(ids[j]))
	}
	emit(0x10, index)
	for j := len(abi.Outputs) - 1; j >= 0; j-- {
		emit(0x21, int(ids[abi.Outputs[j]]))
	}
	emit(0x22, counter)
	return append(out, 0x0d, 1, 0x0b) // retry at $dispatch, reuse the original end
}

// 私有函数排在全部原函数之前。原 call 和 ref.func 按同一数量平移，
// 仅在解码器报告的指令边界操作，避免改动常量、SIMD 数据或跳转表。
// Private functions precede all original functions. Relocate call and ref.func
// only at decoded instruction boundaries, never inside constants, SIMD or tables.
func (b *loopBody) rewrite(out []byte, shift, first int) []byte {
	if len(b.sites) == 0 {
		out = append(out, b.original[:len(b.original)-len(b.ops)]...)
	} else {
		header := b.original
		groups, _ := header.number() // 已在 scan 中解码。Already decoded by scan.
		out = binary.AppendUvarint(out, uint64(groups)+uint64(len(b.sites)))
		out = append(out, header[:len(header)-len(b.ops)]...)
		for range b.sites {
			out = append(out, 1, 0x7f)
		}
	}
	// 合并两个按字节偏移排序的列表。只复制变动点之间的连续区间。
	// Merge the two sorted offset lists, copying untouched spans in bulk.
	start, next := 0, 0
	refs := b.refs
	for len(refs) > 0 || next < len(b.sites) {
		if next < len(b.sites) && (len(refs) == 0 || b.sites[next].start < int(refs[0])) {
			site := b.sites[next]
			out = append(out, b.ops[start:site.start]...)
			out = appendHotLoop(out, b.ops[site.start:site.offset], site, b.locals+next, first+next)
			start = site.offset + 2 // br_if 0
			next++
		} else {
			off := int(refs[0]) + 1
			refs = refs[1:]
			idx, n := binary.Uvarint(b.ops[off:]) // scan 已验证为 u32。Validated u32.
			out = append(out, b.ops[start:off]...)
			out = binary.AppendUvarint(out, idx+uint64(shift))
			start = off + n
		}
	}
	return append(out, b.ops[start:]...)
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
	if !bytes.Contains(sections[10], []byte{0x03, 0x40}) || !bytes.Contains(sections[10], []byte{0x0d, 0, 0x0b}) {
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
	// 函数引用的偏移只追加一次，每个函数保留自己的一段。
	// Keep disjoint spans of one append-only reference buffer.
	refs := make([]uint32, 0, len(code)/64)
	for i := range bodies {
		idx, err := decl.number()
		if err != nil || uint64(idx) >= uint64(len(params)) {
			return nil, nil
		}
		b := &bodies[i]
		if b.original, err = code.block(); err != nil {
			return nil, nil
		}
		b.refs = refs
		if b.scan(params[idx], maxLoopSites-len(loops)) != nil {
			return nil, nil
		}
		refs = b.refs[len(b.refs):]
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
		sig := k.ABI()
		types = appendBlock(append(types, 0x60), sig.Params)
		types = appendBlock(types, sig.Results)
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
	// 追加私有全局变量，保持原编号。单线程模块只允许导入函数。
	// Append private globals without renumbering existing ones. Only function imports are allowed here.
	globals, prior, globalBase, err := extendVector(sections[6], shift)
	if err != nil {
		return nil, nil
	}
	globals = append(globals, prior...)
	for range shift {
		globals = append(globals, 0x7f, 1, 0x41, 0x80-hotBackEdges, 0x0b)
	}
	sections[6] = globals
	// 数据计数节在代码节之前。自定义调试节含原始偏移，不带入执行副本。
	// Data-count precedes code. Drop custom debugging metadata tied to the old offsets.
	out := append(make([]byte, 0, len(data)+shift*192), data[:8]...)
	for _, id := range []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 12} {
		if payload := sections[id]; payload != nil {
			out = appendBlock(append(out, id), payload)
		}
	}
	// 直接在输出缓冲区内生成代码节。预留 u32 长度的最大编码宽度，最后原地回填。
	// Emit into the final module. Reserve five bytes for the u32 size and compact it in place.
	out = append(out, 10)
	size := len(out)
	out = binary.AppendUvarint(append(out, 0, 0, 0, 0, 0), uint64(count))
	first := 0
	var scratch []byte
	for i := range bodies {
		b := &bodies[i]
		if len(b.sites) == 0 && len(b.refs) == 0 {
			out = appendBlock(out, b.original)
			continue
		}
		for j := range b.sites {
			b.sites[j].heat = int(globalBase) + first + j
		}
		scratch = b.rewrite(scratch[:0], shift, first)
		out = appendBlock(out, scratch)
		first += len(b.sites)
	}
	out = appendBlock(out[:size], out[size+5:])
	if sections[11] != nil {
		out = appendBlock(append(out, 11), sections[11])
	}
	if err := checkSections(out, &moduleShape{}); err != nil {
		return nil, nil
	}
	return out, loops
}
