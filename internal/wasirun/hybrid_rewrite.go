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

type funcSignature struct {
	params, results section
}

// 普通调用通过首个循环启用整体入口。已知次数的纯递推还可以在调用点判断热度。
// Most direct entries become available at the first hot loop. A pure mix
// can also prove from its arguments that this call will reach the threshold.
type functionSite struct {
	reg            *registerFunc
	kernel         *builtinjit.WasmFunction
	index, enabled int
	mix            bool
	heat           int
	grouped        bool
	prefixState    int // accumulator local, or -1 for the ordinary loop ABI
	uses           int
	tried, ready   bool
	typeID         uint32
	sig            funcSignature
}

type hybridCode struct {
	batches   []*callBatch
	loops     []*builtinjit.WasmLoop
	functions []*functionSite
	entries   [maxLoopSites]*functionSite
}

type loopSite struct {
	start, offset, heat int
	kernel              *builtinjit.WasmLoop
	function            *functionSite
}

type loopBody struct {
	mixes                  map[int]mixCall
	repeated               bool
	original               section
	locals                 int
	ops                    section
	sites                  []loopSite
	refs                   []uint32
	direct                 *inlinePass
	repeatStart, repeatEnd int
	batch                  *callBatch
}

// 局部变量编号先包含函数参数。按类型节取参数，防止把整数之外的引用值送入 JIT。
// Local indices start with function parameters. Resolve their types before considering a loop.
func signatures(types section) ([]funcSignature, error) {
	count, err := types.number()
	if err != nil || count > 65536 {
		return nil, malformed
	}
	params := make([]funcSignature, count)
	for i := range params {
		if len(types) == 0 || types[0] != 0x60 {
			return nil, malformed
		}
		types = types[1:]
		if params[i].params, err = types.block(); err != nil {
			return nil, err
		}
		if params[i].results, err = types.block(); err != nil {
			return nil, err
		}
	}
	return params, nil
}

func (b *loopBody) scan(params []byte, limit int) error {
	return b.scanCalls(params, limit, nil)
}

