// meter_binary.go 实现 WebAssembly 二进制模块的预检解析器与沙箱规模限制，
// 防止伪造的大向量计数在编译或计量前触发过量分配。
// meter_binary.go implements the WebAssembly binary preflight parser and sandbox size caps
// to prevent crafted vector counts from causing excessive allocation before compilation or metering.

package wasigen

import (
	"bytes"
	"errors"
	"fmt"
)

// 在运行时解析和分配内存前，分别限制模块大小、执行结构数量和改写后的代码体积。
// Cap module size, structural counts, and rewritten code volume before the runtime parses or allocates memory.
const (
	meterInputBytes  = 4 << 20   // 原始模块字节上限（4 MiB） / Maximum raw input module size (4 MiB).
	meterOutputBytes = 8 << 20   // 注入计量代码后的模块字节上限（8 MiB） / Maximum instrumented module size (8 MiB).
	meterMemoryPages = 1024      // 线性内存页数上限（64 MiB，每页 64 KiB） / Maximum linear memory pages (64 MiB at 64 KiB/page).
	meterTableSize   = 16 << 10  // 单张引用表最大表项数（16384） / Maximum entries in a single reference table (16384).
	meterTableCount  = 4         // 模块最多允许的表数量 / Maximum number of tables allowed in a module.
	meterFunctions   = 4096      // 模块最多允许定义的函数数量 / Maximum number of defined functions allowed.
	meterTypes       = 2048      // 类型节最多允许的函数签名数量 / Maximum number of function signatures in the type section.
	meterGlobals     = 1024      // 原始模块最多允许的全局变量数量 / Maximum number of globals in the original module.
	meterSegments    = 1024      // 元素段、数据段及数据计数的最大段数 / Maximum count for element segments, data segments, and data count.
	meterLocalCount  = 1024      // 单个函数局部变量组数与展开总数上限 / Maximum local groups and expanded locals per function.
	meterLocalTotal  = 64 << 10  // 全模块展开后的局部变量总数上限（65536） / Maximum expanded locals across the entire module (65536).
	meterCodeBytes   = 256 << 10 // 单个函数体最大原始字节数（256 KiB） / Maximum raw byte size per function body (256 KiB).
	meterOps         = 100_000   // 模块内累计可执行指令数上限 / Maximum cumulative executable instructions in a module.
)

// wasmHeader 包含 WebAssembly 魔数和版本号，改写结果也必须保留相同文件头。
// wasmHeader holds the WebAssembly magic bytes and version 1 header preserved in instrumented output.
const wasmHeader = "\x00asm\x01\x00\x00\x00"

// 按 WebAssembly 二进制格式的标准节编号排列。编号零留给自定义节，
// 插入新节时还要遵循实际布局顺序。
// Standard WebAssembly binary section IDs; ID 0 is reserved for custom sections
// and injected sections must follow canonical ordering.
const (
	wasmTypeSection      = iota + 1 // 类型节 / Type section (ID 1).
	wasmImportSection               // 导入节 / Import section (ID 2).
	wasmFunctionSection             // 函数节 / Function section (ID 3).
	wasmTableSection                // 表节 / Table section (ID 4).
	wasmMemorySection               // 内存节 / Memory section (ID 5).
	wasmGlobalSection               // 全局节 / Global section (ID 6).
	wasmExportSection               // 导出节 / Export section (ID 7).
	wasmStartSection                // 启动节（沙箱禁止） / Start section (ID 8, forbidden by sandbox).
	wasmElementSection              // 元素节 / Element section (ID 9).
	wasmCodeSection                 // 代码节 / Code section (ID 10).
	wasmDataSection                 // 数据节 / Data section (ID 11).
	wasmDataCountSection            // 数据计数节 / Data count section (ID 12).
)

// meterSection 保存通过预检的标准节编号与原始正文，改写时只重新生成需要变化的节。
// meterSection stores a preflight-validated standard section ID and its raw body so only modified sections are regenerated.
type meterSection struct {
	id   byte   // 标准节编号（1..12） / Standard section ID (1..12).
	body []byte // 去除节编号与长度前缀后的原始正文 / Raw section payload without ID or size prefix.
}

// meterReader 用剩余字节切片表示读取位置，统一保留首个解析错误，
// 让后续字段读取不会覆盖失败原因。
// meterReader tracks the read position via the remaining byte slice and latches the first parse error
// so subsequent reads never mask the original failure.
type meterReader struct {
	data []byte // 尚未消费的剩余字节视图 / Remaining unread byte slice.
	err  error  // 首次触发的解析或限额错误（粘性保留） / Sticky first parse or limit error.
}

