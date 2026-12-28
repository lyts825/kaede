// access.go 实现 WASI 运行时的权限交集核验、策略约束、环境与目录挂载配置以及批处理输入抽样。
// access.go implements WASI runtime permission intersection checks, policy enforcement, environment/directory mount configuration, and batch input sampling.

package wasirun

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/experimental/sysfs"
)

// Grants 表示用户显式授予的资源。环境变量只给名称，目录使用应用内名称和宿主路径的映射。
// Grants represents the resources explicitly granted by the user. Environment variables specify names only, while directories map in-app slot names to host paths.
type Grants struct {
	Env    []string // 允许透传的环境变量名（不得包含 "="）。Allowed environment variable names to pass through (must not contain "=").
	Read   []string // 只读目录挂载，格式为 "槽位名=宿主目录路径"。Read-only directory mounts in "slot=hostDir" format.
	Write  []string // 可写目录挂载（不含改名/删除/时间戳管理），格式同上。Writable directory mounts (excluding rename/delete/utimens), in the same format.
	Manage []string // 可管理目录挂载（蕴含 write），格式同上。Managed directory mounts (implies write), in the same format.
}

// Policy 在命令行授权之外限定可用能力和线程数。
// MaxThreads 为 nil 表示策略未额外限制线程数。
// Policy constrains allowed capabilities and thread count beyond CLI grants.
// A nil MaxThreads means the policy imposes no extra thread limit.
type Policy struct {
	Format     int          `json:"format"`                // 策略格式版本，当前仅接受 1。Policy format version; currently only 1 is accepted.
	Allow      Capabilities `json:"allow"`                 // 允许向应用授予的能力集合上限。Upper bound of capabilities allowed to be granted to the application.
	MaxThreads *int         `json:"max_threads,omitempty"` // 可选的线程总数上限（1..MaxThreads）。Optional maximum total thread count (1..MaxThreads).
}

// mount 记录目录在应用内的名称和宿主路径。manage 同时包含写入权限，
// 普通 write 不授予目录管理能力。
// mount records the in-app slot name and host path of a directory. manage implies write permission,
// whereas plain write does not grant directory management capabilities.
type mount struct {
	name, dir     string // 应用内挂载点名（挂载为 /<name>）与宿主目录路径。In-app mount point name (mounted at /<name>) and host directory path.
	write, manage bool   // write 涵盖普通写与管理；manage 仅在显式授予 manage 时为 true。write covers both plain write and manage; manage is true only when explicitly granted.
}

// access 先保存本次授权通过的名称和路径，配置模块时再打开目录。
// roots 与 dirs 按挂载顺序对应。
// access holds the approved names and paths for this run, opening directories later when configuring the module.
// roots corresponds to dirs in mount order.
type access struct {
	env        []string   // 通过交集且宿主中确实存在的环境变量名。Environment variable names passing the intersection and present on the host.
	dirs       []mount    // 已通过授权核验的目录挂载配置。Directory mount configurations approved by authorization.
	roots      []*os.Root // 与 dirs 一一对应的已打开目录根句柄。Opened directory root handles corresponding 1-to-1 with dirs.
	maxThreads int        // 策略指定的线程上限；0 表示策略未作额外限制。Thread cap specified by policy; 0 means no extra policy limit.
}

// close 释放成功打开的目录根句柄，即使后续某个挂载失败也能清理先前的资源。
// close releases all successfully opened directory root handles so prior resources are cleaned up even if a later mount fails.
func (a *access) close() {
	for _, root := range a.roots {
		_ = root.Close()
	}
}

