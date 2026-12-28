// project.go 将已构建的 SDK 投影为可激活的 C/C++ 环境，并记录可重定位的工具链信息与运行库。
// project.go projects a built SDK into an activatable C/C++ environment and records relocatable toolchain metadata and runtime libraries.

package env

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// Toolchain 记录环境实际使用的工具和默认参数。工具路径相对工具链根目录保存，
// 参数中的根目录改为可重定位占位符。
// Toolchain records the concrete tools and default flags used by an environment.
// Tool paths are stored relative to the toolchain root, and root paths inside arguments use a relocatable placeholder.
func Toolchain(cache string, tools *toolchain.Tools) envshim.Toolchain {
	tools = tools.WithCompilerDefaults()
	r := envshim.Toolchain{Digest: tools.ID, Flavor: tools.Flavor, CompilerTarget: tools.CompilerTarget, CacheDir: cache}
	// 工具链位于默认缓存布局（toolchains/<id> 或 MSVC 专用的 msvc-toolchains/<id>）时留空 Root，
	// 以便缓存目录迁移或通过 KAEDE_CACHE_DIR 覆盖后仍能定位。
	// Leave Root empty when the toolchain resides in the default cache layout (toolchains/<id> or MSVC's msvc-toolchains/<id>)
	// so it remains locatable after cache relocation or KAEDE_CACHE_DIR overrides.
	if filepath.Clean(tools.Root) != filepath.Join(cache, "toolchains", tools.ID) && !(tools.Target == model.MSVCTarget && filepath.Clean(tools.Root) == filepath.Join(cache, "msvc-toolchains", tools.ID)) {
		r.Root = tools.Root
	}
	relative := func(file string) string {
		rel, _ := filepath.Rel(tools.Root, file)
		return filepath.ToSlash(rel)
	}
	record := func(file string, args []string) envshim.Tool {
		out := envshim.Tool{Path: relative(file)}
		for _, arg := range args {
			// 同时替换宿主分隔符和正斜杠形式，覆盖编译器参数里的混合路径写法。
			// Replace both native separator and forward-slash forms to cover mixed path spellings in compiler flags.
			for _, root := range []string{tools.Root, filepath.ToSlash(tools.Root)} {
				arg = strings.ReplaceAll(arg, root, "${TOOLCHAIN_ROOT}")
			}
			out.Args = append(out.Args, arg)
		}
		return out
	}
	r.CC, r.CXX, r.AR = record(tools.CC, tools.CCArgs), record(tools.CXX, tools.CXXArgs), record(tools.AR, tools.ARArgs)
	// Zig 工具链通过 `zig ld.lld` 子命令充当链接器；未显式提供 Linker 时按默认路径兜底。
	// Zig toolchains invoke `zig ld.lld` as the linker; when Linker is unspecified, fall back to the default path.
	if tools.Flavor == "zig" {
		r.Linker = record(tools.CC, []string{"ld.lld"})
	} else if tools.Linker != "" {
		r.Linker = record(tools.Linker, nil)
	} else {
		r.Linker = envshim.Tool{Path: "bin/ld.lld.exe"}
	}
	for _, dir := range tools.RuntimeDirs {
		r.RuntimeDirs = append(r.RuntimeDirs, relative(dir))
	}
	return r
}

