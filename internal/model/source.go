// source.go 负责解码和校验配方源码声明（归档与多文件两种模式），
// 包括摘要规范化、跨平台路径折叠查重、草稿补丁检查以及 HTTP/HTTPS 下载地址语法校验。
// source.go decodes and validates recipe source declarations (archive and multi-file modes),
// covering digest normalization, cross-platform case-folded path checks, draft patch rules, and HTTP/HTTPS URL validation.

package model

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// sourceDocument 单独保留归档摘要字段是否出现的信息，多文件来源即使显式填写空值也应报错。
// sourceDocument tracks whether source.sha256 was explicitly present so multi-file sources reject even an empty value.
type sourceDocument struct {
	Source
	// ArchiveSHA256 使用指针区分字段缺省与显式填写空字符串。
	// ArchiveSHA256 uses a pointer to distinguish an omitted field from an explicit empty string.
	ArchiveSHA256 *string `toml:"sha256"`
}

// source 仅在来源类型允许时合并归档摘要，避免与逐文件摘要混用。
// source merges the archive digest only when permitted by the source kind, preventing confusion with per-file digests.
func (d sourceDocument) source() (Source, error) {
	if d.ArchiveSHA256 != nil {
		if d.Kind == "files" {
			return Source{}, fmt.Errorf("source.sha256 is only allowed with source.kind = \"archive\"")
		}
		d.SHA256 = *d.ArchiveSHA256
	}
	return d.Source, nil
}

// configured 识别不完整的来源配置，使保留字段检查也能发现单独出现的列表或摘要。
// configured reports whether any source field is set so reserved-section checks catch partial declarations.
func (s Source) configured() bool {
	return s.Kind != "" || s.SHA256 != "" || s.TreeSHA256 != "" || s.PatchedTreeSHA256 != "" ||
		s.Patches != nil || s.StripComponents != 0 || s.URLs != nil || s.IncludeFiles != nil || s.Files != nil
}

// ValidateSourceDraft 校验待发布配方的源码声明。允许发布时补齐归档和树摘要，
// 补丁也可暂用配方目录中的文件名。
// ValidateSourceDraft validates a draft recipe's source declaration, allowing archive and tree digests
// to be filled in at publish time and permitting local .patch filenames.
func ValidateSourceDraft(source Source) error {
	return validateSource(&source, true)
}

// validateSource 区分整包归档和逐文件下载的输入规则。
// 二者最终都要用目录树摘要约束还原结果，
// 随后再按草稿或已发布配方的规则检查补丁。
// validateSource enforces distinct rules for archive and multi-file sources.
// Both require a tree digest to pin the materialized tree, followed by draft or published patch checks.
func validateSource(source *Source, draft bool) error {
	// 草稿阶段省略 source.kind 时默认视为 archive；已发布配方必须显式填写 kind。
	// Omitting source.kind defaults to "archive" in draft mode; published recipes must declare it explicitly.
	kind := source.Kind
	if draft && kind == "" {
		kind = "archive"
	}
	switch kind {
	case "archive":
		if source.Files != nil {
			return fmt.Errorf("source.files is only allowed with source.kind = \"files\"")
		}
		// 仅允许剥离 0、1 或 2 层顶层目录（覆盖常见上游源码压缩包布局）。
		// Only stripping 0, 1, or 2 leading directory components is supported for upstream archive layouts.
		if source.StripComponents < 0 || source.StripComponents > 2 {
			return fmt.Errorf("source.strip-components must be 0, 1 or 2")
		}
		if err := validateSourcePin("source.sha256", &source.SHA256, draft); err != nil {
			return err
		}
		if err := validateSourceURLs("source.urls", source.URLs); err != nil {
			return err
		}
		if err := validateSourceGlobs(source.IncludeFiles); err != nil {
			return err
		}
	case "files":
		if source.SHA256 != "" || source.URLs != nil || source.IncludeFiles != nil || source.StripComponents != 0 {
			return fmt.Errorf("source.kind = \"files\" cannot include archive sha256, urls, include-files or nonzero strip-components")
		}
		if len(source.Files) == 0 {
			return fmt.Errorf("source.files requires at least one file")
		}
		if err := validateSourceFiles(source.Files, draft); err != nil {
			return err
		}
	default:
		return fmt.Errorf("source.kind %q is unsupported (expected archive or files)", kind)
	}
	if err := validateSourcePin("source.tree-sha256", &source.TreeSHA256, draft); err != nil {
		return err
	}
	if draft {
		return validateSourceDraftPatches(source)
	}
	return validateRecipePatches(source)
}

