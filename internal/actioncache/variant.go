// 组件构建变体凭据（Variant）的校验、入库投影与列表查询。
// Validation, CAS projection, and listing for component build variant receipts (Variant).

package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"kaede/internal/platform"
)

// FileRecord 是环境清单和组件凭据共用的文件记录。组件变体只允许普通文件，
// 不能通过目录项或符号链接引用可写的工程文件。
// FileRecord is the shared file entry for environment manifests and component receipts; variants restrict entries to regular files.
type FileRecord struct {
	Path   string `json:"path"`                // 相对斜杠路径；变体记录中要求严格递增且可本地化。 / Slash-separated relative path; must be strictly increasing and local in variants.
	SHA256 string `json:"sha256,omitempty"`    // 普通文件内容的无前缀小写十六进制 SHA-256。 / Unprefixed lowercase hex SHA-256 of regular file content.
	Size   int64  `json:"size,omitempty"`      // 普通文件字节大小，不允许为负。 / Non-negative byte size of a regular file.
	Mode   uint32 `json:"mode,omitempty"`      // 低 9 位文件权限掩码（0o777）。 / Lower 9-bit POSIX permission mask (0o777).
	Dir    bool   `json:"directory,omitempty"` // 目录项标记；组件变体中禁止出现。 / Directory marker; forbidden in component variants.
	Link   string `json:"symlink,omitempty"`   // 符号链接目标；组件变体中禁止出现。 / Symlink target; forbidden in component variants.
}

// Variant 保存输入已完全确定的组件构建记录。它只能说明输入与文件的对应关系，
// 消费方仍须先验证依赖选择、工具链和各构建动作。
// Variant stores a fully determined component build receipt tying canonical inputs to output files; consumers must still verify resolution, toolchain, and actions.
type Variant struct {
	BuildID        string          `json:"build_id"`        // Inputs 经规范 JSON 序列化后的 SHA-256（无前缀）。 / Unprefixed SHA-256 of canonicalized Inputs JSON.
	ArtifactDigest string          `json:"artifact_sha256"` // Files 经 JSON 序列化后的 SHA-256（无前缀）。 / Unprefixed SHA-256 of marshaled Files JSON.
	Inputs         json.RawMessage `json:"inputs"`          // 完整输入凭据原始 JSON，原样参与 BuildID 校验。 / Raw input receipt JSON hashed to validate BuildID.
	Files          []FileRecord    `json:"files"`           // 严格按 Path 递增排列的输出普通文件清单。 / Regular output file entries sorted strictly by Path.
}

// VariantInfo 面向列表和验证命令汇总变体的来源、平台与体积。
// Verified 标明是否要求逐个复核内容对象。
// VariantInfo summarizes a variant's origin, target, toolchain, and size for list/verify commands; Verified records whether CAS objects were re-hashed.
type VariantInfo struct {
	BuildID        string `json:"build_id"`                  // 组件构建标识。 / Component build identifier.
	ArtifactDigest string `json:"artifact_sha256"`           // 产物清单摘要。 / Artifact file-list digest.
	Component      string `json:"component"`                 // "<package>/<interface>" 形式的组件名。 / Component name formatted as "<package>/<interface>".
	Origin         string `json:"source_id"`                 // 源码来源标识。 / Source origin identifier.
	Target         string `json:"target"`                    // 目标平台三元组。 / Target platform triple.
	Toolchain      string `json:"toolchain"`                 // 构建所用的工具链标识。 / Toolchain identifier used for the build.
	Prebuilt       string `json:"prebuilt_sha256,omitempty"` // 若来自预编译包，则为其摘要。 / Prebuilt archive digest when sourced from a prebuilt.
	Files          int    `json:"files"`                     // 包含的输出文件数量。 / Number of output files in the variant.
	Bytes          int64  `json:"bytes"`                     // 输出文件累计字节大小。 / Total byte size across output files.
	Verified       bool   `json:"verified"`                  // 本次查询是否逐个复核了 CAS 内容对象摘要。 / Whether every CAS object digest was re-verified during this query.
}

// variantFields 从输入凭据中提取管理缓存需要的字段，原始 Inputs 仍完整参与构建标识的计算。
// variantFields extracts cache-management metadata from Inputs while keeping the raw JSON intact for BuildID verification.
type variantFields struct {
	Schema            int    // 凭据格式版本，当前仅接受 1。 / Receipt schema version (currently only 1 is accepted).
	Target, Toolchain string // 目标平台与工具链标识。 / Target platform and toolchain identifiers.
	Component         struct {
		Package   string
		Interface struct{ Name string }
	}
	Evidence struct {
		Source   string                 `json:"source_id"`
		Prebuilt string                 `json:"prebuilt_sha256"`
		Actions  []struct{ Key string } // 关联的动作键列表，供 GC 保留底层动作缓存映射。 / Associated action keys retained by GC.
	}
}

