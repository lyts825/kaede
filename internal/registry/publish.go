// publish.go 实现传统完整索引镜像的发布流程，涵盖目录租约、历史快照归档、
// 源码与配方对象暂存校验、原子重命名同步及发布路径重叠检测。
// publish.go implements publishing for legacy full-index mirrors, covering directory leases, historical snapshot
// archiving, source and recipe object staging/verification, atomic rename with sync, and output/input overlap checks.

package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// indexDocument 是传统离线仓库使用的完整索引，同一个文档包含该仓库所有包的版本和修订记录。
// indexDocument represents the full index used by legacy offline registries, containing all package versions and revisions in one document.
type indexDocument struct {
	// 索引格式版本，当前固定为 1。 / Index format version, currently fixed at 1.
	Format int `json:"format"`
	// 所属仓库逻辑名称。 / Logical name of the owning registry.
	Name string `json:"name"`
	// 按 compareVersions 排序的全部包版本与修订记录。 / All package version and revision records sorted by compareVersions.
	Versions []Version `json:"versions"`
}

// publishPreparedPort 在镜像目录租约内核实发布位置、版本冲突和对象完整性。
// 先保存旧索引供历史重放，再通过重命名切换当前索引。
// publishPreparedPort verifies destination integrity, version conflicts, and object completeness under a mirror directory lease.
// It archives the previous index for historical replay before atomically switching the active index via rename.
func publishPreparedPort(ctx context.Context, mirror, name string, port preparedPort) (_ string, err error) {
	if err := os.MkdirAll(mirror, 0o755); err != nil {
		return "", err
	}
	info, err := os.Lstat(mirror)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: the mirror must be a regular directory")
	}
	// 规范化路径后获取非阻塞目录租约，并通过 OpenRoot+SameFile 防止目录在加锁前被替换。
	// Canonicalize the path, acquire a non-blocking directory lease, and verify identity via OpenRoot+SameFile
	// to guard against directory replacement before locking.
	mirror, err = platform.CanonicalPath(mirror)
	if err != nil {
		return "", err
	}
	release, acquired, err := platform.TryDirectoryLease(mirror)
	if err != nil {
		return "", err
	}
	if !acquired {
		return "", fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", mirror)
	}
	defer func() { err = errors.Join(err, release()) }()
	root, err := os.OpenRoot(mirror)
	if err != nil {
		return "", err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: mirror directory changed")
	}
	if err := rejectConflictingSparsePublication(mirror, name); err != nil {
		return "", err
	}
	// 按父目录到子目录的顺序确保镜像布局存在，使每次新建后的父目录同步有序完成。
	// Ensure the mirror directory layout from parent to child so parent syncs happen in order after each creation.
	indexDir := filepath.Join("registries", name)
	historyDir := filepath.Join(indexDir, "snapshots")
	for _, dir := range []string{"archives", "ports", "registries", indexDir, historyDir} {
		if err := ensureMirrorDirectory(root, dir); err != nil {
			return "", err
		}
	}
	index := filepath.Join(indexDir, "index.json")
	previous, next, err := nextMirrorIndex(mirror, name, index, historyDir, port.Version)
	if err != nil {
		return "", err
	}
	// 在镜像根下创建独占随机暂存目录，无论成败都尝试清理残留暂存文件。
	// Create an exclusive random staging directory under the mirror root and always attempt cleanup on return.
	stage := ".kaede-registry-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.RemoveAll(stage)) }()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// 必须先发布全部源码对象和配方目录，再切换 index.json，避免消费者看到悬空引用。
	// Publish all source objects and recipe directories before switching index.json so consumers never see dangling references.
	if err := publishMirrorObjects(root, mirror, stage, port); err != nil {
		return "", err
	}
	if bytes.Equal(previous, next) {
		return digestBytes(next), nil
	}
	// 用原始索引字节的摘要命名历史快照。已有同名快照时必须逐字节一致，不能覆盖损坏的历史依据。
	// Name historical snapshots by the digest of raw index bytes; existing snapshots must match byte-for-byte
	// and corrupted historical records must not be overwritten.
	if len(previous) != 0 {
		digest := digestBytes(previous)
		file := filepath.Join(historyDir, digest+".json")
		current, err := readRegular(mirror, file)
		if errors.Is(err, fs.ErrNotExist) {
			old := filepath.Join(stage, "previous.json")
			if err := stageMirrorFile(root, old, bytes.NewReader(previous), 0o644); err != nil {
				return "", err
			}
			if err := renameMirrorPath(root, old, file); err != nil {
				return "", err
			}
		} else if err != nil || !bytes.Equal(current, previous) {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid existing historical snapshot %s", digest)
		}
	}
	pending := filepath.Join(stage, "index.json")
	if err := stageMirrorFile(root, pending, bytes.NewReader(next), 0o644); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := renameMirrorPath(root, pending, index); err != nil {
		return "", err
	}
	return digestBytes(next), nil
}