// Project 在事务暂存区内把 SDK 转换成可激活的环境。先建立组件索引，
// 再安装工具入口和适配文件，
// 等归属清单完成后才切换可见目录。
// Project transforms a staged SDK into an activatable environment inside the transaction stage.
// It builds the component index, installs shims and glue files, and writes the ownership inventory
// before swapping visible directories into place.
func (tx Transaction) Project(ctx context.Context, stage string, m envshim.Metadata, tools *toolchain.Tools,
	executable string, state map[string][]byte, inputs map[string]model.ComponentEvidence, guard func(func() error) error) error {
	// 先清空旧代次与清单摘要，确保后续 LoadInstallation 先读取改写后的旧版 install.json，
	// 直至 createGeneration 与 writeInventory 产出新一代值。
	// Clear prior generation and inventory digests so LoadInstallation reads the rewritten legacy install.json first,
	// until createGeneration and writeInventory produce values for the new generation.
	m.Generation, m.FilesSHA256 = "", ""
	// 写入与暂存目录名一致的归属标记，供崩溃恢复识别遗留的 .staging-* 目录。
	// Write an ownership marker matching the staging directory name so crash recovery recognizes orphaned .staging-* directories.
	if err := platform.WriteFile(filepath.Join(stage, ".kaede-stage"), []byte(filepath.Base(stage)), 0600); err != nil {
		return err
	}
	if err := rewriteInstallation(stage, &m); err != nil {
		return err
	}
	installation, err := envshim.LoadInstallation(stage, m)
	if err != nil {
		return err
	}
	for _, name := range []string{"pkgs", "bin", "lib"} {
		if err := os.MkdirAll(filepath.Join(stage, name), 0o755); err != nil {
			return err
		}
	}
	// 平铺布局只合并直接组件及其公开依赖的头文件，私有实现目录不应因此暴露给使用方。
	// Flat layouts merge headers only for direct components and their public dependencies so private headers stay hidden.
	if m.Layout == "flat" {
		if err := flatHeaders(ctx, stage, envshim.PublicClosure(envshim.Index(installation), m.DirectComponents)); err != nil {
			return err
		}
	}
	if err := addRuntime(stage, m, tools); err != nil {
		return err
	}
	if err := createGeneration(ctx, stage, &m, &installation, inputs); err != nil {
		return err
	}
	if err := installShims(stage, executable, m.Toolchain.Flavor); err != nil {
		return err
	}
	if err := writeBatchDeactivate(stage, m); err != nil {
		return err
	}
	if err := writeGlue(stage, m, installation); err != nil {
		return err
	}
	for _, item := range []struct{ shell, name string }{
		{"bash", "activate"}, {"fish", "activate.fish"}, {"powershell", "activate.ps1"}, {"cmd", "activate.bat"},
	} {
		body, err := Activation(item.shell, "", m)
		if err != nil {
			return err
		}
		// PowerShell 5.1 缺省按 ANSI 代码页读取无 BOM 脚本，附加 UTF-8 BOM 以保护中文提示或路径。
		// PowerShell 5.1 defaults to the ANSI code page for scripts without a BOM; prepend a UTF-8 BOM to preserve non-ASCII text.
		if item.shell == "powershell" {
			body = "\ufeff" + body
		}
		if err := platform.WriteFile(filepath.Join(stage, item.name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if err := writeInventory(ctx, stage, &m); err != nil {
		return err
	}
	if err := tx.publish(ctx, stage, m, state, guard); err != nil {
		return err
	}
	// 临时环境以元数据修改时间记录最近一次发布（供 PruneEphemeral 按截止时间清理），
	// 普通环境则登记到缓存中的环境注册表。
	// Ephemeral environments track last publication via metadata mtime (used by PruneEphemeral);
	// regular environments are recorded in the cache registry.
	if m.Kind == "ephemeral" {
		now := time.Now()
		return os.Chtimes(filepath.Join(tx.Root, envshim.MetadataFile), now, now)
	}
	return Register(ctx, m.Toolchain.CacheDir, tx.Root, m, installation.Components...)
}

// rewriteInstallation 将 SDK 的 include 移到 pkgs，逐项改写安装清单中的包含路径，
// 为后续按组件投影预留布局。
// rewriteInstallation moves the SDK include directory into pkgs and rewrites include paths in the
// installation manifest to prepare for per-component variant projection.
func rewriteInstallation(stage string, m *envshim.Metadata) error {
	include := filepath.Join(stage, "include")
	if present, err := exists(include); err != nil {
		return err
	} else if present {
		if err := platform.PublishNewDirectory(include, filepath.Join(stage, "pkgs")); err != nil {
			return err
		}
	}
	filename := filepath.Join(stage, filepath.FromSlash(envshim.InstallFile))
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	// 使用 json.RawMessage 局部改写，避免丢失 install.json 中未在本处建模的字段。
	// Patch selectively with json.RawMessage to preserve install.json fields not modeled here.
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return err
	}
	var components []map[string]json.RawMessage
	if err := json.Unmarshal(document["components"], &components); err != nil {
		return err
	}
	for _, c := range components {
		var iface map[string]json.RawMessage
		if err := json.Unmarshal(c["interface"], &iface); err != nil {
			return err
		}
		var dirs []string
		if err := json.Unmarshal(iface["IncludeDirs"], &dirs); err != nil {
			return err
		}
		for i, dir := range dirs {
			dirs[i] = "pkgs/" + strings.TrimPrefix(dir, "include/")
		}
		iface["IncludeDirs"], _ = json.Marshal(dirs)
		c["interface"], _ = json.Marshal(iface)
	}
	document["components"], _ = json.Marshal(components)
	data, err = json.MarshalIndent(document, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	m.InstallSHA256 = envshim.Digest(data)
	if err := platform.WriteFile(filename, data, 0o644); err != nil {
		return err
	}
	return nil
}

// rewriteReceipt 将构建记录绑定到新的安装索引，并同步替换公开生成头在新环境中的实际路径。
// rewriteReceipt binds the build receipt to the new installation index and updates install paths for generated public headers.
func rewriteReceipt(stage string, m *envshim.Metadata, mapping map[string]string) error {
	// 只改动安装身份及路径相关字段，保留原 SDK 记录中的构建证据。
	// Update only installation identity and path fields while preserving build evidence from the original SDK receipt.
	file := filepath.Join(stage, "share", "kaede", "build-receipt.json")
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var receipt map[string]json.RawMessage
	if err := json.Unmarshal(data, &receipt); err != nil {
		return err
	}
	receipt["install_sha256"], _ = json.Marshal(m.InstallSHA256)
	if raw := receipt["generated_headers"]; raw != nil {
		var headers []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &headers); err != nil {
			return err
		}
		for _, header := range headers {
			var name string
			// SDK 构建记录里的生成头仍以 include/ 开头，经 pkgs/ 中转键映射到最终变体路径。
			// Generated headers in the SDK receipt still start with include/; map via the pkgs/ intermediate key to the final variant path.
			if json.Unmarshal(header["install_path"], &name) == nil && strings.HasPrefix(name, "include/") {
				projected := mapping["pkgs/"+strings.TrimPrefix(name, "include/")]
				if projected == "" {
					return fmt.Errorf("ENV_CORRUPT: missing generated header %q", name)
				}
				header["install_path"], _ = json.Marshal(projected)
			}
		}
		receipt["generated_headers"], _ = json.Marshal(headers)
	}
	data, err = json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	return platform.WriteFile(file, append(data, '\n'), 0o644)
}

// flatHeaders 将可见头文件合并到公共 include 目录。按不区分大小写的相对路径查重，
// 内容不同时拒绝覆盖。
// flatHeaders merges visible headers into the shared include directory, deduplicating by lowercased
// relative path and rejecting conflicting contents.
func flatHeaders(ctx context.Context, root string, components []envshim.Component) error {
	include := filepath.Join(root, "include")
	if err := os.MkdirAll(include, 0o755); err != nil {
		return err
	}
	seen := make(map[string]string)
	for _, c := range components {
		for _, name := range c.Interface.IncludeDirs {
			dir := filepath.Join(root, filepath.FromSlash(name))
			err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if !entry.Type().IsRegular() {
					return fmt.Errorf("ENV_CORRUPT: header is not a regular file: %s", file)
				}
				rel, err := filepath.Rel(dir, file)
				if err != nil {
					return err
				}
				// 按小写相对路径查重以兼容 Windows/macOS；内容完全相同的重复头文件直接复用。
				// Deduplicate by lowercased relative path for Windows/macOS compatibility; reuse byte-identical duplicates.
				key := strings.ToLower(rel)
				if prior, present := seen[key]; present {
					same, err := equalFiles(prior, file)
					if err != nil {
						return err
					}
					if !same {
						return fmt.Errorf("ENV_HEADER_CONFLICT: %s is provided by both %s and %s", rel, prior, file)
					}
					return nil
				}
				seen[key] = file
				return copyFile(file, filepath.Join(include, rel), 0o644)
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// addRuntime 为 Windows 环境补入经验证的运行库并跳过 ASan 动态库，
// Linux 共享模式则要求找到指定的 C++ 运行库。
// addRuntime copies verified runtime libraries into Windows environments (skipping the ASan DLL)
// and requires libcpx-cxx.so in Linux shared C++ runtime mode.
func addRuntime(stage string, m envshim.Metadata, tools *toolchain.Tools) error {
	if runtime.GOOS == "windows" {
		for _, dir := range tools.RuntimeDirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				lower := strings.ToLower(entry.Name())
				// Windows 将运行库放进 bin/ 以便随 PATH 被装载；每个 DLL 都必须通过工具链完整性登记，
				// ASan 动态库仅在显式插桩构建时按需使用，不默认复制。
				// On Windows, place runtime DLLs in bin/ so PATH loads them; every DLL must be registered by toolchain verification,
				// and the ASan dynamic library is omitted by default since it is only needed for instrumented builds.
				if entry.Type().IsRegular() && strings.HasSuffix(lower, ".dll") && lower != "libclang_rt.asan_dynamic-x86_64.dll" {
					relative, err := filepath.Rel(tools.Root, filepath.Join(dir, entry.Name()))
					if err != nil {
						return err
					}
					source, ok := tools.VerifiedFile(filepath.ToSlash(relative))
					if !ok {
						return fmt.Errorf("ARTIFACT_UNTRUSTED: toolchain runtime library is outside the verified set: %s", relative)
					}
					if err := copyRuntime(source, filepath.Join(stage, "bin", entry.Name())); err != nil {
						return err
					}
				}
			}
		}
	} else if runtime.GOOS == "linux" && m.CXXRuntime == "shared" {
		// Linux 共享 C++ 运行库模式下在工具链运行目录中查找首个 libcpx-cxx.so 复制到 lib/。
		// In Linux shared C++ runtime mode, locate the first libcpx-cxx.so in toolchain runtime directories and copy it to lib/.
		dest := filepath.Join(stage, "lib", "libcpx-cxx.so")
		for _, dir := range tools.RuntimeDirs {
			source := filepath.Join(dir, "libcpx-cxx.so")
			if _, err := os.Stat(source); err == nil {
				return copyRuntime(source, dest)
			}
		}
		return fmt.Errorf("ENV_TOOLCHAIN_MISSING: missing libcpx-cxx.so")
	}
	return nil
}

// copyRuntime 已有同名运行库只有摘要一致时才能复用，防止工具链文件覆盖组件自带的其他版本。
// copyRuntime reuses an existing runtime file only when digests match, preventing toolchain files from overwriting another component-bundled version.
func copyRuntime(source, dest string) error {
	if present, err := exists(dest); err != nil {
		return err
	} else if present {
		same, err := equalFiles(source, dest)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("RUNTIME_NAME_CONFLICT: %s", dest)
		}
		return nil
	}
	return copyFile(source, dest, 0o755)
}

// checksum 流式读取文件计算 SHA-256，读取与关闭时的错误一并返回。
// checksum streams a file to compute its SHA-256 digest and joins any read and close errors.
func checksum(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), errors.Join(err, f.Close())
}
