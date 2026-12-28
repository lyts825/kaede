// author.go 实现作者侧配方发布、源码暂存、补丁规范化、目录打包与摘要回填流程。
// author.go implements author-side recipe publishing, source staging, patch normalization, directory packaging, and digest backfilling.

package registry

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// Publication 汇总一次配方发布的仓库、快照、包身份与可选的修改后源码树摘要，
// 供调用方记录或展示。
// Publication summarizes the registry, snapshot, package identity, and optional patched source tree digest of a recipe publication for callers to record or display.
type Publication struct {
	Registry       string `json:"registry"`        // 目标仓库名称 / Target registry name
	SnapshotSHA256 string `json:"snapshot-sha256"` // 发布后的快照索引或稀疏配置摘要 / Published snapshot index or sparse config digest
	Version
	PatchedTreeSHA256 string `json:"patched-tree-sha256,omitempty"` // 存在覆盖层或补丁时的最终源码树摘要 / Final source tree digest when overlays or patches are present
}

// preparedPort 保存已处理的配方副本、源码对象、预编译变体和索引所需的摘要，
// 发布阶段只消费这份准备结果。
// preparedPort holds the processed recipe copy, source objects, prebuilt variants, and digests required for indexing;
// the publication step consumes only this prepared result.
type preparedPort struct {
	Version
	summary     CatalogSummary         // 仅稀疏仓库发布时填充的目录浏览摘要 / Browsable catalog summary populated only for sparse registry publications
	recipe      string                 // 暂存区中已补全摘要并改写规范补丁名后的配方目录 / Staged recipe directory with digests filled in and canonical patch names
	objects     []preparedSourceObject // 待发布的源码及预编译归档对象清单 / List of source and prebuilt archive objects to publish
	patchedTree string                 // 应用覆盖层和补丁后的源码树摘要，无改动时为空 / Source tree digest after overlays and patches; empty if unmodified
	artifacts   []PackArtifact         // 本次打包核验通过的预编译变体信息 / Prebuilt variant records verified during this pack run
}

// preparedSourceObject 以路径和期望摘要描述待发布的本地字节。
// raw 区分逐文件输入与必须非空的归档。
// preparedSourceObject describes local bytes awaiting publication by path and expected digest.
// raw distinguishes per-file inputs from archives that must be non-empty.
type preparedSourceObject struct {
	// path 与 digest 分别记录本地暂存路径和期望的 SHA-256 摘要。 / Local staged path and expected SHA-256 digest.
	path, digest string
	raw          bool // true 表示逐文件来源（允许空文件）；false 表示必须非空的归档 / true for raw per-file sources (empty allowed); false for non-empty archives
}

// Publish 向离线目录镜像追加不可变的配方修订。先在镜像之外处理作者输入，
// 等引用对象和历史快照都已发布后再替换当前索引。
// Publish appends an immutable recipe revision to an offline directory mirror.
// Author inputs are prepared outside the mirror, and the active index is replaced only after referenced objects and history snapshots are published.
func Publish(ctx context.Context, mirror, registryName, recipeDir, source string) (_ Publication, err error) {
	if !isRegistryName(registryName) {
		return Publication{}, fmt.Errorf("USAGE: invalid registry name %q", registryName)
	}
	if mirror == "" || recipeDir == "" || source == "" {
		return Publication{}, fmt.Errorf("USAGE: publishing requires a mirror, recipe directory and source")
	}
	work, err := os.MkdirTemp("", "kaede-registry-prepare-")
	if err != nil {
		return Publication{}, err
	}
	defer func() { err = errors.Join(err, platform.RemoveAll(work)) }()
	if err := checkAuthorPaths(work, mirror, recipeDir, source); err != nil {
		return Publication{}, err
	}
	prepared, err := preparePort(ctx, work, recipeDir, source)
	if err != nil {
		return Publication{}, err
	}
	digest, err := publishPreparedPort(ctx, mirror, registryName, prepared)
	if err != nil {
		return Publication{}, err
	}
	return Publication{Registry: registryName, SnapshotSHA256: digest, Version: prepared.Version, PatchedTreeSHA256: prepared.patchedTree}, nil
}

