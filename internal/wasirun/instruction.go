// instruction.go 解码 WebAssembly Core 2 与线程扩展指令流，精确定位 atomic.wait32/wait64 等待点并跳过所有立即数。
// instruction.go decodes WebAssembly Core 2 and threads-extension instruction streams to locate atomic.wait32/wait64 sites while skipping all immediates.

package wasirun

import "fmt"

// instruction 从已验证的 Core 2 加线程扩展指令流中消费一条指令，
// 只有原子等待会返回非零 kind。常量、SIMD 数据和分支表都可能包含与等待操作码相同的字节，
// 必须跳过完整立即数。
// instruction consumes one instruction from a validated Core 2 plus threads instruction stream,
// returning a non-zero kind only for atomic waits. Constants, SIMD payloads, and branch tables may contain bytes matching wait opcodes,
// so all immediates must be skipped in full.
func (s *section) instruction() (waitSite, error) {
	op := (*s)[0]
	*s = (*s)[1:]
	var site waitSite
	var err error
	read := func() uint32 {
		if err != nil {
			return 0
		}
		var n uint32
		n, err = s.number()
		return n
	}
	skip := func(n uint32) {
		if err == nil {
			_, err = s.take(n)
		}
	}
	switch {
	case op <= 1 || op == 5 || op == 0xb || op == 0xf || op == 0x1a || op == 0x1b || op >= 0x45 && op <= 0xc4 || op == 0xd1:
		// 无立即数指令：unreachable/nop/else/end/return/drop/select、Core 2 数值运算与 ref.is_null。
		// Zero-immediate instructions: unreachable/nop/else/end/return/drop/select, Core 2 numeric ops, and ref.is_null.
	case op >= 2 && op <= 4 || op == 0x41 || op == 0x42:
		// 块类型（block/loop/if）、i32.const 和 i64.const 使用有符号变长编码（最多 10 字节覆盖 i64）。
		// 这里只需要找到结束字节，无需还原数值。
		// Block types (block/loop/if), i32.const, and i64.const use signed LEB128 (up to 10 bytes for i64).
		// Only the terminating byte is needed here; the decoded value is ignored.
		for i := 0; ; i++ {
			if i == 10 || len(*s) == 0 {
				return site, malformed
			}
			b := (*s)[0]
			*s = (*s)[1:]
			if b&0x80 == 0 {
				break
			}
		}
	case op == 0xc || op == 0xd || op == 0x10 || op >= 0x20 && op <= 0x26 || op == 0x3f || op == 0x40 || op == 0xd2:
		// 单个 u32 立即数：br/br_if/call、局部/全局变量与表操作、memory.size/grow、ref.func。
		// Single u32 immediate: br/br_if/call, local/global/table ops, memory.size/grow, and ref.func.
		read()
	case op == 0xe: // br_table 分支表指令。br_table branch instruction.
		n := read()
		// 提前限制标签数不超过剩余字节数，防止伪造计数值导致无意义的空转循环。
		// Bound label count by remaining bytes up front to prevent forged counts from spinning uselessly.
		if uint64(n) > uint64(len(*s)) {
			return site, malformed
		}
		for range n {
			read()
		}
		// 分支向量之后还有一个默认目标，不计入前面的元素个数。
		// A default target follows the branch vector and is not included in n.
		read()
	case op == 0x11 || op >= 0x28 && op <= 0x3e: // call_indirect(typeidx, tableidx) 与标量内存读写(align, offset)。call_indirect and scalar memory load/store.
		read()
		read()
	case op == 0x1c: // typed select（后跟长度与值类型字节）。typed select followed by count and value types.
		skip(read())
	case op == 0x43: // f32.const（4 字节）。4-byte f32 constant.
		skip(4)
	case op == 0x44: // f64.const（8 字节）。8-byte f64 constant.
		skip(8)
	case op == 0xd0: // ref.null（1 字节引用类型）。1-byte reference type.
		skip(1)
	case op == 0xfc: // 杂项扩展指令（饱和转换与批量内存/表操作）。Miscellaneous prefix (saturating conversions and bulk memory/table ops).
		switch sub := read(); sub {
		case 0, 1, 2, 3, 4, 5, 6, 7: // 饱和数值转换（无立即数）。Saturating numeric conversions (no immediates).
		case 8, 10, 12, 14: // memory.init/copy, table.init/copy（两个索引）。Two index immediates.
			read()
			read()
		case 9, 11, 13, 15, 16, 17: // data.drop, memory.fill, elem.drop, table.grow/size/fill（单个索引）。Single index immediate.
			read()
		default:
			return site, malformed
		}
	case op == 0xfd: // SIMD 前缀，跳过各类立即数以防载荷字节被误识别为 0xfe 等待指令。SIMD prefix; skip immediates so payload bytes are not misread as 0xfe waits.
		sub := read()
		switch {
		case sub <= 11 || sub == 0x5c || sub == 0x5d: // v128 访存与 load_splat/zero（align, offset）。v128 memory ops and load_splat/zero.
			read()
			read()
		case sub == 12 || sub == 13: // v128.const, i8x16.shuffle（16 字节立即数）。16-byte immediate payload.
			skip(16)
		case sub >= 0x15 && sub <= 0x22: // extract_lane / replace_lane（1 字节通道索引）。1-byte lane index.
			skip(1)
		case sub >= 0x54 && sub <= 0x5b: // v128.load*_lane / store*_lane（align, offset, laneidx）。Memory arg plus 1-byte lane index.
			read()
			read()
			skip(1)
		}
	case op == 0xfe: // 线程原子指令前缀。Thread atomic instruction prefix.
		sub := read()
		if sub == 3 { // atomic.fence（1 字节保留零值）。1-byte reserved zero operand.
			skip(1)
		} else {
			// 先跳过对齐指数，再取静态偏移量。只有 wait32（1）和 wait64（2）需要记录等待点。
			// Skip alignment exponent first, then read static offset. Only wait32 (1) and wait64 (2) are recorded as wait sites.
			read()
			offset := read()
			if sub == 1 || sub == 2 {
				site = waitSite{kind: byte(sub), offset: offset}
			}
		}
	default:
		return site, fmt.Errorf("unexpected opcode 0x%02x", op)
	}
	return site, err
}