// reject 只记录第一次违规，避免截断或越界引起的后续错误淹没真实原因。
// reject records only the first violation so cascading truncation or bounds errors do not hide the root cause.
func (r *meterReader) reject(reason string) {
	if r.err == nil {
		r.err = errors.New(reason)
	}
}

// take 检查剩余长度后消费一段字节，发生错误时不继续推进读取位置。
// take checks remaining length and consumes size bytes, leaving the cursor stationary once an error is recorded.
func (r *meterReader) take(size uint32) []byte {
	if r.err != nil {
		return nil
	}
	if uint64(size) > uint64(len(r.data)) {
		r.reject("truncated WASM binary")
		return nil
	}
	data := r.data[:size]
	r.data = r.data[size:]
	return data
}

// next 消费单个字节。失败时返回零占位，调用方通过累计错误区分真实的零值与截断输入。
// next consumes one byte, returning 0 on error; callers inspect the latched error to distinguish zero from truncation.
func (r *meterReader) next() byte {
	if data := r.take(1); data != nil {
		return data[0]
	}
	return 0
}

// u32 读取最多五字节的无符号 LEB128 数，最后一字节仅允许低四位有效。
// u32 decodes an unsigned LEB128 integer of at most 5 bytes, allowing only the low 4 bits in the final byte.
func (r *meterReader) u32() uint32 {
	var value uint32
	for shift := range 5 {
		low := r.next()
		// 第 5 字节只能携带低 4 位（4*7+4=32）且不得再置续位 0x80。
		// The 5th byte may carry only 4 bits (4*7+4=32) and must not set the continuation bit 0x80.
		if shift == 4 && low > 0x0f {
			r.reject("invalid WASM u32 encoding")
			return 0
		}
		value |= uint32(low&0x7f) << (7 * shift)
		if low < 0x80 {
			return value
		}
	}
	return value
}

// signed 在限定字节数内跳过有符号立即数，完整的数值与类型合法性仍由运行时验证。
// signed skips a signed LEB128 immediate within maxBytes; full value and type validation is left to the runtime.
func (r *meterReader) signed(maxBytes int) {
	for range maxBytes {
		if r.next() < 0x80 {
			return
		}
	}
	r.reject("invalid WASM signed integer encoding")
}

// count 解码向量数量并在进入循环前检查预算，超限后返回零防止继续按异常数量遍历。
// count decodes a vector length and checks limit before looping, returning 0 on overflow to prevent runaway iteration.
func (r *meterReader) count(limit uint32) uint32 {
	value := r.u32()
	if value > limit {
		r.reject("WASM vector exceeds the sandbox limit")
		return 0
	}
	return value
}

// finish 检查本节或函数是否恰好读完，拒绝解析器未能解释的尾部字节。
// finish verifies that the section or function body was fully consumed, rejecting trailing unexplained bytes.
func (r *meterReader) finish() error {
	if r.err == nil && len(r.data) != 0 {
		r.reject("unexpected trailing WASM section or function bytes")
	}
	return r.err
}

// referenceType 只接受当前解释器支持的函数引用和外部引用类型。
// referenceType accepts only funcref and externref supported by the interpreter.
func (r *meterReader) referenceType() byte {
	value := r.next()
	if value != 0x70 && value != 0x6f {
		r.reject("unsupported WASM reference type")
	}
	return value
}

// valueType 检查声明中的数值和引用类型，排除当前计量实现未支持的向量等类型。
// valueType validates numeric and reference value types, excluding types such as SIMD vectors unsupported by metering.
func (r *meterReader) valueType() {
	switch r.next() {
	case 0x7f, 0x7e, 0x7d, 0x7c, 0x70, 0x6f:
	default:
		r.reject("unsupported WASM value type")
	}
}

// limits 核验初始值和可选最大值，最大值缺省时补上沙箱上限，显式值更小时沿用较严格的限制。
// limits validates minimum and optional maximum limits, defaulting omitted maxima to maxInitial and keeping tighter explicit caps.
func (r *meterReader) limits(maxInitial uint32) (uint32, uint32) {
	flags := r.u32()
	// 仅接受 0（无显式上限）与 1（含显式上限），排除共享内存等扩展标志。
	// Accept only flags 0 (no maximum) and 1 (explicit maximum), rejecting extensions such as shared memory.
	if flags > 1 {
		r.reject("unsupported WASM table or memory limits")
	}
	minimum := r.count(maxInitial)
	maximum := maxInitial
	if flags == 1 {
		declared := r.u32()
		if declared < minimum {
			r.reject("WASM table or memory maximum is below its minimum")
		}
		maximum = min(declared, maxInitial)
	}
	return minimum, maximum
}

