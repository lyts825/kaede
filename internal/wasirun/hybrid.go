package wasirun

import (
	"context"
	"fmt"
	"strconv"

	"kaede/internal/builtinjit"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// HybridStats 只记录本次运行的优化次数。一次调用可在多个原生时间片中执行。
// HybridStats covers one invocation. A single native call can span many polling intervals.
type HybridStats struct {
	Candidates int `json:"candidates"`
	Compiled   int `json:"compiled"`
	Calls      int `json:"calls"`
	Fallbacks  int `json:"fallbacks"`
}

// runHybrid 始终在原解释器内运行模块，只有已经验证的纯计算回边可以进入 JIT。
// 宿主函数只接收局部变量的副本，不能接触客体的线性内存。实例化后绝不重跑入口。
// runHybrid keeps the guest on its original interpreter and promotes only validated,
// pure back edges. Pass scalar copies, never linear memory. Never replay an instantiated guest.
func (p *program) runHybrid(ctx context.Context, config wazero.ModuleConfig, data []byte, stats *HybridStats) (err error) {
	if !builtinjit.Supported {
		return fmt.Errorf("TARGET_UNSUPPORTED: %w", builtinjit.ErrUnsupported)
	}
	if stats == nil {
		stats = &HybridStats{}
	}
	modified, loops := instrumentLoops(data)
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
	// 二次校验改写后的栈类型和索引。只有启动之前的安装失败才允许使用原模块。
	// Revalidate stack types and indices. Installation fallback is allowed only before startup.
	optimized, e := p.rt.CompileModule(ctx, modified)
	if e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stats.Fallbacks++
		return original()
	}
	defer func() {
		for _, loop := range loops {
			if e := loop.Close(); e != nil && err == nil {
				err = e
			}
		}
	}()
	var fault error
	host := p.rt.NewHostModuleBuilder(loopModule)
	for i, loop := range loops {
		ready, disabled := false, false
		fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			if !ready && !disabled {
				if e := loop.Compile(); e != nil {
					disabled = true
					stats.Fallbacks++
				} else {
					ready = true
					stats.Compiled++
				}
			}
			values := stack[:len(loop.Types())]
			if !disabled {
				stats.Calls++
				if e := loop.Run(ctx, values); e != nil {
					fault = e
					_ = mod.CloseWithExitCode(ctx, 1)
					return
				}
			}
			// 返回栈由一个状态位和原顺序的局部值组成。分配失败时原值原样返回给解释器。
			// Return a status bit followed by locals. Allocation failure resumes with unchanged values.
			copy(stack[1:], values)
			stack[0] = 0
			if disabled {
				stack[0] = 1
			}
		})
		results := append([]byte{api.ValueTypeI32}, loop.Types()...)
		host.NewFunctionBuilder().WithGoModuleFunction(fn, loop.Types(), results).Export(strconv.Itoa(i))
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
	p.mod = optimized
	_, err = p.rt.InstantiateModule(ctx, p.mod, config)
	if fault != nil {
		return fault
	}
	return err
}
