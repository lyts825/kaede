// prepared.go 管理构建与运行/测试阶段之间移交的预校验 Wasm 模块缓存及其资源预算。
// prepared.go manages the handoff cache of pre-validated Wasm modules between build and run/test phases along with its resource budget.

package wasirun

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/tetratelabs/wazero"
)

// program 保存已验证但尚未运行的代码。
// 此时没有挂载目录、应用环境、用户内存或打开的应用句柄。
// program holds validated code that has not yet been executed.
// At this stage there are no mounted directories, app environment, user memory, or open handles.
type program struct {
	hybrid   *hybridPlan           // 本次运行独占的并行校验副本。Private to this run.
	rt       wazero.Runtime        // 初始为解释器运行时；单线程编译执行时会在 translate 中替换。Initially the interpreter runtime; replaced by translate during single-threaded native execution.
	mod      wazero.CompiledModule // 已编译的应用模块；线程模块在 prepare 末尾置 nil 仅保留 rt 的 WASI 导出。Compiled application module; set to nil for threaded modules in prepare while keeping rt's WASI exports.
	shape    moduleShape           // 节预检阶段采集的代码规模与导入统计。Code size and import statistics collected during section prechecks.
	manifest Manifest              // 校验阶段从原始模块字节推导出的清单。Manifest derived from raw module bytes during validation.
}

// close 用独立上下文释放整个运行时，即使原命令已取消也能执行清理。
// close releases the entire runtime with an independent background context so cleanup runs even after command cancellation.
func (p *program) close() error {
	err := p.rt.Close(context.Background())
	if p.hybrid != nil {
		return errors.Join(err, p.hybrid.close())
	}
	return err
}

// PreparedModules 在同一条命令的构建和运行或测试阶段间移交校验结果。
// 每个运行时只有一个所有者，命令结束时统一关闭未取走的模块，包括跳过的测试。零值可用。
// PreparedModules hands off validation results between the build and run/test phases of the same command.
// Each runtime has a single owner, and unconsumed modules (including skipped tests) are closed when the command finishes. Zero value is ready to use.
type PreparedModules struct {
	// Set before first use for an explicit hybrid run. Only interpreter
	// modules are prepared. The guest and JIT still start after authorization.
	Hybrid   bool
	mu       sync.Mutex          // 保护 programs 与 bytes 的并发访问。Guards concurrent access to programs and bytes.
	programs map[string]*program // 键为原始模块 SHA-256 摘要，每个条目至多被 take 一次。Keyed by raw module SHA-256 digest; each entry may be taken at most once.
	bytes    int                 // 当前生命周期内已接纳的原始字节总数（上限 2 MiB，仅 Close 归零）。Cumulative raw bytes admitted in this lifetime (2 MiB cap, reset only by Close).
	pending  map[string]*prepareCall
}

// Only immutable metadata crosses the wait boundary. The runtime is
// handed to one consumer by take, never to the waiting callers.
type prepareCall struct {
	done     chan struct{}
	manifest Manifest
	err      error
	retry    bool
}

const maxPreparedBytes = 2 << 20

// take 按摘要取出并删除模块，将关闭责任移交调用方。累计字节数保留到 Close，
// 限制整个保留周期内接纳的字节总量。
// take retrieves and removes a module by digest, transferring close ownership to the caller. Cumulative bytes persist until Close
// to cap total bytes admitted over the entire retention period.
func (s *PreparedModules) take(hash string) *program {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.programs[hash]
	delete(s.programs, hash)
	return p
}

// Close 逐一关闭剩余模块并合并错误，清空索引和累计字节数。已移交给执行方的运行时不受影响。
// Close closes all remaining modules, joins any errors, and clears the map and byte counter. Runtimes already handed off to execution are unaffected.
func (s *PreparedModules) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for _, p := range s.programs {
		err = errors.Join(err, p.close())
	}
	s.programs = nil
	s.pending = nil // Older calls must close their own runtimes after a reset.
	s.bytes = 0
	return err
}

