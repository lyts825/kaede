// host_limits.go 封装 WASI Preview 1 宿主模块的白名单导出、单次参数边界检查与累计宿主工作量计量。
// host_limits.go wraps WASI Preview 1 host module exports with an allowlist, per-call argument bounds checks, and cumulative host work metering.

package wasigen

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// 限制一次 WASI 调用传入的向量、缓冲区和路径长度，并为整次执行累计宿主工作量。
// 错误值按 Preview 1 的 errno 返回给模块。
// Bound vector, buffer, and path lengths per WASI call and accumulate total host work across the run;
// errors are returned to the module as Preview 1 errnos.
const (
	maxHostWork      = 1 << 20      // 单次生成允许的累计宿主工作量上限 / Cumulative host-work budget allowed per generator run.
	maxHostIOVecs    = 1024         // 单次 scatter/gather 调用最多允许的 iovec 项数 / Maximum iovec entries per scatter/gather call.
	maxHostBuffer    = maxFileBytes // 单次读写、随机生成或截断请求的最大字节数（16 MiB） / Maximum byte size for a single read/write, random_get, or truncate call (16 MiB).
	maxHostDirBuffer = 1 << 20      // 单次 fd_readdir 缓冲区上限（1 MiB） / Maximum buffer size for a single fd_readdir call (1 MiB).
	maxHostPath      = 4096         // 单次路径参数或目录名缓冲区上限（4 KiB） / Maximum length for a path argument or directory-name buffer (4 KiB).
	wasiErrnoTooBig  = 1            // WASI Preview 1 E2BIG（请求或累计预算超限） / WASI Preview 1 E2BIG (request or cumulative budget exceeded).
	wasiErrnoFault   = 21           // WASI Preview 1 EFAULT（客体内存缺失或越界） / WASI Preview 1 EFAULT (missing or out-of-bounds guest memory).
	wasiErrnoIntr    = 27           // WASI Preview 1 EINTR（宿主上下文已取消） / WASI Preview 1 EINTR (host context canceled).
	wasiErrnoNosys   = 52           // WASI Preview 1 ENOSYS（不允许实际调用的接口） / WASI Preview 1 ENOSYS (stubbed interface disallowed at runtime).
)

// instantiateGeneratorWASI 仅用获准的 Preview 1 函数创建宿主模块。
// 在运行时处理客体缓冲区前检查参数并计量，
// 通过函数表发起的间接调用也会经过同一层检查。
// instantiateGeneratorWASI builds the host module with only allowlisted Preview 1 functions,
// validating arguments and metering before guest buffers are processed so indirect calls through tables are covered too.
func instantiateGeneratorWASI(ctx context.Context, runtime wazero.Runtime, quota *runQuota) error {
	// 先在临时命名空间编译标准 Preview 1 导出以复用其函数签名与底层实现，完成后立即释放模板。
	// Compile the stock Preview 1 exports in a temporary namespace to reuse their signatures and implementations, then release it.
	stock := runtime.NewHostModuleBuilder("kaede-wasi-preview1-template")
	wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(stock)
	compiled, err := stock.Compile(ctx)
	if err != nil {
		return err
	}
	defer compiled.Close(context.Background())

	host := runtime.NewHostModuleBuilder(wasi_snapshot_preview1.ModuleName)
	exports := compiled.ExportedFunctions()
	// 仅把白名单函数重新导出到正式 Preview 1 模块，统一套上工作量与取消校验包装。
	// Re-export only allowlisted functions into the real Preview 1 module, wrapping each with work-budget and cancellation checks.
	for _, name := range slices.Sorted(maps.Keys(exports)) {
		if !permittedWASIFunction(name) {
			continue
		}
		def := exports[name]
		implementation, ok := def.GoFunction().(api.GoModuleFunction)
		if !ok {
			return fmt.Errorf("WASI_MODULE_INVALID: unsupported host implementation for %s", name)
		}
		results := def.ResultTypes()
		wrapper := api.GoModuleFunc(func(ctx context.Context, guest api.Module, stack []uint64) {
			if errno := hostWorkErrno(ctx, quota, guest, name, stack); errno != 0 {
				// 除无返回值的 proc_exit 外，Preview 1 接口均以 stack[0] 返回 errno。
				// Every Preview 1 call except proc_exit (no return value) reports its errno in stack[0].
				if len(results) != 0 {
					stack[0] = errno
				}
				return
			}
			// SDK 35 的标准流锁回退路径即使在单线程下也会引用 poll_oneoff。
			// 允许链接该导入，调用时返回未实现，避免等待宿主时钟或描述符。
			// The WASI SDK 35 stdio lock fallback imports poll_oneoff even when single-threaded;
			// allow linking it but return ENOSYS at runtime so it never waits on host clocks or descriptors.
			if name == "poll_oneoff" {
				stack[0] = wasiErrnoNosys
				return
			}
			implementation.Call(ctx, guest, stack)
		})
		host.NewFunctionBuilder().WithGoModuleFunction(wrapper, def.ParamTypes(), results).Export(name)
	}
	_, err = host.Instantiate(ctx)
	return err
}

