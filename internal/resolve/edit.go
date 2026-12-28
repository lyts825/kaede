// edit.go 组织工作区清单编辑事务、成员定位、提交前完整性复核及自动版本下限回填。
// edit.go coordinates workspace manifest edit transactions, member lookup, pre-commit integrity checks, and post-solve caret version pinning.

package resolve

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/registry"
	"github.com/Masterminds/semver/v3"
)

// dependencyMutation 把依赖增删请求或注册表迁移交给同一个工作区求解和提交流程。
// migration 非 nil 时执行注册表迁移，否则按 specs 和 opt 执行依赖增删。
// dependencyMutation unifies dependency add/remove requests and registry migrations under one workspace solve-and-commit pipeline.
// A non-nil migration performs a registry migration; otherwise specs and opt describe the dependency mutation.
type dependencyMutation struct {
	migration *migrationRequest
	specs     []string
	opt       DependencyOptions
}

// manifestEdit 暂存相对路径、原始字节与拟写入内容。others 保存同一事务涉及的其他成员，
// automatic 记录需要在第一轮求解后补全版本的依赖。
// manifestEdit stages a manifest's relative path, original bytes, and proposed replacement.
// others holds additional member edits in the same transaction, and automatic records dependencies needing version inference after the first solve.
type manifestEdit struct {
	path          string
	before, after []byte
	automatic     map[string]bool
	dev           bool
	// others 以工作区相对斜杠路径为键，仅在多清单事务（如注册表迁移）中使用。
	// others is keyed by workspace-relative slash paths and is used only in multi-manifest transactions such as registry migrations.
	others map[string]*manifestEdit
}

// DependencyNames 按忽略大小写的键查找原始拼写，让重复编辑沿用清单中的名称。
// DependencyNames maps lower-cased dependency keys to their original spelling so repeated edits preserve the manifest casing.
func DependencyNames(dependencies map[string]model.Dependency) map[string]string {
	names := make(map[string]string, len(dependencies))
	for name := range dependencies {
		names[strings.ToLower(name)] = name
	}
	return names
}

// dependencyGroup 选择本次增删操作对应的依赖集合，防止开发依赖和普通依赖互相覆盖。
// dependencyGroup selects the dependency map targeted by an edit so dev and regular dependencies do not overwrite each other.
func dependencyGroup(manifest *model.Manifest, dev bool) map[string]model.Dependency {
	if dev {
		return manifest.DevDependencies
	}
	return manifest.Dependencies
}

// dependencyTable 将依赖分组转换为清单表名，供语法树编辑和错误提示共用。
// dependencyTable converts the dev flag into the TOML table name shared by AST edits and error messages.
func dependencyTable(dev bool) string {
	if dev {
		return "dev-dependencies"
	}
	return "dependencies"
}

// editDependency 先定位目标清单，再基于快照生成修改。仅指定路径时，
// 相对于所选成员解析该路径并从依赖自己的清单推断包名。
// editDependency locates the target manifest and computes the staged edit from its snapshot.
// When only a path is supplied, it resolves the path relative to the selected member and infers the package name from that dependency's manifest.
func editDependency(root string, rootData []byte, overrides map[string]model.Dependency, store *registry.Store, mutation dependencyMutation, action projectAction) (*manifestEdit, error) {
	edit, err := selectManifest(root, rootData, mutation.opt.Package)
	if err != nil {
		return nil, err
	}
	if action == removeDependency {
		edit.after, err = removeManifestDependencyGroup(edit.before, mutation.specs, mutation.opt.Dev)
		return edit, err
	}
	specs := mutation.specs
	// 仅传入 --path 而未写包名时，从所指路径的清单中读取包名补全规格。
	// When --path is passed without a package name, read the target manifest to populate the spec name.
	if mutation.opt.Path != "" && (len(specs) == 0 || len(specs) == 1 && specs[0] == "") {
		dependencyPath, err := cleanPath(filepath.Join(root, filepath.Dir(edit.path)), mutation.opt.Path)
		if err != nil {
			return nil, err
		}
		dependency, err := model.LoadManifest(dependencyPath)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: read path dependency %s: %w", mutation.opt.Path, err)
		}
		specs = []string{dependency.Package.Name}
	}
	edit.dev = mutation.opt.Dev
	edit.after, edit.automatic, err = prepareDependencyAdd(edit.before, store, specs, mutation.opt, overrides)
	return edit, err
}