// preparePort 按传统离线镜像规则准备源码配方，不启用稀疏仓库的预编译产物与签名处理。
// preparePort prepares a source recipe under legacy offline mirror rules without sparse prebuilt artifacts or signing.
func preparePort(ctx context.Context, work, recipeDir, source string) (preparedPort, error) {
	return prepareAuthorPort(ctx, work, recipeDir, source, nil)
}

// authorPortDraft 只提取计算发布摘要所需的清单片段，
// 准备工作结束后仍由完整的模型解析器校验最终文档。
// authorPortDraft extracts only the manifest sections needed to compute publication digests;
// the final document is still validated by the full model parser once preparation completes.
type authorPortDraft struct {
	Source    *model.Source            `toml:"source"`    // 源码声明草稿（纯预编译配方可为空） / Draft source section (nil for pure prebuilt recipes)
	Build     model.Build              `toml:"build"`     // 构建驱动与相关设置 / Build driver and settings
	Port      model.Port               `toml:"port"`      // 包元信息与许可文件路径 / Package metadata and license file path
	Artifacts []model.PrebuiltArtifact `toml:"artifacts"` // 可选的预编译产物声明列表 / Optional prebuilt artifact declarations
}

// prepareAuthorPort 复制配方目录并在副本上补充实际源码、补丁与产物摘要。
// 完成全量清单校验后再计算最终配方树身份，保留作者原文件。
// prepareAuthorPort copies the recipe directory and fills in actual source, patch, and artifact digests on the staged copy.
// It computes the final recipe tree identity only after full manifest validation, leaving author files untouched.
func prepareAuthorPort(ctx context.Context, work, recipeDir, source string, pack *sparsePack) (preparedPort, error) {
	// 使用受限根复制配方到独立工作目录，避免后续规范化补丁名和回填摘要改动作者源文件。
	// Copy the recipe via a confined root into an isolated working directory so patch renaming and digest backfilling never mutate author files.
	portRoot, err := os.OpenRoot(recipeDir)
	if err != nil {
		return preparedPort{}, err
	}
	defer portRoot.Close()
	recipe := filepath.Join(work, "port")
	if err := os.Mkdir(recipe, 0o755); err != nil {
		return preparedPort{}, err
	}
	if err := copyPort(portRoot.FS(), recipe); err != nil {
		return preparedPort{}, err
	}
	manifest, err := boundedPatchFile(recipe, "port.toml", 1<<20)
	if err != nil {
		return preparedPort{}, err
	}
	var draft authorPortDraft
	if err := toml.Unmarshal(manifest, &draft); err != nil {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: port.toml: %w", err)
	}
	var prepared preparedPort
	// 传统离线镜像不支持预编译产物，必须通过稀疏仓库 pack 流程发布。
	// Legacy offline mirrors do not support prebuilt artifacts; publish them through the sparse registry pack flow.
	if pack == nil && (draft.Build.Driver == "prebuilt" || len(draft.Artifacts) != 0) {
		return preparedPort{}, fmt.Errorf("USAGE: publish prebuilt recipes with kaede registry pack")
	}
	if pack != nil && (draft.Build.Driver == "prebuilt" || len(draft.Artifacts) != 0) {
		// 源码构建配方附加预编译变体时必须签名，以便消费端独立核验产物来源。
		// Native source-built recipes with prebuilt variants must be signed so consumers can independently verify artifact provenance.
		if draft.Build.Driver == "native" && pack.key == nil {
			return preparedPort{}, fmt.Errorf("USAGE: native artifact variants require a signed sparse registry")
		}
		manifest, prepared.artifacts, prepared.objects, err = pack.prepareArtifacts(ctx, work, manifest, draft)
		if err != nil {
			return preparedPort{}, err
		}
	} else if pack != nil && pack.options.ArtifactsDir != "" {
		return preparedPort{}, fmt.Errorf("USAGE: --artifacts-dir requires [[artifacts]] in the recipe")
	}
	// 只有不含源码声明且未传入源码的纯预编译配方可以跳过基础源码准备，
	// 混合变体仍要核实源码及许可。
	// Only pure prebuilt recipes without a source declaration or --source input may skip base source preparation;
	// hybrid variants must still verify source and license files.
	if pack == nil || draft.Build.Driver != "prebuilt" || draft.Source != nil || source != "" {
		var verifyLicense func(*sourceEdits) error
		if pack != nil {
			verifyLicense = func(edit *sourceEdits) error { return verifyAuthorLicense(edit, draft.Port.LicenseFile) }
		}
		manifest, err = prepareAuthorSource(ctx, work, recipe, source, manifest, draft.Source, verifyLicense, &prepared)
		if err != nil {
			return preparedPort{}, err
		}
	} else {
		prepared.SourceKind = "prebuilt"
	}
	// 摘要回填完成后再执行完整模型校验，确保最终写出的 port.toml 严格合法并据此计算配方树摘要。
	// Run full model validation after backfilling digests so the written port.toml is strictly valid before computing the recipe tree digest.
	port, err := model.ParsePort(manifest)
	if err != nil {
		return preparedPort{}, fmt.Errorf("MANIFEST_INVALID: port.toml: %w", err)
	}
	if err := os.WriteFile(filepath.Join(recipe, "port.toml"), manifest, 0o644); err != nil {
		return preparedPort{}, err
	}
	entries, err := scanTree(recipe, false, false)
	if err != nil {
		return preparedPort{}, err
	}
	if _, _, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches)); err != nil {
		return preparedPort{}, err
	}
	prepared.Name, prepared.Version.Version, prepared.Revision = port.Port.Name, port.Port.Version, port.Port.Revision
	if pack != nil {
		prepared.summary = summarizePort(port)
	}
	prepared.PortTreeSHA256 = treeDigest(entries)
	prepared.recipe = recipe
	return prepared, nil
}

