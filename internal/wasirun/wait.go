// wait.go 对 WebAssembly 原子等待指令（wait32/wait64）执行轻量改写与监听登记，确保线程组取消时能唤醒阻塞实例。
// wait.go instruments WebAssembly atomic wait instructions (wait32/wait64) with listener wrappers so blocked instances can be woken on cancellation.

package wasirun

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// waitRegistry 记录各实例执行原子等待时的地址。
// wazero 的 wait32 和 wait64 在上下文取消后仍可能永久阻塞，
// 退出时需在同一块共享内存上执行 notify。正常执行时不轮询，也不缩短应用设置的超时。
// waitRegistry tracks the memory address where each instance is executing an atomic wait.
// Because wazero's wait32 and wait64 may remain blocked after context cancellation,
// shutdown issues notify on the same shared memory. Normal execution performs no polling and never shortens app timeouts.
type waitRegistry struct {
	mu       sync.Mutex            // 保护 sleeping 映射的并发登记、删除与唤醒遍历。Guards concurrent insert, delete, and wake scans on sleeping.
	sleeping map[api.Module]uint32 // 正在原子等待中的实例与其有效内存字节地址。Instances currently waiting atomically mapped to their effective byte address.
}

// waitSite 用指令种类和静态偏移量标识可共用一个包装函数的等待点，动态基址仍由调用方传入。
// waitSite identifies a wait site sharing a wrapper function by instruction kind and static offset; the dynamic base pointer is passed by callers.
type waitSite struct {
	kind   byte   // 1 表示 memory.atomic.wait32，2 表示 memory.atomic.wait64。1 for memory.atomic.wait32, 2 for memory.atomic.wait64.
	offset uint32 // 指令携带的静态内存偏移量。Static memory offset encoded in the instruction.
}

// waitListener 只监听包装函数，将每次调用的动态参数与该函数对应的偏移量组合成等待地址。
// waitListener attaches only to wrapper functions, combining the dynamic argument with the wrapper's static offset to form the wait address.
type waitListener struct {
	registry *waitRegistry // 所属线程组的等待登记表。Owning thread group's wait registry.
	offset   uint32        // 对应包装函数的静态偏移量。Static offset associated with this wrapper function.
}

// Before 在进入原子等待前登记当前实例和有效地址，使取消处理能够定位阻塞线程。
// Before records the current instance and effective wait address prior to entering atomic wait so cancellation can locate blocked threads.
func (l waitListener) Before(ctx context.Context, m api.Module, _ api.FunctionDefinition, args []uint64, _ experimental.StackIterator) {
	r := l.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sleeping[m] = uint32(args[0]) + l.offset
}

// After 在等待正常返回后移除登记，避免退出时再次通知已结束的等待。
// After removes the registration on normal return so shutdown does not notify a completed wait.
func (l waitListener) After(_ context.Context, m api.Module, _ api.FunctionDefinition, _ []uint64) {
	l.remove(m)
}

// Abort 在包装函数异常中止时也清理登记，保持与正常返回相同的生命周期。
// Abort also cleans up the registration if the wrapper aborts abnormally, matching normal-return lifecycle semantics.
func (l waitListener) Abort(_ context.Context, m api.Module, _ api.FunctionDefinition, _ error) {
	l.remove(m)
}

// remove 在与唤醒遍历共用的锁内删除当前实例的记录。
// remove deletes the current instance entry under the same mutex used by wake scans.
func (l waitListener) remove(m api.Module) {
	r := l.registry
	r.mu.Lock()
	delete(r.sleeping, m)
	r.mu.Unlock()
}