// selectManifest 在根包及已声明成员中按包名查找可编辑的清单。
// 无根包的工作区必须明确选择成员，返回前还会校验编辑路径。
// selectManifest finds the editable manifest among the root package and declared workspace members.
// Virtual workspaces require an explicit package name, and the edit path is validated before returning.
func selectManifest(root string, data []byte, packageName string) (*manifestEdit, error) {
	manifest, err := model.ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("MANIFEST_INVALID: %s: %w", filepath.Join(root, "kaede.toml"), err)
	}
	if manifest.Package.Name != "" && (packageName == "" || packageName == manifest.Package.Name) {
		if _, err := checkedEditPath(root, "kaede.toml"); err != nil {
			return nil, err
		}
		return &manifestEdit{path: "kaede.toml", before: data}, nil
	}
	if packageName == "" {
		return nil, fmt.Errorf("USAGE: specify --package for a virtual workspace")
	}
	if !model.ValidName(packageName) {
		return nil, fmt.Errorf("USAGE: invalid workspace package name %q", packageName)
	}
	for _, member := range manifest.Workspace.Members {
		dir, err := cleanPath(root, member)
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, "kaede.toml")
		before, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		m, err := model.ParseManifest(before)
		if err != nil {
			return nil, fmt.Errorf("MANIFEST_INVALID: workspace member %q: %w", member, err)
		}
		if m.Package.Name == packageName {
			name := relative(root, path)
			if _, err := checkedEditPath(root, name); err != nil {
				return nil, err
			}
			return &manifestEdit{path: name, before: before}, nil
		}
	}
	return nil, fmt.Errorf("MANIFEST_INVALID: workspace package %q is not declared", packageName)
}

// find 按工作区相对路径查找暂存的清单，未传入编辑时直接返回 nil。
// find looks up a staged manifest edit by workspace-relative path, returning nil if no edit is active.
func (e *manifestEdit) find(path string) *manifestEdit {
	if e == nil || e.path == path {
		return e
	}
	return e.others[path]
}

// all 先返回主编辑，再按路径排序其他编辑，保证事务写入和复核顺序稳定。
// all returns the primary edit followed by secondary edits sorted by path for deterministic writes and rechecks.
func (e *manifestEdit) all() []*manifestEdit {
	if e == nil {
		return nil
	}
	items := []*manifestEdit{e}
	for _, path := range sortedKeys(e.others) {
		items = append(items, e.others[path])
	}
	return items
}

// rootData 只有根清单也在本批修改中时才用新内容替代原始字节。
// rootData substitutes the edited root manifest bytes only when kaede.toml is part of this batch.
func (e *manifestEdit) rootData(before []byte) []byte {
	if first := e.find("kaede.toml"); first != nil {
		return first.after
	}
	return before
}

// checkUnchanged 提交前重新检查每个成员的真实位置及原始内容，避免覆盖求解期间的编辑。
// checkUnchanged re-checks every staged member's real path and original content before commit to avoid clobbering concurrent edits.
func (e *manifestEdit) checkUnchanged(root string) error {
	for _, m := range e.all() {
		path, err := checkedEditPath(root, m.path)
		if err != nil {
			return err
		}
		if err := requireContent(path, m.before); err != nil {
			return err
		}
	}
	return nil
}

