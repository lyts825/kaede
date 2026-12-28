// state.go 管理环境注册表、清理与过期回收、环境状态巡检，以及独立环境的清单/锁同步。
// state.go manages the environment registry, cleanup and ephemeral pruning, environment inspection, and standalone manifest/lock synchronization.

package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
)

// Entry 保存环境注册表条目，记录目录、平台、工具链和被该环境引用的组件构建身份。
// Entry stores a single environment registry record including path, platform, toolchain, and referenced component build IDs.
type Entry struct {
	Path      string    `json:"path"`               // 环境根目录路径。 / Environment root directory path.
	Kind      string    `json:"kind"`               // 环境类型（project、standalone 等）。 / Environment kind (project, standalone, etc.).
	Target    string    `json:"target"`             // 目标三元组。 / Target triple.
	Profile   string    `json:"profile"`            // 构建配置名。 / Build profile name.
	Toolchain string    `json:"toolchain"`          // 工具链摘要。 / Toolchain digest.
	Variants  []string  `json:"variants,omitempty"` // 排序后的已安装组件 BuildID 列表。 / Sorted list of installed component BuildIDs.
	Updated   time.Time `json:"updated"`            // 最近一次登记时间（UTC）。 / Last registration timestamp (UTC).
}

// hasEnvironment 通过元数据文件是否存在快速筛选注册表记录，不在此处做完整的内容校验。
// hasEnvironment quickly filters registry entries by checking whether the metadata file exists without full content validation.
func hasEnvironment(root string) bool {
	ok, _ := exists(filepath.Join(root, envshim.MetadataFile))
	return ok
}

// registry 对环境注册表的读、改、写全过程持独占锁。只在编辑回调确认内容变化时写回。
// create 为 false 且注册表文件尚不存在时直接返回空切片，避免只读命令产生副作用目录或锁文件。
// registry holds an exclusive lock across reading, editing, and writing the environment registry, persisting only when edit reports a change.
// When create is false and the file is absent, it returns an empty slice without creating directories or lock files.
func registry(ctx context.Context, cache string, create bool, edit func([]Entry) ([]Entry, bool)) ([]Entry, error) {
	dir := filepath.Join(cache, "envs")
	file := filepath.Join(dir, "registry.json")
	if !create {
		if found, err := exists(file); err != nil || !found {
			return []Entry{}, err
		}
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	release, err := platform.LeaseFile(ctx, filepath.Join(dir, "registry.lock"), platform.ExclusiveLease)
	if err != nil {
		return nil, err
	}
	defer release()
	body, err := os.ReadFile(file)
	entries := []Entry{}
	if err == nil {
		if err := json.Unmarshal(body, &entries); err != nil {
			return nil, fmt.Errorf("ENV_CORRUPT: registry %s: %w", file, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries, changed := edit(entries)
	if changed {
		data, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := platform.WriteFile(file, append(data, '\n'), 0o644); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// samePath 清理路径后按宿主文件名规则比较，Windows 上忽略大小写差异。
// samePath cleans both paths and compares them using host filename semantics, ignoring case on Windows.
func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) || os.PathSeparator == '\\' && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// Register 按环境路径替换旧登记，稳定排序组件构建标识和环境列表，保留更新时间。
// Register replaces any existing registry record for root, stably sorting component build IDs and entries, and updates the timestamp.
func Register(ctx context.Context, cache, root string, m envshim.Metadata, components ...envshim.Component) error {
	var builds []string
	for _, c := range components {
		if c.BuildID != "" {
			builds = append(builds, c.BuildID)
		}
	}
	slices.Sort(builds)
	_, err := registry(ctx, cache, true, func(entries []Entry) ([]Entry, bool) {
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return samePath(e.Path, root) })
		entries = append(entries, Entry{Path: root, Kind: m.Kind, Target: m.Target, Profile: m.Profile, Toolchain: m.Toolchain.Digest, Variants: builds, Updated: time.Now().UTC()})
		slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
		return entries, true
	})
	return err
}

// List 只返回仍有元数据的绝对路径记录。keepExpired 控制是否保留磁盘上的失效条目，
// 不改变返回结果。
// List returns only absolute-path entries whose metadata still exists.
// keepExpired controls whether expired records remain on disk without altering the returned slice.
func List(ctx context.Context, cache string, keepExpired bool) ([]Entry, error) {
	return registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool {
			return !filepath.IsAbs(e.Path) || !hasEnvironment(e.Path)
		})
		return entries, len(entries) != old && !keepExpired
	})
}