// validateSourcePin 只在允许缺省时接受空摘要。有效摘要统一写回小写，
// 便于按文本比较和定位对象。
// validateSourcePin accepts an empty digest only when optional is true and normalizes valid digests to lowercase.
func validateSourcePin(field string, digest *string, optional bool) error {
	if optional && *digest == "" {
		return nil
	}
	if !validDigest(*digest) {
		return fmt.Errorf("%s must contain 64 hexadecimal digits", field)
	}
	*digest = strings.ToLower(*digest)
	return nil
}

// validateSourcePath 限制来源路径的编码、字节长度和深度，拒绝经过清理会改变含义的路径。
// validateSourcePath bounds encoding, byte length, and depth for source paths, rejecting paths altered by cleaning.
func validateSourcePath(value string, glob bool) error {
	if value == "." || path.Clean(value) != value || !utf8.ValidString(value) || len(value) > 1024 || strings.Count(value, "/") >= 64 {
		return fmt.Errorf("expected a normalized portable source path, got %q", value)
	}
	return validatePath(value, glob, false)
}

// validateSourceGlobs 按跨平台路径比较规则检查包含模式，保留原始拼写用于报告冲突。
// validateSourceGlobs validates include-file globs using cross-platform folded comparison while preserving original spellings for errors.
func validateSourceGlobs(patterns []string) error {
	seen := make(map[string]string, len(patterns))
	for i, pattern := range patterns {
		if err := validateSourcePath(pattern, true); err != nil {
			return fmt.Errorf("source.include-files[%d]: %w", i, err)
		}
		key := foldSourcePath(pattern)
		if prior, ok := seen[key]; ok {
			return fmt.Errorf("source.include-files[%d]: %q duplicates %q", i, pattern, prior)
		}
		seen[key] = pattern
	}
	return nil
}

// validateSourceFiles 逐个检查文件路径、摘要和下载地址。即使在草稿阶段，
// 单个文件也必须提供摘要。
// validateSourceFiles checks each file's path, digest, and download URLs; per-file digests are required even in drafts.
func validateSourceFiles(files []SourceFile, draft bool) error {
	// entry 记录已登记路径前缀的原始拼写，以及它是否为叶节点文件。
	// entry records the original spelling of a registered path prefix and whether it represents a leaf file.
	type entry struct {
		path string
		file bool
	}
	paths := make(map[string]entry, len(files))
	for i, file := range files {
		field := fmt.Sprintf("source.files[%d]", i)
		if err := validateSourcePath(file.Path, false); err != nil {
			return fmt.Errorf("%s.path: %w", field, err)
		}
		if err := validateSourcePin(field+".sha256", &file.SHA256, false); err != nil {
			return err
		}
		if err := validateSourceURLs(field+".urls", file.URLs); err != nil {
			return err
		}
		// 为每一级目录和文件登记身份。只有拼写完全一致的目录可以共享，
		// 同名文件、仅大小写不同的路径和文件目录冲突都要拒绝。
		// Register every parent directory and leaf file; only identically spelled directories may be shared,
		// while duplicate files, case-only collisions, and file/directory conflicts are rejected.
		for end := range len(file.Path) + 1 {
			leaf := end == len(file.Path)
			if !leaf && file.Path[end] != '/' {
				continue
			}
			prefix := file.Path[:end]
			key := foldSourcePath(prefix)
			if prior, ok := paths[key]; ok {
				if leaf || prior.file || prior.path != prefix {
					return fmt.Errorf("%s.path: %q conflicts with source path %q", field, file.Path, prior.path)
				}
				continue
			}
			paths[key] = entry{path: prefix, file: leaf}
		}
		// 仅在非草稿（已发布配方）模式下将规范化后的小写摘要写回切片元素。
		// Write back the normalized lowercase digest only for non-draft (published) recipes.
		if !draft {
			files[i].SHA256 = file.SHA256
		}
	}
	return nil
}