// pinSelectedVersions 为首次添加且省略版本的依赖推导兼容约束。
// 只收集所选成员直接请求的目标依赖，
// 完成替换后还需由调用方对整个矩阵重新求解。
// pinSelectedVersions infers caret constraints for newly added dependencies whose version was omitted.
// It collects direct target-context edges from the selected member; the caller must re-solve the entire matrix afterward.
func (e *manifestEdit) pinSelectedVersions(w *workspace, store *registry.Store, results []resolved) error {
	manifest, err := model.ParseManifest(e.after)
	if err != nil {
		return err
	}
	memberDir, err := cleanPath(w.root, filepath.Dir(e.path))
	if err != nil {
		return err
	}
	group := dependencyGroup(manifest, e.dev)
	selected := make(map[string]*semver.Version, len(e.automatic))
	for _, result := range results {
		if result.job.root.dir != memberDir {
			continue
		}
		for _, edge := range result.state.edges[result.state.root] {
			if edge.dev != e.dev || !e.automatic[edge.alias] || edge.child.context != "target" {
				continue
			}
			candidate, err := semver.StrictNewVersion(result.nodes[edge.child].version)
			if err != nil {
				return err
			}
			// 各矩阵行可能选中不同版本。取其中最低者作为兼容范围的下限，避免排除已有的低版本选择。
			// Matrix rows may select different versions; pick the lowest one as the caret lower bound so existing lower selections remain allowed.
			if previous := selected[edge.alias]; previous == nil || candidate.LessThan(previous) {
				selected[edge.alias] = candidate
			}
		}
	}
	replace := make(map[string]bool, len(e.automatic))
	entries := make([]DependencyEntry, 0, len(e.automatic))
	for _, name := range sortedKeys(e.automatic) {
		value := group[name]
		version := selected[name]
		if version == nil {
			// 可选依赖未启用或未被目标引用时没有求解边，改从声明的来源中选择最高可用版本。
			// Disabled optional or unreferenced dependencies have no solved edge, so fall back to the highest eligible version from the declared source.
			version, err = highestDeclaredVersion(w, store, memberDir, name, value)
			if err != nil {
				return err
			}
		}
		value.Version = fmt.Sprintf("^%d.%d.%d", version.Major(), version.Minor(), version.Patch())
		replace[name] = true
		entries = append(entries, DependencyEntry{Name: name, Value: value})
	}
	// 仅在第一轮使用临时通配约束后，才按推导出的 ^x.y.z 覆盖原有条目。
	// Replace the temporary wildcard entries from pass 1 with the inferred ^x.y.z constraints.
	field := dependencyTable(e.dev)
	data, err := removeDependencyDeclarations(e.after, field, replace)
	if err != nil {
		return err
	}
	e.after, err = insertManifestDependencies(data, field, entries)
	return err
}

// highestDeclaredVersion 没有实际依赖边时，路径包沿用自身版本，
// 注册表包从符合约束且未撤回的候选中选最高版本。
// highestDeclaredVersion determines a fallback version when no active edge exists: path packages use their own version,
// while registry packages select the highest non-yanked version matching the constraint.
func highestDeclaredVersion(w *workspace, store *registry.Store, dir, name string, value model.Dependency) (*semver.Version, error) {
	// 先应用根级覆盖，确保未启用可选依赖的默认版本推断与实际来源一致。
	// Apply root overrides first so version inference for inactive optional dependencies matches the effective source.
	value, dir, _ = w.override(name, value, dir)
	if value.Path != "" {
		path, err := cleanPath(dir, value.Path)
		if err != nil {
			return nil, err
		}
		pkg := w.locals[path]
		if pkg == nil || pkg.manifest == nil || pkg.err != nil {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: %s: package %q requires path %s", dir, name, path)
		}
		return semver.StrictNewVersion(pkg.manifest.Package.Version)
	}
	snapshot, err := store.Snapshot(value.Registry, "")
	if err != nil {
		return nil, err
	}
	constraint, err := semver.NewConstraint(value.Version)
	if err != nil {
		return nil, err
	}
	var best *semver.Version
	candidates, err := snapshot.PackageVersions(name)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: package %s missing from registry %s snapshot %s", name, value.Registry, snapshot.SHA256)
	}
	for _, candidate := range candidates {
		version, err := semver.StrictNewVersion(candidate.Version)
		if err == nil && !candidate.Yanked && constraint.Check(version) && (best == nil || version.GreaterThan(best)) {
			best = version
		}
	}
	if best == nil {
		return nil, fmt.Errorf("VERSION_CONFLICT: no eligible version of %s/%s; specify a version constraint", value.Registry, name)
	}
	return best, nil
}