// unregister 仅移除匹配路径的登记，不存在时不创建注册表，也不重写已有内容。
// unregister removes only matching path entries without creating a missing registry or rewriting unchanged contents.
func unregister(ctx context.Context, cache, root string) error {
	_, err := registry(ctx, cache, false, func(entries []Entry) ([]Entry, bool) {
		old := len(entries)
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return samePath(e.Path, root) })
		return entries, len(entries) != old
	})
	return err
}

// Clean 独占并重新读取项目环境，在确认整个目录的归属后删除并注销。
// 独立环境及其可编辑状态会保留。
// Clean locks and reloads a project environment, removes it after verifying full directory ownership, and unregisters it.
// Standalone environments and their editable state are preserved.
func Clean(ctx context.Context, root string) error {
	m, err := envshim.LoadMetadata(root)
	if strings.HasPrefix(fmt.Sprint(err), "ENV_NOT_FOUND:") {
		return nil
	}
	if err != nil {
		return err
	}
	tx, err := Begin(root)
	if err != nil {
		return err
	}
	defer tx.Close()
	// 取得独占锁后重新读取元数据，防止检查与加锁之间环境被替换或改变类型。
	// Reload metadata after acquiring the exclusive lock in case the environment changed between check and lock.
	m, err = envshim.LoadMetadata(root)
	if err != nil {
		return err
	}
	if m.Kind != "project" {
		return fmt.Errorf("ENV_UNOWNED: retained standalone environment and its manifest at %s", root)
	}
	if err := checkOwnership(ctx, root, "", m, envshim.Metadata{}); err != nil {
		return err
	}
	// Windows 不允许删除仍打开文件句柄的目录，删除前先释放文件租约，目录锁仍由 defer tx.Close() 持有。
	// Windows forbids removing a directory with open file handles; release the file lease first while defer tx.Close() keeps the directory lease.
	if err := tx.unlockFile(); err != nil {
		return err
	}
	if err := platform.RemoveAll(root); err != nil {
		return fmt.Errorf("ENV_BUSY: %s: %w", root, err)
	}
	return unregister(ctx, m.Toolchain.CacheDir, root)
}

// PruneEphemeral 筛选早于截止时间的受管临时环境。预演只计数，
// 实际删除前取得租约并再次核对归属。
// PruneEphemeral selects managed ephemeral environments older than cutoff.
// Dry runs only count candidates; actual deletion acquires leases and re-verifies ownership.
func PruneEphemeral(cache string, cutoff time.Time, dry bool) (int, error) {
	base := filepath.Join(cache, "envs")
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		// 仅识别 ephemeral- 加恰好 16 位小写十六进制字符的目录，避免误扫用户手工放置的目录。
		// Match only ephemeral- followed by exactly 16 lowercase hex digits to avoid touching user-created directories.
		key, ok := strings.CutPrefix(e.Name(), "ephemeral-")
		if !e.IsDir() || !ok || len(key) != 16 || strings.Trim(key, "0123456789abcdef") != "" {
			continue
		}
		dir := filepath.Join(base, e.Name())
		// 临时环境在每次发布时会刷新 MetadataFile 的 mtime，以此作为过期判断依据。
		// Ephemeral environments refresh MetadataFile's mtime on every publish, which serves as the expiration clock.
		info, err := os.Stat(filepath.Join(dir, envshim.MetadataFile))
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		m, err := envshim.LoadMetadata(dir)
		if err != nil || m.Kind != "ephemeral" {
			continue
		}
		// 预检归属；若目录含未登记文件则跳过该项而不中断其余临时环境的清理。
		// Pre-check ownership; skip entries containing untracked files without aborting cleanup of remaining ephemeral environments.
		if err := checkOwnership(context.Background(), dir, "", m, envshim.Metadata{}); err != nil {
			if strings.HasPrefix(err.Error(), "ENV_UNOWNED:") {
				continue
			}
			return count, err
		}
		if !dry {
			tx, err := Begin(dir)
			if err != nil {
				return count, err
			}
			// 持锁后再次核对归属，并先释放文件租约再删除整个目录。
			// Re-verify ownership under lock and release the file lease before removing the directory.
			err = checkOwnership(context.Background(), dir, "", m, envshim.Metadata{})
			if err == nil {
				err = tx.unlockFile()
			}
			if err == nil {
				err = platform.RemoveAll(dir)
			}
			err = errors.Join(err, tx.Close())
			if err != nil {
				return count, err
			}
		}
		count++
	}
	return count, nil
}