// foldSourcePath 在每个字符的 Unicode 简单折叠集合中取最小码点，
// 令大小写等价的路径拥有同一个键，包括不止两种写法的字符（如 k/K/K、s/S/ſ）。
// foldSourcePath maps each rune to the minimum rune in its Unicode simple-folding cycle
// so case-equivalent paths share one key even for multi-way folds (such as k/K/K or s/S/ſ).
func foldSourcePath(value string) string {
	return strings.Map(func(r rune) rune {
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			folded = min(folded, next)
		}
		return folded
	}, value)
}

// validateSourceDraftPatches 草稿可用摘要引用已有补丁，或指定同目录的 .patch 文件，
// 不允许借文件名跳到其他目录。
// validateSourceDraftPatches allows draft recipes to reference existing patch digests or local .patch filenames
// in the same directory without traversing into other directories.
func validateSourceDraftPatches(source *Source) error {
	if err := validateSourcePin("source.patched-tree-sha256", &source.PatchedTreeSHA256, true); err != nil {
		return err
	}
	for i, patch := range source.Patches {
		if validDigest(patch) {
			continue
		}
		if path.Base(patch) != patch || !strings.HasSuffix(patch, ".patch") || validateSourcePath(patch, false) != nil {
			return fmt.Errorf("source.patches[%d] must be a SHA-256 digest or local .patch filename", i)
		}
	}
	return nil
}

// validateSourceURLs 逐个检查候选地址，出错时用字段名和下标定位，避免回显原始地址。
// validateSourceURLs validates candidate URLs individually, reporting field name and index without echoing raw URLs.
func validateSourceURLs(field string, values []string) error {
	for i, value := range values {
		if err := ValidateSourceURL(value); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// ValidateSourceURL 只做语法检查，不访问网络。下载端另行执行默认使用 HTTPS 的传输策略。
// ValidateSourceURL performs syntax validation without network access; fetchers enforce HTTPS-by-default transport policy.
func ValidateSourceURL(value string) error {
	if validSourceURL(value) {
		return nil
	}
	// 即使 URL 无效，也可能含有凭据，错误信息只描述要求。
	// Invalid URLs may still contain credentials, so the error message describes only the requirements.
	return fmt.Errorf("expected an absolute HTTP or HTTPS URL without user information, fragments or control characters")
}

// validSourceURL 同时检查原始文本与解码后的路径和查询，防止百分号编码掩盖控制字符。
// validSourceURL checks both raw text and decoded path/query components so percent-encoding cannot hide control characters.
func validSourceURL(value string) bool {
	// 原始串层拒绝片段("#")、反斜杠("\")、任意空白与控制字符。
	// Reject fragments ("#"), backslashes ("\"), whitespace, and control characters in the raw string.
	if value == "" || strings.ContainsAny(value, "#\\") || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || !validSourceURLHost(u) ||
		strings.ContainsFunc(u.Path, unicode.IsControl) {
		return false
	}
	// 查询串先做 QueryUnescape 再检查控制字符，拦截如 %0d%0a 等编码形式。
	// Unescape the query before checking control characters to block encoded forms like %0d%0a.
	query, err := url.QueryUnescape(u.RawQuery)
	return err == nil && !strings.ContainsFunc(query, unicode.IsControl)
}

// validSourceURLHost 检查主机名和显式端口。方括号只允许不带区域标识的 IPv6 地址，
// 普通主机名按点分隔后逐段检查。
// validSourceURLHost validates the hostname and explicit port; bracketed hosts allow only zoneless IPv6 literals,
// and regular hostnames are validated label by label.
func validSourceURLHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return false
	}
	// 显式端口必须为 1~65535 的无符号十进制整数。
	// Explicit ports must be unsigned decimal integers in the range 1..65535.
	if port := u.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return false
		}
	}
	// 方括号主机仅接受纯 IPv6 字面量，且禁止携带 zone 标识（如 %eth0）。
	// Bracketed hosts accept only pure IPv6 literals without zone identifiers (such as %eth0).
	if strings.HasPrefix(u.Host, "[") {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is6() && address.Zone() == ""
	}
	// 普通主机名忽略单个末尾根点后，要求每个标签非空、首尾不为 "-"，且仅含字母、数字或 "-"。
	// After trimming an optional root dot, each label must be non-empty, not start/end with "-", and contain only letters, digits, or "-".
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
			strings.ContainsFunc(label, func(r rune) bool {
				return r != '-' && !unicode.IsLetter(r) && !unicode.IsNumber(r)
			}) {
			return false
		}
	}
	return true
}