// constantExpr 识别 Core 2 支持的初始化指令及其结束标记。
// 指令类型、索引和使用位置由运行时在改写前验证。
// constantExpr parses Core 2 initializer instructions and their end opcode;
// types, indices, and context validity are verified by the runtime prior to rewriting.
func (r *meterReader) constantExpr() {
	switch r.next() {
	case 0x41: // i32.const
		r.signed(5)
	case 0x42: // i64.const
		r.signed(10)
	case 0x43: // f32.const
		r.take(4)
	case 0x44: // f64.const
		r.take(8)
	case 0x23, 0xd2: // global.get, ref.func
		r.u32()
	case 0xd0: // ref.null
		r.referenceType()
	default:
		r.reject("unsupported WASM constant expression")
	}
	if r.next() != 0x0b { // end 结束符 / end opcode
		r.reject("invalid WASM constant expression terminator")
	}
}

// meterLayout 保存待改写的标准节和原始全局变量总数，后者也是计量全局变量可用的首个索引。
// meterLayout holds the standard sections to rewrite and the original global count (also the first index for injected globals).
type meterLayout struct {
	sections []meterSection // 按出现顺序保存的非自定义标准节 / Non-custom standard sections in order of appearance.
	globals  uint32         // 原始模块定义的全局变量总数 / Total number of globals declared by the original module.
}

// validateMeterInput 在运行时验证原始模块前限制各结构的规模，
// 防止仅靠伪造的巨大向量计数就在执行前触发过量分配。
// validateMeterInput bounds structural counts before runtime compilation
// so forged vector lengths cannot trigger excessive allocation ahead of execution.
func validateMeterInput(module []byte) error {
	_, err := parseMeterLayout(module)
	return err
}

// parseMeterLayout 顺序预检模块结构，按节类型限制向量和函数体规模，
// 并验证每一节都被完整消费。
// parseMeterLayout sequentially preflights module structure, capping vectors and function bodies per section type
// and verifying every section is completely consumed.
func parseMeterLayout(module []byte) (meterLayout, error) {
	if len(module) > meterInputBytes || !bytes.HasPrefix(module, []byte(wasmHeader)) {
		return meterLayout{}, fmt.Errorf("invalid WASM header or module exceeds %d bytes", meterInputBytes)
	}
	layout := meterLayout{}
	reader := meterReader{data: module[len(wasmHeader):]}
	var seen [wasmDataCountSection + 1]bool
	var instructions, locals uint32
	for sections := 0; len(reader.data) != 0 && reader.err == nil; sections++ {
		if sections >= 64 {
			return meterLayout{}, fmt.Errorf("too many WASM sections")
		}
		id := reader.next()
		size := reader.u32()
		body := reader.take(size)
		if reader.err != nil {
			break
		}
		// 自定义节不参与执行，其中的代码偏移可能在改写后失效，因此检查名称边界后不再转写。
		// Custom sections do not execute and may contain offsets invalidated by rewriting, so validate their name length and drop them.
		if id == 0 {
			custom := meterReader{data: body}
			custom.take(custom.count(1024))
			if custom.err != nil {
				return meterLayout{}, custom.err
			}
			continue
		}
		if id > wasmDataCountSection || seen[id] {
			return meterLayout{}, fmt.Errorf("unsupported or repeated WASM section %d", id)
		}
		seen[id] = true
		// 不允许模块在实例化阶段自动启动，宿主必须先确认计数器可访问，再调用 WASI 入口。
		// Forbid automatic execution during instantiation; the host must verify counter access before calling _start.
		if id == wasmStartSection {
			return meterLayout{}, fmt.Errorf("WASM Core start section is forbidden; export the WASI _start function")
		}
		section := meterReader{data: body}
		// 注意：节的严格递增顺序由后续 wazero 编译阶段核验；此处按标准顺序读取并校验各节上限。
		// Note: strict ascending section order is verified later by wazero compilation; here we parse and cap each section.
		switch id {
		case wasmTypeSection:
			preflightTypes(&section)
		case wasmImportSection:
			preflightImports(&section)
		case wasmFunctionSection:
			for range section.count(meterFunctions) {
				section.u32()
			}
		case wasmTableSection:
			for range section.count(meterTableCount) {
				section.referenceType()
				section.limits(meterTableSize)
			}
		case wasmMemorySection:
			for range section.count(1) {
				section.limits(meterMemoryPages)
			}
		case wasmGlobalSection:
			layout.globals = section.count(meterGlobals)
			for range layout.globals {
				section.valueType()
				if section.next() > 1 {
					section.reject("unsupported WASM global mutability")
				}
				section.constantExpr()
			}
		case wasmExportSection:
			preflightExports(&section, layout.globals)
		case wasmElementSection:
			preflightElements(&section)
		case wasmCodeSection:
			preflightCode(&section, layout.globals, &instructions, &locals)
		case wasmDataSection:
			preflightData(&section)
		case wasmDataCountSection:
			section.count(meterSegments)
		}
		if err := section.finish(); err != nil {
			return meterLayout{}, fmt.Errorf("WASM section %d: %w", id, err)
		}
		layout.sections = append(layout.sections, meterSection{id: id, body: body})
	}
	if err := reader.finish(); err != nil {
		return meterLayout{}, err
	}
	return layout, nil
}

