// limits.go 在交由 wazero 完整校验前对 WebAssembly 二进制节执行轻量级结构与资源上限预检。
// limits.go performs lightweight structural and resource-limit prechecks on WebAssembly binary sections before full wazero validation.

package wasirun

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// malformed 统一标识截断、数值溢出等二进制结构错误，区别于合法模块超出运行配额。
// malformed uniformly identifies binary structure errors such as truncation or overflow, distinct from valid modules exceeding runtime quotas.
var malformed = errors.New("WASI_MODULE_INVALID: malformed WebAssembly section")

// section 是指向尚未解析字节的游标。读取子块只截取原有切片，避免按模块声明的长度分配内存。
// section is a cursor over unparsed bytes. Reading sub-blocks only slices the original buffer to avoid allocating from declared lengths.
type section []byte

// take 检查剩余空间后推进游标，若长度越界则保持当前位置。
// take advances the cursor after verifying remaining space, leaving its position unchanged if out of bounds.
func (s *section) take(n uint32) (section, error) {
	if uint64(n) > uint64(len(*s)) {
		return nil, malformed
	}
	part := (*s)[:n]
	*s = (*s)[n:]
	return part, nil
}

// number 读取一个无符号 32 位变长整数，既限制编码长度也检查解码值是否越界。
// number reads an unsigned 32-bit LEB128 integer, bounding both encoded length and decoded range.
func (s *section) number() (uint32, error) {
	value, n := binary.Uvarint(*s)
	if n <= 0 || n > 5 || value > 0xffffffff {
		return 0, malformed
	}
	*s = (*s)[n:]
	return uint32(value), nil
}

// block 读取长度前缀并切出独立的解析范围，子结构不能越过自身边界。
// block reads a length prefix and slices an isolated parsing window so sub-structures cannot read past their boundary.
func (s *section) block() (section, error) {
	n, err := s.number()
	if err != nil {
		return nil, err
	}
	return s.take(n)
}

// moduleShape 在边界检查时收集执行计划所需信息。只用代码节估算编译工作量，
// 排除内嵌资源、名称和 DWARF 调试数据。
// moduleShape collects metadata needed for execution planning during bounds checking. Only the code section is used to estimate compile work,
// excluding embedded assets, names, and DWARF debug data.
type moduleShape struct {
	shared          ThreadRequirements // 从 env.memory 导入提取的共享内存页范围；Maximum 非零表示多线程模块。Shared-memory page limits extracted from env.memory import; non-zero Maximum indicates a threaded module.
	codeBytes       int                // 代码节正文长度（不含函数个数前缀），用于编译启发式判断。Code section body length (excluding function count prefix) used for compilation heuristics.
	functions       int                // 代码节定义的函数数量。Number of functions defined in the code section.
	functionImports uint32             // 函数导入数量，决定新增等待包装函数的起始索引。Count of imported functions, determining the starting index for wait wrapper functions.
}