// wake 在取消后反复通知已登记且对齐、位于内存范围内的地址，
// 直到线程组确认全部执行实例已返回。
// wake repeatedly notifies registered, aligned, in-bounds addresses after cancellation
// until the thread group confirms all executing instances have returned.
func (r *waitRegistry) wake(memory api.Module, done <-chan struct{}) {
	notify := memory.ExportedFunction("notify")
	// 监听器可能先登记，随后引擎才把线程加入等待队列。
	// 重复通知可以覆盖首次通知早于入队的时间窗口。
	// The listener may register before the engine enqueues the thread on the wait queue.
	// Periodic retries close the race window where an early notify precedes enqueueing.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		r.mu.Lock()
		for _, addr := range r.sleeping {
			// 仅向 4 字节对齐且位于当前共享内存界内的地址发 notify，避免触发对齐或越界陷阱。
			// Notify only 4-byte-aligned addresses within current shared-memory bounds to avoid alignment or out-of-bounds traps.
			if addr%4 == 0 && addr < memory.Memory().Size() {
				_, _ = notify.Call(context.Background(), uint64(addr))
			}
		}
		r.mu.Unlock()
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

// compile 在已验证的模块末尾追加私有包装函数并进行编译，保留原有类型、函数和表索引。
// 磁盘文件及描述文件绑定的原始字节都不改动。
// compile appends private wrapper functions to a validated module and compiles it while preserving original type, function, and table indices.
// Neither the file on disk nor the raw bytes bound to the manifest are modified.
func (g *threadGroup) compile(ctx context.Context, data []byte, imported uint32) error {
	modified, first, sites, err := instrumentWaits(data, imported)
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait instrumentation: %w", err)
	}
	if len(sites) == 0 {
		g.mod, err = compileNative(ctx, g.rt, data)
		return err
	}
	g.waits.sleeping = make(map[api.Module]uint32)
	factory := experimental.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) experimental.FunctionListener {
		// 导入函数和原有函数都排在包装函数之前。无符号减法下溢也会落在 sites 范围之外。
		// Imported and original functions precede the wrappers; unsigned underflow also falls outside sites bounds.
		i := def.Index() - first
		if i >= uint32(len(sites)) {
			return nil
		}
		return waitListener{&g.waits, sites[i].offset}
	})
	ctx = experimental.WithFunctionListenerFactory(ctx, factory)
	mod, err := compileNative(ctx, g.rt, modified)
	if errors.Is(err, errCompilerUnavailable) {
		return err
	}
	if err != nil {
		return fmt.Errorf("WASI_MODULE_INVALID: atomic wait wrappers: %w", err)
	}
	g.mod = mod
	return nil
}

