// environment.go 定义工作区环境策略模型、继承展开、校验及摘要计算逻辑。
// Defines workspace environment policy models, inheritance expansion, validation, and digest calculation.

package model

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Environment 表示工作区内的环境策略。只有矩阵选择参与求解，
// 构建配置、目录布局和本机偏好可单独变化，无需重写锁文件。
//
// Environment represents a workspace environment policy. Only matrix selections affect
// dependency solving; profiles, layouts, and local preferences may vary independently
// without rewriting the lockfile.
type Environment struct {
	// Extends 指定待继承的父环境名称；在 Environment 方法展开后不再写入 JSON 摘要。
	// Extends names the parent environment to inherit from; omitted from JSON digests after expansion.
	Extends string `toml:"extends,omitempty" json:"-"`
	// Target 为目标平台三元组。
	// Target is the target platform triple.
	Target string `toml:"target,omitempty" json:"target,omitempty"`
	// Profile 为引用的构建配置名（如 debug、release 或自定义配置）。
	// Profile names the referenced build profile (such as debug, release, or a custom profile).
	Profile string `toml:"profile,omitempty" json:"profile,omitempty"`
	// Prebuilt 控制预编译产物策略："auto"、"only" 或 "never"。
	// Prebuilt controls the prebuilt artifact policy: "auto", "only", or "never".
	Prebuilt string `toml:"prebuilt,omitempty" json:"prebuilt,omitempty"`
	// Layout 控制产物输出布局："isolated" 或 "flat"。
	// Layout controls the output layout: "isolated" or "flat".
	Layout string `toml:"layout,omitempty" json:"layout,omitempty"`
	// Isolation 控制环境隔离级别："strict" 或 "inherit"。
	// Isolation controls the environment isolation level: "strict" or "inherit".
	Isolation string `toml:"isolation,omitempty" json:"isolation,omitempty"`
	// Features 为本环境启用的特性列表；不加 omitempty 以保留显式空切片与未设置的差异。
	// Features lists enabled features for this environment; omits omitempty to distinguish explicit empty from unset.
	Features []string `toml:"features" json:"features"`
	// NoDefaultFeatures 用指针区分未设置与显式 true/false。
	// NoDefaultFeatures uses a pointer to distinguish unset from explicit true or false.
	NoDefaultFeatures *bool `toml:"no-default-features,omitempty" json:"no_default_features,omitempty"`
	// Conditions 为附加的自定义矩阵条件，继承时按单个键合并覆盖。
	// Conditions holds additional custom matrix conditions, merged per key during inheritance.
	Conditions map[string]string `toml:"conditions,omitempty" json:"conditions,omitempty"`
}

// ValidEnvironmentName 限制名称长度并排除点号。保留的 default 只能使用小写，
// 避免跨文件系统出现别名。
//
// ValidEnvironmentName bounds name length and forbids dots. The reserved "default" name
// must be lowercase to avoid cross-filesystem aliasing.
func ValidEnvironmentName(name string) bool {
	return ValidName(name) && !strings.Contains(name, ".") && len(name) <= 64 &&
		(name == "default" || !strings.EqualFold(name, "default"))
}

// validateEnvironments 先检查名称是否仅大小写不同，再验证每个环境继承后的实际取值。
//
// validateEnvironments checks for case-only name collisions before validating the
// resolved effective values of every declared environment.
func (m *Manifest) validateEnvironments() error {
	seen := map[string]bool{}
	for _, name := range sortedKeys(m.Environments) {
		lower := strings.ToLower(name)
		if !ValidEnvironmentName(name) || seen[lower] {
			return fmt.Errorf("environments: invalid or duplicate name %q", name)
		}
		seen[lower] = true
		e, _, err := m.Environment(name)
		if err != nil {
			return err
		}
		if err := e.validate(m.Profiles); err != nil {
			return fmt.Errorf("environments.%s: %w", name, err)
		}
	}
	return nil
}