// prepareAuthorSource 建立基础树后在逻辑视图中应用覆盖层和配方补丁，
// 并按需检查最终许可文件。归档、基础树和修改后树分别记录摘要。
// prepareAuthorSource builds the base tree, applies overlays and recipe patches in a logical view, and optionally verifies the final license file.
// The archive, base tree, and patched tree each record their own digest.
func prepareAuthorSource(ctx context.Context, work, recipe, source string, manifest []byte, draft *model.Source, verifyLicense func(*sourceEdits) error, prepared *preparedPort) ([]byte, error) {
	if source == "" {
		return nil, fmt.Errorf("USAGE: packing this recipe requires --source")
	}
	var sourceDraft model.Source
	if draft != nil {
		sourceDraft = *draft
	}
	if err := model.ValidateSourceDraft(sourceDraft); err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	actual, objects, logical, err := preparePortSource(ctx, work, source, sourceDraft)
	if err != nil {
		return nil, err
	}
	patchNames, patches, err := authorPatches(recipe, sourceDraft.Patches)
	if err != nil {
		return nil, err
	}
	entries, err := scanTree(recipe, false, false)
	if err != nil {
		return nil, err
	}
	overlay, err := collectRecipeOverlay(entries)
	if err != nil {
		return nil, err
	}
	patchedTree, err := inspectPatchedTree(filepath.Join(work, "tree"), logical, recipe, overlay, patches, verifyLicense)
	if err != nil {
		return nil, err
	}
	actual.PatchedTreeSHA256, actual.Patches = patchedTree, patchNames
	if actual.Kind == "files" {
		prepared.SourceKind = "files"
	}
	prepared.ArchiveSHA256, prepared.SourceTreeSHA256 = actual.SHA256, actual.TreeSHA256
	prepared.patchedTree = patchedTree
	prepared.objects = append(prepared.objects, objects...)
	return authorManifest(manifest, sourceDraft, actual)
}

