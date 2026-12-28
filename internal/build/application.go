// 本文件负责为根目标绑定并生成内置头文件：应用信息头、WASI 槽位权限查询头以及嵌入资源索引头。
// This file binds and generates built-in headers for the root target: application metadata, WASI slot permission lookup, and embedded asset index headers.

package build

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"

	"github.com/klauspost/compress/zstd"
)

// 内置生成器使用带版本的标识，区分应用信息头与嵌入资源头，供生成计划按类型选择处理逻辑。
// infoGenerator 将已渲染的头文件文本写入 Variables["header"]；assetsGenerator 展开并编码嵌入资源。
// Built-in generators use versioned kinds to distinguish rendered info headers from embedded asset headers.
// infoGenerator stores pre-rendered header text in Variables["header"]; assetsGenerator expands and encodes embedded assets.
const (
	infoGenerator   = "kaede-info-v1"
	assetsGenerator = "kaede-assets-v1"
)

// bindApplication 根据根目标可见的 API 选择内置生成器。
// 最终目标、特性和依赖修订号由消费方决定，
// 只在根目标生成这些信息，以免污染可复用的依赖包。
// bindApplication selects built-in generators based on public API defines visible to the root target.
// Because the final target triple, features, and dependency revisions are determined by the consumer,
// these headers are generated only for the root target to avoid polluting reusable dependency packages.
func (p *plan) bindApplication(target *model.Target, triple string) error {
	u := p.root
	// 沿编译依赖检查公开宏，确定根目标实际启用的内置 API。
	// Walk compile dependencies to inspect public defines and determine which built-in APIs are enabled.
	var app, slots, embed bool
	u.visitCompileDependencies(func(dep *unit) {
		app = app || slices.Contains(dep.publicDefines, "KAEDE_APP_API=1")
		slots = slots || slices.Contains(dep.publicDefines, "KAEDE_FS_API=1")
		embed = embed || slices.Contains(dep.publicDefines, "KAEDE_EMBED_API=1")
	})
	if target.Embedded != nil && !embed {
		return fmt.Errorf("MANIFEST_INVALID: %s: [targets.assets] requires kaede/embed", u.key)
	}
	var generated []model.Generator
	info := func(name, header string) {
		generated = append(generated, model.Generator{
			Name: "kaede-" + name, Kind: infoGenerator, Outputs: []string{"kaede/detail/" + name + ".h"},
			Variables: map[string]string{"header": header},
		})
	}
	if app {
		info("application", p.applicationHeader(triple))
	}
	// 槽位权限查询表仅服务于 WASI 目标的预挂载目录能力检查。
	// The slot permission lookup table is only needed for preopened directory checks on WASI targets.
	if slots && model.IsWASI(triple) {
		info("slots", slotsHeader(u.wasi))
	}
	// 即使未声明 [targets.assets]，只要依赖了 kaede/embed 仍生成空索引头文件以保持包含完整。
	// Even without [targets.assets], generate an empty index header whenever kaede/embed is used so includes stay valid.
	if embed {
		assets := model.Generator{Name: "kaede-assets", Kind: assetsGenerator, Outputs: []string{"kaede/detail/assets.h"}}
		if target.Embedded != nil {
			assets.Inputs = target.Embedded.Files
			assets.Variables = map[string]string{"compression": target.Embedded.Compression}
		}
		generated = append(generated, assets)
	}
	// 按大小写不敏感的文件名检查冲突，防止内置头文件覆盖用户生成或配置的头文件。
	// Check for case-insensitive filename conflicts so built-in headers never overwrite user generators or configured headers.
	for _, g := range generated {
		out := g.Outputs[0]
		for _, other := range u.generators {
			if other.Name == g.Name || slices.ContainsFunc(other.Outputs, func(file string) bool { return strings.EqualFold(file, out) }) {
				return fmt.Errorf("MANIFEST_INVALID: generator %q conflicts with %q", other.Name, out)
			}
		}
		for _, config := range u.configure {
			if strings.EqualFold(config.Header, out) {
				return fmt.Errorf("MANIFEST_INVALID: configured header conflicts with %q", out)
			}
		}
	}
	if len(generated) != 0 {
		u.generators = slices.Concat(u.generators, generated)
	}
	return nil
}

// cLiteral 将 UTF-8 字节编码为 C 字符串字面量。
// 对控制字符、非 ASCII 字节、反斜杠、双引号和问号（避免形成 C 三字母词）使用固定三位八进制，防止吸收后续数字。
// cLiteral encodes raw UTF-8 bytes as a C string literal.
// Control bytes, non-ASCII bytes, backslashes, quotes, and '?' (to avoid C trigraphs) use fixed 3-digit octal escapes so following digits are not absorbed.
func cLiteral(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 32 || b >= 127 || b == '\\' || b == '"' || b == '?' {
			fmt.Fprintf(&out, "\\%03o", b)
		} else {
			out.WriteByte(b)
		}
	}
	out.WriteByte('"')
	return out.String()
}

