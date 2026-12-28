// 本文件在隔离沙箱中对 C/C++ 工具链执行编译、归档、链接及产物格式自检。
// This file probes C/C++ toolchains inside an isolated sandbox, verifying compile, archive, link, and output format checks.

package build

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/bininspect"
	"kaede/internal/model"
	"kaede/internal/toolchain"
)

// CheckCompiler 使用与原生构建相同的隔离环境和固定源码，
// 验证 C 与 C++ 的头文件、驱动、链接器和运行库。
// CheckCompiler validates C and C++ headers, drivers, linkers, and runtimes using fixed probe sources in the same isolated environment as native builds.
func CheckCompiler(ctx context.Context, cache string, tools *toolchain.Tools, profile model.Profile) (resultErr error) {
	stage := newNativeStage(filepath.Join(cache, "tool-tmp"))
	if err := stage.prepare(); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, stage.close()) }()
	opt := Options{Root: stage.path, Profile: profile.Name, Target: tools.Target, CacheDir: cache, Tools: tools.WithCompilerDefaults()}
	environment, err := cleanEnvironment(opt)
	if err != nil {
		return err
	}
	b := executor{opt: opt, env: environment, scratch: stage}
	if err := b.probeDrivers(ctx, stage.path, profile); err != nil {
		return err
	}
	if tools.HostGNU() {
		// 只在本次自检已有的沙箱内查询版本，普通列表或信息查询不应为识别版本而启动编译器。
		// Query --version only inside this probe sandbox; normal listing/info commands must not spawn the compiler.
		var output bytes.Buffer
		if err := b.commandOutput(ctx, stage.path, tools.CC, []string{"--version"}, &output); err == nil {
			line, _, _ := strings.Cut(output.String(), "\n")
			tools.Version = strings.TrimSpace(line)
		}
	}
	return ctx.Err()
}

// probeDrivers 先创建 C 归档，再按项目运行库配置分别链接 C 与 C++ 入口。只检查输出格式，
// 不运行编译产物。
// probeDrivers builds a C static archive, links separate C and C++17 entrypoints against it using the project runtime, and checks output formats without executing binaries.
func (b executor) probeDrivers(ctx context.Context, dir string, profile model.Profile) error {
	t := b.opt.Tools
	u := &unit{dir: dir, kind: "bin", standard: "c++17", cStandard: "c11"}
	p := &plan{root: u, units: []*unit{u}, profile: profile, useCXX: true}
	if err := selectRuntime(t, p); err != nil {
		return err
	}
	// 在编译阶段用预定义宏核实目标架构与所选编译器家族，避免同名驱动指向错误的工具。
	// Assert target architecture and compiler family via predefined macros so shadowed driver names are caught immediately.
	guard := "#if !defined(__x86_64__) && !defined(_M_X64)\n#error x86_64 required\n#endif\n"
	if model.IsWASI(t.Target) {
		guard = "#ifndef __wasm32__\n#error wasm32 required\n#endif\n"
	}
	// 仅对探测到的本地工具链追加家族宏检查（注意 GCC 与 Clang 都定义 __GNUC__，clang-msvc 也定义 _MSC_VER）。
	// Add family guards for discovered local toolchains (both GCC and Clang define __GNUC__, and clang-msvc defines _MSC_VER).
	if t.Local != nil {
		switch t.Local.Family {
		case "gcc":
			guard += "#if !defined(__GNUC__) || defined(__clang__)\n#error GCC required\n#endif\n"
		case "clang", "clang-msvc":
			guard += "#ifndef __clang__\n#error Clang required\n#endif\n"
		case "msvc":
			guard += "#if !defined(_MSC_VER) || defined(__clang__)\n#error MSVC required\n#endif\n"
		}
	}
	if t.Target == model.WindowsTarget {
		guard += "#ifndef __MINGW64__\n#error MinGW x64 required\n#endif\n"
	}
	compile := func(name, text string) (string, error) {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(guard+text), 0600); err != nil {
			return "", err
		}
		driver, flags := compileFlags(b.opt, p, u, file, false)
		obj := file + ".obj"
		return obj, b.command(ctx, dir, driver, compileArguments(flags, file, obj, ""))
	}
	obj, err := compile("lib.c", "int kaede_probe(void){return 0;}\n")
	if err != nil {
		return fmt.Errorf("C compilation failed: %w", err)
	}
	lib := filepath.Join(dir, "probe.a")
	if err := b.command(ctx, dir, t.AR, archiveArguments(b.opt, lib, []actioncache.Input{{Path: obj}}, false)); err != nil {
		return fmt.Errorf("archiving failed: %w", err)
	}
	// 以同一份 C 归档作为依赖，分别验证 C 与 C++17 的编译、链接与产物格式。
	// Link the shared C archive into both C and C++17 probes to verify compilation, linking, and binary format.
	for _, probe := range []struct {
		name, text string
		cxx        bool
	}{
		{"main.c", "#include <stdio.h>\nextern int kaede_probe(void);\nint main(void){puts(\"kaede\");return kaede_probe();}\n", false},
		{"main.cpp", "#include <iostream>\nstatic_assert(__cplusplus >= 201703L, \"C++17 required\");\nextern \"C\" int kaede_probe(void);\nint main(){std::cout<<\"kaede\";return kaede_probe();}\n", true},
	} {
		p.useCXX = probe.cxx
		object, err := compile(probe.name, probe.text)
		if err != nil {
			return fmt.Errorf("%s compilation failed: %w", probe.name, err)
		}
		output := filepath.Join(dir, probe.name+".exe")
		inputs := []linkInput{{Input: actioncache.Input{Path: object}}, {Input: actioncache.Input{Path: lib}}}
		if probe.cxx && p.runtimeLibrary != "" {
			inputs = append(inputs, linkInput{Input: actioncache.Input{Path: p.runtimeLibrary}})
		}
		linker, _ := t.VerifiedFile("bin/ld.lld.exe")
		tool, args := linkArguments(b.opt, p, u, output, "", linker, "", inputs, nil, false)
		if err := b.command(ctx, dir, tool, args); err != nil {
			return fmt.Errorf("%s linking failed: %w", probe.name, err)
		}
		// 最后核实驱动实际生成的文件类型。WASI 检查模块头，原生平台按目标格式检查可执行文件。
		// Verify the generated artifact format: WASM magic header for WASI or bininspect for native targets.
		if model.IsWASI(t.Target) {
			data, err := os.ReadFile(output)
			if err != nil || !bytes.HasPrefix(data, []byte("\x00asm\x01\x00\x00\x00")) {
				return fmt.Errorf("%s self-test did not produce a valid Wasm module", probe.name)
			}
		} else if _, err := bininspect.Inspect(t.Target, output, true); err != nil {
			return fmt.Errorf("%s output does not match %s: %w", probe.name, t.Target, err)
		}
	}
	return nil
}
