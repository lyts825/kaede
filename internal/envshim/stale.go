// stale.go 检查环境的过期状态与组件来源撤销策略。
// stale.go checks environment staleness and component origin revocation policies.

package envshim

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
)

// WorkspaceDigest 对实际使用的工作区、成员声明和工具链固定信息取摘要，
// 即使锁文件未更新也能识别清单变化。
// 只纳入选定配置，环境继承另行跟踪，避免无关配置的编辑令所有环境过期。
//
// WorkspaceDigest digests the effective workspace, member manifests, and toolchain pins so manifest
// edits are detected even if the lockfile was not regenerated. Only the selected profile is included
// (environments are tracked separately) so unrelated edits do not stale every environment.
func WorkspaceDigest(root, profile string) (string, error) {
	m, err := model.LoadManifest(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return "", err
	}
	if len(pins.Entries) != 0 {
		data, err := pins.Encode()
		if err != nil {
			return "", err
		}
		// 按“文件名:长度:内容”拼装摘要输入，防止字段边界歧义。
		// Frame digest input as "filename:length:content" to avoid field-boundary ambiguity.
		fmt.Fprintf(h, "%s:%d:", model.ToolchainFile, len(data))
		h.Write(data)
	}
	for _, dir := range append([]string{"."}, m.Workspace.Members...) {
		item := m
		if dir != "." {
			item, err = model.LoadManifest(filepath.Join(root, filepath.FromSlash(dir)))
			if err != nil {
				return "", err
			}
		}
		// 清空 Environments 且仅保留当前 profile，确保修改其他命名环境或无关构建配置不会触发失效。
		// Clear Environments and keep only the active profile so edits to other named environments or profiles do not invalidate this environment.
		item.Environments = nil
		item.Profiles = map[string]model.Profile{profile: item.Profiles[profile]}
		data, err := toml.Marshal(item)
		if err != nil {
			return "", err
		}
		// 同时写入目录和序列化内容的字节数，避免不同成员边界产生相同的拼接结果。
		// Length-prefix both the directory path and serialized manifest bytes to prevent collisions across member boundaries.
		fmt.Fprintf(h, "%d:%s%d:", len(dir), dir, len(data))
		h.Write(data)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// lockMatches 比较锁文件与环境记录的摘要。只有原来就没有记录摘要时，锁文件缺失才算一致。
// lockMatches compares the lockfile SHA-256 against the recorded digest; a missing lockfile matches only when no digest was originally recorded.
func lockMatches(file, expected string) bool {
	f, err := os.Open(file)
	if err != nil {
		return expected == "" && errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return fmt.Sprintf("%x", h.Sum(nil)) == expected
}

// StaleReasons 列出命名环境、工作区或锁文件的变化。项目已移走时允许保留只读快照，
// 项目仍存在时则检查现有声明是否与环境匹配。
//
// StaleReasons reports changes to the named environment, workspace manifests, or lockfile.
// If the project has been moved away, the environment is kept as a read-only snapshot; otherwise live declarations are checked.
func StaleReasons(root string, m Metadata) []string {
	var result []string
	// 独立或临时环境比对根目录的 kaede-env.lock；项目环境改比对工程目录的清单与 kaede.lock。
	// Standalone and ephemeral environments compare against kaede-env.lock in the environment root; project environments check the project manifest and kaede.lock.
	lock := filepath.Join(root, "kaede-env.lock")
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		// 原项目清单已被移走时将环境视为只读快照，不报告过期。
		// Treat the environment as a read-only snapshot when the original project manifest no longer exists.
		if _, err := os.Stat(filepath.Join(project, "kaede.toml")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		lock = filepath.Join(project, "kaede.lock")
		if m.Environment != "" {
			declaration, err := model.LoadManifest(project)
			if err != nil {
				return []string{"manifest-invalid"}
			}
			value, err := declaration.EnvironmentDigest(m.Environment, m.Profile)
			if err != nil || value != m.EnvironmentSHA256 {
				result = append(result, "environment-changed")
			}
		}
		if m.WorkspaceSHA256 != "" {
			value, err := WorkspaceDigest(project, m.Profile)
			if err != nil || value != m.WorkspaceSHA256 {
				result = append(result, "workspace-changed")
			}
		}
	}
	if !lockMatches(lock, m.LockSHA256) {
		result = append(result, "lock-changed")
	}
	return result
}

// RequireCurrent 在启动工具前检查组件来源撤销策略和环境过期状态。旧环境即使没有代次，
// 也必须先经过撤销检查。
//
// RequireCurrent enforces component origin revocation policy and environment staleness checks before running a tool.
// Even legacy environments without a generation must pass the revocation check first.
func RequireCurrent(root string, m Metadata) error {
	policy, err := model.LoadRevocations()
	if err != nil {
		return err
	}
	if len(policy) != 0 {
		index, err := LoadInstallation(root, m)
		if err != nil {
			return err
		}
		for _, component := range index.Components {
			// 存在撤销策略时，缺少来源标识的旧组件无法证伪，按 ENV_STALE 拒绝运行。
			// When a revocation policy is active, legacy components lacking an origin ID cannot be cleared and fail as ENV_STALE.
			if component.Origin == "" {
				return fmt.Errorf("ENV_STALE: cannot verify the source of components in the old environment. Run kaede env repair --verify")
			}
			if err := policy.Check(component.Origin); err != nil {
				return err
			}
		}
	}
	// 无代次的旧环境在通过撤销检查后跳过后续过期校验。
	// Legacy environments without a generation skip staleness checks after passing revocation checks.
	if m.Generation == "" {
		return nil
	}
	if reasons := StaleReasons(root, m); len(reasons) != 0 {
		return fmt.Errorf("ENV_STALE: %s (%s). Run kaede env repair --verify", root, strings.Join(reasons, ", "))
	}
	return nil
}