// retainLocked 由调用方持锁，在数量和字节预算内保留摘要唯一的模块。预算与工作区测试数量无关，
// 未保留的模块下次执行时走与独立 kaede-vm 相同的校验路径。
// retainLocked keeps uniquely digested modules within count and byte budgets independent of workspace test count;
// unretained modules follow the same validation path as standalone kaede-vm on next run.
func (s *PreparedModules) retainLocked(p *program, size int) bool {
	key := p.manifest.SHA256
	// 最多缓存 4 个模块且累计字节不超过 2 MiB；已存在相同摘要时不覆盖，防止泄露旧 runtime。
	// Cache at most 4 modules totaling 2 MiB; do not overwrite an existing digest so the old runtime is not leaked.
	if len(s.programs) >= 4 || s.bytes+size > maxPreparedBytes || s.programs[key] != nil {
		return false
	}
	if s.programs == nil {
		s.programs = make(map[string]*program)
	}
	s.programs[key] = p
	s.bytes += size
	return true
}

// Describe 读取文件并按解释器模式验证，不提前生成本机代码。
// 接收者为 nil 时仅返回描述信息，不保留运行时。
// Describe reads a file and validates it in interpreter mode without generating native code ahead of time.
// When the receiver is nil, it returns only the manifest without retaining the runtime.
func (s *PreparedModules) Describe(ctx context.Context, file string) (Manifest, error) {
	data, err := readFile(file, MaxModuleSize)
	if err != nil {
		return Manifest{}, err
	}
	return s.DescribeBytes(ctx, data)
}

// DescribeBytes 校验已有模块字节，由校验过程计算摘要，避免为检查模块再创建临时文件。
// DescribeBytes validates in-memory module bytes and computes the digest during validation without creating temporary files.
func (s *PreparedModules) DescribeBytes(ctx context.Context, data []byte) (Manifest, error) {
	return s.describe(ctx, data, "")
}

// describe 接收可选的已核实摘要。未移交给缓存的运行时立即关闭，关闭失败也随描述信息返回。
// describe accepts an optional pre-verified digest. Any runtime not retained in the cache is closed immediately, returning any close error alongside the manifest.
func (s *PreparedModules) describe(ctx context.Context, data []byte, hash string) (Manifest, error) {
	if s == nil || len(data) > MaxModuleSize {
		p, err := prepare(ctx, data, hash)
		if err != nil {
			return Manifest{}, err
		}
		return p.manifest, p.close()
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	// A caller-provided name or digest cannot certify these bytes.
	hash = digest(data)
	for {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		s.mu.Lock()
		if prior := s.programs[hash]; prior != nil {
			s.mu.Unlock()
			return cloneDescription(prior.manifest), nil
		}
		if call := s.pending[hash]; call != nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return Manifest{}, ctx.Err()
			case <-call.done:
				if err := ctx.Err(); err != nil {
					return Manifest{}, err
				}
				if call.retry {
					continue
				}
				return cloneDescription(call.manifest), call.err
			}
		}
		if s.pending == nil {
			s.pending = make(map[string]*prepareCall)
		}
		call := &prepareCall{done: make(chan struct{})}
		s.pending[hash] = call
		s.mu.Unlock()
		return s.prepareOnce(ctx, data, hash, call)
	}
}

func (s *PreparedModules) prepareOnce(ctx context.Context, data []byte, hash string, call *prepareCall) (Manifest, error) {
	defer close(call.done)
	// Do not start an extra compiler worker from a build task.
	p, err := prepareRun(ctx, data, hash, s.Hybrid && len(data) <= maxPreparedBytes, false)
	if err == nil {
		err = ctx.Err()
	}
	s.mu.Lock()
	retained := false
	if s.pending[hash] == call {
		delete(s.pending, hash)
		if err == nil {
			retained = s.retainLocked(p, len(data))
		}
	}
	s.mu.Unlock()
	if p != nil && !retained {
		err = errors.Join(err, p.close())
	}
	call.err = err
	if err != nil {
		// A canceled owner does not cancel other callers.
		call.retry = ctx.Err() != nil
		return Manifest{}, err
	}
	call.manifest = p.manifest
	return cloneDescription(call.manifest), nil
}

// 校验得到的 manifest 在移交和关闭时保持不变。调用方可能补写构建信息，
// 因此每次返回都要复制可变的导入表和线程约束。
func cloneDescription(m Manifest) Manifest {
	// 构建器会补写描述信息，复制其中可变的切片和指针，避免外部改动影响后续核验依据。
	// Builders enrich the manifest, so clone mutable slices and pointers to avoid external mutations affecting subsequent verification.
	m.Imports = slices.Clone(m.Imports)
	if m.Threads != nil {
		threads := *m.Threads
		m.Threads = &threads
	}
	return m
}
