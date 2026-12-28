// explain.go 负责持久化动作诊断历史并提供 Explain/ExplainFiltered 差异报告。
// explain.go persists per-action diagnostic histories and renders Explain/ExplainFiltered diff reports.

package actioncache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// diagnosticAction 记录一次动作采用的输入证据和缓存决策。
// 无缓存执行可以保留原因和声明配置，但没有可复用的键。
// diagnosticAction records the input evidence and cache decision for a single action run.
// Uncached executions may keep their reason and declared settings without a reusable key.
type diagnosticAction struct {
	Key       string   // 完整动作键（带 sha256: 前缀）；无缓存执行时为空。/ Full action key (sha256:-prefixed); empty when uncached.
	Discovery string   // 扫描前声明键，供回收时保护对应的 discovery 索引。/ Pre-scan declared key protecting its discovery index during GC.
	Hit       bool     // 本次动作是否直接复用缓存产物。/ Whether cached outputs were reused directly.
	Scanned   bool     // 本次动作是否执行过依赖扫描。/ Whether dependency scanning ran.
	Reason    string   // 命中、未命中或禁用缓存的诊断说明。/ Diagnostic reason for hit, miss, or disabled caching.
	Evidence  evidence // 参与决策的声明输入与实际读取列表。/ Declared inputs and resolved reads involved in the decision.
}

// diagnosticRecord 按工作区、包与动作保存当前记录及最近一次输入不同的记录，
// 避免连续命中抹掉上次变化。
// diagnosticRecord stores the current run and the most recent run with distinct inputs per workspace, package, and action,
// preventing consecutive hits from erasing the last change.
type diagnosticRecord struct {
	Workspace               string           // 动作所属工作区绝对路径。/ Absolute workspace path owning this action.
	Package                 string           // 所属包名。/ Package name.
	Name                    string           // 动作名。/ Action name.
	Kind                    string           // 动作类别。/ Action kind.
	TargetName              string           `json:",omitempty"` // 包内具体目标名；旧版记录中可能为空。/ Target name within the package; may be empty in legacy records.
	diagnosticConfiguration                  // 嵌入的目标平台与构建配置，参与 v2 索引键计算。/ Embedded target/profile scoping for v2 diagnostic identity.
	Current                 diagnosticAction // 最新一次记录的动作结果。/ Latest recorded action result.
	Previous                diagnosticAction // 最近一次输入与 Current 不同的历史记录。/ Most recent record whose inputs differ from Current.
}

// diagnosticConfiguration 将不同目标平台和构建配置的历史分开，
// 防止把切换平台误报为同一配置中的变化。
// diagnosticConfiguration separates diagnostic histories by target platform and build profile so switching targets is not reported as a change.
type diagnosticConfiguration struct {
	Target  string `json:",omitempty"` // 目标三元组；为空表示旧版未区分平台或未知平台。/ Target triple; empty for legacy or unknown targets.
	Profile string `json:",omitempty"` // 构建配置名（如 debug/release）。/ Build profile name (e.g. debug/release).
}

// identity 为诊断历史生成索引键。没有平台和配置的记录沿用旧版算法，以便读取既有缓存。
// identity computes the index key for a diagnostic history, preserving v1 hashing when Target and Profile are both empty.
func (r diagnosticRecord) identity() string {
	fields := []string{pathID(r.Workspace), r.Package, r.Kind, r.Name}
	if r.diagnosticConfiguration == (diagnosticConfiguration{}) {
		return fingerprint("diagnostic-identity/v1", fields)
	}
	return fingerprint("diagnostic-identity/v2", append(fields, r.Target, r.Profile))
}

// diagnostics 按规范化工作区路径的摘要分隔诊断目录，传空路径时返回供全局回收遍历的根目录。
// diagnostics partitions diagnostic files by hashed normalized workspace path, or returns the root directory when workspace is empty.
func (s store) diagnostics(workspace string) string {
	dir := filepath.Join(s.dir, "diagnostics", "actions")
	if workspace == "" {
		return dir
	}
	return filepath.Join(dir, digestName(fingerprint("workspace/v1", pathID(workspace))))
}