// ensureMirrorDirectory 验证已有条目为真实目录，缺失时新建并同步父目录。
// 调用方应按从父到子的顺序处理多级路径。
// ensureMirrorDirectory confirms an existing entry is a real directory, or creates it and syncs its parent when missing.
// Callers should process multi-level paths from parent to child.
func ensureMirrorDirectory(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		if err := root.Mkdir(name, 0o755); err != nil {
			return err
		}
		return syncMirrorDirectory(root, filepath.Dir(name))
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid mirror directory %q", name)
	}
	return nil
}

// nextMirrorIndex 对当前和历史快照检查同一修订的内容是否一致。
// 已收录的相同修订返回原始字节，只有新增修订才重编码完整索引。
// nextMirrorIndex verifies revision content consistency across the current index and all historical snapshots.
// It returns the original bytes when an identical revision already exists, re-encoding only for new revisions.
func nextMirrorIndex(mirror, name, index, historyDir string, version Version) (previous, next []byte, err error) {
	parser := &Store{}
	previous, err = readRegular(mirror, index)
	var versions []Version
	switch {
	case err == nil:
		current, err := parser.parseSnapshot(name, digestBytes(previous), previous)
		if err != nil {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: current index: %w", err)
		}
		versions = current.allVersions()
	case !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	}
	// 比较同一修订时忽略 Yanked 标记，允许已撤回修订保持原内容不变，但禁止同修订号替换不同内容。
	// Ignore Yanked when comparing a revision so yanked entries keep their original content while different content is rejected.
	checkVersion := func(versions []Version) (bool, error) {
		for _, prior := range versions {
			if prior.Name != version.Name || prior.Version != version.Version || prior.Revision != version.Revision {
				continue
			}
			prior.Yanked = false
			if prior != version {
				return false, fmt.Errorf("VERSION_CONFLICT: %s has other content; choose a new revision", version.id(name))
			}
			return true, nil
		}
		return false, nil
	}
	exists, err := checkVersion(versions)
	if err != nil {
		return nil, nil, err
	}
	// 同时扫描全部历史快照，防止曾经发布过但已从当前索引移出的修订被不同内容复用。
	// Also scan all historical snapshots so revisions removed from the current index cannot be reused with different content.
	histories, err := historyNames(mirror, name)
	if err != nil {
		return nil, nil, err
	}
	for _, digest := range histories {
		data, err := readRegular(mirror, filepath.Join(historyDir, digest+".json"))
		if err != nil {
			return nil, nil, err
		}
		snapshot, err := parser.parseSnapshot(name, digest, data)
		if err != nil {
			return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: history %s: %w", digest, err)
		}
		if _, err := checkVersion(snapshot.Versions(version.Name)); err != nil {
			return nil, nil, err
		}
	}
	if exists {
		return previous, previous, nil
	}
	versions = append(versions, version)
	slices.SortFunc(versions, compareVersions)
	next, err = json.MarshalIndent(indexDocument{Format: 1, Name: name, Versions: versions}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return previous, append(next, '\n'), nil
}

// publishMirrorObjects 先发布全部源码对象，再检查或创建配方目录。
// 已有配方必须重新通过整树和包身份验证。
// publishMirrorObjects publishes all source objects first, then verifies or creates the recipe directory.
// Existing recipe directories must pass full tree and package identity verification again.
func publishMirrorObjects(root *os.Root, mirror, stage string, port preparedPort) error {
	for _, object := range port.objects {
		if err := publishMirrorSourceObject(root, mirror, stage, object); err != nil {
			return err
		}
	}
	recipe := filepath.Join("ports", port.PortTreeSHA256)
	info, err := root.Lstat(recipe)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid existing recipe directory %q", recipe)
		}
		_, err := readPort(filepath.Join(mirror, recipe), port.Version)
		return err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	dir := filepath.Join(stage, "recipe")
	source := os.DirFS(port.recipe)
	var directories []string
	if err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if entry.IsDir() {
			directories = append(directories, dest)
			return root.Mkdir(dest, 0o755)
		}
		file, err := source.Open(name)
		if err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			return errors.Join(err, file.Close())
		}
		mode := fileMode(treeEntry{Executable: info.Mode().Perm()&0o111 != 0})
		return errors.Join(stageMirrorFile(root, dest, file, mode), file.Close())
	}); err != nil {
		return err
	}
	// 从最深的子目录向上同步，确保暂存树的目录项在最终切换前都已写入。
	// Sync directories from deepest child upward so all staged directory entries are durable before the final rename.
	for _, dir := range slices.Backward(directories) {
		if err := syncMirrorDirectory(root, dir); err != nil {
			return err
		}
	}
	return renameMirrorPath(root, dir, recipe)
}

