// environment_selection.go 处理工作区环境选择、本机交互偏好记录、字段来源追踪及声明变更刷新。
// environment_selection.go handles workspace environment selection, local interactive preference persistence, field origin tracking, and declaration refresh.

package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// environmentSelection 保存生效的环境设置、环境名及各字段的来源。
// 声明摘要用于判断后续修复是否需要重新加载清单。
// environmentSelection stores the effective environment settings, name, field origins, and declaration digest used during repair to detect manifest changes.
type environmentSelection struct {
	Name     string            `json:"name"`               // 选中的环境名称（如 default、ci、portable） / Selected environment name (e.g. default, ci, portable).
	Source   string            `json:"source"`             // 名称来源：command、local 或 default / Where the name came from: command, local, or default.
	Settings model.Environment `json:"settings"`           // 合并清单声明、工作区默认与命令行覆盖后的有效设置 / Effective settings after merging manifest, workspace defaults, and CLI overrides.
	Origins  map[string]string `json:"origins"`            // 每个字段的生效来源标记（如 command、builtin、workspace.default-target） / Per-field origin label (e.g. command, builtin, workspace.default-target).
	Digest   string            `json:"declaration_sha256"` // 清单中该环境声明的摘要，用于修复时判定声明是否变更 / Manifest declaration digest used by repair to detect changes.
}

// projectEnv 定位工作区环境。空名称与 default 共用默认目录，
// 其他环境分别放在 .kaede/envs 下。
// projectEnv resolves the workspace environment directory; empty and "default" share the default path, while named environments live under .kaede/envs.
func projectEnv(root, name string) string {
	if name != "" && name != "default" {
		return filepath.Join(root, ".kaede", "envs", name)
	}
	return defaultEnv(root)
}

// selectedEnv 根据已经完成的环境选择定位目录。没有选择记录时沿用默认环境位置。
// selectedEnv returns the directory for the active selection, or the default environment path when none was recorded.
func (o options) selectedEnv(root string) string {
	if o.selection != nil {
		return projectEnv(root, o.selection.Name)
	}
	return defaultEnv(root)
}

// preferencePath 返回工作区内保存本机交互偏好的文件路径，项目清单本身无需改动。
// preferencePath returns the path storing the local interactive default environment preference without modifying the manifest.
func preferencePath(root string) string { return filepath.Join(root, ".kaede", "selected-env") }

// useEnvironment 先通过正式环境选择流程核实名称和配置，再写入交互偏好。
// 此操作不创建或重建环境。
// useEnvironment validates the environment name and settings via selectEnvironment and writes the local preference without creating or rebuilding any environment.
func useEnvironment(o options, out io.Writer) error {
	if len(o.positional) != 1 || !model.ValidEnvironmentName(o.positional[0]) {
		return usageError("Usage: kaede env use <NAME>")
	}
	root, err := projectRoot(o.values["project"])
	if err != nil {
		return err
	}
	o.values["env-name"] = o.positional[0]
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	if err := platform.WriteFile(preferencePath(root), []byte(o.selection.Name+"\n"), 0644); err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, o.selection)
	}
	_, err = fmt.Fprintf(out, "Local interactive default environment %s  %s / %s\n", o.selection.Name, o.selection.Settings.Target, o.selection.Settings.Profile)
	return err
}