// record 记录本次缓存决策。写入前先尝试跳过完全相同的记录，
// 取得锁后再读取最新版本，确保并发写入时仍保留上一次不同输入。
// record persists the latest cache decision, using a lock-free fast path for identical records and re-reading under lock to preserve distinct prior inputs.
func (s store) record(a Action, result Result, value evidence) error {
	record := diagnosticRecord{Workspace: a.Workspace, Package: a.Package, Name: a.Name, Kind: a.Kind, TargetName: a.TargetName,
		diagnosticConfiguration: diagnosticConfiguration{Target: a.Target, Profile: a.Profile}}
	id := record.identity()
	path := filepath.Join(s.diagnostics(a.Workspace), digestName(id)+".json")
	// 没有完整动作键时只展示声明阶段已知的配置和搜索目录，不能虚构文件摘要。
	// Without a full action key, record only declared settings and search roots without fabricating file digests.
	if result.Key == "" {
		value.Base = declaredBase(a)
		for _, root := range a.SearchRoots {
			value.Base.SearchRoots = append(value.Base.SearchRoots, rootInput{Path: a.logicalPath(root)})
		}
	} else {
		value.Base.Features = a.Features
	}
	current := diagnosticAction{
		Key: result.Key, Discovery: result.declaredKey, Hit: result.Hit, Scanned: result.Scanned,
		Reason: result.Reason, Evidence: value,
	}
	// 无锁快速路径：若磁盘记录的所属信息与 Current 完全一致，则跳过加锁和重写。
	// Lock-free fast path: skip locking and rewriting when the on-disk record already matches Current.
	if previous, ok := loadMatchingDiagnostic(path, record); ok && previous.Workspace == a.Workspace && previous.TargetName == record.TargetName && reflect.DeepEqual(previous.Current, current) {
		return nil
	}
	// 使用 Background 上下文等待诊断锁，避免调用方取消时中断已经完成动作的诊断落盘。
	// Wait on the diagnostic lock with Background context so caller cancellation does not drop diagnostics for completed actions.
	release, err := s.lock(context.Background(), id)
	if err != nil {
		return err
	}
	defer release()
	record.Current = current
	if previous, ok := loadMatchingDiagnostic(path, record); ok {
		// 取得锁后二次检查，防止等待期间其他协程已写入相同记录。
		// Re-check under lock in case another goroutine already wrote the same record.
		if previous.Workspace == a.Workspace && previous.TargetName == record.TargetName && reflect.DeepEqual(previous.Current, current) {
			return nil
		}
		// 单纯从执行变为命中不代表输入改变，只有真正不同的输入才能替换历史比较对象。
		// Moving from miss to hit does not change inputs; update Previous only when inputs actually differ.
		record.Previous = previous.Previous
		if previous.Current.present() && !previous.Current.sameInputs(current) {
			record.Previous = previous.Current
		}
	} else if record.diagnosticConfiguration != (diagnosticConfiguration{}) {
		// 首次写入新版带配置记录时，尝试从旧版 v1 索引中继承同配置但键不同的历史作为比较基准。
		// When seeding a new v2 record, inherit a distinct matching-configuration entry from any legacy v1 record.
		legacy := record
		legacy.diagnosticConfiguration = diagnosticConfiguration{}
		oldPath := filepath.Join(s.diagnostics(a.Workspace), digestName(legacy.identity())+".json")
		if previous, ok := loadMatchingDiagnostic(oldPath, legacy); ok {
			for _, candidate := range []diagnosticAction{previous.Current, previous.Previous} {
				if legacyConfiguration(candidate) == record.diagnosticConfiguration && validDigest(candidate.Key) && candidate.Key != result.Key {
					record.Previous = candidate
					break
				}
			}
		}
	}
	return writeJSON(path, record)
}

// present 判断是否有可显示的候选。禁用缓存的动作也可以凭原因和声明信息参与诊断。
// present reports whether a diagnostic entry has displayable data; uncached actions qualify via reason and declared kind.
func (a diagnosticAction) present() bool {
	return validDigest(a.Key) || a.Reason != "" && a.Evidence.Base.Kind != ""
}

