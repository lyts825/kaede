package build

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/kcc"
	"kaede/internal/model"
)

// tryKCC 保留原动作，只有配置不适用或前端明确拒绝该翻译单元时才继续走原驱动。
// 读写、缓存校验和后端错误都必须让本次构建失败。
func (b executor) tryKCC(ctx context.Context, p *plan, u *unit, source string, a actioncache.Action) (actioncache.Result, bool, error) {
	var result actioncache.Result
	reason := b.kccFallbackReason(p, u, source)
	if reason == "" {
		var err error
		result, err = b.runKCC(ctx, a, source)
		if err != nil {
			if !errors.Is(err, kcc.ErrUnsupported) {
				return result, false, err
			}
			reason = strings.TrimPrefix(err.Error(), kcc.ErrUnsupported.Error()+": ")
		}
	}
	if report := b.opt.KCCReport; report != nil && (reason == "" || !b.mustCheckMemory(p, u)) {
		report(source, reason)
	}
	return result, reason == "", nil
}

// kccFallbackReason 用计划中已合并的目标选项和依赖接口判断，避免漏掉传递宏和目标覆盖。
func (b executor) kccFallbackReason(p *plan, u *unit, source string) string {
	if reason := b.kccSourceReason(p, u, source); reason != "" {
		return reason
	}
	switch {
	case b.opt.Export || b.opt.DependenciesOnly || strings.HasPrefix(p.graph.Root, "host:"):
		return "export, dependency, or host tool build"
	case u.kind == "sharedlib" || u.visibility == "hidden":
		return "shared library or hidden symbols"
	case u.debugInfo != "" && u.debugInfo != "none":
		return "debug information debug-info=" + u.debugInfo
	case p.profile.LTO != "" && p.profile.LTO != "none":
		return "link-time optimization (LTO)"
	case len(p.profile.Sanitize) != 0:
		return "runtime sanitizers"
	case p.profile.CPU != "" && p.profile.CPU != "baseline":
		return "explicit CPU selection"
	case p.profile.GCSections != nil && *p.profile.GCSections:
		return "separate function and data sections"
	case u.warningsAsErrors != nil && *u.warningsAsErrors || u.warnings != "" && u.warnings != "default" && u.warnings != "none":
		return "explicit diagnostic requirements"
	}
	return ""
}

// These options change the source seen by the compiler or exceed the
// front end's scope. A native code generator cannot make them checkable.
func (b executor) kccSourceReason(p *plan, u *unit, source string) string {
	lang := sourceLanguage(source)
	_, synthetic := u.syntheticSources[source]
	_, generated := u.generatedSources[source]
	switch {
	case b.opt.Target == model.WASIThreadsTarget:
		return "threaded WASI target"
	case lang != "c" && lang != "c++":
		return "non-C/C++ source"
	case synthetic || generated:
		return "generated source"
	case moduleExtension(source) || p.moduleSource(u, source) != nil:
		return "C++ modules"
	case u.pch != "":
		return "precompiled headers"
	case u.cABI != nil:
		return "C ABI verification"
	case lang == "c" && (u.cStandard == "c89" || u.cStandard == "c90") ||
		lang == "c++" && model.CXXLevel(u.standard) < 2011:
		return "older language standard"
	case !workspaceGeneratorNode(p.graph.Nodes[u.nodeID], b.opt.Root):
		return "source outside the workspace"
	}
	for _, def := range u.compilerInterface().defines {
		if def != "NDEBUG" {
			return "custom preprocessor macros"
		}
	}
	return ""
}

func readKCCSource(ctx context.Context, directory, source string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, err := filepath.Rel(directory, source)
	if err != nil || !filepath.IsLocal(local) {
		return nil, fmt.Errorf("%w: source outside the package directory", kcc.ErrUnsupported)
	}
	file, err := os.OpenInRoot(directory, local)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, kcc.MaxSourceBytes+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	if len(data) > kcc.MaxSourceBytes {
		return nil, fmt.Errorf("%w: source exceeds %d bytes", kcc.ErrUnsupported, kcc.MaxSourceBytes)
	}
	// release 默认定义 NDEBUG。源码不使用该名称时，此宏不影响无预处理指令的子集。
	if bytes.Contains(data, []byte("NDEBUG")) {
		return nil, fmt.Errorf("%w: source uses NDEBUG", kcc.ErrUnsupported)
	}
	return data, nil
}

func (b executor) checksMemory(p *plan) bool {
	return b.opt.MemorySafe || p.graph.MemorySafe
}

func (b executor) mustCheckMemory(p *plan, u *unit) bool {
	if !b.checksMemory(p) {
		return false
	}
	node := p.graph.Nodes[u.nodeID]
	return u == p.root || node != nil && node.WorkspaceMember
}

func uncheckedSource(source, reason string) error {
	return fmt.Errorf("%w: --memory-safe cannot check %s (%s)", kcc.ErrUnsupported, source, reason)
}

type checkedSource struct {
	directory string
	sum       [sha256.Size]byte
}

