// Package timings 按单次命令累计各阶段的工作时间。多个动作可以并行，
// 各阶段之和可能大于从命令开始到结束的实际耗时。
// Package timings accumulates per-phase work durations for a single command invocation; because
// actions run concurrently, the sum of phases may exceed wall-clock duration.
package timings

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// Phase 同时用作计数器和输出标签的下标。增加阶段时要在 count 前声明并补齐 labels。
// Phase indexes both the atomic counters and output labels; add new phases before count and update labels.
type Phase int

// 阶段编号直接索引记录数组，末尾的 count 仅表示容量，不能作为可计时的实际阶段。
// Phase indices directly address the recorder array; count is a sentinel length, not a real timed phase.
const (
	Resolve Phase = iota
	Toolchain
	Sandbox
	Scan
	Compile
	Link
	CacheRead
	CacheWrite
	IDE
	count
)

// labels 将稳定的机器字段名与展示名称分开，文本输出按阶段顺序排列。
// labels separates stable machine-readable keys from human display names in phase order.
var labels = [count]struct{ key, name string }{
	Resolve:    {"resolve", "Dependency resolution"},
	Toolchain:  {"toolchain", "Toolchain loading and verification"},
	Sandbox:    {"sandbox", "Sandbox setup"},
	Scan:       {"scan", "Header dependency scanning"},
	Compile:    {"compile", "Compilation"},
	Link:       {"link", "Linking and archiving"},
	CacheRead:  {"cache_read", "Cache read and verification"},
	CacheWrite: {"cache_write", "Cache write"},
	IDE:        {"ide", "IDE configuration update"},
}

// recorder 由同一次调用的工作协程共享。每个阶段独立累加纳秒数，避免并发更新丢失。
// recorder is shared across goroutines of one invocation; atomic per-phase counters prevent lost updates.
type recorder struct {
	started time.Time
	ns      [count]atomic.Int64
}

// key 标识当前命令的计时器，未启用计时时上下文中没有这个值。
// key is the context key storing the active command's recorder when timing is enabled.
type key struct{}

// commandKey 标记包含沙箱准备工作的外层阶段，供内层计时结束时扣减。
// commandKey marks the enclosing phase covering sandbox setup so nested Sandbox timing can subtract overlap.
type commandKey struct{}

// Enable 为这次调用建立独立的计时器。后续动作需沿用返回的上下文才能汇总到同一份报告。
// Enable attaches a fresh recorder to ctx; downstream actions must inherit it to report into the same summary.
func Enable(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, &recorder{started: time.Now()})
}

// get 允许调用方省略计时器，未启用时返回 nil。
// get retrieves the recorder from ctx, returning nil when timing is not enabled.
func get(ctx context.Context) *recorder {
	r, _ := ctx.Value(key{}).(*recorder)
	return r
}

// noop 让未开启计时的调用方也能无条件用 defer 结束计时。
// noop lets callers unconditionally defer the stop function even when timing is disabled.
func noop() {}

// Start 从调用时刻开始计时，返回的结束函数应恰好调用一次。
// 沙箱准备单独计时，结束时从外层命令的耗时中扣除同一段时间。
// Start begins timing phase p and returns a stop closure to be called exactly once.
// Sandbox time is tracked separately and subtracted from any enclosing Command phase.
func Start(ctx context.Context, p Phase) func() {
	r := get(ctx)
	if r == nil {
		return noop
	}
	started := time.Now()
	return func() {
		d := int64(time.Since(started))
		r.ns[p].Add(d)
		if p == Sandbox {
			// 外层 Command 已包裹整个命令（含沙箱准备），此处扣除避免重复计入外层阶段；
			// 若在父阶段结束前并发读取 Milliseconds，父阶段值可能暂时为负，待其 defer 累加后抵消。
			// Subtract Sandbox duration from the enclosing Command phase to avoid double counting;
			// a concurrent Milliseconds snapshot before the parent defer completes may briefly read negative.
			if parent, ok := ctx.Value(commandKey{}).(Phase); ok {
				r.ns[parent].Add(-d)
			}
		}
	}
}

// Command 为外部命令记录所属阶段，并向下传递阶段标记。命令失败时仍会累计已用时间。
// Command times an external command under phase and tags ctx with that phase; elapsed time is recorded even on failure.
func Command(ctx context.Context, phase Phase, run func(context.Context) error) error {
	if get(ctx) == nil {
		return run(ctx)
	}
	defer Start(ctx, phase)()
	return run(context.WithValue(ctx, commandKey{}, phase))
}

// Milliseconds 按微秒精度返回毫秒数。total 取实际经过的时间，
// 各阶段独立读取累计值，未启用计时时返回 nil。
// Milliseconds returns elapsed wall-clock total and per-phase cumulative durations in milliseconds
// at microsecond precision, or nil when timing is disabled.
func Milliseconds(ctx context.Context) map[string]float64 {
	r := get(ctx)
	if r == nil {
		return nil
	}
	ms := map[string]float64{"total": float64(time.Since(r.started).Microseconds()) / 1000}
	for i, label := range labels {
		// 先按整微秒截断再换算为毫秒，与 total 保持相同精度。
		// Truncate to whole microseconds before dividing by 1000 to match total's precision.
		ms[label.key] = float64(r.ns[i].Load()/1000) / 1000
	}
	return ms
}

// Print 按固定顺序输出人可读的计时报告，未启用计时时保持静默。
// Print writes a human-readable timing report in fixed phase order, doing nothing if timing is disabled.
func Print(ctx context.Context, out io.Writer) {
	ms := Milliseconds(ctx)
	if ms == nil {
		return
	}
	fmt.Fprintf(out, "Total build time %.2f ms (phase times are cumulative and may overlap)\n", ms["total"])
	for _, label := range labels {
		fmt.Fprintf(out, "  %s  %.2f ms\n", label.name, ms[label.key])
	}
}