// sameInputs 有动作键时按键比较，两次都未启用缓存时退回到声明证据比较。
// sameInputs compares action keys when either side has one, falling back to deep comparison of declared evidence when both are uncached.
func (a diagnosticAction) sameInputs(b diagnosticAction) bool {
	if a.Key != "" || b.Key != "" {
		return a.Key == b.Key
	}
	return reflect.DeepEqual(a.Evidence, b.Evidence)
}

// loadMatchingDiagnostic 核对记录所属的工作区、动作与配置，
// 避免只凭文件名把别的动作引入当前历史。
// loadMatchingDiagnostic verifies that the loaded record belongs to the expected workspace, action, and configuration.
func loadMatchingDiagnostic(path string, expected diagnosticRecord) (diagnosticRecord, bool) {
	var record diagnosticRecord
	ok := readJSON(path, &record) && pathID(record.Workspace) == pathID(expected.Workspace) && record.Package == expected.Package &&
		record.Name == expected.Name && record.Kind == expected.Kind && record.diagnosticConfiguration == expected.diagnosticConfiguration
	return record, ok
}

// legacyConfiguration 尝试从旧版命令的规范输出路径还原平台和配置。
// 探测命令没有统一输出路径时，只能尝试从工具身份中还原目标平台。
// legacyConfiguration infers target and profile from canonical output paths in legacy arguments,
// falling back to extracting the target triple from ToolID for probe commands.
func legacyConfiguration(candidate diagnosticAction) diagnosticConfiguration {
	args := candidate.Evidence.Base.Args
	for i, arg := range args {
		if arg != "-o" && arg != "rcsD" || i+1 == len(args) {
			continue
		}
		// 规范化参数中的逻辑路径前带 NUL 标记（由 keyArguments 添加）。
		// Canonicalized logical paths in args carry a leading NUL marker added by keyArguments.
		output, ok := strings.CutPrefix(args[i+1], "\x00"+WorkspacePath+"/.kaede/work/actions/")
		if ok {
			target, rest, _ := strings.Cut(output, "/")
			profile, _, _ := strings.Cut(rest, "/")
			if target != "" && profile != "" {
				return diagnosticConfiguration{Target: target, Profile: profile}
			}
		}
	}
	// 无标准输出路径时，从 ToolID 倒数第二段提取目标三元组（形如 .../<target>/<digest>）。
	// Without a standard output path, parse the target triple from ToolID's penultimate segment (.../<target>/<digest>).
	tool := candidate.Evidence.Base.ToolID
	if i := strings.LastIndexByte(tool, '/'); i >= 0 {
		tool = tool[:i]
		if i := strings.LastIndexByte(tool, '/'); i >= 0 {
			switch target := tool[i+1:]; target {
			case platform.WindowsTarget, platform.LinuxTarget:
				return diagnosticConfiguration{Target: target}
			}
		}
	}
	return diagnosticConfiguration{}
}

// Explain 比较工作区内指定包或目标各动作最近两次不同的输入。
// 诊断材料只用于解释变化，不能代替恢复产物时的验证。
// Explain compares the two most recent distinct inputs for each action matching name in workspace.
// Diagnostics explain changes only and never substitute for verification during restore.
func Explain(cacheDir, workspace, name string) (string, error) {
	return ExplainFiltered(cacheDir, workspace, name, "", "")
}

