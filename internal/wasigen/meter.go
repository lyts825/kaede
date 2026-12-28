// meter.go 对已校验的 WebAssembly 模块进行执行计量插桩，注入燃料计数器全局变量、
// 上限表/内存最大值并重写指令体。
// meter.go instruments validated WebAssembly modules for execution metering by injecting fuel counter globals,
// bounding table/memory maxima, and rewriting function bodies.

package wasigen

import "fmt"

// 新增的全局变量通过保留名称导出给宿主。所有位均为一的值专门表示超出执行预算，
// 不能用作普通初始额度。
// The added global counter is exported to the host under a reserved name; the all-ones value uniquely marks
// budget exhaustion and cannot be used as an initial budget.
const (
	meterFuelExport    = "__kaede_wasi_fuel_v1" // 宿主读取预算余额的保留全局导出名，原模块不得占用 / Reserved global export name read by the host; forbidden in original modules.
	fuelExhaustedValue = ^uint64(0)           // 全 1（i64 视图下为 -1），专用于标记预算耗尽陷阱 / All-ones sentinel (-1 as i64) marking a fuel-exhaustion trap.
)

// meterState 记录计量改写后供宿主读取的全局计数器名称，
// 以便在陷阱发生后区分预算耗尽和其他执行错误。
// meterState records the exported global counter name produced by instrumentation
// so the host can distinguish fuel exhaustion from other runtime traps.
type meterState struct {
	fuelGlobal string // 导出给宿主读取燃料余额的全局变量名 / Name of the exported global storing remaining fuel.
}

// instrumentModule 在运行时已验证的原始模块上添加执行计量。
// 把计数器和临时变量追加到原全局表末尾，
// 保留所有原索引。原客体代码无法引用这两项新增状态，计数器导出仅供宿主读取。
// instrumentModule adds execution metering to a validated raw module by appending the counter and scratch globals
// after existing globals, preserving all original indices so guest code cannot reference them.
func instrumentModule(module []byte, budget uint64) ([]byte, meterState, error) {
	// 拒绝零预算与耗尽哨兵值，避免未执行前就被误判为超限。
	// Reject zero and the exhaustion sentinel so execution cannot appear exhausted before starting.
	if budget == 0 || budget == fuelExhaustedValue {
		return nil, meterState{}, fmt.Errorf("invalid WASM execution budget")
	}
	layout, err := parseMeterLayout(module)
	if err != nil {
		return nil, meterState{}, err
	}
	m := newMeterCode(layout.globals)
	output := append(make([]byte, 0, len(module)), wasmHeader...)
	var globals, exports bool
	// 在遇到相应节或更靠后的节时补入全局变量和导出，原节若存在则扩展其向量，避免重复写节。
	// Insert globals and exports when reaching their section ID or a later section, extending existing vectors to avoid duplicate sections.
	for _, section := range layout.sections {
		if !globals && section.id >= wasmGlobalSection {
			globals = true
			var original []byte
			if section.id == wasmGlobalSection {
				original = section.body
			}
			output = appendMeterSection(output, wasmGlobalSection, appendMeterGlobals(original, budget))
		}
		if !exports && section.id >= wasmExportSection {
			exports = true
			var original []byte
			if section.id == wasmExportSection {
				original = section.body
			}
			output = appendMeterSection(output, wasmExportSection, appendMeterExport(original, layout.globals))
		}
		switch section.id {
		case wasmGlobalSection, wasmExportSection:
			continue
		case wasmTableSection, wasmMemorySection:
			section.body = boundMeterLimits(section.id, section.body)
		case wasmCodeSection:
			section.body, err = m.rewriteCode(section.body)
			if err != nil {
				return nil, meterState{}, err
			}
		}
		output = appendMeterSection(output, section.id, section.body)
		if len(output) > meterOutputBytes {
			return nil, meterState{}, fmt.Errorf("instrumented WASM module exceeds %d bytes", meterOutputBytes)
		}
	}
	// 若原模块缺失全局节或导出节（或最大节号排在其前），循环结束后仍需补写对应节。
	// Append missing global or export sections after the loop when no section with an equal or higher ID existed.
	if !globals {
		output = appendMeterSection(output, wasmGlobalSection, appendMeterGlobals(nil, budget))
	}
	if !exports {
		output = appendMeterSection(output, wasmExportSection, appendMeterExport(nil, layout.globals))
	}
	return output, meterState{fuelGlobal: meterFuelExport}, nil
}

