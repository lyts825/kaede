// generation.go 负责计算组件构建身份与产物摘要，投影变体目录并生成环境代次索引。
// generation.go computes component build identities and artifact digests, projects variant directories, and writes generation indexes.

package env

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// variantInput 界定组件构建身份的输入范围，避免把本次二进制输出纳入自身身份。
// 公开头属于输入，即使纯头文件包没有编译动作也要参与计算。
// variantInput defines the input scope for a component's build identity, excluding binary outputs from their own identity.
// Public headers count as inputs so even header-only packages participate in identity hashing.
type variantInput struct {
	Schema    int                     `json:"schema"`                   // 输入结构版本号，当前固定为 1。 / Input schema version, currently fixed at 1.
	Target    string                  `json:"target"`                   // 目标三元组。 / Target triple.
	Compiler  string                  `json:"compiler"`                 // 编译器目标三元组（Toolchain.CompilerTarget）。 / Compiler target triple (Toolchain.CompilerTarget).
	Toolchain string                  `json:"toolchain"`                // 工具链摘要。 / Toolchain digest.
	Component envshim.Component       `json:"component"`                // 投影前的组件逻辑声明（保持与代次无关）。 / Logical component declaration before projection (generation-independent).
	Evidence  model.ComponentEvidence `json:"evidence"`                 // 构建来源与选项证据。 / Build provenance and option evidence.
	Headers   []ownedFile             `json:"public_headers,omitempty"` // 排序后的公开头文件清单，仅纳入 include/ 下条目。 / Sorted public header list covering only entries under include/.
}

// componentReceipt 分别保存构建输入身份与实际产物集合的摘要，
// 使消费方可以区分配置变化和产物变化。
// componentReceipt stores the digests of build inputs and produced artifacts separately
// so consumers can distinguish configuration changes from artifact changes.
type componentReceipt struct {
	BuildID        string       `json:"build_id"`        // Inputs 的 JSON 摘要。 / JSON digest of Inputs.
	ArtifactDigest string       `json:"artifact_sha256"` // 全部排序后 Files 的 JSON 摘要。 / JSON digest of all sorted Files.
	Inputs         variantInput `json:"inputs"`
	Files          []ownedFile  `json:"files"`
}

// componentPlan 保存组件记录及源路径、组件内路径之间的双向映射，供复制和改写消费接口共用。
// componentPlan holds a component receipt and bidirectional maps between staged source paths and in-variant paths,
// shared across copying and interface-rewriting steps.
type componentPlan struct {
	receipt componentReceipt
	paths   map[string]string // 暂存区相对源路径（含包含目录自身）→ 变体目录内相对路径。 / Staged source path (including include dirs) to in-variant relative path.
	sources map[string]string // 变体目录内相对文件路径 → 暂存区相对源文件路径。 / In-variant relative file path to staged source file path.
}

// contentID 对结构化内容的紧凑 JSON 字节计算摘要，统一组件、文件集合和代次的身份算法。
// contentID computes a digest over the compact JSON encoding of structured data, unifying identity hashing for components, file sets, and generations.
func contentID(v any) (string, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return envshim.Digest(body), nil
}

