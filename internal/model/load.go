// load.go 实现 kaede.toml 与 port.toml 的文件读取、严格 TOML 解码及多态依赖表还原逻辑。
// Implements file loading, strict TOML decoding, and polymorphic dependency-table decoding for kaede.toml and port.toml.

package model

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// LoadManifest 从工程根目录读取 kaede.toml，并按工程格式校验。
//
// LoadManifest reads kaede.toml from the project root directory and validates it using
// project manifest rules.
func LoadManifest(dir string) (*Manifest, error) {
	return load(filepath.Join(dir, "kaede.toml"), ParseManifest)
}

// LoadPort 从配方目录读取 port.toml。配方对来源、修订号和驱动另有约束。
//
// LoadPort reads port.toml from a recipe directory; ports enforce additional rules on
// source declarations, revisions, and build drivers.
func LoadPort(dir string) (*Manifest, error) {
	return load(filepath.Join(dir, "port.toml"), ParsePort)
}

// load 为解析错误补上实际文件路径，保留原始错误以便上层继续分类。
//
// load wraps parse errors with the resolved file path while preserving the underlying
// error for caller classification.
func load(file string, parse func([]byte) (*Manifest, error)) (*Manifest, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	m, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return m, nil
}

// ParseManifest 解析内存中的工程清单，允许调用方先验证待写入内容。
//
// ParseManifest parses an in-memory project manifest so callers can validate pending
// content before writing it to disk.
func ParseManifest(data []byte) (*Manifest, error) {
	return parse(data, false)
}

// ParsePort 按注册表配方的规则解码，拒绝依赖本机工作区配置的字段。
//
// ParsePort decodes bytes under registry recipe rules, rejecting fields that depend on
// local workspace configuration.
func ParsePort(data []byte) (*Manifest, error) {
	return parse(data, true)
}

// workspaceDocument 暂存工作区中的混合类型依赖，待解码后再填入 Workspace。
//
// workspaceDocument stages polymorphic workspace dependency entries before decoding
// them into Workspace.Dependencies.
type workspaceDocument struct {
	// Workspace 为内嵌的工作区强类型字段。
	// Workspace embeds the strongly typed workspace fields.
	Workspace
	// RawDependencies 暂存支持字符串简写或完整表格的共享依赖声明。
	// RawDependencies holds shared dependency declarations written as version strings or tables.
	RawDependencies map[string]any `toml:"dependencies"`
}

// parse 先规范化配置表的写法，再分别解码可用简写的字段。
// 所有字段还原后才检查跨表引用，避免以缺少依赖或目标的中间状态做判断。
//
// parse normalizes configure-table syntax, strictly decodes the document skeleton,
// resolves shorthand-capable sections, and validates cross-table references only after
// every field has been reconstructed.
func parse(data []byte, port bool) (*Manifest, error) {
	// 第一阶段：在 TOML 语法节点层将数组形式的 targets.configure 改写到内部保留键。
	// Phase 1: Rewrite array-form targets.configure keys to the internal key at the TOML AST level.
	data, err := normalizeConfigureTables(data)
	if err != nil {
		return nil, err
	}
	// 第二阶段：严格解码文档骨架；混合写法的字段先保留原始形式，其他字段直接按强类型结构严格解码。
	// Phase 2: Strictly decode the skeleton; polymorphic sections stay raw while others decode directly.
	var doc struct {
		Manifest
		RawSource            sourceDocument             `toml:"source"`
		RawDependencies      map[string]any             `toml:"dependencies"`
		RawDevDependencies   map[string]any             `toml:"dev-dependencies"`
		RawBuildDependencies map[string]any             `toml:"build-dependencies"`
		RawWorkspace         workspaceDocument          `toml:"workspace"`
		RawOverrides         map[string]any             `toml:"overrides"`
		RawTargets           []targetDocument           `toml:"targets"`
		RawProfiles          map[string]profileDocument `toml:"profiles"`
	}
	if err := decode(data, &doc); err != nil {
		return nil, err
	}
	// 第三阶段：逐表还原多态字段并统一规范化格式（如摘要小写、组件排序）。
	// Phase 3: Reconstruct polymorphic tables and normalize representations (lowercase digests, sorted components).
	m := &doc.Manifest
	m.Source, err = doc.RawSource.source()
	if err != nil {
		return nil, err
	}
	m.Workspace = doc.RawWorkspace.Workspace
	m.Dependencies, err = decodeDependencies("dependencies", doc.RawDependencies)
	if err != nil {
		return nil, err
	}
	m.DevDependencies, err = decodeDependencies("dev-dependencies", doc.RawDevDependencies)
	if err != nil {
		return nil, err
	}
	m.Workspace.Dependencies, err = decodeDependencies("workspace.dependencies", doc.RawWorkspace.RawDependencies)
	if err != nil {
		return nil, err
	}
	m.BuildDependencies, err = decodeDependencies("build-dependencies", doc.RawBuildDependencies)
	if err != nil {
		return nil, err
	}
	m.Overrides, err = decodeDependencies("overrides", doc.RawOverrides)
	if err != nil {
		return nil, err
	}
	m.Targets, err = decodeTargets(doc.RawTargets)
	if err != nil {
		return nil, err
	}
	m.Profiles, err = decodeProfiles(doc.RawProfiles)
	if err != nil {
		return nil, err
	}
	// 第四阶段：全部字段就绪后再执行跨表语义校验。
	// Phase 4: Run cross-table semantic validation once all fields are populated.
	if err := validate(m, port); err != nil {
		return nil, err
	}
	return m, nil
}