// preparePortSource 逐文件来源按内容去重待发布对象，目录或归档来源先生成并核验传输文件。
// 两条路径最终复用消费端的展开规则计算树摘要。
// preparePortSource deduplicates per-file source objects by content digest, and stages/verifies transfer archives for directory or archive inputs.
// Both paths reuse consumer materialization rules to compute the tree digest.
func preparePortSource(ctx context.Context, work, source string, actual model.Source) (model.Source, []preparedSourceObject, tree, error) {
	var inputs sourceInputs
	var objects []preparedSourceObject
	if actual.Kind == "files" {
		info, err := os.Lstat(source)
		if err != nil {
			return model.Source{}, nil, nil, err
		}
		if !info.IsDir() {
			return model.Source{}, nil, nil, fmt.Errorf("MANIFEST_INVALID: source.kind files requires a source directory")
		}
		seen := make(map[string]bool)
		for _, file := range sourceFileReferences(actual) {
			name := filepath.FromSlash(file.Path)
			inputs.files = append(inputs.files, sourceFileInput{SourceFileReference: file, root: source, name: name})
			// 逐文件来源按内容摘要去重待发布对象，不同路径共享相同内容时只上传一份。
			// Deduplicate per-file objects by content digest so distinct paths sharing identical bytes upload only once.
			if !seen[file.SHA256] {
				objects = append(objects, preparedSourceObject{path: filepath.Join(work, "tree", name), digest: file.SHA256, raw: true})
				seen[file.SHA256] = true
			}
		}
	} else {
		actual.Kind = "archive"
		inputs.archive = filepath.Join(work, "archive")
		if err := stageArchive(ctx, source, inputs.archive, actual.StripComponents); err != nil {
			return model.Source{}, nil, nil, err
		}
		archive, err := os.Open(inputs.archive)
		if err != nil {
			return model.Source{}, nil, nil, err
		}
		sum, _, err := hashSourceArchive(archive)
		if err := errors.Join(err, archive.Close()); err != nil {
			return model.Source{}, nil, nil, err
		}
		if actual.SHA256 != "" && !strings.EqualFold(actual.SHA256, sum) {
			return model.Source{}, nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: source.sha256 expected %s, got %s", actual.SHA256, sum)
		}
		actual.SHA256 = sum
		objects = append(objects, preparedSourceObject{path: inputs.archive, digest: sum})
	}
	// 统一走消费端的物化逻辑，确保作者侧生成的树摘要与消费端校验结果一致。
	// Reuse consumer-side materialization so author-generated tree digests match consumer verification exactly.
	if err := inputs.materialize(ctx, work, actual.StripComponents, actual.IncludeFiles, actual.SHA256, ""); err != nil {
		return model.Source{}, nil, nil, err
	}
	logical, err := loadSourceTreeRecord(work)
	if err != nil {
		return model.Source{}, nil, nil, err
	}
	actual.TreeSHA256 = treeDigest(logical)
	return actual, objects, logical, nil
}

