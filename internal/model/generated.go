// generated.go 实现公开头文件映射、合成翻译单元与生成文件路径的校验规则。
// Implements validation rules for public header maps, synthesized translation units, and generated paths.

package model

import (
	"fmt"
	"io/fs"
	"strings"
)

// validateHeaderMap 逐级登记公开头文件别名。除了同名文件，
// 还需拒绝目录大小写冲突和文件占用父目录的情况。
//
// validateHeaderMap registers public header aliases segment by segment, rejecting
// duplicate files, directory case conflicts, and files colliding with parent directories.
func validateHeaderMap(headers map[string]string) error {
	// entry 记录规范路径拼写及其是否为最终文件节点（false 表示目录）。
	// entry records a canonical path spelling and whether it is a leaf file (false means directory).
	type entry struct {
		// name 为首次登记的原始路径拼写。
		// name is the original path spelling first registered.
		name string
		// file 标记该路径节点是否为文件而非目录。
		// file marks whether this path node represents a file rather than a directory.
		file bool
	}
	paths := make(map[string]entry)
	for _, alias := range sortedKeys(headers) {
		if err := validateGeneratedPath(alias); err != nil {
			return fmt.Errorf("public-header-map alias: %w", err)
		}
		if err := validateGeneratedPath(headers[alias]); err != nil {
			return fmt.Errorf("public-header-map %q source: %w", alias, err)
		}
		// 逐段记录前缀路径及其类型（文件或目录），同时用小写键检测大小写变体冲突；
		// 仅当两个别名共享拼写完全一致的父目录时允许复用。
		// Record each prefix segment and kind (file vs. directory), keying by lowercase to catch
		// case-variant collisions; reuse is allowed only for identically spelled shared parent directories.
		var prefix string
		for i, segment := range strings.Split(alias, "/") {
			if i != 0 {
				prefix += "/"
			}
			prefix += segment
			current := entry{prefix, prefix == alias}
			key := strings.ToLower(prefix)
			if prior, exists := paths[key]; exists && prior != current {
				return fmt.Errorf("public-header-map path %q conflicts with %q", prefix, prior.name)
			}
			paths[key] = current
		}
	}
	return nil
}

// validateSynthesis 检查合成翻译单元的库类型、唯一名称、语言、私有宏和头文件列表，
// 确保每个单元至少有一个可包含的文件。
//
// validateSynthesis checks target kind, unique names, language, private defines, and
// include lists for synthesized translation units, requiring at least one include each.
func validateSynthesis(kind string, units []Synthesis) error {
	if len(units) == 0 {
		return nil
	}
	// 合成翻译单元仅适用于可归档的目标（staticlib 或通用 lib），并要求单元名大小写不敏感唯一。
	// Synthesized units apply only to archivable targets (staticlib or generic lib) with case-insensitively unique names.
	if kind != "staticlib" && kind != "lib" {
		return fmt.Errorf("synthesize requires a static library target")
	}
	names := make(map[string]bool, len(units))
	for i, u := range units {
		key := strings.ToLower(u.Name)
		if !ValidName(u.Name) || names[key] {
			return fmt.Errorf("synthesize[%d]: invalid or repeated name %q", i, u.Name)
		}
		names[key] = true
		if u.Language != "c" && u.Language != "c++" {
			return fmt.Errorf("synthesize[%d]: language must be c or c++", i)
		}
		if err := validateDefines("defines", u.Defines); err != nil {
			return fmt.Errorf("synthesize[%d]: %w", i, err)
		}
		if len(u.Includes) == 0 {
			return fmt.Errorf("synthesize[%d]: at least one include is required", i)
		}
		for _, header := range u.Includes {
			if err := validateGeneratedPath(header); err != nil {
				return fmt.Errorf("synthesize[%d] includes: %w", i, err)
			}
		}
	}
	return nil
}

// validateGeneratedPath 限制生成路径使用规范的相对文件名，
// 任何路径分量都不能指向 .kaede 或 .git。
//
// validateGeneratedPath restricts generated paths to clean portable relative filenames
// and forbids .kaede or .git at any path segment.
func validateGeneratedPath(name string) error {
	if !fs.ValidPath(name) || name == "." {
		return fmt.Errorf("expected a portable relative file path, got %q", name)
	}
	if err := validatePath(name, false, false); err != nil {
		return err
	}
	for segment := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(segment, ".kaede") || strings.EqualFold(segment, ".git") {
			return fmt.Errorf("reserved path %q", name)
		}
	}
	return nil
}