// componentFiles 收集组件公开头、库、运行库、许可证及模块文件，
// 检查目标重名并分开计算输入和产物的摘要。
// componentFiles collects a component's public headers, libraries, runtime files, licenses, and modules,
// checks for destination collisions, and computes input and artifact digests separately.
func componentFiles(ctx context.Context, stage string, c envshim.Component, input model.ComponentEvidence, m envshim.Metadata) (componentPlan, error) {
	p := componentPlan{paths: map[string]string{}, sources: map[string]string{}}
	// 按小写目标路径去重，提前暴露在大小写不敏感文件系统上的覆盖冲突。
	// Deduplicate by lowercased destination path to catch overwrite conflicts on case-insensitive filesystems early.
	seen := map[string]string{}
	r := &p.receipt
	r.Inputs = variantInput{Schema: 1, Target: m.Target, Compiler: m.Toolchain.CompilerTarget, Toolchain: m.Toolchain.Digest, Component: c, Evidence: input}
	add := func(src, dst string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 同一源文件被重复引用时忽略；不同源文件落到同一目标路径则视为不匹配。
		// Ignore duplicate references to the same source file; treat distinct sources mapping to the same destination as a mismatch.
		if prior, ok := seen[strings.ToLower(dst)]; ok {
			if prior != src {
				return fmt.Errorf("ENV_MISMATCH: %s and %s both map to %s", prior, src, dst)
			}
			return nil
		}
		if !validRelative(src) || !validRelative(dst) {
			return fmt.Errorf("ENV_CORRUPT: invalid artifact %q", src)
		}
		seen[strings.ToLower(dst)] = src
		file, err := fileRecord(stage, src)
		if err != nil {
			return err
		}
		// 组件产物清单只接受普通文件，拒绝目录或符号链接进入变体摘要。
		// Component artifact manifests accept regular files only; reject directories and symbolic links.
		if file.Link != "" || file.Dir {
			return fmt.Errorf("ENV_CORRUPT: expected regular file %q", src)
		}
		file.Path = dst
		r.Files = append(r.Files, file)
		if strings.HasPrefix(dst, "include/") {
			r.Inputs.Headers = append(r.Inputs.Headers, file)
		}
		p.paths[src] = dst
		p.sources[dst] = src
		return nil
	}
	// 按包含目录的原先顺序分配编号，使同名头各自保留路径且不改变编译器的查找顺序。
	// 先登记目录自身映射，确保空的包含目录后续也能被投影出来。
	// Number include directories in their original order so identically named headers keep separate paths without altering search precedence.
	// Record the directory mapping itself first so empty include directories are also projected later.
	for i, dir := range c.Interface.IncludeDirs {
		base := fmt.Sprintf("include/%d", i)
		p.paths[dir] = base
		root := filepath.Join(stage, filepath.FromSlash(dir))
		err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			return add(path.Join(dir, filepath.ToSlash(rel)), path.Join(base, filepath.ToSlash(rel)))
		})
		if err != nil {
			return p, err
		}
	}
	// 非头文件产物沿用其在暂存区中的相对路径（如 lib/、bin/、share/ 等）。
	// Non-header artifacts keep their relative paths from staging (such as lib/, bin/, and share/).
	for _, file := range slices.Concat([]string{c.Interface.Library, c.Interface.ImportLibrary}, c.RuntimeFiles, c.Licenses) {
		if file != "" {
			if err := add(file, file); err != nil {
				return p, err
			}
		}
	}
	for _, mod := range c.Modules {
		if err := add(mod.Source, mod.Source); err != nil {
			return p, err
		}
	}
	// 排序后分别计算输入与产物摘要，确保结果与文件遍历顺序无关。
	// Sort entries before computing input and artifact digests so results do not depend on traversal order.
	sortFiles(r.Files)
	sortFiles(r.Inputs.Headers)
	var err error
	if r.BuildID, err = contentID(r.Inputs); err != nil {
		return p, err
	}
	r.ArtifactDigest, err = contentID(r.Files)
	return p, err
}

// project 把组件变体投影到按包名、版本和构建标识组织的目录，
// 在安装索引中改写库、头文件和模块路径。
// mapping 记录暂存区源路径到投影路径的映射，供后续改写构建记录复用。
// project materializes a component variant into a directory keyed by package, version, and build ID,
// and rewrites library, include, and module paths in the installation index.
// mapping records staged source paths to projected paths for rewriting the build receipt later.
func (p componentPlan) project(ctx context.Context, stage, base, cache string, c *envshim.Component, mapping map[string]string) error {
	r := p.receipt
	version := cmp.Or(c.Version, "0.0.0")
	// 禁止版本号携带目录分隔符或越界片段，确保变体目录严格位于 base/pkgs/<pkg>/<ver>/<id> 下。
	// Reject version strings with path separators or traversal segments so variant directories stay strictly under base/pkgs/<pkg>/<ver>/<id>.
	if !model.ValidName(c.Package) || !validRelative(version) || strings.Contains(version, "/") {
		return fmt.Errorf("ENV_CORRUPT: invalid package identity %q", c.Package)
	}
	// 取 BuildID 前 20 位作为变体短目录名。
	// Use the first 20 characters of BuildID as the short variant directory name.
	prefix := path.Join(base, "pkgs", c.Package, version, r.BuildID[:20])
	c.BuildID, c.ArtifactDigest, c.Origin = r.BuildID, r.ArtifactDigest, r.Inputs.Evidence.SourceID
	c.Receipt = path.Join(prefix, "receipt.json")
	if _, err := os.Lstat(filepath.Join(stage, prefix)); !os.IsNotExist(err) {
		return fmt.Errorf("ENV_MISMATCH: variant path collision %s", prefix)
	}
	for src, dst := range p.paths {
		mapping[src] = path.Join(prefix, dst)
	}
	inputs, err := json.Marshal(r.Inputs)
	if err != nil {
		return err
	}
	variant := actioncache.Variant{BuildID: r.BuildID, ArtifactDigest: r.ArtifactDigest, Inputs: inputs, Files: r.Files}
	sources := make(map[string]string, len(r.Files))
	for name, src := range p.sources {
		sources[name] = filepath.Join(stage, filepath.FromSlash(src))
	}
	// 通过动作缓存投影变体文件：缺失对象从暂存区源路径校验入库，已存在但摘要不符时报错，
	// 最终向目标目录写出独立文件副本。
	// Project variant files through the action cache: missing objects are verified and ingested from staging,
	// existing mismatches fail, and independent file copies are written to the destination directory.
	if err := actioncache.ProjectVariant(ctx, cache, filepath.Join(stage, filepath.FromSlash(prefix)), variant, sources); err != nil {
		return err
	}
	// ProjectVariant 只投影普通文件，这里显式补建空的包含目录。
	// ProjectVariant only projects regular files, so recreate empty include directories explicitly here.
	for _, dir := range c.Interface.IncludeDirs {
		if err := os.MkdirAll(filepath.Join(stage, filepath.FromSlash(prefix), filepath.FromSlash(p.paths[dir])), 0755); err != nil {
			return err
		}
	}
	rewrite := func(name string) string {
		if name == "" {
			return ""
		}
		return path.Join(prefix, p.paths[name])
	}
	c.Interface.Library = rewrite(c.Interface.Library)
	c.Interface.ImportLibrary = rewrite(c.Interface.ImportLibrary)
	// 组件记录需保留与代次无关的逻辑路径，改写安装索引之前先复制各个切片。
	// Component receipts keep generation-independent logical paths, so clone slices before rewriting the installation index.
	remap := func(values []string) []string {
		result := slices.Clone(values)
		for i, v := range result {
			result[i] = rewrite(v)
		}
		return result
	}
	c.Interface.IncludeDirs = remap(c.Interface.IncludeDirs)
	c.Licenses = remap(c.Licenses)
	c.RuntimeFiles = remap(c.RuntimeFiles)
	c.Modules = slices.Clone(c.Modules)
	for i, v := range c.Modules {
		c.Modules[i].Source = rewrite(v.Source)
	}
	_, err = writeDocument(stage, c.Receipt, r)
	return err
}