func (b *loopBody) scanCalls(params []byte, limit int, pass *inlinePass) error {
	s := b.original
	b.repeated = bytes.Contains(s, []byte{3, 0x40})
	eligible := limit > 0 && len(params) <= 4096 && b.repeated && bytes.Contains(s, []byte{0x0d, 0, 0x0b})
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
	// 只需重定位时，最后一个可能的 call 或 ref.func 之后不再解码。
	// For relocation only, stop after the last possible call or ref.func.
	cutoff := 0
	if !eligible {
		tail := s[bytes.LastIndexByte(s, 0x10)+1:]
		cutoff = len(tail) - 1 - bytes.LastIndexByte(tail, 0xd2)
	}
	rescan := eligible
	var candidate, expanded section
	var next, gets, repeat int
	var called bool
	refs := b.refs
	for len(s) > cutoff {
		before := s
		op := s[0]
		if op == 0x20 && len(s) > 1 && s[1] < 0x80 {
			gets++
			s = s[2:]
			continue
		}
		run := gets
		gets = 0
		// 高频数值指令没有立即数，短局部编号和小常量只占一个额外字节。
		// Numeric operations have no immediates. Handle one-byte locals and constants inline.
		switch {
		case op >= 0x45 && op <= 0xc4 || op == 0xb && candidate == nil:
			s = s[1:]
			continue
		case (op >= 0x21 && op <= 0x24 || op == 0x41 || op == 0x42 || op == 2 || op == 0xc) && len(s) > 1 && s[1] < 0x80:
			s = s[2:]
			if op < 0x20 || op == 0x23 || op == 0x24 {
				candidate = nil
			}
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
			if op == 0x10 && repeat > 0 {
				called = true
			}
			candidate = nil
			// 已替换区间的长度差会平移后面的引用。Shift later references by the running edit delta.
			offset := len(b.ops) - len(before) + len(expanded) - next
			if op == 0x10 && pass != nil {
				prior := next
				var ref int
				expanded, ref = pass.expand(expanded, b.original, before, run, &next)
				if next != prior {
					if ref == 0 {
						continue
					}
					offset = ref - 1 - (len(b.original) - len(b.ops))
				}
			}
			b.refs = append(b.refs, uint32(offset))
		case 3:
			repeat, called = 0, false
			candidate = nil
			if eligible && next == 0 && len(before)-len(s) == 2 && before[1] == 0x40 {
				candidate = s
				repeat = len(b.ops) - len(s)
			}
		case 0x0d:
			if repeat > 0 && called && len(before)-len(s) == 2 && before[1] == 0 && len(s) > 0 && s[0] == 0xb {
				end := len(b.ops) - len(before)
				if end-repeat <= 1024 && end-repeat > b.repeatEnd-b.repeatStart {
					b.repeatStart, b.repeatEnd = repeat, end
				}
			}
			repeat = 0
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
	if next == 0 {
		return nil
	}
	header := len(b.original) - len(b.ops)
	b.original = append(expanded, b.original[next:]...)
	if !rescan {
		b.ops = b.original[header:]
		b.repeated = bytes.Contains(b.ops, []byte{3, 0x40})
		// 删除空调用可能让 br_if 与 end 相邻。A removed call can expose a latch.
		if limit == 0 || !b.repeated || !bytes.Contains(b.ops, []byte{0xd, 0, 0xb}) {
			return nil
		}
	}
	// 仅在可能存在候选循环时重新扫描，循环边界以新指令流为准。
	// Only loop candidates need fresh boundaries after an edit.
	*b = loopBody{original: b.original, refs: refs}
	return b.scan(params, limit)
}

func (b *loopBody) localTypes(params []byte) section {
	locals := append(make(section, 0, b.locals), params...)
	s := b.original
	groups, _ := s.number()
	for range groups {
		n, _ := s.number()
		for range n {
			locals = append(locals, s[0])
		}
		s = s[1:]
	}
	return locals
}

func (b *loopBody) planFunction(sig funcSignature) *functionSite {
	if len(b.sites) == 0 || len(b.sites) > 4 || len(b.refs) != 0 || len(sig.results) > 1 || b.locals > 16 || len(b.ops) > 768 {
		return nil
	}
	locals := b.localTypes(sig.params)
	var sites [4]builtinjit.FunctionLoop
	for j, site := range b.sites {
		sites[j] = builtinjit.FunctionLoop{Start: site.start, End: site.offset + 3, Kernel: site.kernel}
	}
	var result byte
	if len(sig.results) > 0 {
		result = sig.results[0]
	}
	k := builtinjit.PlanWasmFunction(b.ops, locals, len(sig.params), result, sites[:len(b.sites)])
	if k == nil {
		return nil
	}
	if k.UsesMemory() {
		// 地址预检失败时保留原始参数。Preserve arguments for a rejected memory range.
		sig.results = append(append(append(section(nil), sig.params...), sig.results...), 0x7f)
	}
	state, mix := k.PrefixPlan()
	return &functionSite{kernel: k, sig: sig, prefixState: state, mix: mix}
}

// Both the rewritten import and the host must use the same live
// parameters followed by the original arguments of a pure recurrence.
func (s *functionSite) loopParams(params []byte) []byte {
	if s == nil || s.prefixState < 0 {
		return params
	}
	return append(params[:len(params):len(params)], s.sig.params...)
}

// 在实例内按循环保存热度。负数表示还差几次回跳，零表示下次直接进入 JIT。
// 回退标志只在当前循环中有效，下一次调用仍可使用不同的参数尝试加速。
// Persist taken edges across calls within one instance. A negative countdown is
// cold, zero enters native code, and a retry stays local to the current loop.
func appendHotLoop(out, body []byte, site loopSite, counter, index int) []byte {
	emit := func(op byte, n int) { out = binary.AppendUvarint(append(out, op), uint64(n)) }
	// A verified zero-based recurrence takes exactly n-1 back edges.
	// Skip interpreting its first 32 iterations only when this call
	// alone must reach the threshold. Short calls still accumulate heat.
	if f := site.function; f != nil && f.prefixState >= 0 {
		emit(0x20, 0)
		out = append(out, 0x41, hotBackEdges, 0x4b, 0x04, 0x40, 0x41, 0) // if n > 32 (unsigned)
		emit(0x24, site.heat)
		out = append(out, 0x0b)
	}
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
	// The bound and all parameters except the accumulator are invariant.
	// A parameter used as accumulator has a private copy at counter+1.
	if f := site.function; f != nil && f.prefixState >= 0 {
		for id := range f.sig.params {
			if id == f.prefixState {
				id = counter + 1
			}
			emit(0x20, id)
		}
	}
	emit(0x10, index)
	if f := site.function; f != nil {
		emit(0x24, f.enabled)
	}
	for j := len(abi.Outputs) - 1; j >= 0; j-- {
		emit(0x21, int(ids[abi.Outputs[j]]))
	}
	emit(0x22, counter)
	return append(out, 0x0d, 1, 0x0b) // retry at $dispatch, reuse the original end
}

// if 的块类型复用原函数签名，栈上的实参只求值一次。块类型索引使用有符号 LEB128。
// Both arms consume the original arguments exactly once. Block type indices use signed LEB128.
func (f *functionSite) block(out []byte, op byte) []byte {
	out = binary.AppendUvarint(append(out, op), uint64(f.typeID))
	if out[len(out)-1]&0x40 != 0 {
		out[len(out)-1] |= 0x80
		out = append(out, 0)
	}
	return out
}

func (f *functionSite) dispatch(out []byte, original uint64, mix mixCall) []byte {
	if len(mix.bound) > 0 {
		// Match the loop's unsigned heat test. A constant above the
		// threshold needs no guard. Short calls with a local bound must
		// still accumulate heat through the original loop.
		local := mix.bound[0] == 0x20
		if local {
			out = append(out, mix.bound...)
			out = append(out, 0x41, hotBackEdges, 0x4b, 0x04, 0x40)
		}
		out = binary.AppendUvarint(append(out, 0x41, 0, 0x24), uint64(f.heat))
		out = binary.AppendUvarint(append(out, 0x41, 1, 0x24), uint64(f.enabled))
		if !local {
			return f.callHost(out, mix)
		}
		out = append(out, 0x0b)
	}
	if f.reg != nil {
		out = f.block(out, 2)
		if f.reg.global {
			out = append(out, 0x23, 0)
		}
		out = binary.AppendUvarint(append(out, 0x10), uint64(f.index))
		out = append(out, 0xd, 0)
		if len(f.sig.results) > f.reg.params+1 {
			out = append(out, 0x1a)
		}
		out = binary.AppendUvarint(append(out, 0x10), original)
		return append(out, 0xb)
	}
	retry := f.kernel.UsesMemory()
	if retry {
		out = f.block(out, 2)
	}
	out = binary.AppendUvarint(append(out, 0x23), uint64(f.enabled))
	out = f.block(out, 4)
	out = f.callHost(out, mix)
	if retry {
		// 成功时分支只带回结果，失败时丢弃占位值，按原实参执行原函数。
		// On success branch with just the result. Otherwise keep the original arguments.
		out = append(out, 0x0d, 1)
		if len(f.sig.results) > len(f.sig.params)+1 {
			out = append(out, 0x1a)
		}
		out = binary.AppendUvarint(append(out, 0x10), original)
	}
	out = binary.AppendUvarint(append(out, 5, 0x10), original)
	out = append(out, 0x0b)
	if retry {
		out = append(out, 0x0b)
	}
	return out
}

// 私有函数排在全部原函数之前。原 call 和 ref.func 按同一数量平移，
// 仅在解码器报告的指令边界操作，避免改动常量、SIMD 数据或跳转表。
// Private functions precede all original functions. Relocate call and ref.func
// only at decoded instruction boundaries, never inside constants, SIMD or tables.
func (b *loopBody) rewrite(out []byte, shift, first int) []byte {
	// 数值循环互不嵌套。每次入口都从对应的全局热度重新载入计数器。
	// Disjoint numeric loops reload their own heat and can share one temporary local.
	count := min(len(b.sites), 1)
	var seed int
	var seedType byte
	if len(b.sites) == 1 {
		if f := b.sites[0].function; f != nil && f.prefixState >= 0 && f.prefixState < len(f.sig.params) {
			seed, seedType = f.prefixState, f.sig.params[f.prefixState]
			count++
		}
	}
	batchCounter := b.locals + count
	if b.batch != nil {
		count++
	}
	if count == 0 {
		out = append(out, b.original[:len(b.original)-len(b.ops)]...)
	} else {
		header := b.original
		groups, _ := header.number() // 已在 scan 中解码。Already decoded by scan.
		out = binary.AppendUvarint(out, uint64(groups)+uint64(count))
		out = append(out, header[:len(header)-len(b.ops)]...)
		for j := range count {
			typ := byte(0x7f)
			if j == 1 && seedType != 0 {
				typ = seedType
			}
			out = append(out, 1, typ)
		}
		if seedType != 0 {
			out = binary.AppendUvarint(append(out, 0x20), uint64(seed))
			out = binary.AppendUvarint(append(out, 0x21), uint64(b.locals+1))
		}
	}
	// 合并两个按字节偏移排序的列表。只复制变动点之间的连续区间。
	// Merge the two sorted offset lists, copying untouched spans in bulk.
	start, next := 0, 0
	copyFrom := -1
	span := func(out []byte, end int) []byte {
		if b.batch != nil && start <= b.repeatStart && b.repeatStart <= end {
			copyFrom = len(out) + b.repeatStart - start
		}
		if c := b.batch; c != nil && copyFrom >= 0 && start <= c.offset && c.offset < end {
			out = append(out, b.ops[start:c.offset]...)
			out = c.latch(out, batchCounter, out[copyFrom:])
			start = c.offset + 2
		}
		return append(out, b.ops[start:end]...)
	}
	refs := b.refs
	for len(refs) > 0 || next < len(b.sites) {
		if next < len(b.sites) && (len(refs) == 0 || b.sites[next].start < int(refs[0])) {
			site := b.sites[next]
			out = span(out, site.start)
			out = appendHotLoop(out, b.ops[site.start:site.offset], site, b.locals, first+next)
			start = site.offset + 2 // br_if 0
			next++
		} else {
			off := int(refs[0]) + 1
			refs = refs[1:]
			idx, n := binary.Uvarint(b.ops[off:]) // scan 已验证为 u32。Validated u32.
			var f *functionSite
			if b.ops[off-1] == 0x10 {
				f = b.direct.target(uint32(idx), b.repeated)
			}
			if f != nil {
				out = span(out, off-1)
				out = f.dispatch(out, idx+uint64(shift), b.mixes[off-1])
			} else {
				out = span(out, off)
				out = binary.AppendUvarint(out, idx+uint64(shift))
			}
			start = off + n
		}
	}
	return span(out, len(b.ops))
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

// 先为真正有直接调用者的数值循环预留入口。短函数的寄存器解释有独立预算，
// 不会挤占 JIT 的循环名额，也不需要为只通过函数表访问的函数建入口。
// Reserve direct entries for numeric loops first. Register helpers have a separate
// scan budget and never displace native loops or target table-only functions.
func (p *inlinePass) planEntries(code *hybridCode, bodies []loopBody, types []funcSignature, globals section) int {
	capacity := 256 - int(p.first) - len(code.loops)
	first := 0
	for i := range bodies {
		b := &bodies[i]
		fn := &p.funcs[i]
		if len(b.sites) == 0 {
			continue
		}
		if fn.called && len(code.functions) < capacity {
			if f := b.planFunction(types[fn.typeID]); f != nil {
				f.typeID = fn.typeID
				p.hasMix = p.hasMix || f.mix
				b.sites[0].function = f
				code.entries[first] = f
				fn.target = f
				code.functions = append(code.functions, f)
			}
		}
		first += len(b.sites)
	}
	// 只有原生入口需要就绪标志。寄存器解释器不分配客体全局变量。
	// Native entries need a readiness flag. Register helpers have no guest globals.
	native := len(code.functions)
	ng, err := globals.number()
	i32global := err == nil && ng > 0 && len(globals) > 0 && globals[0] == 0x7f
	budget, limit := 96<<10, min(capacity, len(code.functions)+48)
	for i := range bodies {
		if budget <= 0 || len(code.functions) >= limit {
			break
		}
		b, fn := &bodies[i], &p.funcs[i]
		if len(b.sites) != 0 || !fn.repeated || len(b.original) < 36 || len(b.original) > 640 {
			continue
		}
		budget -= len(b.original)
		sig := types[fn.typeID]
		reg := registerCandidate(b.original, sig)
		if reg == nil || reg.global && !i32global {
			continue
		}
		sig.results = append(append(append(section(nil), sig.params...), sig.results...), 0x7f)
		if reg.global {
			sig.params = append(append(section(nil), sig.params...), 0x7f)
		}
		f := &functionSite{reg: reg, sig: sig, typeID: fn.typeID}
		fn.target = f
		code.functions = append(code.functions, f)
	}
	return native
}

// Both the release linker and the hybrid VM decode the same original sections.
func loopSections(data []byte) (sections [13]section, ok bool) {
	if len(data) < 8 || len(data) > maxHybridBytes {
		return sections, false
	}
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		payload, err := s.block()
		if err != nil || int(id) >= len(sections) {
			return sections, false
		}
		if id != 0 {
			sections[id] = payload
		}
	}
	if !bytes.Contains(sections[10], []byte{0x03, 0x40}) || !bytes.Contains(sections[10], []byte{0x0d, 0, 0x0b}) {
		return sections, false
	}
	return sections, true
}

// instrumentLoops 只构造运行期副本。原始字节、清单摘要、权限和磁盘缓存均不改变。
// instrumentLoops produces a runtime-only copy. Original bytes, digest, grants and caches remain unchanged.
func instrumentLoops(data []byte) ([]byte, *hybridCode) {
	return planLoops(data, nil)
}

func planLoops(data []byte, validation *[]byte) ([]byte, *hybridCode) {
	sections, ok := loopSections(data)
	if !ok {
		return nil, nil
	}
	params, err := signatures(sections[1])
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
	pass := inlinePass{funcs: make([]inlineFunc, count), budget: min(len(code)/3, 64<<10), calls: 4096}
	if imp := sections[2]; len(imp) > 0 {
		if pass.first, err = imp.number(); err != nil || pass.first > 256 {
			return nil, nil
		}
	}
	for i := range bodies {
		idx, err := decl.number()
		if err != nil || uint64(idx) >= uint64(len(params)) {
			return nil, nil
		}
		if bodies[i].original, err = code.block(); err != nil {
			return nil, nil
		}
		pass.funcs[i] = inlineCandidate(bodies[i].original, params[idx].params)
		pass.funcs[i].typeID = idx
	}
	var result hybridCode
	// 函数引用的偏移只追加一次，每个函数保留自己的一段。
	// Keep disjoint spans of one append-only reference buffer.
	refs := make([]uint32, 0, len(sections[10])/64)
	for i := range bodies {
		idx := pass.funcs[i].typeID
		b := &bodies[i]
		b.refs = refs
		if b.scanCalls(params[idx].params, maxLoopSites-len(result.loops), &pass) != nil {
			return nil, nil
		}
		// 只按内联之后仍存在的直接调用选择入口。短辅助函数仅在调用者含循环时改写。
		// Use surviving direct references only. Lower register helpers in callers with loops.
		for _, off := range b.refs {
			if b.ops[off] != 0x10 {
				continue
			}
			idx, _ := binary.Uvarint(b.ops[off+1:])
			local := uint32(idx) - pass.first
			if local >= count {
				continue
			}
			f := &pass.funcs[local]
			f.called = true
			f.repeated = f.repeated || b.repeated
		}
		refs = b.refs[len(b.refs):]
		for _, site := range b.sites {
			result.loops = append(result.loops, site.kernel)
		}
	}
	if len(result.loops) == 0 || len(decl) != 0 || len(code) != 0 {
		return nil, nil
	}
	native := pass.planEntries(&result, bodies, params, sections[6])
	if native > 0 {
		if pass.hasMix {
			pass.planMixCalls(bodies)
		}
		pass.planBatches(&result, bodies, params)
	}
	shift := len(result.loops) + len(result.functions) + len(result.batches)
	types, existing, typeBase, err := extendVector(sections[1], shift)
	if err != nil {
		return nil, nil
	}
	types = append(types, existing...)
	imports, original, importCount, err := extendVector(sections[2], shift)
	if err != nil || int(importCount)+shift > 256 {
		return nil, nil
	}
	for i := range shift {
		var sig funcSignature
		if i < len(result.loops) {
			abi := result.loops[i].ABI()
			sig = funcSignature{result.entries[i].loopParams(abi.Params), abi.Results}
			if result.entries[i] != nil {
				sig.results = append(sig.results[:len(sig.results):len(sig.results)], 0x7f)
			}
		} else if i-len(result.loops) < len(result.functions) {
			f := result.functions[i-len(result.loops)]
			f.index = i
			sig = f.sig
			sig.params = f.hostParams()
		} else {
			c := result.batches[i-len(result.loops)-len(result.functions)]
			c.index = i
			sig = funcSignature{params: c.params, results: append(section{0x7f}, c.params...)}
		}
		types = appendBlock(append(types, 0x60), sig.params)
		types = appendBlock(types, sig.results)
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
	globals, prior, globalBase, err := extendVector(sections[6], len(result.loops)+native)
	if err != nil {
		return nil, nil
	}
	globals = append(globals, prior...)
	for j := range result.loops {
		if f := result.entries[j]; f != nil && f.mix {
			f.heat = int(globalBase) + j
		}
		globals = append(globals, 0x7f, 1, 0x41, 0x80-hotBackEdges, 0x0b)
	}
	for _, f := range result.functions[:native] {
		f.enabled = int(globalBase) + f.index
		globals = append(globals, 0x7f, 1, 0x41, 0, 0x0b)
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
	for i := range bodies {
		b := &bodies[i]
		if len(b.sites) == 0 && len(b.refs) == 0 {
			out = appendBlock(out, b.original)
			continue
		}
		for j := range b.sites {
			b.sites[j].heat = int(globalBase) + first + j
		}
		if len(result.functions) > 0 {
			b.direct = &pass
		}
		// 函数体和代码节一样直接写入最终缓冲区，避免为最大函数另留一份空间。
		// Emit the function into the final buffer too, then compact its size prefix.
		header := len(out)
		out = b.rewrite(append(out, 0, 0, 0, 0, 0), shift, first)
		out = appendBlock(out[:header], out[header+5:])
		first += len(b.sites)
	}
	out = appendBlock(out[:size], out[size+5:])
	if sections[11] != nil {
		out = appendBlock(append(out, 11), sections[11])
	}
	if err := checkSections(out, &moduleShape{}); err != nil {
		return nil, nil
	}
	if validation != nil {
		*validation = sharedBodies(data, bodies, &pass, len(params), globalBase)
	}
	return out, &result
}
