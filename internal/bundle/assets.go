// assets.go 负责随包资源的受限根目录打开、模式展开、安装位置校验、去重与目录冲突检查。
// assets.go handles confined root opening, pattern expansion, destination validation,
// deduplication, and directory conflict detection for bundled assets.

package bundle

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"kaede/internal/build"
	"kaede/internal/model"
	platformfs "kaede/internal/platform"
)

// bundleAssetSource 保存通过 os.OpenRoot 打开的包根、根内相对路径（正斜杠）和首次读取的文件身份。
// 复制资源时借此重新核对来源，防止收集到写出期间被替换为其他文件或符号链接。
//
// bundleAssetSource stores the package root opened via os.OpenRoot, the slash-separated
// relative path inside that root, and the initial file identity so copying can re-verify
// the source against replacement by another file or symlink between collection and writing.
type bundleAssetSource struct {
	root *os.Root    // 受限包根句柄。Confined package root handle.
	name string      // 根内正斜杠相对路径。Slash-separated relative path inside the root.
	info fs.FileInfo // 首次检查时的文件身份信息。File identity captured on first inspection.
}

// open 通过受限根目录打开资源，并与当前路径检查及首次登记的文件身份比较，
// 发现替换时关闭句柄并报错。
//
// open opens the asset through the confined root handle, verifies it against both the
// current path inspection and the originally recorded file identity, and closes the
// handle with an error if a replacement is detected.
func (a *bundleAssetSource) open() (*os.File, error) {
	// 先验证路径本身（禁止中间符号链接及非常规文件），再在打开后比对文件身份与首次登记值，防 TOCTOU 替换。
	// Validate the path itself first (forbidding intermediate symlinks and non-regular files),
	// then compare the opened file identity against both checks to prevent TOCTOU replacement.
	info, err := platformfs.AssetPathInfo(a.root, a.name, false)
	if err != nil {
		return nil, err
	}
	file, err := a.root.Open(a.name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || a.info != nil && !os.SameFile(a.info, opened) {
		file.Close()
		return nil, fmt.Errorf("bundle asset %q changed while opening", a.name)
	}
	return file, nil
}

// collectAssets 按各包自己的根目录展开资源模式。目录型目标保留匹配前缀之后的子路径，
// 文件型目标直接改名。
//
// collectAssets expands asset patterns relative to each package's own root directory.
// Directory destinations preserve the subpath after the matched prefix, while file
// destinations rename the matched source directly.
func (c *closure) collectAssets(ctx context.Context, assets []build.BundleAsset, roots map[string]*os.Root) error {
	for _, asset := range assets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := asset.Validate(); err != nil {
			return err
		}
		// 复用已打开的包根句柄，由调用方 write 的 defer 统一关闭。
		// Reuse already-opened package root handles; the caller (write) closes them in its defer.
		root := roots[asset.Directory]
		if root == nil {
			var err error
			root, err = openAssetRoot(asset.Directory)
			if err != nil {
				return err
			}
			roots[asset.Directory] = root
		}
		sources, prefix, err := platformfs.AssetMatches(ctx, root, asset.From)
		if err != nil {
			return fmt.Errorf("bundle assets %q in %s: %w", asset.From, asset.Directory, err)
		}
		for _, source := range sources {
			if err := ctx.Err(); err != nil {
				return err
			}
			// To 为空时保留源相对路径；以 "/" 结尾时视为目标目录，仅保留匹配前缀之后的子路径；否则直接重命名为单文件。
			// Keep the source relative path when To is empty; treat trailing "/" as a target
			// directory keeping only the subpath after prefix; otherwise rename as a single file.
			dest := source
			if asset.To != "" {
				dest = asset.To
				if strings.HasSuffix(dest, "/") {
					suffix := source
					if prefix != "." {
						suffix = strings.TrimPrefix(source, prefix+"/")
					}
					dest = path.Join(dest, suffix)
				}
			}
			if err := c.addAsset(root, source, dest); err != nil {
				return err
			}
		}
	}
	return nil
}

