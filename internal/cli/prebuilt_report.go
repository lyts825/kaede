// prebuilt_report.go 在本地 `.kaede/compatibility` 目录中记录与读取预编译不兼容诊断，
// 供 `explain` 和 `info` 命令展示拒绝原因及源码回退决定。
//
// prebuilt_report.go records and reads prebuilt incompatibility diagnostics under `.kaede/compatibility`
// so `explain` and `info` can surface rejection reasons and source-fallback decisions.

package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// compatibilityRecord 为 explain 保留预编译不兼容的具体原因、所属目标与配置、处理决定及可执行建议。
// compatibilityRecord persists a prebuilt mismatch reason, target/profile context, policy decision,
// and actionable hint for later display by explain and info.
type compatibilityRecord struct {
	Target   string                  `json:"target"`   // 发生冲突时的目标平台三元组。 / Target triple where the mismatch occurred.
	Profile  string                  `json:"profile"`  // 发生冲突时的构建配置名称。 / Build profile name where the mismatch occurred.
	Decision string                  `json:"decision"` // 策略决定（如拒绝或回退源码构建）。 / Policy decision (e.g., rejected or fell back to source).
	Mismatch *model.PrebuiltMismatch `json:"mismatch"` // 结构化的预编译不兼容原因详情。 / Structured details of the prebuilt incompatibility.
	Hint     string                  `json:"hint"`     // 提取自原始错误的可执行修复建议。 / Actionable remediation hint extracted from the original error.
}

// recordCompatibility 按目标、配置和组件身份记录最近一次不兼容决定。
// 诊断记录写入失败不改变原构建的成败。
// recordCompatibility persists the latest incompatibility decision keyed by target, profile, and component identity.
// Failures while writing the diagnostic file never alter the original build outcome.
func recordCompatibility(root, target, profile, decision string, err error) {
	var mismatch *model.PrebuiltMismatch
	if !errors.As(err, &mismatch) {
		return
	}
	record := compatibilityRecord{Target: target, Profile: profile, Decision: decision, Mismatch: mismatch,
		Hint: ExtractHint(err, "PREBUILT_INCOMPATIBLE")}
	body, err := json.Marshal(record)
	if err != nil {
		return
	}
	// 用空字节分隔各身份字段再散列为文件名，
	// 避免不同字段拼接后产生相同键或把组件路径带入文件名。
	// Join identity fields with NUL separators before hashing so concatenation cannot collide
	// and component paths never appear directly in filenames.
	key := sha256.Sum256([]byte(strings.Join([]string{target, profile, mismatch.Component}, "\x00")))
	output := filepath.Join(root, ".kaede", "compatibility", fmt.Sprintf("%x.json", key))
	_ = platform.WriteFile(output, append(body, '\n'), 0o600)
}

// readCompatibility 在本地诊断记录中按组件、包名及可选目标和配置过滤。
// 忽略超限、损坏或不可读的记录，以免影响主诊断。
// readCompatibility loads and filters local compatibility records by component/package name and optional target/profile.
// Oversized, corrupt, or unreadable files are skipped so they never break the primary diagnostic output.
func readCompatibility(root, name, target, profile string) []compatibilityRecord {
	var records []compatibilityRecord
	name = strings.TrimPrefix(name, "host:")
	dir := filepath.Join(root, ".kaede", "compatibility")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		// 过滤并忽略非普通文件、超过 64 KiB 或结构不完整的记录，避免旧诊断干扰本次 explain。
		// Skip non-regular files, files larger than 64 KiB, or incomplete JSON records so stale artifacts cannot interfere.
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		record := compatibilityRecord{}
		if err != nil || json.Unmarshal(body, &record) != nil || record.Mismatch == nil ||
			target != "" && target != record.Target || profile != "" && profile != record.Profile {
			continue
		}
		// 同时支持按完整组件 ID、去除版本后的包标识、短包名或前缀/后缀片段匹配。
		// Match against the full component ID, unversioned package identity, short registry name, or path prefix/suffix.
		component := strings.TrimPrefix(record.Mismatch.Component, "host:")
		identity, _, _ := strings.Cut(component, "@")
		_, short, registered := strings.Cut(identity, "/")
		if component == name || identity == name || registered && short == name ||
			strings.HasPrefix(component, name+"/") || strings.HasSuffix(component, "/"+name) {
			records = append(records, record)
		}
	}
	return records
}

// printCompatibility 在动作缓存解释后补充兼容性原因及当时采取的处理方式，
// 便于区分拒绝和源码回退。
// printCompatibility prints recorded incompatibility reasons and policy decisions after cache explanations
// so users can distinguish hard rejections from source fallbacks.
func printCompatibility(out io.Writer, records []compatibilityRecord) error {
	for _, record := range records {
		r := record.Mismatch
		if _, err := fmt.Fprintf(out, "%s [%s %s / %s]\n  %s\n", r.Error(), record.Target, record.Profile, record.Decision, record.Hint); err != nil {
			return err
		}
	}
	return nil
}