// preflightTypes 检查函数类型向量，分别限制每个签名中的参数和返回值数量。
// preflightTypes validates the function-type vector, capping parameter and result counts per signature.
func preflightTypes(r *meterReader) {
	for range r.count(meterTypes) {
		if r.next() != 0x60 { // functype 标签 / functype tag
			r.reject("unsupported WASM function type")
		}
		for range r.count(128) { // 参数最多 128 个 / at most 128 parameters
			r.valueType()
		}
		for range r.count(32) { // 返回值最多 32 个 / at most 32 results
			r.valueType()
		}
	}
}

// preflightImports 限制模块名、导入名与导入数量，只允许函数导入。
// 具体宿主函数在编译原模块后另行核对。
// preflightImports bounds module/import names and import count while permitting only function imports;
// specific host functions are checked after compiling the original module.
func preflightImports(r *meterReader) {
	for range r.count(128) {
		r.take(r.count(1024))
		r.take(r.count(1024))
		if r.next() != 0 {
			r.reject("only WASM function imports are allowed")
		}
		r.u32()
	}
}

// preflightExports 禁止占用计量导出的保留名称，原模块导出的全局索引也必须处于原始范围内。
// preflightExports forbids claiming the reserved fuel export name and ensures exported global indices stay within original bounds.
func preflightExports(r *meterReader, globals uint32) {
	for range r.count(4096) {
		name := r.take(r.count(1024))
		if bytes.Equal(name, []byte(meterFuelExport)) {
			r.reject("WASM module uses the reserved fuel export")
		}
		kind := r.next()
		if kind > 3 { // 0=func, 1=table, 2=mem, 3=global
			r.reject("unsupported WASM export kind")
		}
		index := r.u32()
		if kind == 3 && index >= globals {
			r.reject("WASM global export is outside the original global space")
		}
	}
}

// preflightElements 按标志区分表索引、偏移初始化式及元素表示，跨段累计元素数量，
// 防止拆段绕开上限。
// preflightElements parses table indices, offset expressions, and element encodings by flag bits,
// summing element counts across segments so splitting cannot bypass the cap.
func preflightElements(r *meterReader) {
	var elements uint32
	for range r.count(meterSegments) {
		// Core 2 元素段 flags（0..7）按位区分：
		// bit0=1 为被动/声明段（无偏移表达式）；bit1=1 且 bit0=0（即 2 或 6）含显式表索引；
		// bit2=1 元素以常量表达式编码并显式给出引用类型，否则为函数索引（非 0 时 elemkind 必为 0）。
		// Core 2 element segment flags (0..7) encode:
		// bit0=1 passive/declarative (no offset expr); bit1=1 & bit0=0 (2 or 6) explicit table index;
		// bit2=1 constant-expression elements with explicit reftype, else function indices (elemkind must be 0 when flags!=0).
		flags := r.u32()
		if flags > 7 {
			r.reject("unsupported WASM element segment")
		}
		if flags == 2 || flags == 6 {
			r.u32()
		}
		if flags&1 == 0 {
			r.constantExpr()
		}
		if flags != 0 && flags != 4 {
			if flags&4 != 0 {
				r.referenceType()
			} else if r.next() != 0 {
				r.reject("unsupported WASM element kind")
			}
		}
		// 跨段累计上限为 65536 个元素。
		// Cumulative cap across all element segments is 65536 entries.
		count := r.count((64 << 10) - elements)
		elements += count
		for range count {
			if flags&4 == 0 {
				r.u32()
			} else {
				r.constantExpr()
			}
		}
	}
}

// preflightData 解析主动或被动数据段的索引和偏移字段，在声明的字节范围内跳过载荷。
// preflightData parses active and passive data segment indices and offset expressions, skipping declared payload bytes.
func preflightData(r *meterReader) {
	for range r.count(meterSegments) {
		switch r.u32() {
		case 0: // 主动默认内存段（仅含偏移表达式） / Active default-memory segment (offset expression only).
			r.constantExpr()
		case 1: // 被动数据段 / Passive data segment.
		case 2: // 主动显式内存索引段（含内存索引与偏移表达式） / Active explicit-memory segment (memory index and offset expression).
			r.u32()
			r.constantExpr()
		default:
			r.reject("unsupported WASM data segment")
		}
		r.take(r.count(meterInputBytes))
	}
}