// ExplainFiltered 合并可识别的旧版记录，再按目标平台和配置筛选历史。
// 稳定排序后分别展示缓存状态及可比较的输入差异。
// ExplainFiltered merges recognizable legacy records, filters by target and profile,
// and prints cache status and comparable input differences in stable sorted order.
func ExplainFiltered(cacheDir, workspace, name, target, profile string) (string, error) {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return "", err
	}
	s := store{cacheDir}
	dir := s.diagnostics(abs)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// 阶段 1：收集并校验工作区目录下的合法诊断文件，按是否携带平台/配置拆分为新版与旧版。
	// Phase 1: Collect and validate diagnostic files for the workspace, splitting versioned and legacy records.
	var records []diagnosticRecord
	var legacy []diagnosticRecord
	identities := make(map[string]bool)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		var record diagnosticRecord
		if !entry.Type().IsRegular() || !isMappingName(entry.Name()) ||
			!readJSON(path, &record) || pathID(record.Workspace) != pathID(abs) || !s.validDiagnostic(path, record) {
			continue
		}
		if record.diagnosticConfiguration == (diagnosticConfiguration{}) {
			legacy = append(legacy, record)
			continue
		}
		identities[record.identity()] = true
		records = append(records, record)
	}
	// 阶段 2：旧记录的前后两次动作可能来自不同配置。先按配置拆开，再让已有新版记录优先。
	// Phase 2: Split legacy Current/Previous across inferred configurations and prefer existing v2 records.
	for _, record := range legacy {
		record.diagnosticConfiguration = legacyConfiguration(record.Current)
		priorConfig := legacyConfiguration(record.Previous)
		if priorConfig != record.diagnosticConfiguration {
			prior := record
			prior.diagnosticConfiguration = priorConfig
			prior.Current, prior.Previous = record.Previous, diagnosticAction{}
			if priorConfig != (diagnosticConfiguration{}) && !identities[prior.identity()] {
				records = append(records, prior)
			}
			record.Previous = diagnosticAction{}
		}
		if !identities[record.identity()] {
			records = append(records, record)
		}
	}
	// 阶段 3：按包/目标名以及可选的 target/profile 筛选，并按固定字段排序输出。
	// Phase 3: Filter by package/target name and optional target/profile, then sort deterministically for display.
	records = matchingRecords(records, name)
	records = slices.DeleteFunc(records, func(r diagnosticRecord) bool {
		return target != "" && r.Target != target || profile != "" && r.Profile != profile
	})
	if len(records) == 0 {
		if target != "" || profile != "" {
			return fmt.Sprintf("No cached action candidates for %s in workspace %s (cache %s, target %q, profile %q).\n", name, abs, cacheDir, target, profile), nil
		}
		return fmt.Sprintf("No cached action candidates for %s in workspace %s (cache %s).\n", name, abs, cacheDir), nil
	}
	slices.SortFunc(records, func(a, b diagnosticRecord) int {
		if n := strings.Compare(a.Kind, b.Kind); n != 0 {
			return n
		}
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		if n := strings.Compare(a.Target, b.Target); n != 0 {
			return n
		}
		return strings.Compare(a.Profile, b.Profile)
	})
	var out strings.Builder
	for _, record := range records {
		fmt.Fprintf(&out, "%s %s", record.Kind, record.Name)
		if record.diagnosticConfiguration != (diagnosticConfiguration{}) {
			profile := record.Profile
			if profile == "" {
				profile = "unknown profile"
			}
			fmt.Fprintf(&out, " [%s / %s]", record.Target, profile)
		}
		fmt.Fprintln(&out)
		current, prior := record.Current, record.Previous
		if features := current.Evidence.Base.Features; len(features) > 0 {
			fmt.Fprintf(&out, "  Enabled build features: %s\n", strings.Join(features, ", "))
		}
		if current.Key == "" {
			fmt.Fprintf(&out, "  Cache disabled (%s)\n", current.Reason)
		} else {
			operation := "executed"
			if current.Hit {
				operation = "restored"
			}
			if current.Scanned {
				operation += " after dependency scan"
			}
			fmt.Fprintf(&out, "  %s %s\n", operation, current.Key)
		}
		if !prior.present() {
			for _, setting := range current.Evidence.Base.Settings {
				fmt.Fprintf(&out, "  %s = %q\n", setting.Name, setting.Value)
			}
			fmt.Fprintln(&out, "  No distinct prior candidate")
			continue
		}
		for _, setting := range current.Evidence.Base.Settings {
			if component, ok := strings.CutPrefix(setting.Name, PrebuiltDependencySetting); ok {
				fmt.Fprintf(&out, "  Prebuilt %s from SDK %s\n", component, setting.Value)
			}
		}
		// 若任一侧缺少经过验证的依赖列表，只比较双方共同拥有的声明信息。
		// When either side lacks verified resolved dependencies, compare only declared settings common to both.
		if current.Key == "" || prior.Key == "" {
			fmt.Fprintln(&out, "  Comparing declared settings without resolved dependencies")
			describeChanges(&out, declaredEvidence(prior.Evidence), declaredEvidence(current.Evidence))
		} else {
			describeChanges(&out, prior.Evidence, current.Evidence)
		}
	}
	return out.String(), nil
}