// authorManifest 将实际计算的源码信息补入发布副本。已有摘要不符时拒绝发布，
// 所有字段一致时保留原始 TOML 字节以稳定配方摘要。
// authorManifest writes computed source metadata into the staged manifest copy.
// Mismatched existing digests are rejected; when all fields already match, the original TOML bytes are preserved to keep recipe digests stable.
func authorManifest(data []byte, draft, source model.Source) ([]byte, error) {
	pins := []struct{ field, prior, actual string }{
		{"sha256", draft.SHA256, source.SHA256},
		{"tree-sha256", draft.TreeSHA256, source.TreeSHA256},
		{"patched-tree-sha256", draft.PatchedTreeSHA256, source.PatchedTreeSHA256},
	}
	for _, pin := range pins {
		// 草稿中已固定的摘要允许大小写差异，但不允许内容不一致。
		// Existing pinned digests in the draft may differ in letter case, but their values must match.
		if pin.prior != "" && !strings.EqualFold(pin.prior, pin.actual) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: source.%s expected %s, got %s", pin.field, pin.prior, pin.actual)
		}
	}
	// 所有受控字段均已是规范值时直接保留原字节，避免重新序列化破坏注释或格式并保持配方摘要稳定。
	// Preserve original bytes when all controlled fields are already canonical to avoid disturbing comments/formatting or changing the recipe digest.
	if draft.Kind == source.Kind && draft.SHA256 == source.SHA256 && draft.TreeSHA256 == source.TreeSHA256 &&
		draft.PatchedTreeSHA256 == source.PatchedTreeSHA256 && slices.Equal(draft.Patches, source.Patches) {
		return data, nil
	}
	var document map[string]any
	if err := toml.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	fields, _ := document["source"].(map[string]any)
	if fields == nil {
		fields = make(map[string]any)
		document["source"] = fields
	}
	fields["kind"], fields["tree-sha256"] = source.Kind, source.TreeSHA256
	if source.SHA256 != "" {
		fields["sha256"] = source.SHA256
	}
	if len(source.Patches) != 0 {
		fields["patches"] = source.Patches
	}
	if source.PatchedTreeSHA256 != "" {
		fields["patched-tree-sha256"] = source.PatchedTreeSHA256
	}
	return toml.Marshal(document)
}

// authorPatches 按声明顺序校验非空且不重复的补丁，支持文件名或已有摘要。
// 只在暂存副本中改成以内容摘要命名的规范文件。
// authorPatches validates non-empty, non-duplicate patches in declared order, accepting either filenames or existing digests.
// Files are renamed to canonical digest filenames only inside the staged copy.
func authorPatches(recipe string, names []string) ([]string, []verifiedPatch, error) {
	if len(names) > maxPatchSeries {
		return nil, nil, fmt.Errorf("source requires more than %d patches", maxPatchSeries)
	}
	var digests []string
	var patches []verifiedPatch
	remaining := int64(maxPatchInput) // 整组补丁共享的输入字节余量 / Shared remaining input-byte budget for the entire patch series
	seen := make(map[string]bool)
	for _, name := range names {
		filename := name
		// 已固定摘要的条目对应 patches/<sha256>.patch；否则须为安全的 .patch 文件名。
		// Digest-pinned entries map to patches/<sha256>.patch; otherwise require a safe .patch filename.
		if validDigest(name) {
			filename += ".patch"
		} else if !safeComponent(name) || !strings.HasSuffix(name, ".patch") {
			return nil, nil, fmt.Errorf("MANIFEST_INVALID: invalid recipe patch %q", name)
		}
		file := filepath.Join("patches", filename)
		data, err := boundedPatchFile(recipe, file, remaining)
		if err != nil {
			return nil, nil, err
		}
		remaining -= int64(len(data))
		digest := digestBytes(data)
		if len(data) == 0 || seen[digest] {
			return nil, nil, fmt.Errorf("MANIFEST_INVALID: empty or repeated patch %s", file)
		}
		seen[digest] = true
		if validDigest(name) && name != digest {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: recipe patch %s does not match its SHA-256", file)
		}
		// 仅在暂存副本内把普通文件名重命名为摘要文件名，若目标已存在则拒绝静默覆盖。
		// Rename plain filenames to digest filenames only in the staged copy, refusing silent overwrite if the target already exists.
		if canonical := digest + ".patch"; filename != canonical {
			src := filepath.Join(recipe, file)
			dst := filepath.Join(recipe, "patches", canonical)
			if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
				if err != nil {
					return nil, nil, err
				}
				return nil, nil, fmt.Errorf("duplicate normalized patch %s", canonical)
			}
			if err := os.Rename(src, dst); err != nil {
				return nil, nil, err
			}
		}
		digests = append(digests, digest)
		patches = append(patches, verifiedPatch{name: filename, data: data})
	}
	return digests, patches, nil
}

