package wasirun

import (
	"context"
	"fmt"
	"runtime"
	"strconv"

	"kaede/internal/builtinjit"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// HybridStats 只记录本次运行的优化次数。一次调用可在多个原生时间片中执行。
// HybridStats covers one invocation. A single native call can span many polling intervals.
type HybridStats struct {
	Candidates int `json:"candidates"`
	Compiled   int `json:"compiled"`
	Calls      int `json:"calls"`
	Fallbacks  int `json:"fallbacks"`
}

// 并行时两份校验各用一个解释器。此处不安装宿主函数，不实例化应用，也不分配可执行页。
// Parallel validation uses independent interpreters. No host functions, guest instances or executable pages.
type hybridPlan struct {
	own   wazero.Runtime
	mod   wazero.CompiledModule
	loops []*builtinjit.WasmLoop
}

func (opt Options) parallelHybrid() bool {
	return opt.Engine == Hybrid && builtinjit.Supported && opt.CompilerWorkers != 1 && runtime.GOMAXPROCS(0) > 1
}

func (h *hybridPlan) compile(ctx context.Context, data []byte, rt wazero.Runtime) {
	modified, loops := instrumentLoops(data)
	if len(loops) == 0 || ctx.Err() != nil {
		return
	}
	h.loops = loops
	if rt == nil {
		cfg := wazero.NewRuntimeConfigInterpreter().WithMemoryLimitPages(maxMemoryPages).WithCloseOnContextDone(true)
		rt = wazero.NewRuntimeWithConfig(ctx, cfg)
		h.own = rt
	}
	// 只有副本校验成功才使用它。否则回退到原始模块。
	// A rejected copy leaves the original interpreter module available.
	if mod, err := rt.CompileModule(ctx, modified); err == nil {
		h.mod = mod
	}
}

func (h *hybridPlan) close() error {
	if h.own != nil {
		return h.own.Close(context.Background())
	}
	return nil
}

// runHybrid 用解释器运行模块，只将经校验的数值计算和连续数组循环交给 JIT。
// 机器码只接收数值和经虚拟机校验的数组副本。实例化后绝不重跑入口。
// runHybrid promotes only validated numeric and contiguous array loops.
// Native code sees copies only. Never replay an instantiated guest.
func (p *program) runHybrid(ctx context.Context, config wazero.ModuleConfig, data []byte, stats *HybridStats) (err error) {
	if !builtinjit.Supported {
		return fmt.Errorf("TARGET_UNSUPPORTED: %w", builtinjit.ErrUnsupported)
	}
	if stats == nil {
		stats = &HybridStats{}
	}
	variant := p.hybrid
	if variant == nil {
		variant = &hybridPlan{}
		variant.compile(ctx, data, p.rt)
	}
	loops := variant.loops
	stats.Candidates = len(loops)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	original := func() error {
		_, e := p.rt.InstantiateModule(ctx, p.mod, config)
		return e
	}
	if len(loops) == 0 {
		return original()
	}
	if variant.mod == nil {
		stats.Fallbacks++
		return original()
	}
	rt := p.rt
	if variant.own != nil {
		rt = variant.own
		if _, e := wasi_snapshot_preview1.Instantiate(ctx, rt); e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			stats.Fallbacks++
			return original()
		}
	}
	defer func() {
		for _, loop := range loops {
			if e := loop.Close(); e != nil && err == nil {
				err = e
			}
		}
	}()
	var fault error
	host := rt.NewHostModuleBuilder(loopModule)
	for i, loop := range loops {
		ready, disabled := false, false
		abi := loop.ABI()
		var values []uint64
		fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			if !ready && !disabled {
				values = make([]uint64, len(loop.Types()))
				if e := loop.Compile(); e != nil {
					disabled = true
					stats.Fallbacks++
				} else {
					ready = true
					stats.Compiled++
				}
			}
			for p, j := range abi.Inputs {
				values[j] = stack[p]
			}
			retry := disabled
			if !disabled {
				var read func(uint32, uint32) ([]byte, bool)
				if loop.ReadsArray() {
					if memory := mod.Memory(); memory != nil {
						read = memory.Read
					}
				}
				stats.Calls++
				done, e := loop.Run(ctx, values, read)
				if !done && e == nil {
					stats.Fallbacks++
					retry = true
				}
				if e != nil {
					fault = e
					_ = mod.CloseWithExitCode(ctx, 1)
					return
				}
			}
			// 返回栈由一个状态位和原顺序的局部值组成。回退时将下一轮所需的值交还解释器。
			// Return a status bit followed by locals. Resume from the last completed iteration on fallback.
			for p, j := range abi.Outputs {
				stack[p+1] = values[j]
			}
			stack[0] = 0
			if retry {
				stack[0] = 1
			}
		})
		host.NewFunctionBuilder().WithGoModuleFunction(fn, abi.Params, abi.Results).Export(strconv.Itoa(i))
	}
	if _, e := host.Instantiate(ctx); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stats.Fallbacks++
		return original()
	}
	if err = p.mod.Close(ctx); err != nil {
		return err
	}
	_, err = rt.InstantiateModule(ctx, variant.mod, config)
	if fault != nil {
		return fault
	}
	return err
}