// selectEnvironment 将环境声明、工作区默认值与本次选项合并，
// 记录字段来源并将有效选择传给后续命令。
// selectEnvironment merges manifest declarations, workspace defaults, and CLI flags, recording field origins and storing the effective selection on o.
func (o *options) selectEnvironment(root string) error {
	n := o.values["env-name"]
	if root == "" {
		if n != "" {
			return usageError("--env-name requires a workspace with kaede.toml")
		}
		return nil
	}
	m, err := model.LoadManifest(root)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	explicit := n != ""
	source := "command"
	if !explicit {
		n, source = "default", "default"
		// 只有交互式、非 CI 且非冻结的调用才读取本机偏好，
		// 避免自动化构建依赖某个终端用户的上次选择。
		// Read the local preference only for interactive, non-CI, non-frozen runs so automated builds stay deterministic.
		if os.Getenv("CI") == "" && o.values["frozen"] == "" && isTerminalWriter(os.Stdin) {
			data, err := os.ReadFile(preferencePath(root))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err == nil {
				n, source = strings.TrimSpace(string(data)), "local"
				if !model.ValidEnvironmentName(n) {
					return fmt.Errorf("ENV_MISMATCH: invalid local environment preference. Run kaede env use default")
				}
			}
		}
	}
	e, origins, err := m.Environment(n)
	if err != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %w", err)
	}
	if e.Target == "" && m.Workspace.DefaultTarget != "" {
		e.Target = m.Workspace.DefaultTarget
		origins["target"] = "workspace.default-target"
	}
	// 布局默认值取决于清单格式。新版使用隔离目录，旧版仍沿用平铺布局。
	// Default layout depends on manifest format: format 2 uses isolated directories while legacy manifests stay flat.
	layout := "flat"
	if m.Format == 2 {
		layout = "isolated"
	}
	for _, field := range []struct {
		k        string
		at       *string
		fallback string
	}{
		{"target", &e.Target, model.HostTarget()}, {"profile", &e.Profile, "debug"},
		{"layout", &e.Layout, layout}, {"isolation", &e.Isolation, "strict"}, {"prebuilt", &e.Prebuilt, "auto"},
	} {
		value := o.values[field.k]
		switch {
		case value != "":
			// 显式点名环境后，目标和配置必须与已有声明一致。
			// 由交互偏好选中的环境则允许本次命令覆盖这些值。
			// Explicitly named environments enforce declared target and profile; locally preferred environments allow per-command overrides.
			if explicit && (field.k == "target" || field.k == "profile") && *field.at != "" && value != *field.at {
				return usageError("--%s %s conflicts with environment %s, which declares %s", field.k, value, n, *field.at)
			}
			*field.at = value
			origins[field.k] = "command"
		case *field.at != "":
			o.values[field.k] = *field.at
		default:
			*field.at = field.fallback
			origins[field.k] = "builtin"
			if field.k == "layout" && m.Format == 2 {
				o.values[field.k] = layout
			}
		}
	}
	// 特性列表由本次选择整体替换，条件则逐键覆盖。保留 nil 和显式空列表之间的差别。
	// Features are replaced as a whole while conditions merge per key, preserving the distinction between nil and an explicit empty list.
	if o.features != nil || o.values["all-features"] != "" {
		e.Features = slices.Clone(o.features)
		origins["features"] = "command"
	} else {
		o.features = slices.Clone(e.Features)
	}
	if o.values["no-default-features"] != "" {
		v := true
		e.NoDefaultFeatures = &v
		origins["no-default-features"] = "command"
	} else if e.NoDefaultFeatures != nil && *e.NoDefaultFeatures {
		o.values["no-default-features"] = "true"
	}
	for k, v := range o.conditions {
		if e.Conditions == nil {
			e.Conditions = map[string]string{}
		}
		e.Conditions[k] = v
		origins["conditions."+k] = "command"
	}
	o.conditions = e.Conditions
	// 记录清单对该环境及配置的声明摘要，供修复时区分声明变化和仅锁文件变化。
	// Record the declaration digest so repair can distinguish declaration edits from lockfile-only updates.
	digest, err := m.EnvironmentDigest(n, e.Profile)
	if err != nil {
		return err
	}
	o.selection = &environmentSelection{Name: n, Source: source, Settings: e, Origins: origins, Digest: digest}
	return nil
}

// record 仅在项目环境中保存选择记录。独立环境没有可回溯的工作区环境声明。
// record persists selection metadata on project environments only; standalone environments have no workspace declaration.
func (s *environmentSelection) record(m *envshim.Metadata) {
	if s == nil || m.Kind != "project" {
		return
	}
	m.Environment = s.Name
	m.EnvironmentSHA256 = s.Digest
	m.Origins = s.Origins
}

// refreshDeclaration 修复时比较环境声明摘要。仅锁变化时保留创建环境时的显式覆盖，
// 声明变化时重新选取配置并同步自动生成的提示符。
// refreshDeclaration compares the environment declaration digest during repair, keeping creation-time overrides on lockfile-only changes and re-resolving settings plus auto-prompt otherwise.
func refreshDeclaration(root string, m *envshim.Metadata) error {
	if m.Environment == "" {
		return nil
	}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return fmt.Errorf("MANIFEST_INVALID: %w", err)
	}
	digest, err := manifest.EnvironmentDigest(m.Environment, m.Profile)
	if err != nil {
		return fmt.Errorf("ENV_NOT_FOUND: %w", err)
	}
	// 仅锁文件变动时声明摘要不变，保留环境创建时携带的命令行覆盖项。
	// Unchanged digest means only the lockfile changed; preserve command-line overrides from environment creation.
	if digest == m.EnvironmentSHA256 {
		return nil
	}
	// 清单声明已变更，重新按环境名计算设置并刷新自动提示符。
	// The declaration changed; re-evaluate settings for the environment name and refresh the auto-generated prompt.
	o := options{values: map[string]string{"env-name": m.Environment}}
	if err := o.selectEnvironment(root); err != nil {
		return err
	}
	s := o.selection
	m.Target, m.Profile = s.Settings.Target, s.Settings.Profile
	m.Prebuilt, m.Layout, m.Isolation = s.Settings.Prebuilt, s.Settings.Layout, s.Settings.Isolation
	m.Features, m.FeaturesSelected = cloneFeatures(o.features), o.features != nil
	m.AllFeatures, m.NoDefaultFeatures = false, o.values["no-default-features"] != ""
	m.Conditions = o.conditions
	if m.AutoPrompt {
		m.Prompt = cmp.Or(m.Member, filepath.Base(root)) + "/" + m.Profile
	}
	s.record(m)
	return nil
}