// publishMirrorSourceObject 按传统镜像的 archives 布局发布单个原始归档或逐文件来源。
// publishMirrorSourceObject publishes a single raw archive or per-file source under the legacy mirror archives layout.
func publishMirrorSourceObject(root *os.Root, mirror, stage string, object preparedSourceObject) error {
	return publishMirrorObjectAt(root, mirror, stage, object, filepath.Join("archives", object.digest))
}

// publishMirrorObjectAt 复核目标路径下的已有对象，缺失时限量复制源文件，
// 并重新读取暂存副本核对摘要后才发布。
// publishMirrorObjectAt re-verifies any existing object at target, or performs a bounded copy into staging
// and re-hashes the staged copy before renaming it into place.
func publishMirrorObjectAt(root *os.Root, mirror, stage string, object preparedSourceObject, target string) error {
	verify := func(name string) error {
		file, err := openRegular(mirror, name)
		if err != nil {
			return err
		}
		hash, _, err := hashSourceObject(file, object.raw)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		if hash != object.digest {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: source object %q does not match SHA-256 %s", name, object.digest)
		}
		return nil
	}
	// 已存在对象时先复核摘要，仅在目标不存在时才复制新对象，避免覆盖或掩盖损坏。
	// Re-verify existing objects first and copy only when absent, preventing overwrites or masked corruption.
	if err := verify(target); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	source, err := openRegular(filepath.Dir(object.path), filepath.Base(object.path))
	if err != nil {
		return err
	}
	size, err := sourceObjectSize(source, object.raw)
	if err != nil {
		return errors.Join(err, source.Close())
	}
	// 限制读取 size+1 字节以检测复制期间源文件变大，写完后重新回读暂存副本校验摘要。
	// Limit the read to size+1 bytes to detect source growth during copying, then re-read and hash the staged file.
	file := filepath.Join(stage, "source")
	if err := errors.Join(stageMirrorFile(root, file, io.LimitReader(source, size+1), 0o644), source.Close()); err != nil {
		return err
	}
	if err := verify(file); err != nil {
		return err
	}
	return renameMirrorPath(root, file, target)
}