// declaredEvidence 移除实际输入和目录摘要，使有缓存与无缓存的记录可以在同一范围比较。
// 复制目录列表后再清空摘要，避免改变仍在使用的原始证据。
// declaredEvidence strips file inputs and search-root digests so cached and uncached records compare on equal footing
// without mutating the original evidence slices.
func declaredEvidence(value evidence) evidence {
	value.Base.Inputs = nil
	value.Reads = nil
	value.Base.SearchRoots = slices.Clone(value.Base.SearchRoots)
	for i := range value.Base.SearchRoots {
		value.Base.SearchRoots[i].Digest = ""
	}
	return value
}

// matchingRecords 优先按完整包名查找，再解析带包名前缀或独立的目标名。
// 预编译库自身可能没有本地编译记录，此时可从消费方的设置反查。
// matchingRecords matches by exact package name first, then qualified or bare target name,
// and finally falls back to consumer prebuilt-dependency settings when no local records exist.
func matchingRecords(records []diagnosticRecord, name string) []diagnosticRecord {
	// 第 1 层：优先按完整包名精确匹配。
	// Tier 1: Exact package name match.
	var selected []diagnosticRecord
	for _, record := range records {
		if record.Package == name {
			selected = append(selected, record)
		}
	}
	if len(selected) > 0 {
		return selected
	}

	// 第 2 层：按 "pkg/target" 或单独 target 匹配；优先比对 TargetName，缺失时从旧记录路径反推单元前缀。
	// Tier 2: Match "pkg/target" or bare target via TargetName, inferring unit prefixes for legacy records.
	pkg, target, qualified := strings.Cut(name, "/")
	if !qualified {
		pkg, target = "", name
	}
	// 老记录缺少目标名。链接和归档动作以目标名结尾，编译动作以源文件路径结尾，
	// 先找出同一构建单元的前缀，再归并对应的动作。
	// Legacy records omit TargetName; derive unit prefixes from link, archive, and configure action names.
	units := make(map[string][]string)
	for _, record := range records {
		if pkg != "" && pkg != record.Package {
			continue
		}
		name := record.Name
		if strings.HasPrefix(record.Kind, "configure-") {
			// configure-* 动作名可能包含 "/<target>/<target>/" 结构，截取到首个 target 末尾作为前缀。
			// configure-* names may contain "/<target>/<target>/"; truncate after the first target segment as the prefix.
			if i := strings.LastIndex(name, "/"+target+"/"+target+"/"); i >= 0 {
				end := i + 2 + len(target)
				units[record.Package] = append(units[record.Package], name[:end])
				continue
			}
			if i := strings.LastIndexByte(name, '/'); i >= 0 {
				name = name[:i]
			}
		} else if record.Kind != "link" && record.Kind != "archive" {
			continue
		}
		if i := strings.LastIndexByte(name, '/'); i >= 0 && name[i+1:] == target {
			units[record.Package] = append(units[record.Package], name[:i+1])
		}
	}
	for _, record := range records {
		if pkg != "" && pkg != record.Package {
			continue
		}
		if record.TargetName != "" {
			if record.TargetName == target {
				selected = append(selected, record)
			}
		} else if slices.ContainsFunc(units[record.Package], func(unit string) bool {
			return strings.HasPrefix(record.Name, unit)
		}) {
			selected = append(selected, record)
		}
	}
	// 第 3 层：仍无命中时，从消费方的预编译依赖设置反查（可匹配组件全名、包名或目标名）。
	// Tier 3: Fall back to reverse-lookup through consumer prebuilt-dependency settings.
	if len(selected) == 0 {
		for _, record := range records {
			for _, setting := range record.Current.Evidence.Base.Settings {
				component, ok := strings.CutPrefix(setting.Name, PrebuiltDependencySetting)
				if !ok {
					continue
				}
				pkg, target, _ := strings.Cut(component, "/")
				if name == component || name == pkg || name == target {
					selected = append(selected, record)
					break
				}
			}
		}
	}
	return selected
}