// Info 汇总环境身份、组件数量、工具链可用性和项目状态，另列需要重新同步的原因。
// Info summarizes environment identity, component count, toolchain availability, project status, and reasons requiring resync.
type Info struct {
	envshim.Metadata
	Path            string   `json:"path"`                    // 环境根目录路径。 / Environment root directory path.
	Components      int      `json:"components"`              // 索引中的组件总数。 / Total number of components in the index.
	ToolchainStatus string   `json:"toolchain_status"`        // 取值："存在"、"缺失" 或 "可升级"。 / Status value: "存在" (present), "缺失" (missing), or "可升级" (upgradable).
	ProjectStatus   string   `json:"project_status"`          // 仅 project 类型填充："存在" 或 "未找到（只读）"。 / Populated only for project kind: "存在" (present) or "未找到（只读）" (missing, read-only).
	StaleReasons    []string `json:"stale_reasons,omitempty"` // 导致环境过期的原因标识列表。 / List of reason codes marking the environment stale.
	Stale           bool     `json:"stale"`                   // StaleReasons 非空时为 true。 / True when StaleReasons is non-empty.
}

// Inspect 核验元数据和组件索引，查看当前工具文件及项目清单。项目已移走时保留只读环境信息。
// Inspect verifies metadata and the component index, checks toolchain binaries and project manifest,
// and retains read-only info when the project directory has been moved.
func Inspect(root, bundle string) (Info, error) {
	m, err := envshim.LoadMetadata(root)
	if err != nil {
		return Info{}, err
	}
	installation, err := envshim.LoadInstallation(root, m)
	if err != nil {
		return Info{}, err
	}
	info := Info{Metadata: m, Path: root, Components: len(installation.Components), ToolchainStatus: "present"}
	// 四个核心工具任意一个缺失、非普通文件或为空文件即判定工具链缺失。
	// Mark the toolchain missing if any of the four core tools is absent, non-regular, or empty.
	for _, tool := range []envshim.Tool{m.Toolchain.CC, m.Toolchain.CXX, m.Toolchain.AR, m.Toolchain.Linker} {
		file, err := os.Stat(filepath.Join(m.ToolRoot(), filepath.FromSlash(tool.Path)))
		if err != nil || !file.Mode().IsRegular() || file.Size() <= 0 {
			info.ToolchainStatus = "missing"
			break
		}
	}
	// WASI 和 MSVC 使用按目标独立维护的工具链摘要，覆盖调用方传入的默认 bundle 摘要。
	// WASI and MSVC maintain target-specific toolchain digests that override the caller's default bundle digest.
	if model.IsWASI(m.Target) || m.Target == model.MSVCTarget {
		bundle = toolchain.DigestForTarget(m.Target)
	}
	if info.ToolchainStatus == "present" && bundle != "" && m.Toolchain.Digest != bundle {
		info.ToolchainStatus = "upgrade available"
	}
	if m.Kind == "project" {
		project := filepath.Join(root, filepath.FromSlash(m.ProjectRoot))
		if found, _ := exists(filepath.Join(project, "kaede.toml")); !found {
			info.ProjectStatus = "not found (read-only)"
			return info, nil
		}
		info.ProjectStatus = "present"
	}
	info.StaleReasons = envshim.StaleReasons(root, m)
	info.Stale = len(info.StaleReasons) > 0
	return info, nil
}