// appendWasmU32 以无符号 LEB128 编码写入节长度、索引或向量元素数，
// 每个字节携带七位有效数据。
// appendWasmU32 appends an unsigned LEB128-encoded section size, index, or vector count with 7 payload bits per byte.
func appendWasmU32(out []byte, value uint32) []byte {
	for value >= 0x80 {
		out = append(out, byte(value)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

// appendWasmI64 使用有符号 LEB128 编码 i64 常量，
// 只有剩余位与当前字节的符号位一致时才停止。
// appendWasmI64 appends a signed LEB128-encoded i64 constant, terminating once the remaining bits match the current byte's sign bit.
func appendWasmI64(out []byte, value int64) []byte {
	for {
		low := byte(value & 0x7f)
		value >>= 7
		// 剩余高位均为 0 且当前字节符号位（第 6 位）为 0，或高位均为 -1 且符号位为 1 时方可终止。
		// Stop only when remaining upper bits are 0 with sign bit 0, or -1 with sign bit 1.
		if value == 0 && low&0x40 == 0 || value == -1 && low&0x40 != 0 {
			return append(out, low)
		}
		out = append(out, low|0x80)
	}
}

// appendMeterSection 用改写后正文的实际长度重新编码节头，再附上该节的完整正文。
// appendMeterSection re-encodes the section header using the rewritten body length and appends the body bytes.
func appendMeterSection(out []byte, id byte, body []byte) []byte {
	out = appendWasmU32(append(out, id), uint32(len(body)))
	return append(out, body...)
}

// incrementWasmVector 扩展已校验向量的计数并保留原始元素字节。
// 原节缺失时直接生成新增元素的计数。
// incrementWasmVector bumps the element count of a validated vector while preserving original element bytes,
// or emits only the added count when the original section is absent.
func incrementWasmVector(original []byte, extra uint32) []byte {
	if len(original) == 0 {
		return appendWasmU32(nil, extra)
	}
	r := meterReader{data: original}
	count := r.u32()
	out := appendWasmU32(make([]byte, 0, len(original)+32), count+extra)
	return append(out, r.data...)
}

// appendMeterGlobals 追加可变 i64 预算与可变 i32 临时值，
// 临时值用来保存批量指令的栈顶操作数。
// appendMeterGlobals appends a mutable i64 fuel counter and a mutable i32 scratch global
// used to hold the top-of-stack operand for bulk instructions.
func appendMeterGlobals(original []byte, budget uint64) []byte {
	out := incrementWasmVector(original, 2)
	out = append(out, 0x7e, 0x01, 0x42) // 可变 i64，i64.const / mutable i64, i64.const
	out = appendWasmI64(out, int64(budget))
	// 结束计数器的初始化表达式，再将批量操作的临时变量初始化为零。
	// Terminate the counter init expression, then initialize the bulk-operation scratch global to zero.
	return append(out, 0x0b, 0x7f, 0x01, 0x41, 0, 0x0b)
}

// appendMeterExport 将预算计数器按保留名称导出，供运行时在命令结束后查询。
// appendMeterExport exports the fuel counter global under the reserved name so the host can read it after execution.
func appendMeterExport(original []byte, index uint32) []byte {
	out := appendWasmU32(incrementWasmVector(original, 1), uint32(len(meterFuelExport)))
	out = append(out, meterFuelExport...)
	return appendWasmU32(append(out, 3), index) // 全局导出类型 / global export kind
}

// boundMeterLimits 保留已核实的初始大小，
// 为每张表和线性内存显式写出经沙箱上限约束的最大值。
// boundMeterLimits preserves validated initial sizes and explicitly encodes sandbox-capped maxima for every table and memory.
func boundMeterLimits(section byte, original []byte) []byte {
	r := meterReader{data: original}
	count := r.u32()
	out := appendWasmU32(nil, count)
	for range count {
		maximum := uint32(meterMemoryPages)
		if section == wasmTableSection {
			out = append(out, r.referenceType())
			maximum = meterTableSize
		}
		minimum, maximum := r.limits(maximum)
		// 标志位 1 表示显式同时编码 minimum 和 maximum，避免无上限表或内存在运行时任意增长。
		// Flag 1 explicitly encodes both minimum and maximum so tables and memories cannot grow unboundedly at runtime.
		out = appendWasmU32(append(out, 1), minimum)
		out = appendWasmU32(out, maximum)
	}
	return out
}

// meterCode 按成本类型保存可复用的计量指令片段，index 是新增预算全局变量的索引。
// meterCode caches reusable instrumentation bytecode snippets by cost class, where index is the injected fuel global index.
type meterCode struct {
	index uint32                        // 新增燃料计数器全局索引；index+1 为批量操作临时 i32 变量 / Global index of the fuel counter; index+1 is the i32 scratch global for bulk ops.
	fuel  [meterTableEntries + 1][]byte // 按 meterCost 下标缓存的扣费指令字节（meterStructural 为空） / Metering bytecode cached by meterCost (empty for meterStructural).
}

// newMeterCode 预先编码计量逻辑。普通指令消耗一个单位，批量操作还要按长度付费，
// 结构分隔符不扣费。
// newMeterCode pre-encodes metering snippets: normal ops cost one unit, bulk ops charge extra based on length,
// and structural delimiters are free.
func newMeterCode(index uint32) meterCode {
	m := meterCode{index: index}
	readFuel := appendWasmU32([]byte{0x23}, index) // global.get 读取燃料 / global.get fuel
	writeFuel := appendWasmU32([]byte{0x24}, index)
	// 预算不足时先写入全一位的耗尽标记再触发陷阱，避免把客体自身触发的陷阱误判为超限。
	// On exhaustion, store the all-ones sentinel before trapping so guest-initiated traps are never misclassified as out-of-fuel.
	trap := appendWasmU32([]byte{0x04, 0x40, 0x42, 0x7f, 0x24}, index) // if; i64.const -1; global.set
	trap = append(trap, 0x00, 0x0b)                                    // unreachable; end
	unit := append(append([]byte{}, readFuel...), 0x50)                // i64.eqz
	unit = append(unit, trap...)
	unit = append(unit, readFuel...)
	unit = append(unit, 0x42, 0x01, 0x7d) // i64.const 1; i64.sub
	unit = append(unit, writeFuel...)
	m.fuel[meterUnit] = unit
	readSize := appendWasmU32([]byte{0x23}, index+1)
	writeSize := appendWasmU32([]byte{0x24}, index+1)
	for cost := meterMemoryBytes; cost <= meterTableEntries; cost++ {
		// 按无符号 32 位零扩展为 i64，防止原长度被解释为负数或后续加法溢出。
		// Zero-extend i32 to i64 so lengths are never treated as negative or overflow subsequent arithmetic.
		size := append(append([]byte{}, readSize...), 0xad) // i64.extend_i32_u
		switch cost {
		case meterMemoryBytes:
			// 批量访问内存按每 64 字节加收一个单位，不足 64 字节也算一份。
			// Charge one extra unit per 64 bytes of bulk memory access, rounding partial chunks up.
			size = append(size, 0x42, 0x3f, 0x7c, 0x42, 0x06, 0x88) // (size + 63) >> 6
		case meterMemoryGrow:
			// 每页为 64 KiB，按 64 字节折算，一页增加 1024 个单位。
			// Each 64 KiB page equals 1024 units at 64 bytes per unit.
			size = append(size, 0x42, 0x0a, 0x86) // size << 10
		case meterTableEntries:
			// 操作表时每个表项额外消耗一个单位。
			// Charge one extra unit per table entry touched.
		}
		// 栈约定：进入时栈顶为原 i32 长度。先扣基础 1 单位并把长度暂存入临时全局变量，
		// 用无符号比较确认余额足够再扣减附加成本，最后把原 i32 长度压回栈顶供真实指令使用。
		// Stack contract: top is the original i32 length. Charge the base unit, stash length in the scratch global,
		// verify remaining fuel with unsigned comparison, subtract extra cost, and push length back for the real instruction.
		charge := append(append([]byte{}, unit...), writeSize...)
		charge = append(charge, readFuel...)
		charge = append(charge, size...)
		charge = append(charge, 0x54) // i64.lt_u
		charge = append(charge, trap...)
		charge = append(charge, readFuel...)
		charge = append(charge, size...)
		charge = append(charge, 0x7d) // i64.sub
		charge = append(charge, writeFuel...)
		m.fuel[cost] = append(charge, readSize...)
	}
	return m
}

// rewriteCode 保留每个函数的局部变量声明，在指令前插入相应计量片段，
// 检查扩展后大小再重写函数体长度。
// rewriteCode preserves each function's local declarations, prepends metering bytecode before instructions,
// enforces the expanded module size cap, and re-encodes function body lengths.
func (m meterCode) rewriteCode(code []byte) ([]byte, error) {
	reader := meterReader{data: code}
	count := reader.u32()
	out := appendWasmU32(nil, count)
	for range count {
		original := reader.take(reader.u32())
		body := meterReader{data: original}
		// 保留函数开头原样的局部变量声明，仅对后续指令体插入计量片段。
		// Keep leading local declarations untouched and only instrument the instruction body that follows.
		readMeterLocals(&body)
		locals := original[:len(original)-len(body.data)]
		modified := append(make([]byte, 0, len(original)), locals...)
		err := walkMeterInstructions(&body, m.index, func(instruction []byte, cost meterCost) error {
			// 额外预留 5 字节给改写后函数体长度的 u32 LEB128 前缀。
			// Reserve 5 extra bytes for the rewritten body's u32 LEB128 length prefix.
			if len(out)+len(modified)+len(m.fuel[cost])+len(instruction)+5 > meterOutputBytes {
				return fmt.Errorf("instrumented WASM code exceeds %d bytes", meterOutputBytes)
			}
			modified = append(modified, m.fuel[cost]...)
			modified = append(modified, instruction...)
			return nil
		})
		if err != nil {
			return nil, err
		}
		out = appendWasmU32(out, uint32(len(modified)))
		out = append(out, modified...)
	}
	return out, reader.finish()
}