// renameMirrorPath 在镜像根内移动已完成的暂存内容并同步目标父目录。
// 同步报错时新名称可能已经可见。
// renameMirrorPath renames completed staged content inside the mirror root and syncs the target parent directory.
// Note that the new name may already be visible if the directory sync fails.
func renameMirrorPath(root *os.Root, old, target string) error {
	if err := root.Rename(old, target); err != nil {
		return err
	}
	return syncMirrorDirectory(root, filepath.Dir(target))
}

// syncMirrorDirectory 在提供目录同步的宿主上同时检查同步和关闭错误，Windows 跳过该操作。
// syncMirrorDirectory joins sync and close errors on platforms supporting directory fsync, skipping on Windows.
func syncMirrorDirectory(root *os.Root, name string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// stageMirrorFile 独占创建暂存文件并写入完整内容，设置最终权限后同步并关闭，
// 合并收尾阶段的错误。
// stageMirrorFile exclusively creates a staging file, copies its full contents, sets its final mode,
// syncs, and closes it, joining any finalization errors.
func stageMirrorFile(root *os.Root, name string, data io.Reader, mode fs.FileMode) error {
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, data); err != nil {
		return errors.Join(err, file.Close())
	}
	return errors.Join(file.Chmod(mode), file.Sync(), file.Close())
}

// checkAuthorPaths 确认工作目录和镜像不位于输入目录内部。否则准备过程可能复制自身，
// 后续修订也可能意外打包已经发布的镜像。
// checkAuthorPaths verifies that the work and mirror paths do not lie inside any input directory,
// preventing self-copying during staging or accidentally bundling an already published mirror in later revisions.
func checkAuthorPaths(work, mirror string, inputs ...string) error {
	canonicalWork, err := platform.CanonicalPath(work)
	if err != nil {
		return err
	}
	resolvedMirror, err := canonicalMissingPath(mirror)
	if err != nil {
		return err
	}
	for _, input := range inputs {
		if input == "" {
			continue
		}
		info, err := os.Lstat(input)
		if err != nil {
			return err
		}
		// 拒绝软链输入，避免借由符号链接绕过后续的输出目录重叠检查。
		// Reject symlink inputs so symbolic links cannot bypass the output-overlap check below.
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: input must not be a symbolic link: %s", input)
		}
		if !info.IsDir() {
			continue
		}
		dir, err := platform.CanonicalPath(input)
		if err != nil {
			return err
		}
		// 相对路径既不是 ".." 也不以 "../" 开头，说明目标与输入目录重合或位于其子目录内。
		// A relative path that is neither ".." nor prefixed with "../" means the destination matches or sits inside the input directory.
		for _, destination := range []string{canonicalWork, resolvedMirror} {
			relative, err := filepath.Rel(dir, destination)
			if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return fmt.Errorf("USAGE: registry output or staging overlaps input directory %s", input)
			}
		}
	}
	return nil
}

// canonicalMissingPath 从目标向上找到最近的已存在祖先，解析实际路径后再拼回缺失部分，
// 用于尚未创建的镜像和输出路径。
// canonicalMissingPath walks upward to the nearest existing ancestor, resolves its canonical path,
// and re-appends the missing suffix for not-yet-created mirror and output paths.
func canonicalMissingPath(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	var suffix []string
	for {
		if _, err := os.Lstat(name); err == nil {
			parent, err := platform.CanonicalPath(name)
			return filepath.Join(append([]string{parent}, suffix...)...), err
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		dir := filepath.Dir(name)
		if dir == name {
			return "", fmt.Errorf("cannot resolve mirror path %s", name)
		}
		suffix = append([]string{filepath.Base(name)}, suffix...)
		name = dir
	}
}