// writeDocument 将带缩进和末尾换行的完整 JSON 字节写到指定位置，返回与磁盘内容对应的摘要。
// writeDocument writes indented JSON with a trailing newline to the target path and returns the digest matching the bytes on disk.
func writeDocument(root, name string, v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	return envshim.Digest(data), platform.WriteFile(filepath.Join(root, filepath.FromSlash(name)), data, 0644)
}

// createGeneration 根据组件构建身份和产物摘要生成环境代次，再创建统一的组件索引。
// CLI、编译器入口及 CMake 读取相同字节，旧的安装路径保留一份兼容副本。
// createGeneration derives the environment generation from component build IDs and artifact digests,
// then writes a single canonical component index shared by the CLI, compiler shims, and CMake,
// while retaining a compatible copy at the legacy install path.
func createGeneration(ctx context.Context, stage string, m *envshim.Metadata, install *envshim.Installation, inputs map[string]model.ComponentEvidence) error {
	plans := make([]componentPlan, len(install.Components))
	var ids [][2]string
	// 第一阶段：收集每个组件的输入/产物清单并计算 BuildID 与 ArtifactDigest。
	// Phase 1: collect each component's input/artifact manifests and compute BuildID and ArtifactDigest.
	for i, c := range install.Components {
		ev, ok := inputs[c.ID()]
		if !ok {
			return fmt.Errorf("ENV_CORRUPT: missing build inputs for %s", c.ID())
		}
		p, err := componentFiles(ctx, stage, c, ev, *m)
		if err != nil {
			return fmt.Errorf("%s: %w", c.ID(), err)
		}
		plans[i] = p
		ids = append(ids, [2]string{p.receipt.BuildID, p.receipt.ArtifactDigest})
	}
	// 代次标识由协议版本、环境维度及有序的组件 (BuildID, ArtifactDigest) 对共同决定。
	// The generation ID is determined by the protocol version, environment dimensions, and ordered component (BuildID, ArtifactDigest) pairs.
	generation, err := contentID([]any{"kaede-components-v1", m.Target, m.Toolchain.Digest, m.Profile, m.Layout, m.DirectComponents, ids})
	if err != nil {
		return err
	}
	m.Generation, install.Generation = generation, generation
	// 第二阶段：把每个组件投影到 generations/<gen[:20]>/pkgs/... 并改写 install.Components 路径。
	// Phase 2: project each component under generations/<gen[:20]>/pkgs/... and rewrite paths in install.Components.
	base := path.Dir(m.IndexFile())
	mapping := map[string]string{}
	for i, p := range plans {
		if err := p.project(ctx, stage, base, m.Toolchain.CacheDir, &install.Components[i], mapping); err != nil {
			return err
		}
	}
	// 所有组件的相对路径都已切换到新代次，此时才可计算最终索引摘要并更新构建记录。
	// Only after every component's relative paths move to the new generation can the final index digest be computed and the receipt updated.
	if m.InstallSHA256, err = writeDocument(stage, m.IndexFile(), install); err != nil {
		return err
	}
	// 在旧路径保留同字节副本供兼容工具读取，最后用 LoadInstallation 做一次自检。
	// Keep an identical copy at the legacy path for compatibility readers, then run LoadInstallation as a self-check.
	if err := copyFile(filepath.Join(stage, m.IndexFile()), filepath.Join(stage, envshim.InstallFile), 0644); err != nil {
		return err
	}
	if err := rewriteReceipt(stage, m, mapping); err != nil {
		return err
	}
	_, err = envshim.LoadInstallation(stage, *m)
	return err
}