// openAssetRoot 拒绝通过链接作为包根，打开后核实目录身份，随后同一包的各项资源共用该句柄。
//
// openAssetRoot rejects symlinks or reparse points as package roots, verifies directory
// identity after opening, and returns a handle shared across all assets from the same package.
func openAssetRoot(directory string) (*os.Root, error) {
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	// 用 Mode().Type() 严格区分普通目录与符号链接/重解析点，打开后再核对目录身份防竞态替换。
	// Use Mode().Type() to strictly distinguish ordinary directories from symlinks or reparse
	// points, then verify directory identity after opening to guard against race replacements.
	if info.Mode().Type() != os.ModeDir {
		return nil, fmt.Errorf("asset package root %q must be an ordinary directory", directory)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("asset package root %q changed while opening", directory)
	}
	return root, nil
}

// addAsset 核验资源的安装位置并登记输入摘要。
// 相同目标只有指向同一资源且拼写一致时才能合并。
//
// addAsset validates the asset destination and records its input digest.
// Duplicate destinations are merged only when both the spelling and underlying file match.
func (c *closure) addAsset(root *os.Root, source, dest string) error {
	if err := model.ValidateAssetDestination(dest); err != nil {
		return err
	}
	// Windows 将入口和动态库置于分发根目录，资源不能以可执行文件或 DLL 的名称占用该位置。
	// Windows places the entry executable and DLLs at the bundle root, so assets may not occupy
	// executable or DLL names there.
	if c.target == windows && path.Dir(dest) == "." {
		switch strings.ToLower(path.Ext(dest)) {
		case ".dll", ".exe":
			return fmt.Errorf("bundle asset %q occupies the executable or runtime library directory", dest)
		}
	}
	input := &bundleAssetSource{root: root, name: source}
	opened, err := input.open()
	if err != nil {
		return err
	}
	defer opened.Close()
	input.info, err = opened.Stat()
	if err != nil {
		return err
	}
	filename := filepath.Join(root.Name(), filepath.FromSlash(source))
	key := c.target.key(dest)
	// 仅在目标路径拼写完全一致且指向同一底层文件时合并重复匹配，其余同名冲突一律报错。
	// Deduplicate repeated matches only when the destination spelling matches exactly and refers
	// to the same underlying file; report all other name collisions as conflicts.
	if previous := c.files[key]; previous != nil {
		if previous.Path == dest && previous.asset != nil && os.SameFile(previous.asset.info, input.info) {
			return nil
		}
		return fmt.Errorf("conflicting bundle name %q: %s and %s", dest, previous.source, filename)
	}
	file, err := readBundledFile(opened, filename)
	if err != nil {
		return err
	}
	// 随包资源不继承宿主可执行位，统一使用 0o644。
	// Bundled assets do not inherit host executable bits and always use mode 0o644.
	file.Path, file.Kind, file.asset, file.mode = dest, "asset", input, 0o644
	c.files[key] = file
	return nil
}

// validateBundleDirectories 反向枚举每个文件的所有父目录，
// 在写出前发现文件与目录同名或目录仅大小写不同的冲突。
//
// validateBundleDirectories walks all parent directories of each bundled file to detect
// file-vs-directory collisions and case-only directory conflicts before writing.
func (c *closure) validateBundleDirectories() error {
	directories := make(map[string]string)
	for _, file := range c.files {
		for dir := path.Dir(file.Path); dir != "."; dir = path.Dir(dir) {
			// 使用目标平台的折叠键，使交叉打包时也能发现 Windows 大小写不敏感的目录冲突。
			// Use the target platform's folded key so cross-bundling still catches Windows
			// case-insensitive directory collisions.
			key := c.target.key(dir)
			if existing := c.files[key]; existing != nil {
				return fmt.Errorf("bundle path %q is both a file and a directory for %q", existing.Path, file.Path)
			}
			if previous := directories[key]; previous != "" && previous != dir {
				return fmt.Errorf("bundle directories %q and %q differ only in case", previous, dir)
			}
			directories[key] = dir
		}
	}
	return nil
}
