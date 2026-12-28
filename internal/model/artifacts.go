// artifacts.go 定义预编译产物元数据、变体选择与文件契约校验逻辑。
// Defines prebuilt artifact metadata, variant selection, and file contract validation.

package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
)

// PrebuiltArtifact 固定一个 SDK 变体的选用条件和内容。归档、展开目录与安装凭据分别校验，
// 下载地址仅用于取回文件，不参与这里的 JSON 表示。
//
// PrebuiltArtifact pins the selection conditions and verified contents of a single SDK
// variant. The archive, extracted tree, and install receipt are verified separately;
// download URLs are only used to fetch files and are excluded from JSON output.
type PrebuiltArtifact struct {
	// When 声明变体匹配条件（如 os、arch、host、target、feature 及原生配方专用的构建期键）。
	// When declares variant matching conditions (such as os, arch, host, target, feature, and build-time keys reserved for native recipes).
	When map[string]string `toml:"when,omitempty"`
	// URLs 为归档的候选下载地址列表，仅用于获取产物，不写入 JSON 输出。
	// URLs lists candidate download addresses for the archive; used only for fetching and omitted from JSON output.
	URLs []string `toml:"urls,omitempty" json:"-"`
	// SHA256 为下载归档原始字节的小写十六进制摘要（64 位）。
	// SHA256 is the lowercase 64-character hex digest of the raw downloaded archive bytes.
	SHA256 string `toml:"sha256"`
	// TreeSHA256 为归档展开后目录树的规范摘要（64 位十六进制）。
	// TreeSHA256 is the canonical 64-character hex digest of the extracted archive directory tree.
	TreeSHA256 string `toml:"tree-sha256"`
	// ReceiptSHA256 为随产物附带的安装凭据文件摘要（64 位十六进制）。
	// ReceiptSHA256 is the 64-character hex digest of the accompanying install receipt file.
	ReceiptSHA256 string `toml:"receipt-sha256"`
	// ReceiptProofSHA256 为可选的凭据证明摘要，为空时表示未附加证明。
	// ReceiptProofSHA256 is the optional digest of the receipt proof; empty means no proof is attached.
	ReceiptProofSHA256 string `toml:"receipt-proof-sha256,omitempty" json:",omitempty"`
	// ABIContract 声明该预编译产物承诺对外提供的 ABI 类型及运行库约定。
	// ABIContract declares the ABI type and runtime linkage promised by this prebuilt artifact.
	ABIContract PrebuiltABI `toml:"abi-contract"`
}

// PrebuiltABI 声明配方承诺的接口类型。跨 C++ 边界时还须指定运行库的链接方式。
//
// PrebuiltABI declares the interface kind promised by a recipe. When crossing a C++
// boundary, the runtime library linkage mode must also be specified.
type PrebuiltABI struct {
	// ABI 为接口类型：规范化后为 "c" 或 "c++"（输入时亦接受 "cxx"）。
	// ABI is the interface kind: normalized to "c" or "c++" ("cxx" is also accepted on input).
	ABI string `toml:"abi"`
	// CXXRuntime 为 C++ 运行库链接方式："static" 或 "shared"；ABI 为 "c" 时必须留空。
	// CXXRuntime specifies C++ runtime linkage: "static" or "shared"; must be empty when ABI is "c".
	CXXRuntime string `toml:"cxx-runtime,omitempty"`
}

// VariantID 仅用选择条件标识变体。空表和缺省表等价，更新同一规则下的归档不会改变规则标识。
//
// VariantID identifies a variant solely by its selection conditions. Empty and omitted
// maps are equivalent, so updating the archive under the same rule preserves its ID.
func (a PrebuiltArtifact) VariantID() string {
	// 将空映射归一化为 nil，使 map[string]string{} 与 nil 均序列化为 JSON null，
	// 从而得到相同的哈希；json.Marshal 对 map 会按键排序，且 string 键值不会产生编码错误。
	// Normalize empty maps to nil so map[string]string{} and nil both marshal as JSON null
	// and yield the same hash; json.Marshal sorts map keys and cannot fail for string entries.
	when := a.When
	if len(when) == 0 {
		when = nil
	}
	encoded, _ := json.Marshal(when)
	return fmt.Sprintf("%x", sha256.Sum256(encoded))
}

// ValidatePrebuiltArtifactDraft 供发布前检查草稿。允许暂缺将由打包阶段计算的摘要，
// 已给出的值仍要校验。
//
// ValidatePrebuiltArtifactDraft validates a prebuilt artifact draft before publishing.
// Digests to be computed during packaging may be omitted, while any provided values are still checked.
func ValidatePrebuiltArtifactDraft(a *PrebuiltArtifact) error {
	return validatePrebuiltArtifact(a, true)
}

