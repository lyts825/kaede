// meter_op.go 解码 WebAssembly 函数体中的局部变量与指令边界，为预检和插桩改写提供统一的指令遍历与成本分类。
// meter_op.go decodes locals and instruction boundaries in WebAssembly function bodies, providing shared traversal and cost classification for preflight and instrumentation.

package wasigen

import "fmt"

// meterCost 区分不独立执行的结构标记、固定成本指令以及按字节、页或表项另行计费的指令。
// meterCost distinguishes non-executable structural delimiters, fixed-cost ops, and instructions billed dynamically by bytes, pages, or table entries.
type meterCost uint8

// 计量器根据指令类别决定是否追加扣费代码。涉及动态长度的操作需要在运行时读取实际参数，
// 不能都按固定成本结算。
// The meter picks instrumentation code from the cost class; dynamically sized ops must inspect runtime operands rather than charging a flat fee.
const (
	meterStructural   meterCost = iota // else/end 等结构分隔符，不插入扣费也不计入 meterOps / Structural delimiters such as else/end: no charge and excluded from meterOps.
	meterUnit                          // 固定消耗 1 个预算单位的普通指令 / Regular instruction costing a flat 1 fuel unit.
	meterMemoryBytes                   // 基础 1 单位 + 按栈顶字节数每 64 字节向上取整加收 / Base 1 unit plus 1 per 64 bytes (rounded up) from stack top.
	meterMemoryGrow                    // 基础 1 单位 + 按新增页数每页 1024 单位加收 / Base 1 unit plus 1024 units per grown page.
	meterTableEntries                  // 基础 1 单位 + 按栈顶表项数每项 1 单位加收 / Base 1 unit plus 1 unit per table entry from stack top.
)

// readMeterLocals 按组读取局部变量声明，同时约束组数和各组展开后的总变量数。
// readMeterLocals parses grouped local declarations while capping both group count and expanded local count.
func readMeterLocals(r *meterReader) uint32 {
	var total uint32
	for range r.count(meterLocalCount) {
		total += r.count(meterLocalCount - total)
		r.valueType()
	}
	return total
}

// preflightCode 限制每个函数的字节数，跨函数累计局部变量与可执行指令，
// 避免大量小函数共同超过预算。
// preflightCode caps each function body size and accumulates locals and executable instructions across functions
// so many small functions cannot exceed module budgets together.
func preflightCode(section *meterReader, globals uint32, instructions, locals *uint32) {
	for range section.count(meterFunctions) {
		body := meterReader{data: section.take(section.count(meterCodeBytes))}
		*locals += readMeterLocals(&body)
		if *locals > meterLocalTotal {
			section.reject("WASM function locals exceed the module limit")
			return
		}
		err := walkMeterInstructions(&body, globals, func(_ []byte, cost meterCost) error {
			if cost != meterStructural {
				*instructions++
				if *instructions > meterOps {
					return fmt.Errorf("WASM executable instruction count exceeds %d", meterOps)
				}
			}
			return nil
		})
		if err != nil {
			section.reject(err.Error())
			return
		}
	}
}

// walkMeterInstructions 按指令边界遍历函数体，向回调提供含立即数的原始字节与成本类别，
// 供预检及改写共用。
// walkMeterInstructions iterates a function body on instruction boundaries, passing raw bytes (with immediates) and cost class to visit
// for both preflight and rewriting.
func walkMeterInstructions(r *meterReader, globals uint32, visit func([]byte, meterCost) error) error {
	// 函数体本身也占一层。嵌套块各自消耗 end，深度回到零才应到达本函数末尾。
	// The function body itself counts as depth 1; nested blocks each consume an end, reaching 0 at function exit.
	depth := 1
	for depth > 0 && r.err == nil {
		remaining := r.data
		op := r.next()
		cost := r.meterInstruction(op, globals)
		if r.err != nil {
			return r.err
		}
		switch op {
		case 0x02, 0x03, 0x04: // block, loop, if
			depth++
			if depth > 1024 {
				return fmt.Errorf("WASM control nesting exceeds the sandbox limit")
			}
		case 0x0b: // end
			depth--
		}
		// remaining 与当前 r.data 的差值即为本条指令的操作码及全部立即数字节。
		// The difference between remaining and current r.data is this instruction's opcode plus all immediate bytes.
		if err := visit(remaining[:len(remaining)-len(r.data)], cost); err != nil {
			return err
		}
	}
	return r.finish()
}

// meterMemoryIndex 生成器只支持默认线性内存，所有显式内存索引都必须为零。
// meterMemoryIndex enforces that all explicit memory indices are 0 since only the default linear memory is supported.
func (r *meterReader) meterMemoryIndex() {
	if r.u32() != 0 {
		r.reject("only the default WASM memory is allowed")
	}
}