// stageArchive 接受已打好的常规归档，或将源码目录封装成 ZIP。目录模式不引入外层包装目录，
// 因此不能再剥离路径分量。
// stageArchive accepts an existing regular archive or packs a source directory into a ZIP.
// Directory mode adds no outer wrapper directory, so strip-components must be 0.
func stageArchive(ctx context.Context, source, archive string, strip int) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if strip != 0 {
			return fmt.Errorf("MANIFEST_INVALID: source directory requires strip-components = 0")
		}
		return writeDirectoryZIP(ctx, source, archive)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: source must be a regular archive or source directory")
	}
	file, err := openRegular(filepath.Dir(source), filepath.Base(source))
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := sourceArchiveSize(file); err != nil {
		return err
	}
	return copyRegular(io.LimitReader(file, maxSourceArchiveInput+1), archive, 0o644)
}

// writeDirectoryZIP 按遍历顺序写入无压缩 ZIP，规范化权限并跳过根部版本库与构建状态。
// 文件先核对身份和大小，符号链接只保存相对目标。
// writeDirectoryZIP writes a stored (uncompressed) ZIP in walk order, normalizing modes and skipping top-level VCS and build state.
// Regular files are checked for identity and size before reading, while symlinks record only their relative target text.
func writeDirectoryZIP(ctx context.Context, source, destination string) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	file, err := os.Create(destination)
	if err != nil {
		return err
	}
	writer := zip.NewWriter(file)
	names := make(map[string]string)
	var total int64
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// 这里比较相对根目录的完整路径，只排除顶层的版本库与构建状态，
		// 避免无意打包开发机的本地状态。
		// Compare the full root-relative path to skip only top-level repository and build state so local machine state is not packaged.
		if name == ".git" || name == ".kaede" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := checkPath(names, name); err != nil {
			return err
		}
		if len(names) > maxSourceArchiveEntries || len(name) > 1024 || strings.Count(name, "/") >= 64 {
			return fmt.Errorf("source directory exceeds archive path or entry limits at %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		switch {
		case entry.IsDir():
			header.SetMode(fs.ModeDir | 0o755)
			header.Name += "/"
			_, err := writer.CreateHeader(header)
			return err
		case entry.Type()&fs.ModeSymlink != 0:
			header.SetMode(fs.ModeSymlink | 0o777)
			// 归档保存链接目标文本，不能跟随链接读取目标内容。先按源码恢复时的规则检查链接写法。
			// Archives store link target text rather than following the target; validate link syntax with the same rules used during extraction.
			target, err := root.Readlink(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			if _, err := linkParts(target); err != nil {
				return err
			}
			body, err := writer.CreateHeader(header)
			if err != nil {
				return err
			}
			_, err = io.WriteString(body, target)
			return err
		case entry.Type().IsRegular():
			input, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer input.Close()
			// 从目录遍历到打开文件之间可能发生替换，必须以已打开的文件身份和大小复核单项及累计限制。
			// A file may be replaced between directory walk and Open, so re-verify identity and both per-file and cumulative limits on the opened handle.
			opened, err := input.Stat()
			if err != nil {
				return err
			}
			size := opened.Size()
			if !opened.Mode().IsRegular() || !os.SameFile(info, opened) || size > maxSourceArchiveFile || size > maxSourceArchiveInput-total {
				return fmt.Errorf("invalid or oversized source file %q", name)
			}
			total += size
			header.SetMode(fileMode(treeEntry{Executable: opened.Mode().Perm()&0o111 != 0}))
			body, err := writer.CreateHeader(header)
			if err != nil {
				return err
			}
			// 多读一个字节可以识别复制期间增长的文件，读到的长度更短则说明文件被截断。
			// Read one extra byte to detect files that grow during copy; a shorter count indicates truncation.
			n, err := io.Copy(body, io.LimitReader(input, size+1))
			if err == nil && n != size {
				err = fmt.Errorf("source file %q changed size while packaging", name)
			}
			return err
		default:
			return fmt.Errorf("unsupported source directory entry %q", name)
		}
	})
	return errors.Join(err, writer.Close(), file.Close())
}
