// inventory.go 维护受管环境的文件归属清单，并负责完整性校验与覆盖/清理前的归属检查。
// inventory.go maintains the managed file ownership inventory and performs integrity and ownership verification before updates or deletion.

package env

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/envshim"
)

// inventoryPath 指向当前代的文件归属清单，其摘要单独保存在环境元数据中。
// inventoryPath points to the current generation's file ownership inventory, whose digest is stored separately in environment metadata.
const inventoryPath = "share/kaede/files.json"

// ownedFile 沿用动作缓存的文件记录格式，使环境验证与组件投影使用一致的文件属性表示。
// ownedFile aliases the action cache file record so environment verification and component projection share the same attribute format.
type ownedFile = actioncache.FileRecord

// inventory 将归属清单绑定到具体代次，防止把上次发布的文件列表用于新目录。
// inventory binds the ownership manifest to a specific generation, preventing a previous release's file list from applying to a new layout.
type inventory struct {
	Format     int         `json:"format"`     // 清单格式版本号，当前固定为 1。 / Inventory format version, currently fixed at 1.
	Generation string      `json:"generation"` // 对应环境元数据中的 Generation 摘要。 / Generation digest matching the environment metadata.
	Files      []ownedFile `json:"files"`      // 按相对路径升序排列的受管条目集合（不含清单自身）。 / Managed entries sorted by relative path (excluding the inventory file itself).
}

// validRelative 限制清单项为已规范化的本地相对路径，
// 不能指向环境根自身或包含平台特有的路径分隔符。
// validRelative restricts inventory entries to normalized local relative paths
// that neither refer to the environment root itself nor contain platform-specific separators.
func validRelative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) && !strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

// sortFiles 按环境内相对路径排序，让相同的文件集合产生可重复的清单摘要。
// sortFiles sorts records by environment-relative path so identical file sets yield reproducible inventory digests.
func sortFiles(files []ownedFile) {
	slices.SortFunc(files, func(a, b ownedFile) int { return cmp.Compare(a.Path, b.Path) })
}

// fileRecord 目录记录类型，普通文件记录权限、大小和摘要。
// 符号链接只允许出现在 bin 下并指向同级文件名。
// fileRecord records directory flags for directories and mode, size, and digest for regular files.
// Symbolic links are permitted only inside bin/ and must target a sibling filename.
func fileRecord(root, name string) (ownedFile, error) {
	f := ownedFile{Path: name}
	file := filepath.Join(root, filepath.FromSlash(name))
	// 使用 Lstat 而非 Stat，确保符号链接按自身记录而非被穿透成目标文件。
	// Use Lstat rather than Stat so symlinks are recorded as links instead of dereferencing their targets.
	info, err := os.Lstat(file)
	if err != nil {
		return f, err
	}
	switch {
	case info.IsDir():
		f.Dir = true
	case info.Mode()&os.ModeSymlink != 0:
		f.Link, err = os.Readlink(file)
		// 仅允许 bin/ 下的工具入口使用指向同目录文件名的相对符号链接，阻止越界或跨目录链接。
		// Allow only relative sibling symlinks for tool shims under bin/, blocking escaping or cross-directory links.
		if err == nil && (path.Dir(name) != "bin" || filepath.Base(f.Link) != f.Link || !validRelative(f.Link)) {
			return f, fmt.Errorf("ENV_CORRUPT: unexpected symbolic link %s", name)
		}
	case info.Mode().IsRegular():
		f.Mode = uint32(info.Mode().Perm())
		f.Size = info.Size()
		f.SHA256, err = checksum(file)
	default:
		// FIFO、套接字、设备节点等特殊文件一律视为环境损坏。
		// Treat special files such as FIFOs, sockets, and device nodes as environment corruption.
		return f, fmt.Errorf("ENV_CORRUPT: unexpected file type %s", name)
	}
	return f, err
}

// walkManaged 只遍历受管理的顶层路径，跳过归属清单自身。
// 独立环境的可编辑状态、锁文件和外部项目不参与清单。
// walkManaged traverses only managed top-level slots while skipping the inventory file itself;
// editable standalone state, lock files, and external projects are excluded.
func walkManaged(ctx context.Context, root string, visit func(name string, d fs.DirEntry) error) error {
	for _, slot := range managed {
		dir := filepath.Join(root, slot)
		// 某些顶层槽位可能不存在（如 isolated 布局没有 include），直接跳过。
		// Some top-level slots may be absent (for example, isolated layouts omit include); skip them.
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(rel)
			// 清单文件本身由元数据中的 FilesSHA256 校验，跳过以免产生自指摘要。
			// Skip the inventory file itself to avoid a self-referential digest; it is verified via FilesSHA256 in metadata.
			if name == inventoryPath && !d.IsDir() {
				return nil
			}
			return visit(name, d)
		}); err != nil {
			return err
		}
	}
	return nil
}

// writeInventory 从实际暂存内容生成有序的归属清单，并把写出的文档摘要存入环境元数据。
// writeInventory builds a sorted ownership inventory from staged contents and stores the written document digest in metadata.
func writeInventory(ctx context.Context, stage string, m *envshim.Metadata) error {
	doc := inventory{Format: 1, Generation: m.Generation}
	err := walkManaged(ctx, stage, func(name string, _ fs.DirEntry) error {
		f, err := fileRecord(stage, name)
		if err == nil {
			doc.Files = append(doc.Files, f)
		}
		return err
	})
	if err != nil {
		return err
	}
	sortFiles(doc.Files)
	m.FilesSHA256, err = writeDocument(stage, inventoryPath, doc)
	return err
}

