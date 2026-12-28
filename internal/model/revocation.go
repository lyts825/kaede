// revocation.go 解析注册表精确修订标识，并加载和检查本机独立的包修订撤销策略。
// revocation.go parses exact registry revision identifiers and loads and enforces local package revocation policies.

package model

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/Masterminds/semver/v3"
	"github.com/pelletier/go-toml/v2"
)

// RegistryRevision 只接受精确的 包名@版本#修订号 写法。修订号必须是规范的正整数，
// 不允许版本范围或隐式选择最新修订。
// RegistryRevision parses only exact name@version#revision specs; revision must be a canonical positive integer
// with no version ranges or implicit latest-revision selection.
func RegistryRevision(spec string) (name, version string, revision int, ok bool) {
	name, tail, at := strings.Cut(spec, "@")
	version, raw, hash := strings.Cut(tail, "#")
	if !at || !hash || !ValidName(name) {
		return "", "", 0, false
	}
	revision, err := strconv.Atoi(raw)
	// 回转字符串校验可同时拒绝前导零（如 "01"）和正号（如 "+1"）等非规范写法。
	// Round-tripping through Itoa rejects non-canonical forms such as leading zeros ("01") or plus signs ("+1").
	if err != nil || revision <= 0 || strconv.Itoa(revision) != raw {
		return "", "", 0, false
	}
	// StrictNewVersion 拒绝 "v" 前缀及不完整的版本号（如 "1.2"）。
	// StrictNewVersion rejects "v" prefixes and incomplete version strings (such as "1.2").
	if _, err := semver.StrictNewVersion(version); err != nil {
		return "", "", 0, false
	}
	return name, version, revision, true
}

// Revocations 保存本机独立指定的撤销原因。
// 注册表、工程清单和先前签名的锁文件都不能覆盖此策略。
// Revocations maps full registry revision IDs to locally configured revocation reasons.
// Registries, project manifests, and previously signed lockfiles cannot override this policy.
type Revocations map[string]string

// LoadRevocations 从 KAEDE_REVOCATIONS 指定的绝对路径读取有大小限制的撤销表。
// 未设置时不启用，已指定但无法完整读取或校验时必须报告错误。
// LoadRevocations loads the size-bounded revocation table from the absolute path in KAEDE_REVOCATIONS.
// It is disabled when unset, and fails if set to a file that cannot be fully read or validated.
func LoadRevocations() (Revocations, error) {
	path := os.Getenv("KAEDE_REVOCATIONS")
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires an absolute path")
	}
	// 撤销策略文件限制为 1 MiB 以内的普通文件，用 Lstat 拒绝符号链接及非常规文件。
	// Cap the policy file at 1 MiB and use Lstat to reject symlinks and non-regular files.
	const maxBytes = 1 << 20
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires a regular file up to 1 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("CONFIG_INVALID: cannot open KAEDE_REVOCATIONS: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	var policy struct {
		// Format 为撤销策略文件格式版本，必须显式设为 1。
		// Format is the revocation policy file format version and must be explicitly 1.
		Format int `toml:"format"`
		// Revoked 为被撤销修订及其原因的映射表，必须显式存在（不可为 nil）。
		// Revoked maps revoked revision identifiers to reasons and must be explicitly present (non-nil).
		Revoked Revocations `toml:"revoked"`
	}
	// 校验读取字节数与打开前 Lstat 一致，且严格解码要求显式声明 format = 1 和 [revoked] 表（非 nil）。
	// Verify that read length matches Lstat size and require strict TOML with explicit format = 1 and [revoked].
	if err != nil || int64(len(data)) != st.Size() || toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&policy) != nil || policy.Format != 1 || policy.Revoked == nil {
		return nil, fmt.Errorf("CONFIG_INVALID: KAEDE_REVOCATIONS requires format = 1 and [revoked]")
	}
	// 每条撤销键须为 "registry/name@version#revision"，原因须非空、无控制字符且不超过 512 字节。
	// Each entry key must be "registry/name@version#revision" with a non-empty, control-free reason of at most 512 bytes.
	for id, reason := range policy.Revoked {
		registry, spec, found := strings.Cut(id, "/")
		_, _, _, ok := RegistryRevision(spec)
		if !found || !ValidName(registry) || !ok || strings.TrimSpace(reason) == "" || len(reason) > 512 || strings.ContainsFunc(reason, unicode.IsControl) {
			return nil, fmt.Errorf("CONFIG_INVALID: invalid KAEDE_REVOCATIONS entry %q", id)
		}
	}
	return policy.Revoked, nil
}

// Check 按包含注册表名的完整修订标识检查撤销状态，命中时返回策略中记录的原因。
// Check tests whether the given full registry-qualified revision ID is revoked and returns the configured reason if so.
func (r Revocations) Check(id string) error {
	if reason, ok := r[id]; ok {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: %s was revoked by local policy (%s). Upgrade the dependency explicitly and rebuild the environment", id, reason)
	}
	return nil
}