// instrumentWaits 将 wait32 和 wait64 改为签名相同的包装函数调用，
// 返回新模块、首个包装函数索引及对应等待点。没有等待指令时返回空结果，
// 调用方直接编译原模块。
// instrumentWaits rewrites wait32 and wait64 into calls to same-signature wrapper functions,
// returning the modified module, first wrapper index, and wait sites. Returns empty results when no waits exist so callers compile the original module directly.
func instrumentWaits(data []byte, imports uint32) ([]byte, uint32, []waitSite, error) {
	var vec [11]section
	var count [11]uint32
	// 阶段 1：扫描定位类型节(1)、函数节(3)与代码节(10)的元素计数及正文切片。
	// Phase 1: locate element counts and body slices for the type (1), function (3), and code (10) sections.
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		p, err := s.block()
		if err != nil {
			return nil, 0, nil, err
		}
		if id == 1 || id == 3 || id == 10 {
			count[id], err = p.number()
			if err != nil {
				return nil, 0, nil, err
			}
			vec[id] = p
		}
	}
	// 函数索引空间先列导入函数，再列模块定义的函数。新增索引从这两部分之后开始。
	// Function index space lists imported functions first, then defined functions; wrapper indices start immediately after both.
	first := imports + count[3]
	declarations, code := vec[3], vec[10]
	indices := map[waitSite]uint32{}
	var sites []waitSite
	var bodies []byte
	unchanged := code
	// 阶段 2：逐个函数体解码并把 wait32/wait64 替换为等签名的 call <wrapperIndex>。
	// Phase 2: decode each function body and replace wait32/wait64 with equal-signature call <wrapperIndex>.
	for range count[10] {
		start := code
		body, err := code.block()
		if err != nil {
			return nil, 0, nil, err
		}
		// 没有原子指令前缀的函数体可直接跳过。命中字节也可能只是立即数，
		// 只有按指令解码后才能决定是否替换。
		// Skip bodies without any 0xfe byte outright. Hits may still be immediate bytes, so only full instruction decoding decides replacement.
		if bytes.IndexByte(body, 0xfe) < 0 {
			continue
		}
		cursor := body
		groups, err := cursor.number()
		if err != nil {
			return nil, 0, nil, err
		}
		for range groups {
			if _, err = cursor.number(); err != nil {
				return nil, 0, nil, err
			}
			if _, err = cursor.take(1); err != nil {
				return nil, 0, nil, err
			}
		}
		var rewritten []byte
		for len(cursor) > 0 {
			before := cursor
			site, err := cursor.instruction()
			if err != nil {
				return nil, 0, nil, err
			}
			if site.kind == 0 {
				continue
			}
			// 相同种类和偏移量复用包装函数，限制不同组合总数，避免改写后的模块过度膨胀。
			// Reuse wrappers for identical (kind, offset) pairs and cap distinct pairs to avoid bloating the rewritten module.
			index, ok := indices[site]
			if !ok {
				if len(sites) >= 4096 {
					return nil, 0, nil, fmt.Errorf("too many distinct wait offsets")
				}
				index = first + uint32(len(sites))
				indices[site] = index
				sites = append(sites, site)
			}
			rewritten = append(rewritten, body[:len(body)-len(before)]...)
			rewritten = binary.AppendUvarint(append(rewritten, 0x10), uint64(index))
			body = cursor
		}
		if rewritten == nil {
			continue
		}
		if bodies == nil {
			bodies = make([]byte, 0, len(vec[10])+128)
		}
		// 未修改的完整函数体连续复制。只为发生替换的函数体重新编码长度。
		// Copy unmodified function bodies contiguously; re-encode length prefixes only for rewritten bodies.
		bodies = append(bodies, unchanged[:len(unchanged)-len(start)]...)
		bodies = appendBlock(bodies, append(rewritten, body...))
		unchanged = code
	}
	if len(sites) == 0 {
		return nil, 0, nil, nil
	}
	bodies = append(bodies, unchanged...)
	// 阶段 3：为 i32/i64 两类等待在类型节末尾追加签名 (addr:i32, expected:i32|i64, timeout:i64) -> i32。
	// 使用三索引切片限制容量以免 append 覆写原始模块字节。
	// Phase 3: append wait32/wait64 signatures (addr:i32, expected:i32|i64, timeout:i64) -> i32 to the type section.
	// Use three-index slices to cap capacity so appends never overwrite original module bytes.
	vec[1] = append(vec[1][:len(vec[1]):len(vec[1])], 0x60, 3, 0x7f, 0x7f, 0x7e, 1, 0x7f, 0x60, 3, 0x7f, 0x7e, 0x7e, 1, 0x7f)
	vec[3] = declarations[:len(declarations):len(declarations)]
	for _, site := range sites {
		vec[3] = binary.AppendUvarint(vec[3], uint64(count[1])+uint64(site.kind-1))
		// 包装体：local.get 0..2; atomic.wait{32|64} align=site.kind+1（2→4 字节，3→8 字节） offset; end
		// Wrapper body: local.get 0..2; atomic.wait{32|64} align=site.kind+1 (2→4 bytes, 3→8 bytes) offset; end.
		fn := []byte{0, 0x20, 0, 0x20, 1, 0x20, 2, 0xfe, site.kind, site.kind + 1}
		fn = binary.AppendUvarint(fn, uint64(site.offset))
		bodies = appendBlock(bodies, append(fn, 0x0b))
	}
	count[1] += 2
	count[3] += uint32(len(sites))
	count[10] += uint32(len(sites))
	vec[10] = bodies
	out := make([]byte, 0, len(data)+len(sites)*24+32)
	out = append(out, data[:8]...)
	// 阶段 4：按原顺序重建各节。只有类型节、函数节和代码节需要同时更新元素个数和负载长度。
	// Phase 4: rebuild all sections in original order; only type, function, and code sections update both element counts and payload lengths.
	for s := section(data[8:]); len(s) > 0; {
		id := s[0]
		s = s[1:]
		payload, err := s.block()
		if err != nil {
			return nil, 0, nil, err
		}
		if id == 1 || id == 3 || id == 10 {
			var tmp [binary.MaxVarintLen32]byte
			n := binary.PutUvarint(tmp[:], uint64(count[id]))
			out = binary.AppendUvarint(append(out, id), uint64(n+len(vec[id])))
			out = append(out, tmp[:n]...)
			out = append(out, vec[id]...)
			continue
		}
		out = appendBlock(append(out, id), payload)
	}
	return out, first, sites, nil
}