// decode 拒绝未声明的字段。字段名在预处理时可能改写，报错时还原为用户看到的 TOML 名称，
// 语法错误则附上解码器报告的行列。
//
// decode rejects undeclared TOML fields, restoring internal preprocessed key names back
// to the user-facing spelling in errors and attaching line/column positions to syntax errors.
func decode(data []byte, out any) error {
	err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(out)
	var unknown *toml.StrictMissingError
	if errors.As(err, &unknown) {
		fields := make([]string, 0, len(unknown.Errors))
		for _, issue := range unknown.Errors {
			key := issue.Key()
			// 将预处理改写的内部字段名还原为清单原始键名 "configure"，避免暴露实现细节。
			// Restore the preprocessed internal key back to "configure" so implementation details stay hidden.
			if len(key) > 1 && key[0] == "targets" && key[1] == configureArrayField {
				key[1] = "configure"
			}
			fields = append(fields, fmt.Sprintf("%q", strings.Join(key, ".")))
		}
		return fmt.Errorf("unsupported TOML field(s): %s", strings.Join(fields, ", "))
	}
	var invalid *toml.DecodeError
	if errors.As(err, &invalid) {
		line, column := invalid.Position()
		return fmt.Errorf("line %d, column %d: %w", line, column, err)
	}
	return err
}

// decodeTable 将动态表重新交给严格解码器，嵌套表中的拼写错误也能得到和顶层相同的诊断。
//
// decodeTable re-encodes a dynamic table through the strict decoder so typos inside
// nested tables receive the same diagnostics as top-level fields.
func decodeTable(fields map[string]any, out any) error {
	data, err := toml.Marshal(fields)
	if err != nil {
		return err
	}
	return decode(data, out)
}

// DecodeDependencyTable 将工程依赖表中的版本简写和完整表格转换为同一种声明，
// 便于内联清单复用。
//
// DecodeDependencyTable converts version shorthands and full tables in a project
// dependency map into uniform Dependency declarations for reuse by inline manifests.
func DecodeDependencyTable(raw map[string]any) (map[string]Dependency, error) {
	return decodeDependencies("dependencies", raw)
}

// decodeDependencies 按名称顺序解码，保证首个错误稳定。保留缺省表的 nil 状态，
// 并统一摘要大小写和组件顺序，避免等价写法产生不同表示。
//
// decodeDependencies decodes entries in sorted name order for deterministic errors,
// preserves nil for absent tables, and normalizes digest casing and component order so
// equivalent declarations share one canonical representation.
func decodeDependencies(field string, raw map[string]any) (map[string]Dependency, error) {
	if raw == nil {
		return nil, nil
	}
	deps := make(map[string]Dependency, len(raw))
	for _, name := range sortedKeys(raw) {
		var dep Dependency
		switch value := raw[name].(type) {
		case string:
			if value == "" {
				return nil, fmt.Errorf("%s.%s: version must not be empty", field, name)
			}
			dep.Version = value
		case map[string]any:
			if err := decodeTable(value, &dep); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", field, name, err)
			}
		default:
			return nil, fmt.Errorf("%s.%s: wanted a version string or dependency table", field, name)
		}
		// 统一摘要大小写和组件切片顺序，避免等价声明在后续比较或哈希中产生差异。
		// Normalize digest casing and component order so equivalent declarations compare and hash identically.
		dep.SHA256 = strings.ToLower(dep.SHA256)
		slices.Sort(dep.Components)
		deps[name] = dep
	}
	return deps, nil
}