// validatePrebuiltArtifact 校验选择条件和来源，规范化摘要与 ABI 拼写。
// C 接口不能附带 C++ 运行库要求，C++ 接口则必须明确选择静态或动态运行库。
//
// validatePrebuiltArtifact checks selection conditions and sources, normalizing digests
// and ABI spellings. C interfaces cannot require a C++ runtime, while C++ interfaces
// must explicitly choose static or shared runtime linkage.
func validatePrebuiltArtifact(a *PrebuiltArtifact, draft bool) error {
	// 第一阶段：校验通用平台条件以及仅用于筛选产物的构建期选择器。
	// Phase 1: Validate general platform conditions and artifact-only build-time selectors.
	if err := validateConditions(a.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if v := a.When["profile"]; v != "" && !ValidName(v) {
		return fmt.Errorf("invalid artifact profile %q", v)
	}
	for _, key := range []string{"linkage", "cxx-runtime"} {
		if v := a.When[key]; v != "" && v != "static" && v != "shared" {
			return fmt.Errorf("artifact %s must be static or shared", key)
		}
	}
	// 第二阶段：校验下载来源地址与各层摘要；草稿模式下允许暂缺待打包阶段填入的必需摘要，
	// receipt-proof-sha256 在任何模式下均为可选。
	// Phase 2: Validate download URLs and layered digests; draft mode allows omitting required
	// digests filled during packaging, while receipt-proof-sha256 is optional in all modes.
	if err := validateSourceURLs("urls", a.URLs); err != nil {
		return err
	}
	for _, pin := range []struct {
		name  string
		value *string
	}{
		{"sha256", &a.SHA256}, {"tree-sha256", &a.TreeSHA256}, {"receipt-sha256", &a.ReceiptSHA256},
	} {
		if err := validateSourcePin(pin.name, pin.value, draft); err != nil {
			return err
		}
	}
	if err := validateSourcePin("receipt-proof-sha256", &a.ReceiptProofSHA256, true); err != nil {
		return err
	}
	// 第三阶段：校验并规范化 ABI 契约，统一把 "cxx" 改写为 "c++"。
	// Phase 3: Validate and normalize the ABI contract, rewriting "cxx" to "c++".
	switch a.ABIContract.ABI {
	case "c":
		if a.ABIContract.CXXRuntime != "" {
			return fmt.Errorf("a C abi-contract cannot specify cxx-runtime")
		}
	case "cxx", "c++":
		a.ABIContract.ABI = "c++"
		if !slices.Contains([]string{"static", "shared"}, a.ABIContract.CXXRuntime) {
			return fmt.Errorf("a C++ abi-contract requires cxx-runtime = static or shared")
		}
	default:
		return fmt.Errorf("abi-contract.abi must be c or c++")
	}
	return nil
}

// validatePrebuiltArtifacts 按规则标识拒绝完全重复的变体。
// 只有原生配方可用构建期配置筛选产物，不同规则是否重叠还要在具体选择时判断。
//
// validatePrebuiltArtifacts rejects variants with identical rule IDs. Only native
// recipes may filter artifacts by build-time settings; whether distinct rules overlap
// is checked during concrete selection.
func validatePrebuiltArtifacts(m *Manifest) error {
	if len(m.Artifacts) == 0 {
		return fmt.Errorf("build.driver = prebuilt requires at least one artifact")
	}
	seen := make(map[string]int, len(m.Artifacts))
	for i := range m.Artifacts {
		artifact := &m.Artifacts[i]
		// 纯预编译驱动不执行源码构建，因此禁止按 profile、linkage 或 cxx-runtime 分派变体。
		// Pure prebuilt drivers perform no source build, so dispatching by profile, linkage, or cxx-runtime is forbidden.
		if m.Build.Driver == "prebuilt" && (artifact.When["profile"] != "" || artifact.When["linkage"] != "" || artifact.When["cxx-runtime"] != "") {
			return fmt.Errorf("artifacts[%d]: build-time selectors require a native recipe", i)
		}
		if err := validatePrebuiltArtifact(artifact, false); err != nil {
			return fmt.Errorf("artifacts[%d]: %w", i, err)
		}
		// 通过 VariantID 检测条件完全相同的重复变体，并保留首次出现的下标便于报错定位。
		// Detect duplicate variants with identical conditions via VariantID, retaining the first index for diagnostics.
		key := artifact.VariantID()
		if previous, exists := seen[key]; exists {
			return fmt.Errorf("artifacts[%d] duplicates the selection rule of artifacts[%d]", i, previous)
		}
		seen[key] = i
	}
	return nil
}

// SelectPrebuiltArtifact 按主机、目标、条件和特性选择唯一变体。匹配到第二项立即报歧义，
// 避免清单顺序影响结果。返回的指针指向原清单中的条目。
//
// SelectPrebuiltArtifact picks the unique variant matching host, target, conditions, and
// features. A second match fails immediately with ambiguity so manifest ordering never
// affects the result. The returned pointer references the entry inside the manifest.
func (m *Manifest) SelectPrebuiltArtifact(host, target string, conditions map[string]string, features []string) (*PrebuiltArtifact, error) {
	var selected *PrebuiltArtifact
	// 必须遍历全部候选变体而不提前返回，以确保不存在第二个同时匹配的规则。
	// Scan every candidate instead of returning early to guarantee no second rule matches simultaneously.
	for i := range m.Artifacts {
		candidate := &m.Artifacts[i]
		if !MatchesFeatureConditions(candidate.When, host, target, conditions, features) {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("PREBUILT_VARIANT_AMBIGUOUS: %s has multiple artifacts for host=%s target=%s features=%v", m.Port.Name, host, target, features)
		}
		selected = candidate
	}
	if selected == nil {
		return nil, fmt.Errorf("PREBUILT_VARIANT_MISSING: %s has no artifact for host=%s target=%s features=%v", m.Port.Name, host, target, features)
	}
	return selected, nil
}

// validatePrebuiltTarget 将库文件、导入库和运行时文件限制在适用的驱动与目标类型内，
// 同时检查路径合法性及跨平台文件名冲突。
//
// validatePrebuiltTarget restricts library, import library, and runtime file declarations
// to applicable drivers and target kinds while validating paths and cross-platform collisions.
func validatePrebuiltTarget(t Target, prebuilt bool) error {
	// 非 prebuilt 配方禁止填写预编译产物字段；PrebuiltRuntimeFiles 使用 != nil 检查，
	// 以便区分未设置（nil）与显式空列表（[]string{}）。
	// Non-prebuilt recipes must omit prebuilt file fields; PrebuiltRuntimeFiles is checked against nil
	// to distinguish unset (nil) from an explicit empty list ([]string{}).
	if !prebuilt {
		if t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "" || t.PrebuiltRuntimeFiles != nil {
			return fmt.Errorf("prebuilt file fields require build.driver = prebuilt")
		}
		return nil
	}
	if !LibraryTarget(t.Kind) {
		return fmt.Errorf("prebuilt driver requires a library target")
	}
	// header-only 目标不含库文件和导入库；staticlib 目标不含导入库。
	// Header-only targets carry no library or import library; staticlib targets carry no import library.
	if t.Kind == "header-only" && (t.PrebuiltLibrary != "" || t.PrebuiltImportLibrary != "") ||
		t.Kind == "staticlib" && t.PrebuiltImportLibrary != "" {
		return fmt.Errorf("prebuilt library and import library must match the target kind %q", t.Kind)
	}
	for _, file := range []string{t.PrebuiltLibrary, t.PrebuiltImportLibrary} {
		if file != "" {
			if err := validateSourcePath(file, false); err != nil {
				return err
			}
		}
	}
	// 使用 Unicode 简单折叠后的路径查重，避免在大小写不敏感文件系统上产生同名运行时文件冲突。
	// Deduplicate using Unicode simple case-folded paths to prevent runtime file collisions on case-insensitive filesystems.
	seen := make(map[string]bool, len(t.PrebuiltRuntimeFiles))
	for _, file := range t.PrebuiltRuntimeFiles {
		if err := validateSourcePath(file, false); err != nil {
			return err
		}
		key := foldSourcePath(file)
		if seen[key] {
			return fmt.Errorf("duplicate prebuilt runtime file %q", file)
		}
		seen[key] = true
	}
	return nil
}

// MatchesPrebuiltFiles 只核对配方显式声明的路径。运行时文件按集合比较，
// 省略列表表示由 SDK 决定，显式空列表则要求 SDK 不提供运行时文件。
//
// MatchesPrebuiltFiles verifies only paths explicitly declared by the recipe. Runtime
// files are compared as a set: nil defers to the SDK, while an explicit empty slice
// requires the SDK to provide no runtime files.
func (t Target) MatchesPrebuiltFiles(component PrebuiltComponent) bool {
	if t.PrebuiltLibrary != "" && t.PrebuiltLibrary != component.Library ||
		t.PrebuiltImportLibrary != "" && t.PrebuiltImportLibrary != component.ImportLibrary {
		return false
	}
	if t.PrebuiltRuntimeFiles == nil {
		return true
	}
	// 排序前克隆切片，避免原地排序修改目标声明或组件元数据中的原始顺序。
	// Clone slices before sorting so in-place sorting never mutates target declarations or component metadata.
	want, actual := slices.Clone(t.PrebuiltRuntimeFiles), slices.Clone(component.RuntimeFiles)
	slices.Sort(want)
	slices.Sort(actual)
	return slices.Equal(want, actual)
}