// PrepareState 将独立环境的外部清单和锁映射到内部求解目录。初次创建提供缺省清单，
// 外层锁已删除时同步移除旧副本。
// PrepareState mirrors a standalone environment's external manifest and lock file into its internal solver directory,
// seeding a default manifest on first creation and removing the internal lock copy if the external lock was deleted.
func (tx Transaction) PrepareState(target, name string) (string, error) {
	dir := filepath.Join(tx.Root, ".kaede-state")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if _, err := platform.DirectoryExists(dir); err != nil {
		return "", err
	}
	manifest, err := os.ReadFile(filepath.Join(tx.Root, "kaede-env.toml"))
	// 首次初始化且尚无用户清单时，生成一个仅含 header-only 目标的最小清单模板。
	// On initial setup without a user manifest, generate a minimal template containing a single header-only target.
	if errors.Is(err, os.ErrNotExist) {
		manifest = []byte(fmt.Sprintf("format = 1\n[workspace]\nresolve-targets = [{ target = %q }]\n[package]\nname = %q\nversion = \"0.1.0\"\nedition = \"c++20\"\n[dependencies]\n[[targets]]\nname = %q\nkind = \"header-only\"\n", target, name, name))
	} else if err != nil {
		return "", err
	}
	if err := writeChanged(filepath.Join(dir, "kaede.toml"), manifest); err != nil {
		return "", err
	}
	lock, err := os.ReadFile(filepath.Join(tx.Root, "kaede-env.lock"))
	dest := filepath.Join(dir, "kaede.lock")
	if errors.Is(err, os.ErrNotExist) {
		// 外部锁被移除时同步删掉内部副本，触发重新求解而非沿用陈旧锁定结果。
		// Remove the internal copy when the external lock disappears so the solver re-resolves instead of reusing stale lock data.
		if err := platform.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	} else if err != nil {
		return "", err
	} else if err := writeChanged(dest, lock); err != nil {
		return "", err
	}
	return dir, nil
}

// StateFiles 读取求解目录中的两份状态文件，按独立环境使用的外部文件名返回，
// 供事务一起发布。
// StateFiles reads both state files from the solver directory and returns them keyed by standalone external filenames
// so the transaction can publish them together.
func StateFiles(dir string) (map[string][]byte, error) {
	state := make(map[string][]byte)
	for _, ext := range []string{"toml", "lock"} {
		data, err := os.ReadFile(filepath.Join(dir, "kaede."+ext))
		if err != nil {
			return nil, err
		}
		state["kaede-env."+ext] = data
	}
	return state, nil
}

// writeChanged 只在内容摘要变化或目标不存在时写入文件，避免无关修改时间导致环境过期。
// writeChanged writes a file only when its content digest differs or it does not yet exist, avoiding spurious mtime staleness.
func writeChanged(name string, data []byte) error {
	before, err := os.ReadFile(name)
	if err == nil && envshim.Digest(before) == envshim.Digest(data) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return platform.WriteFile(name, data, 0o644)
}

// SyncState 将求解结果写回独立环境。先保留旧清单，
// 若第二步写锁失败则回滚清单并报告两步错误。
// SyncState writes solver outputs back to a standalone environment, saving the prior manifest first
// and rolling it back while joining both errors if writing the lock file fails.
func (tx Transaction) SyncState(dir string) error {
	state, err := StateFiles(dir)
	if err != nil {
		return err
	}
	manifest := filepath.Join(tx.Root, "kaede-env.toml")
	previous, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	if err := writeChanged(manifest, state["kaede-env.toml"]); err != nil {
		return err
	}
	if err := writeChanged(filepath.Join(tx.Root, "kaede-env.lock"), state["kaede-env.lock"]); err != nil {
		return errors.Join(err, writeChanged(manifest, previous))
	}
	return nil
}
