// migrate_manifest.go 负责从旧锁推断依赖来源，并在保留原有格式与注释的前提下按 TOML 语法树改写清单中的注册表声明。
// migrate_manifest.go infers dependency origins from the existing lock and rewrites registry declarations in manifests by TOML AST spans while preserving formatting and comments.

package resolve

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
	"github.com/pelletier/go-toml/v2/unstable"
)

// lockedOrigins 从已锁定的工作区入边推断省略注册表名的依赖来源。
// 分别记录各成员（键为 [成员名, 依赖名]）和整个工作区（键为 ["*", 依赖名]）的结论，
// 遇到非注册表或来源不唯一时写入哨兵 "-"，避免误改同名私有包。
// lockedOrigins infers origins for dependencies that omit an explicit registry name from locked workspace edges.
// It records both per-member ([member, dep]) and workspace-wide (["*", dep]) results, using "-" when non-registry or ambiguous to avoid rewriting private packages.
func lockedOrigins(lock *lockFile) map[[2]string]string {
	result := map[[2]string]string{}
	for _, sol := range lock.Solutions {
		for _, e := range sol.Edges {
			parent := strings.TrimPrefix(e.From, "host:")
			if !strings.HasPrefix(parent, "workspace:") {
				continue
			}
			pkg := strings.TrimPrefix(parent, "workspace:")
			id := strings.TrimPrefix(e.To, "host:")
			source, _, ok := strings.Cut(id, "/")
			if !ok || !model.ValidName(source) {
				source = "-"
			}
			for _, owner := range []string{pkg, "*"} {
				k := [2]string{owner, e.Name}
				if old, ok := result[k]; ok && old != source {
					result[k] = "-"
				} else {
					result[k] = source
				}
			}
		}
	}
	return result
}

// edits 在原始锁仍覆盖整个工作区时逐成员构造编辑。
// 若旧源带有工作区补丁，先要求复核目标配方，避免将补丁直接移植到另一份源码。
// edits constructs per-member manifest edits when the original lock still covers the full workspace,
// blocking migration if workspace patches target the source registry so they are reviewed against the destination recipe first.
func (m *migrationRequest) edits(root string, data, originalLock []byte) (*manifestEdit, error) {
	lock, err := parseLock(originalLock)
	if err != nil {
		return nil, err
	}
	w, err := loadWorkspace(root, data, nil)
	if err != nil {
		return nil, err
	}
	if w.hash != lock.ManifestSHA256 || !hasSolutions(lock, w.jobs) {
		return nil, fmt.Errorf("LOCK_STALE: refresh kaede.lock with the original registry before migration")
	}
	for name := range w.manifest.Patches {
		if strings.HasPrefix(name, m.from+"/") {
			return nil, fmt.Errorf("SOURCE_CONFLICT: patches for %s must be reviewed against the destination recipe before migrating", name)
		}
	}
	origins := lockedOrigins(lock)
	var first *manifestEdit
	for _, dir := range sortedKeys(w.members) {
		name := relative(root, filepath.Join(dir, "kaede.toml"))
		path, err := checkedEditPath(root, name)
		if err != nil {
			return nil, err
		}
		before, err := readOptional(path)
		if err != nil {
			return nil, err
		}
		if dir == root && !equalContent(before, data) {
			return nil, errWorkspaceChanged
		}
		after, err := m.rewrite(before, origins)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if bytes.Equal(before, after) {
			continue
		}
		e := &manifestEdit{path: name, before: before, after: after}
		if first == nil {
			first = e
			first.others = map[string]*manifestEdit{}
		} else {
			first.others[name] = e
		}
	}
	if first == nil {
		return nil, fmt.Errorf("SOURCE_CONFLICT: no workspace dependency is bound to registry %q", m.from)
	}
	return first, nil
}

// migrationField 用声明分组和包名共同定位依赖，防止普通、开发和构建依赖互相覆盖。
// migrationField identifies a dependency by its declaration group and package name so regular, dev, and build dependencies never collide.
type migrationField struct {
	group, name string
}

