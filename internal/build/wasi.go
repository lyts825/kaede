// wasi.go 为构建出的 WASI 可执行程序和测试模块校验目标与摘要，
// 并生成随视图一同发布的 JSON 描述清单（含权限、工具链、锁摘要与构建参数）。
// wasi.go verifies linked WASI application and test modules against expected targets and digests
// and emits accompanying JSON manifest descriptors (permissions, toolchain, lock digest, and flags)
// published in the same view generation.

package build

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/wasirun"
)

// stageApplications 为 WASI 程序或测试模块生成随同一代视图发布的描述文件。
// 即使链接命中缓存也要重新生成描述文件，使权限或锁文件的变化能够独立生效。
// stageApplications generates manifest descriptor files published alongside WASI application and
// test modules. Descriptors are regenerated even on link cache hits so permission or lock-file
// updates take effect independently.
func stageApplications(ctx context.Context, stage string, outputs []stagedProduct, plans []*plan, opt Options) ([]stagedProduct, error) {
	for _, p := range plans {
		u := p.root
		if u.kind != "bin" && u.kind != "test" {
			continue
		}
		rel, err := filepath.Rel(stage, u.output)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("invalid WASI output path %s", u.output)
		}
		name := filepath.ToSlash(rel)
		index := slices.IndexFunc(outputs, func(item stagedProduct) bool { return item.path == name })
		if index < 0 {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: no staged product for %s", name)
		}
		module := outputs[index]
		var descriptor wasirun.Manifest
		// 尚未写出的模块可从缓存产物限量读取。两种读取路径都要核对目标平台与已收集的内容摘要。
		// Modules not yet materialized can be read bounded from the cache artifact; both paths must verify target platform and recorded digest.
		if module.artifact != nil {
			data, err := module.artifact.ReadBounded(ctx, wasirun.MaxModuleSize)
			if err != nil {
				return nil, err
			}
			descriptor, err = opt.PreparedWASI.DescribeBytes(ctx, data)
			if err != nil {
				return nil, err
			}
		} else {
			descriptor, err = opt.PreparedWASI.Describe(ctx, module.source)
			if err != nil {
				return nil, err
			}
		}
		if descriptor.Target != opt.Target {
			return nil, fmt.Errorf("WASI_MODULE_INVALID: expected %s but linked %s", opt.Target, descriptor.Target)
		}
		if descriptor.SHA256 != module.digest {
			return nil, fmt.Errorf("INTEGRITY_FAILURE: changed WASI output %s", name)
		}
		if u.wasi != nil {
			descriptor.Permissions = *u.wasi
		}
		// 将链接动作身份与本次工具链、锁摘要及目标参数写在一起，供运行前核对。
		// Record the link action ID alongside the toolchain, lock digest, and target arguments for pre-run verification.
		descriptor.BuildID = strings.TrimPrefix(u.linkKey, "sha256:")
		descriptor.Toolchain = opt.Tools.ID
		descriptor.Lock = opt.LockSHA256
		descriptor.Arguments = []string{"--target=" + opt.Tools.CompilerTarget}
		if opt.Target == platform.WASIThreadsTarget {
			descriptor.Arguments = append(descriptor.Arguments, "-pthread")
		}
		descriptor.Arguments = append(descriptor.Arguments, platform.WASILinkArgs(opt.Target)...)
		if u.cxx {
			// WASI 目标在 selectRuntime 中已强制禁用异常与 RTTI，这里同步记录实际链接/编译约束。
			// selectRuntime enforces disabled exceptions and RTTI for WASI targets; mirror those constraints here.
			descriptor.Arguments = append(descriptor.Arguments, "-std="+u.standard, "-fno-exceptions", "-fno-rtti")
		}
		if u.debugInfo == "none" {
			descriptor.Arguments = append(descriptor.Arguments, "-Wl,--strip-all")
		}
		raw, err := json.MarshalIndent(descriptor, "", "  ")
		if err != nil {
			return nil, err
		}
		raw = append(raw, '\n')
		outputs = append(outputs, stagedProduct{productFile: productFile{path: name + ".json", mode: exportMetadataMode(), digest: digest(string(raw))}, data: raw})
	}
	slices.SortFunc(outputs, func(a, b stagedProduct) int { return strings.Compare(a.path, b.path) })
	return outputs, nil
}