// applicationHeader 由最终构建计划生成应用信息头。按包名去重并排序依赖以保证输出确定性，
// 特性取自根节点，两个数组均以全零项作为哨兵结尾。
// applicationHeader renders the application metadata header from the final build plan.
// Dependencies are deduplicated by package name and sorted for determinism; features come from the root node, and both arrays are zero-sentinel terminated.
func (p *plan) applicationHeader(triple string) string {
	var out strings.Builder
	u := p.root
	fmt.Fprintf(&out, "#pragma once\n#define KAEDE_APP_NAME %s\n#define KAEDE_APP_VERSION %s\n#define KAEDE_APP_TARGET %s\n#define KAEDE_APP_PROFILE %s\n",
		cLiteral(u.pkg), cLiteral(u.packageVersion), cLiteral(triple), cLiteral(p.profile.Name))
	out.WriteString("KAEDE_APP_DATA const kaede_dependency kaede_app_dependencies[] = {\n")
	deps := make(map[string]*unit)
	for _, dep := range p.units {
		if dep.nodeID != u.nodeID {
			deps[dep.pkg] = dep
		}
	}
	for _, name := range slices.Sorted(maps.Keys(deps)) {
		d := deps[name]
		fmt.Fprintf(&out, "{%s,%s,%d},\n", cLiteral(name), cLiteral(d.packageVersion), d.packageRevision)
	}
	out.WriteString("{0,0,0}};\nKAEDE_APP_DATA const char * const kaede_app_features[] = {\n")
	for _, f := range p.graph.Nodes[p.graph.Root].Features {
		fmt.Fprintf(&out, "%s,\n", cLiteral(f))
	}
	out.WriteString("0};\n")
	return out.String()
}

// slotsHeader 为 WASI 生成槽位的声明权限查询，返回 1/2/3 分别对应 Read/Write/Manage，0 表示未声明。
// 声明只规定权限上限，实际挂载由虚拟机决定，每次操作还要检查相应目录句柄的权限。
// slotsHeader generates the declared WASI slot permission lookup, returning 1/2/3 for Read/Write/Manage and 0 if undeclared.
// Declarations specify only the upper bound; actual mounts are decided by the runtime VM and verified per directory handle on each operation.
func slotsHeader(permissions *model.WASIPermissions) string {
	var out strings.Builder
	// 权限为空时仍保留 (void)slot 以避免未用参数告警。
	// Keep (void)slot so empty permission sets do not trigger unused-parameter warnings.
	out.WriteString("#pragma once\n#include <string.h>\nstatic inline int kaede_fs_declared(const char *slot) {\n(void)slot;\n")
	if permissions != nil {
		for _, caps := range []model.WASICapabilities{permissions.Required, permissions.Optional} {
			for level, group := range [][]string{caps.Read, caps.Write, caps.Manage} {
				for _, slot := range group {
					fmt.Fprintf(&out, "if (!strcmp(slot,%s)) return %d;\n", cLiteral(slot), level+1)
				}
			}
		}
	}
	out.WriteString("return 0;\n}\n")
	return out.String()
}