// describeChanges 按动作键的构成分别解释工具、参数、特性、环境和文件变化，
// 区分声明输入与扫描发现的依赖。
// describeChanges reports differences across every component of the action key, separating declared inputs from resolved reads.
func describeChanges(out *strings.Builder, prior, current evidence) {
	a, b := prior.Base, current.Base
	if a.ToolID != b.ToolID {
		fmt.Fprintf(out, "  Toolchain digest changed: %s -> %s\n", a.ToolID, b.ToolID)
	}
	if a.Directory != b.Directory {
		fmt.Fprintf(out, "  Working directory changed: %s -> %s\n", a.Directory, b.Directory)
	}
	if !slices.Equal(a.Args, b.Args) {
		fmt.Fprintln(out, "  Effective arguments changed")
		describeArguments(out, a.Args, b.Args)
	}
	if !slices.Equal(a.Features, b.Features) {
		fmt.Fprintf(out, "  Enabled build features changed: %q -> %q\n", a.Features, b.Features)
	}
	if !slices.Equal(a.Settings, b.Settings) {
		describeSettings(out, a.Settings, b.Settings)
	}
	if !slices.Equal(a.Environment, b.Environment) {
		fmt.Fprintln(out, "  Effective environment changed")
		describeEnvironment(out, a.Environment, b.Environment)
	}
	if !slices.Equal(a.ImmutableRoots, b.ImmutableRoots) {
		fmt.Fprintln(out, "  Immutable toolchain or sysroot trees changed")
		describeRoots(out, "immutable root", a.ImmutableRoots, b.ImmutableRoots)
	}
	if !slices.Equal(a.SearchRoots, b.SearchRoots) {
		fmt.Fprintln(out, "  Ordered include search roots or directory entries changed")
		describeRoots(out, "search root", a.SearchRoots, b.SearchRoots)
	}
	if !slices.Equal(a.OutputNames, b.OutputNames) {
		fmt.Fprintln(out, "  Declared output names changed")
	}
	describeInputs(out, a.Inputs, b.Inputs, "Ordered declared inputs changed")
	describeInputs(out, prior.Reads, current.Reads, "Resolved compiler dependencies changed")
}

// describeSettings 将同名设置的值归为一组比较，保留多值项，
// 按名称顺序报告新增、删除和修改。
// describeSettings groups multi-value settings by name and reports additions, removals, and changes in sorted name order.
func describeSettings(out *strings.Builder, prior, current []Setting) {
	before, after := make(map[string][]string), make(map[string][]string)
	for _, setting := range prior {
		before[setting.Name] = append(before[setting.Name], setting.Value)
	}
	for _, setting := range current {
		after[setting.Name] = append(after[setting.Name], setting.Value)
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		switch old, now := before[name], after[name]; {
		case now == nil:
			fmt.Fprintf(out, "  Removed setting %s: %q\n", name, old)
		case !slices.Equal(old, now):
			fmt.Fprintf(out, "  Changed setting %s: %q -> %q\n", name, old, now)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if before[name] == nil {
			fmt.Fprintf(out, "  Added setting %s: %q\n", name, after[name])
		}
	}
}

// describeArguments 去掉相同前后缀，再用最长公共子序列定位中间的插入和删除。
// 剩余参数过多时退回分段比较，限制大型链接命令的内存消耗。
// describeArguments trims common prefixes/suffixes and runs LCS on the middle slice to align insertions/deletions,
// falling back to a direct run comparison when the DP table would exceed maxComparisons.
func describeArguments(out *strings.Builder, prior, current []string) {
	first := 0
	for first < len(prior) && first < len(current) && prior[first] == current[first] {
		first++
	}
	a, b := prior[first:], current[first:]
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	// 先剥离公共前后缀缩减动态规划规模；用除法比较 len(a)*len(b) 上限（1<<20）以防整数溢出。
	// Bound len(a)*len(b) via division against maxComparisons (1<<20) to avoid integer overflow.
	const maxComparisons = 1 << 20
	if len(a) == 0 || len(b) == 0 || len(a) > maxComparisons/len(b) {
		describeArgumentRun(out, first, first, a, b)
		return
	}

	// 用未变化的参数划分比较区间，避免一次插入引起后续所有参数的位置变化都被报告为修改。
	// matches 以一维数组存储 (len(a)+1)*(len(b)+1) 的后缀 LCS 长度表。
	// Split comparison runs on unchanged arguments so one insertion does not cascade into shifted diffs.
	// matches stores the flattened (len(a)+1)*(len(b)+1) suffix LCS length table.
	width := len(b) + 1
	matches := make([]int, (len(a)+1)*width)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				matches[i*width+j] = 1 + matches[(i+1)*width+j+1]
			} else {
				matches[i*width+j] = max(matches[(i+1)*width+j], matches[i*width+j+1])
			}
		}
	}
	// 正向回溯匹配点，遇到等价分支时优先推进旧参数下标（>=）。
	// Walk forward along matches, preferring to advance the old index on ties (>=).
	i, j, startA, startB := 0, 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			describeArgumentRun(out, first+startA, first+startB, a[startA:i], b[startB:j])
			i, j = i+1, j+1
			startA, startB = i, j
		} else if matches[(i+1)*width+j] >= matches[i*width+j+1] {
			i++
		} else {
			j++
		}
	}
	describeArgumentRun(out, first+startA, first+startB, a[startA:], b[startB:])
}

