// sources.go 负责源文件语言识别、包相对路径校验、包含目录解析以及通配模式展开与排除，
// 输出稳定排序后的原生源文件列表。
// sources.go handles source-language detection, package-relative path validation, include-directory
// resolution, and glob expansion with exclusions to produce a deterministically sorted list of native sources.

package build

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// sourceLanguage 由扩展名选择编译语言。先区分 .C、.S 和 .s，再处理不区分大小写的其他后缀。
// sourceLanguage selects the compilation language from the file extension, distinguishing
// case-sensitive .C, .S, and .s before matching other suffixes case-insensitively.
func sourceLanguage(file string) string {
	ext := filepath.Ext(file)
	switch ext {
	case ".C":
		return "c++"
	case ".S":
		return "assembler-with-cpp"
	case ".s":
		return "assembler"
	}
	switch strings.ToLower(ext) {
	case ".c":
		return "c"
	case ".cc", ".cpp", ".cxx", ".c++", ".cp", ".cppm", ".ixx":
		return "c++"
	default:
		return ""
	}
}

// cxxLanguage 判断源文件是否需要 C++ 编译路径，汇编的预处理步骤不会使其成为 C++ 源文件。
// cxxLanguage reports whether a language requires the C++ compilation path; preprocessed assembly does not.
func cxxLanguage(language string) bool {
	return language == "c++"
}

// includeDirs 按声明顺序解析并去重包含目录，每项都必须是包相对路径且指向已有目录。
// includeDirs resolves and deduplicates include directories in declaration order; each entry must
// be package-relative and point to an existing directory.
func includeDirs(dir string, entries []string) ([]string, error) {
	var result []string
	for _, entry := range entries {
		if !packageRelative(entry) {
			return nil, fmt.Errorf("invalid include directory %q", entry)
		}
		location := filepath.Join(dir, filepath.FromSlash(entry))
		info, err := os.Stat(location)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%q is not an include directory", location)
		}
		result = append(result, location)
	}
	return unique(result), nil
}

// sourceFiles 展开显式文件和通配模式，再统一应用排除规则。每个包含模式都须有结果，
// 排除后也须保留至少一个源文件。最终按包相对路径排序，确保任务顺序可重复。
// sourceFiles expands explicit files and glob patterns and then applies exclusions. Every include
// pattern must match at least one file, at least one source must remain after exclusions, and the
// result is sorted by package-relative path for deterministic ordering.
func sourceFiles(dir string, patterns, exclusions []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("no sources specified")
	}
	var sources []string
	for _, pattern := range patterns {
		rel := filepath.ToSlash(pattern)
		if !packageRelative(rel) {
			return nil, fmt.Errorf("invalid source pattern %q", pattern)
		}
		rel = path.Clean(rel)
		if !strings.ContainsAny(rel, "*?[") {
			// 显式文件路径必须指向存在的普通文件且拥有受支持的源扩展名。
			// Explicit file paths must exist, be regular files, and have a supported native source extension.
			info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || sourceLanguage(rel) == "" {
				return nil, fmt.Errorf("unsupported native source %q", pattern)
			}
			sources = append(sources, rel)
			continue
		}
		matches, err := expandSources(dir, rel)
		if err != nil {
			return nil, err
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("source pattern %q matched no native source files", pattern)
		}
		sources = append(sources, matches...)
	}
	sources = unique(sources)
	if len(exclusions) > 0 {
		var excluded [][]string
		for _, pattern := range exclusions {
			rel := filepath.ToSlash(pattern)
			if !packageRelative(rel) {
				return nil, fmt.Errorf("invalid source exclusion %q", pattern)
			}
			parts, err := sourceGlob(path.Clean(rel))
			if err != nil {
				return nil, err
			}
			excluded = append(excluded, parts)
		}
		sources = slices.DeleteFunc(sources, func(source string) bool {
			parts := strings.Split(source, "/")
			return slices.ContainsFunc(excluded, func(pattern []string) bool {
				return platform.MatchPathGlob(pattern, parts)
			})
		})
		if len(sources) == 0 {
			return nil, fmt.Errorf("no source files remain after exclusions")
		}
	}
	// 排除全部匹配模式后，按包相对斜杠路径排序再拼接为磁盘路径，确保构建顺序可复现。
	// After applying all exclusions, sort by package-relative slash path before joining to disk paths for reproducible build ordering.
	slices.Sort(sources)
	for i, source := range sources {
		sources[i] = filepath.Join(dir, filepath.FromSlash(source))
	}
	return sources, nil
}

// packageRelative 对路径做词法检查，拒绝卷名、绝对路径、越界的上级目录及不允许的分隔符。
// packageRelative lexically checks a path, rejecting volume names, absolute paths, parent traversal, and disallowed separators.
func packageRelative(value string) bool {
	cleaned := path.Clean(filepath.ToSlash(value))
	return value != "" && !filepath.IsAbs(value) && filepath.VolumeName(value) == "" && cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.ContainsAny(value, "\\:\x00")
}

// sourceGlob 拆分模式并逐段检查语法，即使目录为空也能报告无效模式。
// sourceGlob splits a glob pattern into segments and validates each segment's syntax even when directories are empty.
func sourceGlob(pattern string) ([]string, error) {
	parts := strings.Split(pattern, "/")
	for _, part := range parts {
		if _, err := path.Match(part, ""); err != nil {
			return nil, fmt.Errorf("invalid source glob %q: %w", pattern, err)
		}
	}
	return parts, nil
}

// expandSources 从首个通配符之前的固定目录开始遍历，跳过下层 .kaede 与 .git，
// 只接纳受支持的普通源文件。
// expandSources walks from the static directory prefix before the first wildcard, skips nested
// .kaede and .git directories, and accepts only regular files with supported native extensions.
func expandSources(dir, pattern string) ([]string, error) {
	parts, err := sourceGlob(pattern)
	if err != nil {
		return nil, err
	}
	// 定位首个含通配符的目录段，仅从其之前的固定前缀目录开始遍历。
	// Find the first segment containing wildcards and start walking only from the static prefix before it.
	prefix := 0
	for prefix < len(parts) && !strings.ContainsAny(parts[prefix], "*?[") {
		prefix++
	}
	base := filepath.Join(dir, filepath.FromSlash(strings.Join(parts[:prefix], "/")))
	var matches []string
	err = filepath.WalkDir(base, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if file != base && (entry.Name() == ".kaede" || entry.Name() == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		if sourceLanguage(file) == "" {
			return nil
		}
		rel, err := filepath.Rel(base, file)
		if err != nil {
			return err
		}
		if platform.MatchPathGlob(parts[prefix:], strings.Split(filepath.ToSlash(rel), "/")) {
			info, err := os.Stat(file)
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				matches = append(matches, path.Join(strings.Join(parts[:prefix], "/"), filepath.ToSlash(rel)))
			}
		}
		return nil
	})
	return matches, err
}
