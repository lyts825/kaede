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

// HybridStats 以原数值循环为单位统计编译。批量执行按逻辑调用计数，
// 不把寄存器解释或内部的取消检查计作 JIT 调用。
// Count compiled source sites and logical calls, including calls in a batch.
// Register interpretation and internal cancellation polls do not count as JIT calls.
type HybridStats struct {
	Candidates int `json:"candidates"`
	Compiled   int `json:"compiled"`
	Calls      int `json:"calls"`
	Fallbacks  int `json:"fallbacks"`
}

// 并行时两份校验各用一个解释器。此处不安装宿主函数，不实例化应用，也不分配可执行页。
// Parallel validation uses independent interpreters. No host functions, guest instances or executable pages.
type hybridPlan struct {
	own  wazero.Runtime
	mod  wazero.CompiledModule
	wasi wazero.CompiledModule
	*hybridCode
}

func (opt Options) parallelHybrid() bool {
	return opt.Engine == Hybrid && builtinjit.Supported && opt.CompilerWorkers != 1 && runtime.GOMAXPROCS(0) > 1
}

func (h *hybridPlan) compile(ctx context.Context, data []byte, rt wazero.Runtime) {
	modified, code := instrumentLoops(data)
	h.build(ctx, modified, code, rt)
}

func (h *hybridPlan) build(ctx context.Context, modified []byte, code *hybridCode, rt wazero.Runtime) {
	if code == nil || ctx.Err() != nil {
		return
	}
	h.hybridCode = code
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

// 内层循环或调用它的外层循环达到阈值后，才编译该函数。同一热点只计一次。
// Either the inner latch or its caller must be hot. Count the shared site once.
func (f *functionSite) prepare(stats *HybridStats) bool {
	if !f.tried {
		f.tried = true
		if f.kernel.Compile() == nil {
			f.ready = true
			stats.Compiled++
		}
	}
	return f.ready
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
	stats.Candidates = 0
	if ctx.Err() != nil {
		return ctx.Err()
	}
	original := func() error {
		// The description used for joint validation was closed in
		// prepareRun. Only the original bytes can be a fallback.
		if p.mod == nil {
			var err error
			p.mod, err = p.rt.CompileModule(ctx, data)
			if err != nil {
				return err
			}
		}
		if variant.wasi != nil {
			if _, e := wasi_snapshot_preview1.Instantiate(ctx, p.rt); e != nil {
				return e
			}
		}
		_, e := p.rt.InstantiateModule(ctx, p.mod, config)
		return e
	}
	if variant.hybridCode == nil {
		return original()
	}
	loops := variant.loops
	stats.Candidates = len(loops)
	if variant.mod == nil {
		stats.Fallbacks++
		return original()
	}
	rt := p.rt
	if variant.own != nil {
		rt = variant.own
	}
	if variant.wasi != nil {
		if _, e := rt.InstantiateModule(ctx, variant.wasi, wazero.NewModuleConfig()); e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			stats.Fallbacks++
			return original()
		}
	}
	defer func() {
		for _, c := range variant.batches {
			for _, b := range c.paths {
				if b != nil {
					if e := b.Close(); e != nil && err == nil {
						err = e
					}
				}
			}
		}
		for _, f := range variant.functions {
			if f.reg != nil {
				continue
			}
			if e := f.kernel.Close(); e != nil && err == nil {
				err = e
			}
		}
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
		f := variant.entries[i]
		var enabled uint64
		results := abi.Results
		if f != nil {
			results = append(results[:len(results):len(results)], 0x7f)
		}
		fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			// A proven recurrence can start at index zero or transfer
			// a live back edge. Both seed subsequent direct calls.
			if f != nil && f.prefixState >= 0 && f.prepare(stats) {
				done, err := f.kernel.ResumeLoop(ctx, loop, stack)
				if err != nil {
					fault = err
					_ = mod.CloseWithExitCode(ctx, 1)
					return
				}
				if done {
					stats.Calls++
					stack[len(abi.Results)] = 1
					return
				}
			}
			if !ready && !disabled {
				if e := loop.Compile(); e != nil {
					disabled = true
					stats.Fallbacks++
				} else {
					ready = true
					if f != nil && f.prepare(stats) {
						enabled = 1
					} else {
						stats.Compiled++
					}
				}
			}
			var read func(uint32, uint32) ([]byte, bool)
			if ready && loop.ReadsArray() {
				if memory := mod.Memory(); memory != nil {
					read = memory.Read
				}
			}
			if ready {
				stats.Calls++
			}
			done, e := loop.Invoke(ctx, stack, read)
			if e != nil {
				fault = e
				_ = mod.CloseWithExitCode(ctx, 1)
				return
			}
			if ready && !done {
				stats.Fallbacks++
			}
			if f != nil {
				stack[len(abi.Results)] = enabled
			}
		})
		host.NewFunctionBuilder().WithGoModuleFunction(fn, f.loopParams(abi.Params), results).Export(strconv.Itoa(i))
	}
	// 直接入口和首个循环共享同一热点。已知会达到阈值的递推可以在这里首次编译。
	// A direct entry shares its loop's statistics. A proven hot mix may
	// also take this path on the first call.
	for _, f := range variant.functions {
		// 连续失败时暂时走原函数。参数分布变化后，下一次成功会恢复正常频率。
		// Back off on repeated misses. A later success restores the normal trial rate.
		var misses, skip uint8
		fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			if f.reg != nil {
				status := len(f.sig.results) - 1
				if skip != 0 {
					skip--
					stack[status] = 0
					return
				}
				if m := mod.Memory(); m != nil {
					if data, ok := m.Read(0, m.Size()); ok {
						if v, yes := f.reg.run(stack, data); yes {
							misses = 0
							stack[status] = 1
							if status > f.reg.params {
								stack[status-1] = uint64(v)
							}
							return
						}
					}
				}
				if misses < 8 {
					misses++
				} else {
					skip = 63
				}
				stack[status] = 0
				return
			}
			if f.mix && !f.ready {
				f.prepare(stats)
			}
			stats.Calls++
			var read func(uint32, uint32) ([]byte, bool)
			if f.kernel.UsesMemory() {
				if memory := mod.Memory(); memory != nil {
					read = memory.Read
				}
			}
			var v uint64
			var done bool
			var e error
			if f.grouped && stack[2] != 0 {
				v, done, e = f.kernel.RunMixGroup(ctx, stack, mixFollowers(stack))
			} else {
				v, done, e = f.kernel.Run(ctx, stack, read)
			}
			if e != nil {
				fault = e
				_ = mod.CloseWithExitCode(ctx, 1)
				return
			}
			if f.kernel.UsesMemory() {
				status := len(f.sig.results) - 1
				if status > len(f.sig.params) {
					stack[status-1] = v
				}
				stack[status] = 1
				if !done {
					stats.Fallbacks++
					stack[status] = 0
				}
			} else {
				stack[0] = v
			}
		})
		host.NewFunctionBuilder().WithGoModuleFunction(fn, f.hostParams(), f.sig.results).Export(strconv.Itoa(f.index))
	}
	for _, c := range variant.batches {
		fn := api.GoModuleFunc(func(ctx context.Context, mod api.Module, stack []uint64) {
			path := 0
			if c.key >= 0 {
				path = int(min(uint32(stack[c.key]), uint32(c.last)))
			}
			retry := uint64(1)
			if b := c.paths[path]; b != nil && c.targets[path].prepare(stats) {
				var read func(uint32, uint32) ([]byte, bool)
				if m := mod.Memory(); m != nil {
					read = m.Read
				}
				calls, done, e := b.Run(ctx, stack, read)
				stats.Calls += calls
				if e != nil {
					fault = e
					_ = mod.CloseWithExitCode(ctx, 1)
					return
				}
				if done {
					retry = 0
				}
			}
			// 未选中的分支从未尝试 JIT。Count only attempted native batches.
			if retry != 0 && c.paths[path] != nil {
				stats.Fallbacks++
			}
			copy(stack[1:], stack[:len(c.params)])
			stack[0] = retry
		})
		host.NewFunctionBuilder().WithGoModuleFunction(fn, c.params, append(section{0x7f}, c.params...)).Export(strconv.Itoa(c.index))
	}
	if _, e := host.Instantiate(ctx); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stats.Fallbacks++
		return original()
	}
	if p.mod != nil {
		if err = p.mod.Close(ctx); err != nil {
			return err
		}
	}
	// 所有可能回退的步骤均已完成。释放原模块，若副本使用独立运行时，
	// 则把它交给 program 统一关闭。应用入口只在选定的运行时执行一次。
	// No fallback remains. Release the original module and hand the winning
	// runtime to program.close before entering the guest exactly once.
	p.mod = nil
	if variant.own != nil {
		if err = p.rt.Close(context.Background()); err != nil {
			return err
		}
		p.rt, variant.own = rt, nil
	}
	_, err = rt.InstantiateModule(ctx, variant.mod, config)
	if fault != nil {
		return fault
	}
	return err
}
