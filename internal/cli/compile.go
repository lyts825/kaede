package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"kaede/internal/build"
	"kaede/internal/kcc"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

type objectResult struct {
	Source   string   `json:"source"`
	Output   string   `json:"output,omitempty"`
	Sources  []string `json:"sources,omitempty"`
	Checked  bool     `json:"memory_checked,omitempty"`
	Target   string   `json:"target"`
	Backend  string   `json:"backend"`
	Compiler string   `json:"compiler"`
	Fallback string   `json:"fallback_reason,omitempty"`
}

func compileCommand(ctx context.Context, cmd command, args []string, inv Invocation, out, errOut io.Writer) error {
	o, req, err := normalizeObjectFlags(cmd, args)
	if err != nil {
		return err
	}
	o.color, o.structured = inv.Color, inv.JSON
	if o.help {
		commandHelp(out, cmd, o.color, o.helpLong)
		return nil
	}
	result := objectResult{Source: req.Source, Target: cmp.Or(o.values["target"], toolchain.HostTarget()), Output: o.values["output"]}
	switch result.Target {
	case platform.WindowsTarget, platform.LinuxTarget, platform.MSVCTarget, platform.WASITarget:
	default:
		return fmt.Errorf("TARGET_UNSUPPORTED: compile 不支持 %q", result.Target)
	}
	if o.values["check-only"] != "" {
		return checkOnly(ctx, o, req, result, out)
	}
	result.Checked = o.values["memory-safe"] != ""
	info, err := os.Stat(req.Source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return usageError("输入必须是普通文件 %q", req.Source)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var data []byte
	if o.values["backend"] != "native" && o.values["compiler"] == "" {
		result.Backend, result.Compiler = "builtin", "kcc"
		result.Fallback = objectNativeReason(req)
		if result.Fallback == "" {
			source, readErr := readObjectSource(req.Source)
			if readErr != nil {
				return phase("BUILD_FAILED", readErr)
			}
			data, err = kcc.Compile(source, req.Language == "c++", result.Target)
			if err != nil {
				if errors.Is(err, kcc.ErrMemorySafety) {
					return phase("BUILD_FAILED", fmt.Errorf("%s:%w", req.Source, err))
				}
				if !errors.Is(err, kcc.ErrUnsupported) {
					return phase("BUILD_FAILED", err)
				}
				result.Fallback = strings.TrimPrefix(err.Error(), kcc.ErrUnsupported.Error()+": ")
				if result.Checked || errors.Is(err, kcc.ErrNeedsNative) {
					if !errors.Is(err, kcc.ErrNeedsNative) {
						if err := kcc.Check(source, req.Language == "c++", result.Target); err != nil {
							return phase("BUILD_FAILED", fmt.Errorf("%s:%w", req.Source, err))
						}
					}
					req.CheckedSource = source
					result.Fallback = strings.TrimPrefix(kcc.ErrNeedsNative.Error(), kcc.ErrUnsupported.Error()+": ")
				}
			}
		}
		if result.Fallback != "" && o.values["backend"] == "builtin" {
			return phase("BUILD_FAILED", fmt.Errorf("%w: %s:%s", kcc.ErrUnsupported, req.Source, result.Fallback))
		}
	}
	if result.Backend == "" || result.Fallback != "" {
		if result.Fallback != "" && o.showProgress() && o.values["verbose"] != "" {
			fmt.Fprintf(errOut, "KCC → native  %s  %s\n", req.Source, result.Fallback)
		}
		data, err = compileNativeObject(ctx, o, req, &result, errOut)
		if err != nil {
			return err
		}
	}
	if result.Output == "" {
		ext := ".o"
		if result.Target == platform.WindowsTarget || result.Target == platform.MSVCTarget {
			ext = ".obj"
		}
		result.Output = strings.TrimSuffix(filepath.Base(req.Source), filepath.Ext(req.Source)) + ext
	}
	result.Output, err = filepath.Abs(result.Output)
	if err != nil {
		return err
	}
	if dest, e := os.Lstat(result.Output); e == nil {
		ext := strings.ToLower(filepath.Ext(result.Output))
		if !dest.Mode().IsRegular() || os.SameFile(info, dest) || (ext != ".o" && ext != ".obj") {
			return usageError("只允许覆盖已有的 .o 或 .obj 普通文件 %q", result.Output)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := platform.WriteFile(result.Output, data, 0644); err != nil {
		return phase("BUILD_FAILED", err)
	}
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	if o.values["quiet"] == "" {
		_, err = fmt.Fprintf(out, "%s  %s  %s\n", result.Compiler, result.Target, result.Output)
	}
	return err
}

func readObjectSource(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, kcc.MaxSourceBytes+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	return data, nil
}

func checkOnly(ctx context.Context, o options, req build.ObjectOptions, result objectResult, out io.Writer) error {
	var sources []kcc.Source
	total := 0
	for _, name := range o.positional {
		if err := ctx.Err(); err != nil {
			return err
		}
		path, err := filepath.Abs(name)
		if err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return usageError("输入必须是普通文件 %q", path)
		}
		data, err := readObjectSource(path)
		if err != nil {
			return err
		}
		cpp := filepath.Ext(path) != ".c"
		if len(o.positional) == 1 {
			cpp = req.Language == "c++"
		}
		result.Sources = append(result.Sources, path)
		sources = append(sources, kcc.Source{Name: path, Data: data, CPP: cpp})
		total += len(data)
		if len(data) > kcc.MaxSourceBytes || total > kcc.MaxProgramBytes || len(sources) > kcc.MaxProgramSources {
			break
		}
	}
	if err := kcc.CheckProgram(sources, result.Target); err != nil {
		return phase("BUILD_FAILED", err)
	}
	result.Backend, result.Compiler, result.Checked = "analysis", "kcc", true
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	if o.values["quiet"] == "" {
		_, err := fmt.Fprintf(out, "KCC 内存检查通过  %s  %d 个源文件\n", result.Target, len(sources))
		return err
	}
	return nil
}

func compileNativeObject(ctx context.Context, o options, req build.ObjectOptions, result *objectResult, errOut io.Writer) (data []byte, resultErr error) {
	o.values["project"] = filepath.Dir(req.Source)
	entry, err := compilerProject(o)
	if err != nil {
		return nil, err
	}
	root := entry.source
	opt, err := environmentOptions(ctx, o)
	if err != nil {
		return nil, err
	}
	profile, err := compilerProfile(root, opt.Profile, entry.member)
	if err != nil {
		return nil, err
	}
	o.probeProfile = &profile
	ctx, release, err := platform.LeaseCacheContext(ctx, opt.CacheDir, platform.SharedLease)
	if err != nil {
		return nil, phase("CACHE_FAILED", err)
	}
	defer releaseAfter(&resultErr, release)
	if err := o.selectLocalCompiler(ctx, root, &opt, errOut); err != nil {
		return nil, err
	}
	tools := o.checkedCompiler
	if tools == nil {
		if err := toolchain.RequirePin(root, opt.CacheDir, opt.Target, nil); err != nil {
			return nil, err
		}
		// Development builds have no distribution. Try the same verified
		// candidates as --compiler auto only when no binding or pin applies.
		if o.values["compiler"] == "" && opt.Target == toolchain.HostTarget() && toolchain.BundleDigest() == "" {
			tools, err = probeLocalCompiler(ctx, root, opt.CacheDir, "auto", o.values["target"], o, errOut)
		} else {
			tools, err = toolchain.OpenFrom(ctx, opt.CacheDir, opt.Target, false, toolchain.Source{}, o.toolchainProgress(errOut))
		}
		if err != nil {
			if errors.Is(err, toolchain.ErrUntrusted) {
				return nil, phase("ARTIFACT_UNTRUSTED", err)
			}
			return nil, phase("TOOLCHAIN_MISSING", err)
		}
	}
	defer releaseAfter(&resultErr, tools.Close)
	if err := toolchain.RequirePin(root, opt.CacheDir, tools.Target, tools); err != nil {
		return nil, err
	}
	if req.CheckedSource != nil && result.Target != tools.Target {
		if err := kcc.Check(req.CheckedSource, req.Language == "c++", tools.Target); err != nil {
			return nil, phase("BUILD_FAILED", fmt.Errorf("%s:%w", req.Source, err))
		}
	}
	result.Target, result.Backend, result.Compiler = tools.Target, "native", tools.Flavor
	if tools.Local != nil {
		result.Compiler = tools.Local.Family
	}
	if tools.Target == platform.MSVCTarget {
		req.CRT = profile.CRT
	}
	var diagnostics io.Writer
	if o.showProgress() {
		diagnostics = errOut
	}
	data, err = build.CompileObject(ctx, opt.CacheDir, tools, req, diagnostics)
	return data, phase("BUILD_FAILED", err)
}

// Compile actions run concurrently. Serialize both callbacks, even when errOut
// is a bytes.Buffer rather than the terminal.
func reportObjectBackend(progress func(build.Event), w io.Writer) (func(build.Event), func(string, string)) {
	var mu sync.Mutex
	return func(e build.Event) {
			mu.Lock()
			defer mu.Unlock()
			progress(e)
		}, func(source, reason string) {
			mu.Lock()
			defer mu.Unlock()
			if reason == "" {
				fmt.Fprintf(w, "KCC  %s\n", source)
			} else {
				fmt.Fprintf(w, "native  %s  %s\n", source, reason)
			}
		}
}