// describeArgumentRun 比较两段未匹配的参数。重叠部分按位置报告替换，其余部分报告增删，
// 并保留各自原始序号。
// describeArgumentRun compares two unmatched spans, reporting positional changes for the overlap and additions/removals for the tail with original 1-based indices.
func describeArgumentRun(out *strings.Builder, oldOffset, newOffset int, prior, current []string) {
	common := min(len(prior), len(current))
	for i := range common {
		if prior[i] != current[i] {
			fmt.Fprintf(out, "    Changed argument (old #%d, new #%d): %q -> %q\n",
				oldOffset+i+1, newOffset+i+1, displayValue(prior[i]), displayValue(current[i]))
		}
	}
	for i, value := range prior[common:] {
		fmt.Fprintf(out, "    Removed argument (old #%d): %q\n", oldOffset+common+i+1, displayValue(value))
	}
	for i, value := range current[common:] {
		fmt.Fprintf(out, "    Added argument (new #%d): %q\n", newOffset+common+i+1, displayValue(value))
	}
}

// describeEnvironment 按环境变量名的并集查找变化，以稳定顺序展示，忽略无关的列表位置移动。
// describeEnvironment diffs the union of environment variable names in sorted order, ignoring unrelated slice reordering.
func describeEnvironment(out *strings.Builder, prior, current []string) {
	before, after := environmentByName(prior), environmentByName(current)
	names := make(map[string]bool, len(before)+len(after))
	for key := range before {
		names[key] = true
	}
	for key := range after {
		names[key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(names)) {
		old, had := before[key]
		now, has := after[key]
		switch {
		case !had:
			fmt.Fprintf(out, "    Added environment variable %s=%q\n", now.name, displayValue(now.value))
		case !has:
			fmt.Fprintf(out, "    Removed environment variable %s=%q\n", old.name, displayValue(old.value))
		case old != now:
			fmt.Fprintf(out, "    Changed environment variable %s: %q -> %q\n", now.name, displayValue(old.value), displayValue(now.value))
		}
	}
}

// environmentValue 同时保留实际拼写和值，名称归一化只用于查找，输出仍使用原始拼写。
// environmentValue keeps both original key spelling and value so display preserves exact casing while lookups normalize.
type environmentValue struct {
	name, value string // 原始变量名拼写与变量值。/ Original variable name spelling and value.
}

// environmentByName 按宿主大小写规则建立索引，
// 单独处理以等号开头的 Windows 驱动器状态变量。
// environmentByName indexes entries under host case rules while handling leading-'=' Windows drive-state keys.
func environmentByName(entries []string) map[string]environmentValue {
	result := make(map[string]environmentValue, len(entries))
	for _, entry := range entries {
		// 先去掉可能的前导 '=' 再拆分首个 '='，以免将 Windows 驱动器状态键 "=C:=..." 的首字符误切为空键。
		// Trim a leading '=' before cutting at the next '=' so Windows drive keys like "=C:=..." are parsed intact.
		key, value, _ := strings.Cut(strings.TrimPrefix(entry, "="), "=")
		if strings.HasPrefix(entry, "=") {
			key = "=" + key
		}
		result[pathID(key)] = environmentValue{name: key, value: value}
	}
	return result
}

// displayValue 仅在展示时去掉用于区分逻辑路径的内部 NUL 标记，原始证据保持不变。
// displayValue strips internal NUL markers added for logical-path disambiguation during display without altering stored evidence.
func displayValue(value string) string {
	return strings.ReplaceAll(value, "\x00", "")
}

// describeRoots 分别比较目录摘要和共有目录的相对次序。即使文件内容未变，
// 搜索顺序改变也会影响头文件选择。
// describeRoots reports root digest changes, additions, removals, and reordering among shared roots because search order affects header lookup.
func describeRoots(out *strings.Builder, label string, prior, current []rootInput) {
	before, after := make(map[string]string, len(prior)), make(map[string]string, len(current))
	// oldOrder/newOrder 仅记录两边共有的根目录顺序，避免把新增或删除误报为重排。
	// Track relative order only for roots present on both sides so additions/removals are not misreported as reordering.
	var oldOrder, newOrder []string
	for _, root := range prior {
		before[root.Path] = root.Digest
	}
	for _, root := range current {
		after[root.Path] = root.Digest
		if old, found := before[root.Path]; found {
			newOrder = append(newOrder, root.Path)
			if old != root.Digest {
				fmt.Fprintf(out, "    Changed %s %q (digest %s -> %s)\n", label, root.Path, old, root.Digest)
			}
		} else {
			fmt.Fprintf(out, "    Added %s %q (digest %s)\n", label, root.Path, root.Digest)
		}
	}
	for _, root := range prior {
		if _, found := after[root.Path]; found {
			oldOrder = append(oldOrder, root.Path)
		} else {
			fmt.Fprintf(out, "    Removed %s %q (digest %s)\n", label, root.Path, root.Digest)
		}
	}
	if !slices.Equal(oldOrder, newOrder) {
		fmt.Fprintf(out, "    Reordered %ss: %q -> %q\n", label, oldOrder, newOrder)
	}
}

// describeInputs 以路径和输入种类定位同一文件，区分文件增删、摘要变化及输入顺序变化。
// describeInputs matches entries by (Path, Kind) to report ordering changes, additions, digest changes, and removals.
func describeInputs(out *strings.Builder, prior, current []fileInput, label string) {
	if slices.Equal(prior, current) {
		return
	}
	sameOrder := len(prior) == len(current)
	for i := 0; sameOrder && i < len(current); i++ {
		sameOrder = prior[i].Path == current[i].Path && prior[i].Kind == current[i].Kind
	}
	if !sameOrder {
		fmt.Fprintln(out, "  "+label)
	}
	for _, input := range current {
		pos := slices.IndexFunc(prior, func(candidate fileInput) bool {
			return candidate.Path == input.Path && candidate.Kind == input.Kind
		})
		// 新增与变更展示时将 "staticlib" 简写为 "static"；删除分支沿用原始 Kind。
		// Shorten "staticlib" to "static" for additions and changes while preserving raw Kind on removals.
		kind := input.Kind
		if kind == "staticlib" {
			kind = "static"
		}
		if pos < 0 {
			fmt.Fprintf(out, "  Added %s input %s (%s)\n", kind, input.Path, input.Digest)
		} else if from := prior[pos].Digest; from != input.Digest {
			fmt.Fprintf(out, "  %s input digest changed for %s: %s -> %s\n", kind, input.Path, from, input.Digest)
		}
	}
	for _, input := range prior {
		if !slices.ContainsFunc(current, func(candidate fileInput) bool {
			return candidate.Path == input.Path && candidate.Kind == input.Kind
		}) {
			fmt.Fprintf(out, "  Removed %s input %s (%s)\n", input.Kind, input.Path, input.Digest)
		}
	}
}