// authorize 取应用声明、用户授权和可选策略的交集。裸模块没有资源声明，
// 不能凭命令行参数直接取得宿主资源。
// authorize computes the intersection of application declarations, user grants, and optional policy. Bare modules declare no resources
// and cannot acquire host resources via CLI flags alone.
func authorize(m *Manifest, g Grants, policyFile string) (access, error) {
	var a access
	var p Permissions
	if m != nil {
		p = m.Permissions
	}
	var policy Policy
	if policyFile != "" {
		if err := decode(policyFile, &policy); err != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: policy: %w", err)
		}
		if policy.MaxThreads != nil {
			a.maxThreads = *policy.MaxThreads
			if a.maxThreads < 1 || a.maxThreads > MaxThreads {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: max_threads must be between 1 and %d", MaxThreads)
			}
		}
		if policy.Format != 1 || (Permissions{Required: policy.Allow}).Validate() != nil {
			return a, fmt.Errorf("WASI_PERMISSION_DENIED: invalid policy %s", policyFile)
		}
	}
	// seen 用来拒绝重复参数，granted 只记录通过策略且资源可用的授权。
	// 二者按权限类别和名称共同索引。
	// seen rejects duplicate flags, while granted records only grants allowed by policy and available on the host.
	// Both are indexed by permission category and slot name.
	seen, granted := map[string]bool{}, map[string]bool{}
	// 逐类求“清单声明 ∩ 用户授权 ∩ 可选策略”；无清单时 p 为零值，任何授权都会被拒绝。
	// Compute "manifest declaration ∩ user grant ∩ optional policy" per category; without a manifest p is zero so every grant is denied.
	for _, rule := range []struct {
		kind                             string
		required, optional, grant, allow []string
	}{
		{"env", p.Required.Env, p.Optional.Env, g.Env, policy.Allow.Env},
		{"read", p.Required.Read, p.Optional.Read, g.Read, policy.Allow.Read},
		{"write", p.Required.Write, p.Optional.Write, g.Write, policy.Allow.Write},
		{"manage", p.Required.Manage, p.Optional.Manage, g.Manage, policy.Allow.Manage},
	} {
		for _, item := range rule.grant {
			slot, dir, assigned := strings.Cut(item, "=")
			if rule.kind == "env" && assigned || rule.kind != "env" && (!assigned || dir == "") {
				return a, fmt.Errorf("USAGE: invalid %s permission %q", rule.kind, item)
			}
			key := rule.kind + ":" + slot
			if seen[key] {
				return a, fmt.Errorf("USAGE: duplicate permission %s", key)
			}
			seen[key] = true
			if !slices.Contains(rule.required, slot) && !slices.Contains(rule.optional, slot) {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: application did not request %s", key)
			}
			// 策略排除的项目和宿主未设置的变量都视为未授予。等本类授权处理完再统一检查必需项。
			// Items excluded by policy and unset host environment variables are treated as ungranted. Required items are verified after processing the category.
			if policyFile != "" && !slices.Contains(rule.allow, slot) {
				continue
			}
			if rule.kind == "env" {
				if _, exists := os.LookupEnv(slot); !exists {
					continue
				}
				a.env = append(a.env, slot)
			} else {
				a.dirs = append(a.dirs, mount{
					name: slot, dir: dir,
					write: rule.kind == "write" || rule.kind == "manage", manage: rule.kind == "manage",
				})
			}
			granted[key] = true
		}
		// 统一核验本类必需能力是否最终均已授予，防止被策略裁剪或缺失的必需项漏检。
		// Verify that every required capability in this category was ultimately granted, catching items dropped by policy or omitted.
		for _, slot := range rule.required {
			if !granted[rule.kind+":"+slot] {
				return a, fmt.Errorf("WASI_PERMISSION_DENIED: required %s:%s was not granted", rule.kind, slot)
			}
		}
	}
	return a, nil
}

// configure 只注入获准的变量，并为每个挂载点打开独立的 os.Root。
// 目录操作由 rootFS 根据对应的写入和管理权限裁决。
// configure injects only approved environment variables and opens an isolated os.Root for each mount point.
// Directory operations are enforced by rootFS according to the corresponding write and manage permissions.
func (a *access) configure(config wazero.ModuleConfig) (wazero.ModuleConfig, error) {
	for _, key := range a.env {
		config = config.WithEnv(key, os.Getenv(key))
	}
	files := wazero.NewFSConfig()
	for _, entry := range a.dirs {
		root, err := os.OpenRoot(entry.dir)
		if err != nil {
			return nil, fmt.Errorf("WASI_PERMISSION_DENIED: %s: %w", entry.name, err)
		}
		a.roots = append(a.roots, root)
		fsys := &rootFS{root: root, writable: entry.write, managed: entry.manage}
		files = files.(sysfs.FSConfig).WithSysFSMount(fsys, "/"+entry.name)
	}
	return config.WithFSConfig(files), nil
}

// batchInput 最多抽查首个只读挂载点中的八项元数据，用常规文件的总大小估计是否值得编译。
// 单独打开目录以保留应用读取位置，不读文件内容、不跟随链接、不递归。
// 元数据缺失只影响自动选择引擎。
// batchInput samples metadata for at most eight entries in the first read-only mount point to estimate whether compilation is worthwhile from total regular file size.
// It opens the directory separately to preserve the app's read cursor without reading file contents, following links, or recursing.
// Missing metadata only affects automatic engine selection.
func (a *access) batchInput(ctx context.Context) bool {
	// 抽样首个只读挂载点根目录的前 8 项，累计常规文件大小达到 32 KiB 即倾向编译执行。
	// Sample the first 8 entries in the first read-only mount root; favor compilation once cumulative regular file size reaches 32 KiB.
	const threshold = 32 << 10
	for i, root := range a.roots {
		if a.dirs[i].write {
			continue
		}
		dir, err := root.Open(".")
		if err != nil {
			return false
		}
		names, _ := dir.Readdirnames(8)
		_ = dir.Close()
		var size int64
		for _, name := range names {
			if ctx.Err() != nil {
				return false
			}
			info, err := root.Lstat(name)
			if err == nil && info.Mode().IsRegular() {
				size += info.Size()
				if size >= threshold {
					return true
				}
			}
		}
		break
	}
	return false
}
