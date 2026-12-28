package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/model"
	"kaede/internal/toolchain"
)

// ObjectOptions holds the normalized, single-source subset of driver options.
// The CLI never forwards raw compiler arguments to the sandbox.
type ObjectOptions struct {
	Source, Language, Standard, CRT   string
	Optimization, DebugInfo, Warnings string
	WarningsAsErrors                  bool
	Includes, Defines                 []string
	// If non-nil the driver must compile the exact bytes KCC checked.
	CheckedSource []byte
}

// CompileObject uses the same driver defaults and isolation as a project build.
// Only the caller publishes the output, after the tool and staging cleanup succeed.
func CompileObject(ctx context.Context, cache string, tools *toolchain.Tools, req ObjectOptions, diagnostics io.Writer) (data []byte, resultErr error) {
	stage := newNativeStage(filepath.Join(cache, "tool-tmp"))
	if err := stage.prepare(); err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, stage.close()) }()
	if req.CheckedSource != nil {
		req.Source = filepath.Join(stage.path, "checked"+filepath.Ext(req.Source))
		if err := os.WriteFile(req.Source, req.CheckedSource, 0600); err != nil {
			return nil, err
		}
	}
	dir := filepath.Dir(req.Source)
	opt := Options{Root: dir, Profile: "debug", Target: tools.Target, CacheDir: cache, Tools: tools.WithCompilerDefaults()}
	env, err := cleanEnvironment(opt)
	if err != nil {
		return nil, err
	}
	u := &unit{dir: dir, kind: "staticlib", sources: []string{req.Source},
		optimization: cmp.Or(req.Optimization, "0"), debugInfo: req.DebugInfo,
		warnings: req.Warnings, includes: req.Includes, defines: req.Defines}
	if req.WarningsAsErrors {
		u.warningsAsErrors = &req.WarningsAsErrors
	}
	if req.Language == "c++" {
		u.standard = req.Standard
	} else {
		u.cStandard = req.Standard
	}
	if tools.CL() && (req.Standard == "c++11" || req.Standard == "c99") {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: cl.exe cannot select %s exactly", req.Standard)
	}
	p := &plan{root: u, units: []*unit{u}, profile: model.Profile{Name: opt.Profile, CRT: req.CRT}, useCXX: req.Language == "c++"}
	if err := selectRuntime(opt.Tools, p); err != nil {
		return nil, err
	}
	tool, flags := compileLanguageFlags(opt, p, u, req.Source, req.Language, false)
	output := filepath.Join(stage.path, "unit.obj")
	b := executor{opt: opt, env: env, stage: stage.path, scratch: stage, objectOnly: true}
	if err := b.commandDiagnostics(ctx, dir, tool, compileArguments(flags, req.Source, output, ""), nil, diagnostics); err != nil {
		return nil, err
	}
	data, err = os.ReadFile(output)
	if err == nil && len(data) == 0 {
		err = errors.New("compiler produced an empty object file")
	}
	return data, err
}