// Validate one closed set of definitions per link plan before scheduling
// anything, including cache hits and tasks shared by several root targets.
// A declaration in a different executable cannot satisfy a missing callee.
func (b *executor) checkPlans(ctx context.Context, plans []*plan) error {
	b.checked = make(map[string]checkedSource)
	for _, p := range plans {
		var sources []kcc.Source
		total := 0
		for _, u := range p.units {
			if !b.mustCheckMemory(p, u) {
				continue
			}
			if u.prebuilt != nil {
				return uncheckedSource(u.key, "prebuilt workspace target")
			}
			for _, path := range u.sources {
				if reason := b.kccSourceReason(p, u, path); reason != "" {
					return uncheckedSource(path, reason)
				}
				data, err := readKCCSource(ctx, u.dir, path)
				if err != nil {
					return fmt.Errorf("%s: %w", path, err)
				}
				if bytes.IndexByte(data, '#') >= 0 {
					inputs := u.compilerInterface()
					if len(inputs.local)+len(inputs.system) != 0 {
						return uncheckedSource(path, "custom include directories may shadow standard headers")
					}
				}
				total += len(data)
				if total > kcc.MaxProgramBytes || len(sources) >= kcc.MaxProgramSources {
					return uncheckedSource(path, "combined checks support up to 1,024 files and 16 MiB of source")
				}
				sources = append(sources, kcc.Source{Name: path, Data: data, CPP: cxxLanguage(sourceLanguage(path))})
				sum := sha256.Sum256(data)
				if err := b.verifySourceDigest(path, sum); err != nil {
					return err
				}
				b.checked[path] = checkedSource{u.dir, sum}
			}
		}
		if len(sources) > 0 {
			if err := kcc.CheckProgram(sources, b.opt.Target); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b executor) verifySourceDigest(source string, sum [sha256.Size]byte) error {
	if prior, ok := b.checked[source]; ok && prior.sum != sum {
		return fmt.Errorf("%s changed after the combined KCC memory check", source)
	}
	return nil
}

func (b executor) verifyCheckedSources(ctx context.Context) error {
	for path, proof := range b.checked {
		data, err := readKCCSource(ctx, proof.directory, path)
		if err != nil {
			return err
		}
		if err := b.verifySourceDigest(path, sha256.Sum256(data)); err != nil {
			return err
		}
	}
	return nil
}

// For example, Windows startup and debug info need the native driver.
// Validate before even looking up a native object. Bind the source to the
// cache input and check it around execution for uncached local compilers.
func (b executor) checkNativeSource(ctx context.Context, a *actioncache.Action, source string) error {
	directory := a.Directory
	data, err := readKCCSource(ctx, directory, source)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if _, ok := b.checked[source]; ok {
		if err := b.verifySourceDigest(source, sum); err != nil {
			return err
		}
	} else if err := kcc.Check(data, cxxLanguage(sourceLanguage(source)), b.opt.Target); err != nil {
		return err
	}
	a.Inputs[0].ExpectedSHA256 = hex.EncodeToString(sum[:])
	verify := func(ctx context.Context) error {
		current, err := readKCCSource(ctx, directory, source)
		if err != nil {
			return err
		}
		if sha256.Sum256(current) != sum {
			return fmt.Errorf("%s changed after the KCC memory check", source)
		}
		return nil
	}
	execute := a.Execute
	a.Execute = func(ctx context.Context, outputs []string, dep string) error {
		if err := verify(ctx); err != nil {
			return err
		}
		if err := execute(ctx, outputs, dep); err != nil {
			return err
		}
		return verify(ctx)
	}
	return nil
}

// runKCC 将有界读取的源码与缓存动作核对。仅在未命中时编译这份快照，避免重读
// 另一版源码。RequireTracked 防止摘要不符时缓存层改用未经核验的快照直接执行。
func (b executor) runKCC(ctx context.Context, a actioncache.Action, source string) (actioncache.Result, error) {
	data, err := readKCCSource(ctx, a.Directory, source)
	if err != nil {
		return actioncache.Result{}, err
	}
	// KCC receives only these inputs. The external compiler, its search
	// paths, link settings and environment cannot affect the object.
	// Keep the caller's native action intact for an unsupported source.
	a.ToolID = "kaede/" + kcc.ABI + "/tokens-v1"
	sum := sha256.Sum256(data)
	if err := b.verifySourceDigest(source, sum); err != nil {
		return actioncache.Result{}, err
	}
	raw := hex.EncodeToString(sum[:])
	// Reusing small token streams on disk can cost more than scanning them.
	// Include the lexer version, not the compilation target, in this lookup.
	tokens, err := b.cache.NormalizedSource(ctx, a.ToolID, sum, len(data) >= 32<<10, func() (string, error) {
		digest, err := kcc.TokenDigest(data)
		if err != nil {
			return "", err
		}
		return hex.EncodeToString(digest[:]), nil
	})
	if err != nil {
		return actioncache.Result{}, err
	}
	lang, target := sourceLanguage(source), b.opt.Target
	a.NormalizedSourceSHA256 = tokens
	a.Args = []string{"kcc", "--target", target, "-x", lang, "-c", "unit"}
	a.Environment, a.Features, a.Settings, a.ImmutableRoots = nil, nil, nil, nil
	a.StagingRoot = b.stage
	a.RequireTracked = true
	a.Inputs = []actioncache.Input{{Path: source, Kind: "source", LogicalPath: "unit", ExpectedSHA256: raw}}
	a.Execute = func(ctx context.Context, outputs []string, _ string) error {
		object, err := kcc.CompileUnit(data, cxxLanguage(lang), target)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.WriteFile(outputs[0], object, 0o644)
	}
	return b.runAction(ctx, a)
}