// knownFiles 核对清单摘要、格式和代次后建立路径索引，拒绝越界或重复的清单项。
// knownFiles verifies the inventory digest, format, and generation, then indexes entries while rejecting invalid or duplicate paths.
func knownFiles(root string, m envshim.Metadata) (map[string]ownedFile, error) {
	file := filepath.Join(root, inventoryPath)
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("ENV_CORRUPT: %s: %w", inventoryPath, err)
	}
	var doc inventory
	if envshim.Digest(data) != m.FilesSHA256 || json.Unmarshal(data, &doc) != nil || doc.Format != 1 || doc.Generation != m.Generation {
		return nil, fmt.Errorf("ENV_CORRUPT: content or generation mismatch for %s", inventoryPath)
	}
	files := map[string]ownedFile{}
	for _, f := range doc.Files {
		// validRelative 保证了 Path 非空，因此 files[f.Path].Path != "" 准确检出重复记录。
		// validRelative guarantees Path is non-empty, so files[f.Path].Path != "" reliably detects duplicates.
		if !validRelative(f.Path) || files[f.Path].Path != "" {
			return nil, fmt.Errorf("ENV_CORRUPT: invalid inventory path %q", f.Path)
		}
		files[f.Path] = f
	}
	return files, nil
}

// Verify 核对有代次记录的环境中所有托管条目。已登记但损坏的文件可修复，
// 未登记的文件不能覆盖或删除。无代次的旧环境直接放行。
// Verify checks all managed entries in a generation-tracked environment. Tracked corrupted files can be repaired,
// whereas untracked files must not be overwritten or deleted. Legacy environments without a generation pass through.
func Verify(ctx context.Context, root string, m envshim.Metadata) error {
	if m.Generation == "" {
		return nil
	}
	files, err := knownFiles(root, m)
	if err != nil {
		return err
	}
	if err := walkManaged(ctx, root, func(name string, _ fs.DirEntry) error {
		want, ok := files[name]
		if !ok {
			return unowned(root, name)
		}
		got, err := fileRecord(root, name)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("ENV_CORRUPT: digest or attribute mismatch for %s: expected %s, got %s", name, want.SHA256, got.SHA256)
		}
		// 逐项剔除已匹配条目，遍历完成后集合非空即表示磁盘缺少清单内文件或目录。
		// Remove matched entries as we walk; any remaining entry means a listed file or directory is missing from disk.
		delete(files, name)
		return nil
	}); err != nil {
		return err
	}
	if len(files) != 0 {
		var names []string
		for name := range files {
			names = append(names, name)
		}
		slices.Sort(names)
		return fmt.Errorf("ENV_CORRUPT: %s is missing %d files or directories, starting with %s", root, len(names), names[0])
	}
	return nil
}

// unowned 标识必须保留的未登记条目，让调用方区分用户文件与可替换的损坏产物。
// unowned constructs an error marking an untracked entry that must be preserved, distinguishing user files from replaceable artifacts.
func unowned(root, name string) error {
	return fmt.Errorf("ENV_UNOWNED: untracked file %s was retained. Move it out of the environment directory before retrying", filepath.Join(root, filepath.FromSlash(name)))
}

// checkOwnership 在替换或清理前核实已有路径的归属与类型。允许修复托管文件的内容，
// 禁止误删不属于环境的文件。
// checkOwnership verifies ownership and entry types of existing paths before replacement or removal,
// allowing content repair for managed files while refusing to delete unrelated files.
func checkOwnership(ctx context.Context, root, stage string, old, next envshim.Metadata) error {
	var files map[string]ownedFile
	var err error
	switch {
	case old.Generation != "":
		files, err = knownFiles(root, old)
	case stage != "":
		if _, err := os.Lstat(filepath.Join(root, inventoryPath)); !errors.Is(err, os.ErrNotExist) {
			return unowned(root, inventoryPath)
		}
		// 旧环境没有完整的归属清单，迁移时只认可新暂存区能够重建的路径，其他内容一律保留。
		// Legacy environments lack a full inventory; during migration trust only paths recreated in the new stage and keep everything else.
		files, err = knownFiles(stage, next)
	default:
		return fmt.Errorf("ENV_UNOWNED: the old environment lacks a file ownership inventory. Migrate it with kaede venv or back up %s first", root)
	}
	if err != nil {
		return err
	}
	// 删除整个环境时（stage 为空）还需核对根目录中的额外条目，更新时则仅涉及要切换的托管路径。
	// When deleting the whole environment (empty stage), also inspect extra root entries; updates touch only swapped managed paths.
	if stage == "" {
		entries, err := os.ReadDir(root)
		if err != nil {
			return err
		}
		for _, d := range entries {
			// 临时环境把可编辑状态和清单放在根目录下，允许随临时环境一并清理。
			// Ephemeral environments keep editable state and manifests at the root and may be removed together with the environment.
			if old.Kind == "ephemeral" && (d.Name() == ".kaede-state" && d.IsDir() || slices.Contains(standaloneFiles, d.Name()) && d.Type().IsRegular()) {
				continue
			}
			if n := d.Name(); n != leaseFile && n != envshim.MetadataFile && !slices.Contains(managed, n) {
				return unowned(root, n)
			}
		}
	}
	// 仅比对路径归属和条目类型（目录/符号链接/普通文件），不比对普通文件内容摘要，
	// 以便在内容损坏时仍允许事务覆盖修复，同时拒绝类型被替换或未登记的条目。
	// Compare only path ownership and entry kind (directory, symlink, or regular file) rather than content digests
	// so corrupted managed files remain repairable while type-swapped or untracked entries are rejected.
	return walkManaged(ctx, root, func(name string, d fs.DirEntry) error {
		f, ok := files[name]
		if !ok || f.Dir != d.IsDir() || (d.Type()&os.ModeSymlink != 0) != (f.Link != "") {
			return unowned(root, name)
		}
		return nil
	})
}