// rewrite 按语法树改写注册表名或补充省略的来源。只替换必要的字节区间，
// 保留条件表、原有版本写法、注释和换行风格。
// rewrite updates registry names or materializes omitted origins using TOML syntax spans,
// replacing only minimal byte ranges to preserve condition tables, version specs, comments, and newline style.
func (m *migrationRequest) rewrite(data []byte, origins map[[2]string]string) ([]byte, error) {
	doc, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	// fields[k] 为 true 表示清单省略了 registry 字段、依赖锁文件推断来源；
	// overrides 表不允许隐式推断，只能改写显式声明的来源。
	// fields[k] is true when the manifest omitted the registry field and relies on lockfile inference;
	// overrides entries never use implicit inference and only rewrite explicitly declared sources.
	fields := map[migrationField]bool{}
	for group, deps := range map[string]map[string]model.Dependency{
		"dependencies": doc.Dependencies, "dev-dependencies": doc.DevDependencies,
		"build-dependencies": doc.BuildDependencies, "overrides": doc.Overrides,
		"workspace.dependencies": doc.Workspace.Dependencies,
	} {
		owner := doc.Package.Name
		if group == "workspace.dependencies" {
			owner = "*"
		}
		for name, dep := range deps {
			implicit := dep.Registry == "" && group != "overrides" && !dep.Workspace && dep.Prefix == "" && dep.URL == "" && dep.Path == "" && origins[[2]string{owner, name}] == m.from
			if dep.Registry == m.from || implicit {
				fields[migrationField{group, name}] = implicit
			}
		}
	}
	if len(fields) == 0 {
		return data, nil
	}
	var edits []manifestSpan
	var visit func(*unstable.Node, []string, bool)
	visit = func(node *unstable.Node, base []string, inline bool) {
		if node.Kind != unstable.KeyValue {
			return
		}
		keys := append(slices.Clone(base), tomlKeys(node)...)
		v := node.Value()
		if v.Kind == unstable.InlineTable {
			members := v.Children()
			for members.Next() {
				visit(members.Node(), keys, true)
			}
			return
		}
		// 将 [workspace.dependencies] 与点分写法统一归一到 "workspace.dependencies" 分组。
		// Normalize both [workspace.dependencies] tables and dotted keys to the "workspace.dependencies" group.
		if (len(keys) == 3 || len(keys) == 4) && keys[0] == "workspace" && keys[1] == "dependencies" {
			keys = append([]string{"workspace.dependencies"}, keys[2:]...)
		}
		if (len(keys) != 2 && len(keys) != 3) || v.Kind != unstable.String {
			return
		}
		k := migrationField{keys[0], keys[1]}
		implicit, ok := fields[k]
		if !ok {
			return
		}
		start, end := int(v.Raw.Offset), int(v.Raw.Offset+v.Raw.Length)
		value := strconv.Quote(m.to)
		// 已有来源时只换字符串。版本简写需要扩成内联表，完整声明则在版本键前插入同级字段。
		// Replace only the string when registry is already explicit; expand shorthand versions to inline tables, or insert a sibling field before version.
		switch {
		case !implicit && len(keys) == 3 && keys[2] == "registry" && string(v.Data) == m.from:
			edits = append(edits, manifestSpan{start, end, value})
		case implicit && len(keys) == 2:
			edits = append(edits, manifestSpan{start, end, "{ registry = " + value + ", version = " + string(data[start:end]) + " }"})
		case implicit && len(keys) == 3 && keys[2] == "version":
			start = expressionOffset(node)
			last := start
			iter := node.Key()
			for iter.Next() {
				last = int(iter.Node().Raw.Offset)
			}
			suffix := ", "
			if !inline {
				suffix = manifestNewline(data) + string(data[manifestLineStart(data, start):start])
			}
			edits = append(edits, manifestSpan{start, start, string(data[start:last]) + "registry = " + value + suffix})
		default:
			return
		}
		delete(fields, k)
	}
	var table []string
	var parser unstable.Parser
	parser.Reset(data)
	for parser.NextExpression() {
		node := parser.Expression()
		switch node.Kind {
		case unstable.Table, unstable.ArrayTable:
			table = tomlKeys(node)
		case unstable.KeyValue:
			visit(node, table, false)
		}
	}
	if err := parser.Error(); err != nil {
		return nil, err
	}
	// 必须定位每一个计划修改的声明，随后再解析整份结果，避免提交只改了一部分的清单。
	// Every planned declaration must be located before splicing edits so a partially rewritten manifest is never emitted.
	if len(fields) != 0 {
		return nil, fmt.Errorf("MANIFEST_INVALID: could not locate every registry declaration in the original manifest")
	}
	// 按出现顺序拼接未改动字节与替换文本，再完整解析以证实输出清单仍合法。
	// Splice untouched byte ranges with replacement spans in order, then re-parse the output to confirm the manifest remains valid.
	var buf bytes.Buffer
	last := 0
	for _, edit := range edits {
		buf.Write(data[last:edit.start])
		buf.WriteString(edit.text)
		last = edit.end
	}
	buf.Write(data[last:])
	if _, err := model.ParseManifest(buf.Bytes()); err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: migrated manifest: %w", err)
	}
	return buf.Bytes(), nil
}