// validate 检查目标、配置引用和环境策略，拒绝同时禁用默认特性又显式选中 default。
//
// validate checks target triple, profile reference, and policy fields, rejecting the
// contradictory combination of no-default-features with an explicit "default" feature.
func (e Environment) validate(profiles map[string]Profile) error {
	if e.Target != "" && !SupportedTarget(e.Target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", e.Target)
	}
	if e.Profile != "" {
		if _, err := EffectiveProfile(e.Profile, profiles); err != nil {
			return err
		}
	}
	if !slices.Contains([]string{"", "auto", "only", "never"}, e.Prebuilt) {
		return fmt.Errorf("invalid prebuilt %q", e.Prebuilt)
	}
	if !slices.Contains([]string{"", "strict", "inherit"}, e.Isolation) {
		return fmt.Errorf("invalid isolation %q", e.Isolation)
	}
	if !slices.Contains([]string{"", "isolated", "flat"}, e.Layout) {
		return fmt.Errorf("invalid layout %q", e.Layout)
	}
	if err := validateNames(e.Features); err != nil {
		return fmt.Errorf("features: %w", err)
	}
	if e.NoDefaultFeatures != nil && *e.NoDefaultFeatures && slices.Contains(e.Features, "default") {
		return fmt.Errorf("features includes default with no-default-features")
	}
	return ValidateMatrixConditions(e.Conditions)
}

// Environment 返回可独立修改的环境值和逐字段的声明来源。先沿 extends 检查循环与缺失父项，
// 再由祖先到子项覆盖，确保子环境的显式设置优先。
//
// Environment returns a mutable resolved environment and per-field provenance map. It
// first walks extends to detect cycles and missing parents, then replays ancestors down
// to the child so explicit child settings take precedence.
func (m *Manifest) Environment(name string) (Environment, map[string]string, error) {
	var result Environment
	sources := map[string]string{}
	// 第一阶段：沿 extends 链自下而上追溯祖先，检查循环引用与缺失父环境。
	// Phase 1: Walk the extends chain upward to detect inheritance cycles and missing parent environments.
	var chain []string
	seen := map[string]bool{}
	for cur := name; cur != ""; {
		if seen[cur] {
			return result, nil, fmt.Errorf("environments.%s: inheritance cycle %s -> %s", name, strings.Join(chain, " -> "), cur)
		}
		seen[cur] = true
		e, ok := m.Environments[cur]
		if !ok {
			// 入口请求未声明的 default 时可使用空配置，继承链上缺失的父项仍需报错。
			// Allow an undeclared entry-level "default" as an empty config; missing parents along extends still fail.
			if name == "default" && cur == name {
				break
			}
			return result, nil, fmt.Errorf("environments.%s: unknown environment %q", name, cur)
		}
		chain = append(chain, cur)
		cur = e.Extends
	}
	// 第二阶段：从最顶层祖先逆序回放至子环境，记录每个生效字段的最终声明来源。
	// Phase 2: Replay from root ancestor down to the child, recording the winning source of each field.
	for _, n := range slices.Backward(chain) {
		e := m.Environments[n]
		set := func(field string, dst *string, v string) {
			if v != "" {
				*dst = v
				sources[field] = "environments." + n
			}
		}
		set("target", &result.Target, e.Target)
		set("profile", &result.Profile, e.Profile)
		set("layout", &result.Layout, e.Layout)
		set("isolation", &result.Isolation, e.Isolation)
		set("prebuilt", &result.Prebuilt, e.Prebuilt)
		// 特性列表整体替换，显式空列表会清除继承值；克隆切片以与原清单解耦。
		// 条件表则逐键覆盖并保留其他键的来源。
		// Features replace as a whole (an explicit empty slice clears inherited values) and are cloned to decouple from the manifest;
		// conditions override per key while preserving provenance for unaffected keys.
		if e.Features != nil {
			result.Features = slices.Clone(e.Features)
			sources["features"] = "environments." + n
		}
		if e.NoDefaultFeatures != nil {
			v := *e.NoDefaultFeatures
			result.NoDefaultFeatures = &v
			sources["no-default-features"] = "environments." + n
		}
		for k, v := range e.Conditions {
			if result.Conditions == nil {
				result.Conditions = map[string]string{}
			}
			result.Conditions[k] = v
			sources["conditions."+k] = "environments." + n
		}
	}
	return result, sources, nil
}

// EnvironmentDigest 把环境、工作区默认目标和所选配置一同纳入摘要。这样即使依赖锁保持有效，
// 本地环境也能识别影响构建的变化。摘要中不写入工作区的绝对路径。
//
// EnvironmentDigest hashes the resolved environment, workspace default target, and
// selected profile so local environments detect build-relevant changes even when the
// dependency lock remains valid. Workspace absolute paths are excluded from the digest.
func (m *Manifest) EnvironmentDigest(name, profile string) (string, error) {
	e, _, err := m.Environment(name)
	if err != nil {
		return "", err
	}
	// 摘要绑定展开后的环境、工作区默认目标以及所选原始 profile 声明。
	// Bind the expanded environment, workspace default target, and raw selected profile declaration.
	data, err := json.Marshal([]any{e, m.Workspace.DefaultTarget, m.Profiles[profile]})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}