// checkSections 在交给 wazero 完整校验前限制解码时的资源开销。普通导入只允许函数，
// 线程应用还可导入一块有明确上限的 env.memory。
// checkSections bounds decoding resource usage before full wazero validation. Ordinary imports allow functions only,
// while threaded applications may additionally import a single bounded shared env.memory.
func checkSections(data []byte, shape *moduleShape) error {
	shared := &shape.shared
	if len(data) < 8 || string(data[:8]) != "\x00asm\x01\x00\x00\x00" {
		return malformed
	}
	module := section(data[8:])
	for len(module) > 0 {
		id := module[0]
		module = module[1:]
		s, err := module.block()
		if err != nil {
			return err
		}
		// 自定义节、启动节和数据计数节不采用普通向量格式，不能将开头的整数当作元素数量。
		// Custom, start, and data-count sections do not use vector format, so their leading integer must not be treated as an element count.
		if id == 0 || id == 8 || id == 12 {
			continue
		}
		n, err := s.number()
		if err != nil {
			return err
		}
		if n > 65536 {
			return fmt.Errorf("WASI_RESOURCE_LIMIT: excessive section %d count", id)
		}
		switch id {
		case 2: // Import 节：限制总导入数 256，除一次共享 env.memory 外仅允许函数导入。Import section: cap total imports at 256 and allow only functions plus one shared env.memory.
			if n > 256 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: excessive imports")
			}
			for range n {
				ns, err := s.block()
				if err != nil {
					return err
				}
				name, err := s.block()
				if err != nil {
					return err
				}
				kind, err := s.take(1)
				if err != nil {
					return err
				}
				// kind=2 为内存导入；标志值 3（bit0 显式上限 | bit1 共享）同时要求共享属性和显式最大页数。
				// 记录成功后，第二个内存导入会落入下方非函数导入的拒绝分支。
				// kind=2 denotes a memory import; flags=3 (bit0 hasMax | bit1 shared) requires both shared memory and an explicit maximum.
				// Once recorded, any second memory import falls through to the non-function rejection below.
				if kind[0] == 2 && string(ns) == "env" && string(name) == "memory" && shared.Maximum == 0 {
					flags, err := s.take(1)
					if err != nil || flags[0] != 3 {
						return fmt.Errorf("WASI_IMPORT_DENIED: env.memory must be shared, 32-bit and bounded")
					}
					if shared.Minimum, err = s.number(); err != nil {
						return err
					}
					if shared.Maximum, err = s.number(); err != nil {
						return err
					}
					if shared.Minimum > shared.Maximum || shared.Maximum == 0 || shared.Maximum > maxMemoryPages {
						return fmt.Errorf("WASI_RESOURCE_LIMIT: invalid shared memory limits (maximum 64 MiB)")
					}
					continue
				}
				if kind[0] != 0 { // 仅允许函数导入（kind=0）。Only function imports (kind=0) are allowed.
					return fmt.Errorf("WASI_IMPORT_DENIED: non-function import")
				}
				shape.functionImports++
				if _, err = s.number(); err != nil {
					return err
				}
			}
		case 4: // Table 节：最多 1 张表，必须声明显式上限且不超过 65536 项。Table section: at most 1 table with an explicit maximum <= 65536 entries.
			if n > 1 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: multiple tables")
			}
			if n == 0 {
				continue
			}
			kind, err := s.take(2)
			if err != nil {
				return err
			}
			if kind[1] != 1 { // limits flags 必须为 1（显式包含 maximum）。Limits flags must be 1 (explicit maximum required).
				return fmt.Errorf("WASI_RESOURCE_LIMIT: an explicit table maximum is required")
			}
			minimum, err := s.number()
			if err != nil {
				return err
			}
			maximum, err := s.number()
			if err != nil {
				return err
			}
			if minimum > 65536 || maximum > 65536 {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: table exceeds 65536 entries")
			}
		case 5: // Memory 节：最多 1 块非共享本地内存，且不得与导入的共享内存共存。Memory section: at most 1 non-shared local memory, incompatible with imported shared memory.
			if n == 0 {
				continue
			}
			if n != 1 || shared.Maximum != 0 {
				return fmt.Errorf("WASI_MODULE_INVALID: multiple memories")
			}
			flags, err := s.take(1)
			if err != nil {
				return err
			}
			if flags[0] > 1 { // 标志位 > 1 表示共享或 64 位扩展内存，均被禁止。Flags > 1 indicate shared or 64-bit memory, both forbidden here.
				return fmt.Errorf("WASI_IMPORT_DENIED: shared memory must be imported as env.memory")
			}
			initial, err := s.number()
			if err != nil {
				return err
			}
			if initial > maxMemoryPages {
				return fmt.Errorf("WASI_RESOURCE_LIMIT: initial linear memory exceeds 64 MiB")
			}
		case 11: // Data 节：共享内存模块严禁主动数据段。Data section: active data segments are forbidden in shared-memory modules.
			if shared.Maximum != 0 {
				// 工作实例创建时不能用初始数据覆盖运行中的共享状态。仅允许被动数据段（kind=1），
				// 由 wasm-ld 生成的受保护初始化代码负责复制。
				// Instantiating worker instances must not overwrite live shared state with initial data. Only passive segments (kind=1) are permitted,
				// copied once by wasm-ld's guarded initialization code.
				for range n {
					if kind, err := s.number(); err != nil || kind != 1 {
						return fmt.Errorf("WASI_MODULE_INVALID: shared memory requires passive data segments")
					}
					if _, err := s.block(); err != nil {
						return err
					}
				}
			}
		case 10: // Code 节：记录正文体积与函数数，并约束全模块展开后的局部变量总数。Code section: record body size/function count and cap expanded local variable count.
			shape.codeBytes, shape.functions = len(s), int(n)
			// 局部变量按组压缩存储。累加展开后的变量总数，防止很短的声明触发大量分配。
			// Locals are run-length encoded in groups. Sum the expanded total to prevent compact declarations from causing huge allocations.
			var locals uint64
			for range n {
				body, err := s.block()
				if err != nil {
					return err
				}
				groups, err := body.number()
				if err != nil {
					return err
				}
				for range groups {
					count, err := body.number()
					if err != nil {
						return err
					}
					locals += uint64(count)
					if locals > 1<<20 {
						return fmt.Errorf("WASI_RESOURCE_LIMIT: too many local variables")
					}
					if _, err = body.take(1); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}