// hostWorkErrno 将上下文取消、单次超限与累计超限转换成 WASI 错误码，
// 记录超限状态以阻止最终输出被接受。
// hostWorkErrno converts context cancellation, per-call limits, and cumulative exhaustion into WASI errnos,
// latching quota.exceeded so final outputs are rejected.
func hostWorkErrno(ctx context.Context, quota *runQuota, guest api.Module, name string, stack []uint64) uint64 {
	if ctx.Err() != nil {
		return wasiErrnoIntr
	}
	if quota.exceeded {
		return wasiErrnoTooBig
	}
	cost, errno := generatorHostWork(ctx, guest, name, stack)
	if errno == wasiErrnoTooBig || cost > maxHostWork-quota.hostWork {
		quota.exceeded = true
		return wasiErrnoTooBig
	}
	quota.hostWork += cost
	return errno
}

// generatorHostWork 根据各宿主调用的参数位置估算本次处理的字节数或向量数量，
// 未涉及缓冲区的普通调用按固定成本计量。
// generatorHostWork estimates byte or vector work from each host call's stack arguments,
// charging a fixed unit cost for calls that do not touch buffers.
func generatorHostWork(ctx context.Context, guest api.Module, name string, stack []uint64) (uint64, uint64) {
	switch name {
	case "fd_read", "fd_write", "fd_pread", "fd_pwrite":
		// stack[1] 为 iovec 数组偏移，stack[2] 为向量条数。
		// stack[1] is the iovec array offset and stack[2] is the vector count.
		return ioVectorWork(ctx, guest.Memory(), uint32(stack[1]), uint32(stack[2]))
	case "fd_readdir":
		// stack[2] 为接收目录项的缓冲区字节长度。
		// stack[2] is the byte length of the buffer receiving directory entries.
		cost, errno := hostBufferWork(uint64(uint32(stack[2])), maxHostDirBuffer)
		// 即使客体提供空缓冲区，读取目录也可能遍历虚拟文件清单，需在字节数之外限制重复调用。
		// Even with an empty buffer, reading a directory may scan the virtual manifest, so add maxFileCount to bound repeated calls.
		return cost + maxFileCount, errno
	case "fd_prestat_dir_name", "path_create_directory":
		// stack[2] 为路径缓冲区或名称长度。
		// stack[2] is the path buffer or directory-name length.
		return hostBufferWork(uint64(uint32(stack[2])), maxHostPath)
	case "path_open", "path_filestat_get":
		// stack[3] 为路径字节长度。
		// stack[3] is the path byte length.
		return hostBufferWork(uint64(uint32(stack[3])), maxHostPath)
	case "random_get":
		// stack[1] 为请求的随机字节数。
		// stack[1] is the requested number of random bytes.
		return hostBufferWork(uint64(uint32(stack[1])), maxHostBuffer)
	case "fd_filestat_set_size":
		// stack[1] 为 64 位目标文件大小，直接按完整 uint64 校验以免高位被截断。
		// stack[1] is the 64-bit target file size; validate the full uint64 to avoid truncating high bits.
		return hostBufferWork(stack[1], maxHostBuffer)
	case "args_get":
		// 按参数个数与字节总上限固定计费，避免逐指针扫描客体内存。
		// Charge a fixed ceiling based on max argument count and bytes instead of scanning guest pointers one by one.
		return 1 + maxArguments + (maxArgumentBytes+63)/64, 0
	default:
		return 1, 0
	}
}

// hostBufferWork 先检查单次请求上限，再收取固定调用成本和向上取整的每 64 字节成本。
// hostBufferWork enforces the per-call limit and charges a fixed call cost plus one unit per 64 bytes (rounded up).
func hostBufferWork(size, limit uint64) (uint64, uint64) {
	if size > limit {
		return 0, wasiErrnoTooBig
	}
	return 1 + (size+63)/64, 0
}

// ioVectorWork 限制向量数量，再读取客体内存中的 iovec 表。逐项累计长度并检查总量，
// 防止分散请求绕过字节上限。
// ioVectorWork caps vector count, reads the guest iovec table, and sums entry lengths against maxHostBuffer
// so scattered requests cannot bypass byte limits.
func ioVectorWork(ctx context.Context, memory api.Memory, offset, count uint32) (uint64, uint64) {
	if count > maxHostIOVecs {
		return 0, wasiErrnoTooBig
	}
	cost := 1 + uint64(count)
	if memory == nil {
		return cost, wasiErrnoFault
	}
	// 上面已限制 count <= maxHostIOVecs，因此 count*8 不会在 uint32 内溢出。
	// count <= maxHostIOVecs above guarantees count*8 cannot overflow uint32.
	vectors, ok := memory.Read(offset, count*8)
	if !ok {
		return cost, wasiErrnoFault
	}
	var bytes uint64
	// 每项是两个小端 32 位整数，第二个才是长度，使用更宽的累加器避免总和回绕。
	// Each entry is two little-endian uint32 values where the second is length; accumulate in uint64 to prevent wraparound.
	for i := 4; i < len(vectors); i += 8 {
		if ctx.Err() != nil {
			return cost, wasiErrnoIntr
		}
		bytes += uint64(binary.LittleEndian.Uint32(vectors[i : i+4]))
		if bytes > maxHostBuffer {
			return 0, wasiErrnoTooBig
		}
	}
	return cost + (bytes+63)/64, 0
}