// validate 分别从输入和输出文件列表重算构建标识与产物摘要。
// 文件名须严格递增且能在当前主机安全定位，防止重复路径、目录穿越或链接混入组件。
// validate recomputes BuildID and ArtifactDigest and enforces strictly ordered, local, regular-file entries.
func (v Variant) validate(id string) (variantFields, error) {
	var inputs variantFields
	body, err := json.Marshal(v.Inputs)
	files, encodeErr := json.Marshal(v.Files)
	if !validDigest(digestPrefix+id) || v.BuildID != id || err != nil || encodeErr != nil ||
		bytesDigest(body) != digestPrefix+id || bytesDigest(files) != digestPrefix+v.ArtifactDigest ||
		json.Unmarshal(body, &inputs) != nil || inputs.Schema != 1 || inputs.Target == "" || inputs.Component.Package == "" || inputs.Component.Interface.Name == "" {
		return inputs, fmt.Errorf("INTEGRITY_FAILURE: invalid component receipt %q", id)
	}
	// 逐项核对严格递增路径、无盘符/反斜杠/NUL、可本地化、普通文件、权限掩码、非负大小和合法摘要。
	// Verify strictly increasing local paths without drive/backslash/NUL, regular file type, 0777 mode mask, non-negative size, and valid digest.
	previous := ""
	for _, file := range v.Files {
		name := file.Path
		if name <= previous || name == "." || name != path.Clean(name) || strings.ContainsAny(name, ":\\\x00") || !filepath.IsLocal(filepath.FromSlash(name)) ||
			file.Link != "" || file.Dir || file.Mode&^0777 != 0 || file.Size < 0 || !validDigest(digestPrefix+file.SHA256) {
			return inputs, fmt.Errorf("INTEGRITY_FAILURE: invalid component file %q", name)
		}
		previous = name
	}
	return inputs, nil
}

// variantPath 按输入计算出的构建标识定位组件凭据，实际文件内容由各自的摘要定位。
// variantPath returns the receipt index path for build id; file contents live separately in CAS by digest.
func (s store) variantPath(id string) string {
	return filepath.Join(s.dir, "variants", "sha256", id+".json")
}

// maxVariantBytes 同时限制组件变体收据的读写长度，避免写出缓存端无法再次加载的记录。
// maxVariantBytes bounds both read and write sizes of variant receipts so persisted entries remain reloadable.
const maxVariantBytes = 64 << 20

