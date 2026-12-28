// assets.go 定义嵌入资源与分发资源的解码及路径安全校验。
// Defines decoding and path-safety validation for embedded and bundled assets.

package model

import (
	"fmt"
	"path"
	"strings"
)

// EmbeddedAssets 采用表形式声明编译期嵌入的数据。
// 原有的资源数组只负责把文件复制到分发目录。
//
// EmbeddedAssets declares compile-time embedded data using table form.
// The legacy asset array only copies files into the distribution bundle directory.
type EmbeddedAssets struct {
	// Files 为包内相对路径或通配符模式列表，至少需声明一项。
	// Files lists package-relative paths or glob patterns; at least one entry is required.
	Files []string `toml:"files"`
	// Compression 指定嵌入数据的压缩算法：留空、"none" 或 "zstd"。
	// Compression specifies the compression algorithm for embedded data: empty, "none", or "zstd".
	Compression string `toml:"compression"`
}

// validate 检查嵌入资源的压缩方式和非空匹配列表，实际匹配在确定包根目录后执行。
//
// validate checks the compression mode and nonempty pattern list of embedded assets;
// actual glob matching runs after the package root is determined.
func (a EmbeddedAssets) validate() error {
	if len(a.Files) == 0 {
		return fmt.Errorf("assets.files requires at least one pattern")
	}
	if a.Compression != "" && a.Compression != "none" && a.Compression != "zstd" {
		return fmt.Errorf("assets.compression must be none or zstd")
	}
	for _, pattern := range a.Files {
		if err := validateAssetPath(pattern, true); err != nil {
			return fmt.Errorf("assets.files: %w", err)
		}
	}
	return nil
}

// decodeAssets 将路径简写和来源、目的地表转成统一列表。表形式必须指定目的地，
// 只有路径简写能隐式沿用原相对路径。
//
// decodeAssets normalizes path shorthands and from/to tables into a uniform slice.
// Table entries must specify a destination; only string shorthands implicitly reuse their source path.
func decodeAssets(raw []any) ([]Asset, error) {
	var assets []Asset
	// 只有表形式允许重命名目标路径；省略 To 仅在字符串简写中合法。
	// Only table form permits remapping the destination; omitting To is valid only in string shorthand.
	for i, item := range raw {
		var asset Asset
		switch item := item.(type) {
		case string:
			asset.From = item
		case map[string]any:
			if err := decodeTable(item, &asset); err != nil {
				return nil, fmt.Errorf("assets[%d]: %w", i, err)
			}
			if asset.To == "" {
				return nil, fmt.Errorf("assets[%d]: a table requires a nonempty to path", i)
			}
		default:
			return nil, fmt.Errorf("assets[%d]: expected a source path or a from/to table", i)
		}
		assets = append(assets, asset)
	}
	return assets, nil
}

// Validate 检查资源的来源和目的地。通配符可能选中多个文件，
// 显式重定向时必须以斜杠结尾，表示目的地是目录。
//
// Validate checks an asset's source and destination. Because a glob can match multiple
// files, an explicit redirect must end with a slash to denote a destination directory.
func (a Asset) Validate() error {
	if err := validateAssetPath(a.From, true); err != nil {
		return fmt.Errorf("from: %w", err)
	}
	if a.To == "" {
		// 单文件简写可直接在此验证目标位置；通配符需等展开后对每个实际文件调用 ValidateAssetDestination。
		// Single-file shorthands can validate the destination immediately; globs defer checking each expanded file to ValidateAssetDestination.
		if !a.Glob() {
			return ValidateAssetDestination(a.From)
		}
		return nil
	}
	if a.Glob() && !strings.HasSuffix(a.To, "/") {
		return fmt.Errorf("to: glob %q requires a directory ending in /", a.From)
	}
	// 去除目录尾部斜杠后再做规范化相对路径与保留前缀校验。
	// Trim the trailing directory slash before running clean relative-path and reserved-prefix checks.
	return ValidateAssetDestination(strings.TrimSuffix(a.To, "/"))
}

// Glob 判断来源是否需要展开通配符，包含字符集模式的左方括号也算作模式起始符。
//
// Glob reports whether the source requires wildcard expansion, treating character-class
// opening brackets as pattern metacharacters as well.
func (a Asset) Glob() bool { return strings.ContainsAny(a.From, "*?[") }

// ValidateAssetFile 对展开后得到的具体文件名再做一次检查，避免只验证声明中的模式。
//
// ValidateAssetFile re-validates a concrete filename produced after glob expansion,
// ensuring checks are not limited to the declared pattern.
func ValidateAssetFile(value string) error {
	return validateAssetPath(value, false)
}

// ValidateAssetDestination 检查分发目录内的目标路径。
// 第一级名称不能占用程序、运行库、许可证和清单的保留位置。
//
// ValidateAssetDestination checks a destination path inside the distribution bundle.
// Its top-level segment cannot collide with reserved binary, library, license, or manifest paths.
func ValidateAssetDestination(value string) error {
	if err := ValidateAssetFile(value); err != nil {
		return fmt.Errorf("to: %w", err)
	}
	// 按大小写不敏感规则截取顶层路径段，防止与分发包的固定目录或元数据文件冲突。
	// Extract the lowercased top-level segment to prevent collisions with reserved bundle directories or metadata files.
	first, _, _ := strings.Cut(strings.ToLower(value), "/")
	switch first {
	case "bin", "lib", "licenses", "bundle.json", "sbom.spdx.json":
		return fmt.Errorf("to: %q overlaps a reserved bundle path", value)
	}
	return nil
}

// validateAssetPath 限制资源使用规范的包内相对路径，并在任意层级排除版本库和构建状态目录。
//
// validateAssetPath restricts assets to clean package-relative paths and rejects
// VCS and build-state directories at any path segment.
func validateAssetPath(value string, glob bool) error {
	if err := validatePath(value, glob, false); err != nil {
		return err
	}
	// 拒绝 "." 以及包含冗余斜杠或 "." 分量的未规范化路径。
	// Reject "." and unnormalized paths containing redundant slashes or "." segments.
	if value == "." || path.Clean(value) != value {
		return fmt.Errorf("expected a clean relative asset path, got %q", value)
	}
	for part := range strings.SplitSeq(value, "/") {
		if strings.EqualFold(part, ".kaede") || strings.EqualFold(part, ".git") {
			return fmt.Errorf("asset path %q enters a reserved directory", value)
		}
	}
	return nil
}