// expandEmbeddedAssets 在包目录内展开资源模式，确认每个源文件与嵌入名称一一对应，
// 再固定生成器输入顺序。使用 os.OpenRoot 限制匹配范围不超过包目录。
// expandEmbeddedAssets expands asset glob patterns within the package directory, ensures a one-to-one mapping between source files and embedded names,
// and fixes the generator input order. os.OpenRoot confines matching strictly to the package directory.
func expandEmbeddedAssets(ctx context.Context, u *unit, g *model.Generator) error {
	root, err := os.OpenRoot(u.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// names 按小写嵌入名映射源文件以防大小写冲突；files 按源文件映射原始嵌入名以防同一文件被赋予多个名称。
	// names maps lowercased embedded names to source files to prevent case-insensitive collisions; files maps source files to original names to prevent duplicate aliases.
	names := map[string]string{}
	files := map[string]string{}
	for _, pattern := range g.Inputs {
		matches, prefix, err := platform.AssetMatches(ctx, root, pattern)
		if err != nil {
			return err
		}
		for _, file := range matches {
			if err := model.ValidateAssetFile(file); err != nil {
				return err
			}
			// 去掉模式的公共前缀得到应用内名称。按小写名称查重，同时保留原始拼写供生成索引使用。
			// Strip the pattern prefix to form the in-app asset name; deduplicate case-insensitively while preserving original casing in the generated index.
			name := strings.TrimPrefix(file, prefix+"/")
			key := strings.ToLower(name)
			if prev, exists := names[key]; exists && prev != file {
				return fmt.Errorf("duplicate embedded name %q for %q and %q", name, prev, file)
			}
			if prev, exists := files[file]; exists && prev != name {
				return fmt.Errorf("conflicting names %q and %q for %q", prev, name, file)
			}
			names[key], files[file] = file, name
			// 限制单个目标的嵌入资源数量，控制生成头文件与索引规模。
			// Cap the embedded file count per target to bound generated header and index size.
			if len(files) > 4096 {
				return fmt.Errorf("at most 4096 embedded files per target")
			}
		}
	}
	// 防止嵌入资源路径直接指向其他生成器的输出文件，导致构建图产生隐式依赖或循环。
	// Prevent embedded assets from referencing outputs of other generators, avoiding implicit dependencies or cycles.
	for _, other := range u.generators {
		for _, output := range other.Outputs {
			if _, found := files[output]; found {
				return fmt.Errorf("asset %q conflicts with a generated output", output)
			}
		}
	}
	// 按路径排序并克隆 Variables 写入 file/<path> 映射，保证输入顺序和缓存键稳定且不污染原结构。
	// Sort paths and clone Variables to store file/<path> mappings, keeping input order and cache keys stable without mutating the caller's map.
	g.Inputs = slices.Sorted(maps.Keys(files))
	g.Variables = maps.Clone(g.Variables)
	for file, name := range files {
		g.Variables["file/"+file] = name
	}
	return nil
}

// renderAssets 将资源编码为 C 数组和名称索引。内容相同的路径共享数据，仍各自保留索引项。
// renderAssets encodes embedded assets as C byte arrays and a lookup index. Paths with identical content share one data blob while keeping separate index entries.
func renderAssets(ctx context.Context, g model.Generator, inputs map[string][]byte) ([]byte, error) {
	var encoder *zstd.Encoder
	if g.Variables["compression"] == "zstd" {
		var err error
		// 固定单线程编码，保证相同输入在任意机器上产出一致的压缩字节流。
		// Pin single-threaded encoding so identical inputs produce byte-identical compressed streams on any host.
		encoder, err = zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		defer encoder.Close()
	}
	// blobs 按原始内容摘要去重，记录数组编号、实际存储字节数和压缩标记（0/1）。
	// blob tracks deduplicated asset payloads keyed by raw content digest, storing array id, encoded length, and compression flag (0/1).
	type blob struct{ id, stored, compressed int }
	blobs := map[string]blob{}
	out := []byte("#pragma once\n")
	var index strings.Builder
	index.WriteString("KAEDE_ASSET_DATA kaede_asset kaede_asset_index[] = {\n")
	for _, file := range g.Inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw := inputs[file]
		hash := digest(string(raw))
		item, known := blobs[hash]
		if !known {
			data := raw
			// 只有压缩后字节数更少才保存压缩表示，索引同时记录原始长度和实际存储长度。
			// Keep the compressed representation only when it is strictly smaller; the index records both raw and stored sizes.
			if encoder != nil && len(raw) > 0 {
				if packed := encoder.EncodeAll(raw, nil); len(packed) < len(raw) {
					data, item.compressed = packed, 1
				}
			}
			item.id, item.stored = len(blobs), len(data)
			blobs[hash] = item
			out = fmt.Appendf(out, "KAEDE_ASSET_DATA unsigned char kaede_asset_%d[] = {\n", item.id)
			// 空资源写一个占位字节以形成有效的 C 数组，索引里的有效长度仍为零。
			// Emit one placeholder byte for empty assets so the C array is valid while keeping stored length at zero in the index.
			if len(data) == 0 {
				out = append(out, '0')
			}
			for i, b := range data {
				out = strconv.AppendUint(out, uint64(b), 10)
				out = append(out, ',')
				if i%32 == 31 {
					out = append(out, '\n')
				}
				if len(out) > maxGeneratorFile {
					return nil, fmt.Errorf("embedded asset header exceeds %d bytes", maxGeneratorFile)
				}
			}
			out = append(out, "};\n"...)
		}
		fmt.Fprintf(&index, "{%s,kaede_asset_%d,%d,%d,%s,%d},\n", cLiteral(g.Variables["file/"+file]), item.id, len(raw), item.stored, cLiteral(hash), item.compressed)
	}
	if encoder != nil {
		out = append(out, "#define KAEDE_ASSET_ZSTD 1\n"...)
	}
	index.WriteString("{0,0,0,0,0,0}};\n")
	return append(out, index.String()...), nil
}