// meterInstruction 按操作码消费相应立即数并确定计量类型，未知指令直接拒绝，
// 避免后续解析错位。
// meterInstruction consumes immediates and classifies metering cost for an opcode, rejecting unknown opcodes immediately
// to prevent parser desynchronization.
func (r *meterReader) meterInstruction(op byte, globals uint32) meterCost {
	switch {
	case op == 0x05 || op == 0x0b: // else, end
		return meterStructural
	case op == 0x00 || op == 0x01 || op == 0x0f || op == 0x1a || op == 0x1b || op == 0xd1:
		// unreachable, nop, return, drop, select, ref.is_null
	case op >= 0x02 && op <= 0x04: // block, loop, if（blocktype 按 s33 有符号变长整数最多 5 字节） / blocktype is s33 (up to 5 bytes)
		r.signed(5)
	case op == 0x0c || op == 0x0d || op == 0x10: // br, br_if, call
		r.u32()
	case op == 0x0e: // br_table（分支向量上限 4096，另加末尾 1 个默认目标） / up to 4096 targets plus 1 default target
		for range r.count(4096) {
			r.u32()
		}
		r.u32()
	case op == 0x11: // call_indirect（typeidx, tableidx）
		r.u32()
		r.u32()
	case op == 0x1c: // typed select（最多包含 1 个值类型） / at most 1 value type
		for range r.count(1) {
			r.valueType()
		}
	case op >= 0x20 && op <= 0x22 || op == 0x25 || op == 0x26 || op == 0xd2:
		// local.get, local.set, local.tee, table.get, table.set, ref.func
		r.u32()
	case op == 0x23 || op == 0x24: // global.get, global.set
		// 按改写前的上界检查，防止客体访问稍后附加的预算与临时变量。
		// Check against the pre-rewrite count so guest code cannot access the injected fuel or scratch globals.
		if r.u32() >= globals {
			r.reject("WASM global access is outside the original global space")
		}
	case op >= 0x28 && op <= 0x3e: // 标量内存读写（align 指数不得超过 3，即最大 8 字节对齐） / scalar memory ops (align exponent <= 3, max 8-byte align)
		if r.u32() > 3 {
			r.reject("unsupported WASM memory alignment")
		}
		r.u32()
	case op == 0x3f: // memory.size
		r.meterMemoryIndex()
	case op == 0x40: // memory.grow
		r.meterMemoryIndex()
		return meterMemoryGrow
	case op == 0x41: // i32.const
		r.signed(5)
	case op == 0x42: // i64.const
		r.signed(10)
	case op == 0x43: // f32.const
		r.take(4)
	case op == 0x44: // f64.const
		r.take(8)
	case op >= 0x45 && op <= 0xc4: // Core 2 数值指令 / Core 2 numeric instructions
	case op == 0xd0: // ref.null
		r.referenceType()
	case op == 0xfc: // 扩展杂项指令前缀；0xfd（SIMD）与 0xfe（原子线程）会落入 default 被拒绝 / misc prefix; 0xfd (SIMD) and 0xfe (threads) fall through and are rejected
		return r.meterMiscInstruction()
	default:
		r.reject(fmt.Sprintf("unsupported WASM opcode 0x%02x", op))
	}
	return meterUnit
}

// meterMiscInstruction 解码 0xfc 前缀的数值转换与批量操作，
// 按栈顶长度所代表的字节数或表项数选择附加计量。
// meterMiscInstruction decodes 0xfc-prefixed saturating conversions and bulk operations,
// selecting extra metering based on bytes or table entries on the stack.
func (r *meterReader) meterMiscInstruction() meterCost {
	switch op := r.u32(); op {
	case 0, 1, 2, 3, 4, 5, 6, 7: // 饱和数值转换（无立即数） / saturating numeric conversions (no immediates)
	case 8: // memory.init（dataidx, memidx）
		r.u32()
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 9, 13, 16: // data.drop, elem.drop, table.size（单个索引） / single index operand
		r.u32()
	case 10: // memory.copy（dstMemidx, srcMemidx）
		r.meterMemoryIndex()
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 11: // memory.fill（memidx）
		r.meterMemoryIndex()
		return meterMemoryBytes
	case 12, 14: // table.init（elemidx, tableidx）, table.copy（dstTableidx, srcTableidx）
		r.u32()
		r.u32()
		return meterTableEntries
	case 15, 17: // table.grow（tableidx）, table.fill（tableidx）
		r.u32()
		return meterTableEntries
	default:
		r.reject(fmt.Sprintf("unsupported WASM 0xfc instruction %d", op))
	}
	return meterUnit
}