// readVariant 对有大小限制的普通文件做严格 JSON 解码，并检查尾部没有其他值，最后复核凭据和路径。
// readVariant strictly decodes a size-bounded regular receipt file, rejects trailing JSON values, and validates its contents.
func (s store) readVariant(id string) (Variant, variantFields, error) {
	var v Variant
	var fields variantFields
	name := s.variantPath(id)
	st, err := os.Lstat(name)
	if err != nil {
		return v, fields, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxVariantBytes {
		return v, fields, fmt.Errorf("INTEGRITY_FAILURE: invalid variant index %s", id)
	}
	f, err := os.Open(name)
	if err != nil {
		return v, fields, err
	}
	defer f.Close()
	// 多读 1 字节配合严格解码和尾随值检查，拒绝超限、未知字段或拼接多个 JSON 对象。
	// Read up to maxVariantBytes+1 with DisallowUnknownFields and an EOF check to reject oversize, unknown, or trailing JSON data.
	dec := json.NewDecoder(io.LimitReader(f, maxVariantBytes+1))
	dec.DisallowUnknownFields()
	if dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF {
		return v, fields, fmt.Errorf("INTEGRITY_FAILURE: invalid variant index %s", id)
	}
	fields, err = v.validate(id)
	return v, fields, err
}

// ProjectVariant 在同一构建标识的独占锁内比对已有凭据。
// 缺失内容可以由已验证的暂存文件补齐，现有内容的摘要与预期不符时必须报错。环境中只安装独立副本。
// ProjectVariant reconciles a variant receipt under a per-BuildID exclusive lock, populating missing CAS objects from sources and installing independent copies to dest.
func ProjectVariant(ctx context.Context, cache, dest string, v Variant, sources map[string]string) (resultErr error) {
	if _, err := v.validate(v.BuildID); err != nil {
		return err
	}
	// 锁顺序：缓存共享锁 → 按构建标识（独立域 kaede.variant.v1）的逐键独占锁。
	// Lock order: shared cache lease -> exclusive per-BuildID lock in domain kaede.variant.v1.
	s := store{cache}
	lease, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lease()) }()
	unlock, err := s.lock(ctx, fingerprint("kaede.variant.v1", v.BuildID))
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, unlock()) }()
	index := s.variantPath(v.BuildID)
	old, _, err := s.readVariant(v.BuildID)
	hit := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// 同一份完整输入只能对应一份产物清单。不同结果可能意味着遗漏了输入或出现非确定性构建。
	// Identical inputs must yield a single artifact digest; divergence indicates missing inputs or nondeterminism.
	if hit && old.ArtifactDigest != v.ArtifactDigest {
		return fmt.Errorf("INTEGRITY_FAILURE: build %s produced different artifacts (%s and %s)", v.BuildID, old.ArtifactDigest, v.ArtifactDigest)
	}
	// 逐个确保内容对象已入库（缺失时从 sources 写入并校验摘要），再向 dest 写出独立副本。
	// Ensure each object is stored in CAS (copying from sources if missing) and materialize an independent copy at dest.
	for _, file := range v.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		digest := digestPrefix + file.SHA256
		stored := s.objectPath(digest)
		info, err := os.Lstat(stored)
		if errors.Is(err, os.ErrNotExist) {
			if err := copyFile(sources[file.Path], stored, 0644, digest); err != nil {
				return fmt.Errorf("INTEGRITY_FAILURE: store %s: %w", file.Path, err)
			}
		} else if err != nil || !info.Mode().IsRegular() || info.Size() != file.Size {
			return fmt.Errorf("INTEGRITY_FAILURE: invalid cached object %s for %s", digest, file.Path)
		}
		output := filepath.Join(dest, filepath.FromSlash(file.Path))
		if err := copyFile(stored, output, fs.FileMode(file.Mode), digest); err != nil {
			// 复制失败后复核源对象，区分缓存对象损坏与目标目录写入失败。
			// Re-verify the CAS source on copy failure to distinguish corruption from destination write errors.
			if !verifiedFile(stored, digest) {
				return fmt.Errorf("INTEGRITY_FAILURE: cached object %s for %s: %w", digest, file.Path, err)
			}
			return err
		}
	}
	// 命中时只刷新凭据时间，保留原始内容，供按使用时间回收的逻辑判断。
	// On a hit, touch the receipt timestamp without rewriting content so LRU-style GC sees recent use.
	if hit {
		now := time.Now()
		return os.Chtimes(index, now, now)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// 计入末尾换行符，确保落盘文件满足 readVariant 的大小上限。
	// Account for the trailing newline so the persisted file stays within maxVariantBytes.
	if len(data)+1 > maxVariantBytes {
		return fmt.Errorf("CACHE_FAILED: variant receipt exceeds %d bytes", maxVariantBytes)
	}
	return platform.WriteFile(index, append(data, '\n'), 0644)
}

// walkVariants 仅遍历索引目录下符合摘要命名规则的普通文件，逐个验证凭据后再交给访问者。
// walkVariants visits each validated variant receipt matching a digest filename directly under variants/sha256.
func (s store) walkVariants(ctx context.Context, visit func(Variant, variantFields, fs.DirEntry) error) error {
	dir := filepath.Join(s.dir, "variants", "sha256")
	return walkFiles(dir, func(name string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if filepath.Dir(name) != dir || !isMappingName(d.Name()) {
			return nil
		}
		id := strings.TrimSuffix(d.Name(), ".json")
		v, fields, err := s.readVariant(id)
		if err != nil {
			return err
		}
		return visit(v, fields, d)
	})
}

// Variants 在共享锁内列出组件凭据。开启内容验证后，相同摘要即使被多个变体引用也只需计算一次。
// Variants lists component receipts under a shared cache lease; when verify is true, each unique CAS digest is re-hashed once.
func Variants(ctx context.Context, cache string, verify bool) (result []VariantInfo, resultErr error) {
	s := store{cache}
	lease, err := s.lease(ctx, platform.SharedLease)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, lease()) }()
	// 返回非 nil 空切片以便 JSON 编码输出 []；checked 按原始摘要去重已复核的内容对象。
	// Initialize a non-nil slice so JSON encodes []; checked deduplicates verified CAS digests across variants.
	result = []VariantInfo{}
	checked := map[string]bool{}
	err = s.walkVariants(ctx, func(v Variant, f variantFields, _ fs.DirEntry) error {
		info := VariantInfo{BuildID: v.BuildID, ArtifactDigest: v.ArtifactDigest, Component: f.Component.Package + "/" + f.Component.Interface.Name, Origin: f.Evidence.Source, Target: f.Target, Toolchain: f.Toolchain, Prebuilt: f.Evidence.Prebuilt, Files: len(v.Files), Verified: verify}
		for _, file := range v.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			info.Bytes += file.Size
			if verify && !checked[file.SHA256] {
				digest := digestPrefix + file.SHA256
				if !verifiedFile(s.objectPath(digest), digest) {
					return fmt.Errorf("INTEGRITY_FAILURE: variant %s, file %s, expected %s", v.BuildID, file.Path, digest)
				}
				checked[file.SHA256] = true
			}
		}
		result = append(result, info)
		return nil
	})
	return result, err
}
