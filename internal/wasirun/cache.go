// Wasm 的磁盘机器码缓存和自适应选择都由用户显式开启。
// On-disk Wasm compilation and adaptive selection are both opt-in.
package wasirun

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kaede/internal/platform"

	"github.com/tetratelabs/wazero"
)

// cachedRuntime 先关闭所有实例，再释放只属于本次调用的编译缓存。
// cachedRuntime closes all instances before releasing this invocation's cache handle.
type cachedRuntime struct {
	wazero.Runtime
	cache wazero.CompilationCache
}

func (r *cachedRuntime) Close(ctx context.Context) error {
	return errors.Join(r.Runtime.Close(ctx), r.cache.Close(context.Background()))
}

// 单独存放可执行代码，不信任工程目录、注册表和共享构建缓存。
// Keep executable code outside project, registry and shared build caches.
func machineCodeDir(a *access) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("expected an absolute user cache directory")
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	base, err = platform.CanonicalPath(base)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "kaede-wasm-v1")
	for _, m := range a.dirs {
		path, err := filepath.Abs(m.dir)
		if err != nil {
			return "", err
		}
		path, err = platform.CanonicalPath(path)
		if err != nil {
			return "", err
		}
		if overlapsCache(path, dir) || overlapsCache(dir, path) {
			return "", fmt.Errorf("WASI_PERMISSION_DENIED: mount %q overlaps the machine code cache", m.name)
		}
	}
	if err := platform.PrivateDirectory(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func overlapsCache(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// 每个模块至多保留 16 组采样，参数只参与摘要。碰撞或损坏时重新采样。
// Keep at most 16 samples per module, never raw arguments. Resample collisions or invalid records.
type engineHistory struct {
	Key                          string
	Interpreted, Compiled, Guest time.Duration
	file                         string
	start, entered               time.Time
}

func loadHistory(dir, hash string, args []string, initial Engine) *engineHistory {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d\x00%s", initial, len(args), strings.Join(args, "\x00")))))
	file := filepath.Join(dir, hash+"-"+key[:1]+".json")
	var h engineHistory
	if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.Size() <= 512 && time.Since(info.ModTime()) < 7*24*time.Hour {
		data, err := os.ReadFile(file)
		if err == nil && json.Unmarshal(data, &h) == nil && h.Key == key &&
			h.Interpreted >= 0 && h.Interpreted <= time.Hour && h.Compiled >= 0 && h.Compiled <= time.Hour &&
			h.Guest >= 0 && h.Guest <= h.Compiled {
			h.file = file
			return &h
		}
	}
	return &engineHistory{Key: key, file: file}
}

// 只在后续调用改变引擎。短任务试一次解释执行，慢解释任务试一次编译。
// 有两条路径的观测值时，编译耗时需比解释少一成，以免在相近值间切换。
// Switch only on subsequent calls. Try interpretation for tiny guests and compilation for slow
// interpreted workloads. When both were measured, require a 10% saving to prefer compilation.
func (h *engineHistory) choose(initial Engine) Engine {
	switch {
	case h.Interpreted > 0 && h.Compiled > 0:
		if h.Compiled*10 < h.Interpreted*9 {
			return Compiler
		}
		return Interpreter
	case h.Interpreted > 0:
		if h.Interpreted >= 8*time.Millisecond {
			return Compiler
		}
		return Interpreter
	case h.Compiled > 0:
		if h.Guest < time.Millisecond {
			return Interpreter
		}
		return Compiler
	}
	return initial
}

func (h *engineHistory) record(engine Engine) {
	if h.entered.IsZero() {
		return
	}
	previous := *h
	now := time.Now()
	// 零表示未采样。短任务可能在同一个系统时钟刻度内完成。
	// Zero means unobserved, even when execution fits inside one clock tick.
	elapsed := max(time.Nanosecond, now.Sub(h.entered))
	if engine == Compiler {
		h.Compiled = max(elapsed, now.Sub(h.start))
		h.Guest = elapsed
	} else {
		h.Interpreted = elapsed
	}
	// 仅在首次采样、选择改变或耗时显著变化时同步磁盘。
	// Avoid a synchronous write on every warm invocation of a short command.
	if previous.choose(engine) == h.choose(engine) && comparableTime(previous.Interpreted, h.Interpreted) &&
		comparableTime(previous.Compiled, h.Compiled) && comparableTime(previous.Guest, h.Guest) {
		return
	}
	data, err := json.Marshal(h)
	if err == nil {
		// 计时写入失败不能使已成功的应用重试。
		// Timing is advisory. A failed update must never trigger replay.
		_ = platform.WriteFile(h.file, data, 0600)
	}
}

func comparableTime(old, now time.Duration) bool {
	return old == now || old > 0 && now >= old/2 && now <= old*2
}

func (p *program) cachedPlan(ctx context.Context, opt Options, a *access, plan executionPlan) (executionPlan, error) {
	if !opt.PersistentCache || opt.Engine == Interpreter {
		return plan, nil
	}
	adaptive := p.manifest.Threads == nil && opt.Engine != Compiler
	if deadline, ok := ctx.Deadline(); adaptive && ok && time.Until(deadline) < 100*time.Millisecond {
		return executionPlan{engine: Interpreter}, nil
	}
	dir, err := machineCodeDir(a)
	if err != nil {
		if strings.HasPrefix(err.Error(), "WASI_PERMISSION_DENIED:") {
			return plan, err
		}
		return plan, fmt.Errorf("CACHE_FAILED: Wasm: %w", err)
	}
	if adaptive {
		h := loadHistory(dir, p.manifest.SHA256, opt.Args, plan.engine)
		opt.Engine = h.choose(plan.engine)
		if opt.Engine != plan.engine {
			plan = p.planExecution(ctx, opt, a)
		}
		plan.history = h
		h.start = time.Now()
	}
	if plan.engine == Compiler {
		plan.cacheDir = dir
	}
	return plan, nil
}
