// Package bundle 根据实际装载依赖、资源声明和许可信息生成可迁移的应用发行目录，
// 按目标平台检查运行时文件。
//
// Package bundle builds relocatable application distribution directories from actual loader
// dependencies, declared assets, and license notices, validating runtime files per target platform.
package bundle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"kaede/internal/build"
	platformfs "kaede/internal/platform"
	"kaede/internal/toolchain"
)

// binaryInfo 保存从本机二进制格式提取的导入、装载搜索路径、库标识、glibc 版本需求及签名存在标志。
//
// binaryInfo stores imports, loader search paths, library identity, glibc version requirements,
// and code-signature presence extracted from a native binary image.
type binaryInfo struct {
	imports   []string // 直接动态依赖列表。Direct dynamic dependency names.
	search    []string // 装载搜索路径（如 ELF RPATH/RUNPATH）。Loader search paths (e.g. ELF RPATH/RUNPATH).
	identity  string   // 动态库标识（如 ELF DT_SONAME）。Shared library identity (e.g. ELF DT_SONAME).
	glibc     string   // 所需的最高 glibc 符号版本。Highest required glibc symbol version.
	signature bool     // 是否存在代码签名。Whether a code signature is present.
}

// bundledFile 将分发清单 bundle.json 需要的路径、摘要和检查元数据与复制时的本地来源关联起来。
// 带 JSON 标签的导出字段写入清单，小写字段仅在打包期间驻留内存。
//
// bundledFile pairs the path, digest, and inspection metadata emitted to bundle.json with the
// local source information used during copying. Exported fields with JSON tags are written to
// the manifest; unexported fields remain in memory only while bundling.
type bundledFile struct {
	Path          string   `json:"path"`                             // 分发目录内的正斜杠相对路径。Slash-separated path inside the bundle.
	SHA256        string   `json:"sha256"`                           // 文件内容 SHA-256 十六进制摘要。Hex-encoded SHA-256 content digest.
	Kind          string   `json:"kind,omitempty"`                   // 可选文件类别（如 asset）。Optional file kind (e.g. asset).
	Imports       []string `json:"imports,omitempty"`                // 随包解析的直接非系统依赖。Bundled non-system direct imports.
	SystemImports []string `json:"system_imports,omitempty"`         // 视为目标系统或宿主例外的导入。Imports treated as system or host-exception libraries.
	RequiredGLIBC string   `json:"required_glibc,omitempty"`         // 所需的最低 glibc 版本。Minimum required glibc version.
	CodeSignature bool     `json:"code_signature_present,omitempty"` // 二进制是否包含代码签名。Whether the binary carries a code signature.
	source        string                                             // 本地源文件规范路径。Canonical local source file path.
	info          binaryInfo                                         // 二进制检查元数据缓存。Cached binary inspection metadata.
	mode          os.FileMode                                        // 目标文件权限位。Destination file permission bits.
	asset         *bundleAssetSource                                 // 若为资源文件，保存受限根及身份。Confined root and identity for asset files.
}

// distribution 对应 bundle.json，记录入口、构建环境、分发状态和所有随附文件。
//
// distribution maps to bundle.json and records the entry point, build environment,
// distribution status, and all bundled files.
type distribution struct {
	Format    int           `json:"format"`    // 清单格式版本号。Manifest format version.
	Target    string        `json:"target"`    // 目标三元组。Target triple.
	Profile   string        `json:"profile"`   // 构建配置名称（如 debug/release）。Build profile name (e.g. debug/release).
	Toolchain string        `json:"toolchain"` // 工具链标识。Toolchain identifier.
	Status    string        `json:"status"`    // 分发状态（built/local-debug/local-toolchain）。Distribution status.
	Entry     string        `json:"entry"`     // 入口文件相对路径。Relative path of the entry executable.
	Files     []bundledFile `json:"files"`     // 按目标键排序的文件条目清单。Sorted list of bundled file entries.
}

// inputFile 限定候选文件及其允许解析到的目录范围，避免沿符号链接引入范围外的运行库。
//
// inputFile pairs a candidate file path with the directory boundary it may resolve within,
// preventing symlinks from pulling in runtime libraries outside the allowed scope.
type inputFile struct {
	path string // 候选文件路径。Candidate file path.
	root string // 允许解析的根目录边界。Allowed root directory boundary.
}

// closure 从应用入口出发按广度优先逐步扩展依赖闭包：
//   - products 与 runtimes 以目标平台键索引候选库，保留同名多候选以检测内容冲突；
//   - files 按目标平台键索引最终落盘路径；
//   - binaries 按规范化绝对路径缓存二进制解析结果；
//   - byName 按文件基名检测不同目录间的同名冲突；
//   - pending 保存尚待检查导入的二进制队列；
//   - usesRuntime 记录是否实际引入了工具链提供的运行库，用于强制校验工具链许可文件。
//
// closure expands the dependency closure breadth-first from the application entry point:
//   - products and runtimes index candidate libraries by target key, keeping multiple candidates to detect content conflicts;
//   - files indexes final destination paths by target key;
//   - binaries caches inspection results by canonical absolute path;
//   - byName detects basename collisions across directories;
//   - pending queues binaries whose imports still need inspection;
//   - usesRuntime records whether any toolchain runtime library was pulled in, enforcing toolchain license declarations.
type closure struct {
	target      platform
	manifest    distribution
	products    map[string][]inputFile
	runtimes    map[string][]inputFile
	files       map[string]*bundledFile
	binaries    map[string]*bundledFile
	byName      map[string]*bundledFile
	pending     []*bundledFile
	usesRuntime bool
}

// Create 组装应用发行目录，释放发布租约后返回入口的绝对路径。
// 需持续占用该版本时使用 CreateLeasedContext。
//
// Create assembles an application bundle, releases the publication lease, and returns the
// absolute path to the entry executable. Use CreateLeasedContext to keep the bundle pinned.
func Create(root, target string, product build.Product, tools *toolchain.Tools) (string, error) {
	file, release, err := CreateLeasedContext(context.Background(), root, target, product, tools)
	if err != nil {
		return "", err
	}
	return file, release()
}

// CreateLeasedContext 按目标平台和构建配置发布应用，返回入口绝对路径与释放函数。
// 使用方释放前，同名发布和整个分发目录的清理都不能替换正在使用的内容。
//
// CreateLeasedContext publishes an application for the given target and profile, returning
// the absolute entry path and a release function. While held, neither republishing the same
// name nor cleaning the dist directory may replace the active bundle.
func CreateLeasedContext(ctx context.Context, root, target string, product build.Product, tools *toolchain.Tools) (_ string, release func() error, resultErr error) {
	p, err := platformFor(target)
	if err != nil {
		return "", nil, err
	}
	// tools.Target 为空表示未限定目标的工具链，其余情况须与发布目标严格一致。
	// An empty tools.Target denotes an unscoped toolchain; otherwise it must match target exactly.
	if tools == nil || tools.Target != "" && tools.Target != target {
		return "", nil, fmt.Errorf("bundle: toolchain does not match target %q", target)
	}
	// 禁止 ".kaede-" 前缀，避免应用名或配置名与 publish 内部工作目录冲突。
	// Disallow the ".kaede-" prefix so application and profile names cannot collide with publish work directories.
	if !validLeaf(product.Name) || strings.HasPrefix(strings.ToLower(product.Name), ".kaede-") {
		return "", nil, fmt.Errorf("bundle: invalid application name %q", product.Name)
	}
	profile := product.Profile
	if profile == "" {
		profile = "debug"
	}
	if !validLeaf(profile) || strings.HasPrefix(strings.ToLower(profile), ".kaede-") {
		return "", nil, fmt.Errorf("bundle: invalid profile %q", profile)
	}
	// Windows 入口位于发行根目录，禁止占用清单文件名；Linux 入口统一放入 bin/。
	// Windows places the entry executable at the bundle root (reserving manifest filenames),
	// whereas Linux always places it under bin/.
	name := filepath.Base(product.Path)
	if !validLeaf(name) || p == windows && (strings.EqualFold(name, "bundle.json") || strings.EqualFold(name, "sbom.spdx.json")) {
		return "", nil, fmt.Errorf("bundle: invalid executable name %q", name)
	}
	if p == linux {
		name = path.Join("bin", name)
	}
	state := &closure{
		target:   p,
		manifest: distribution{Format: 1, Target: target, Profile: profile, Toolchain: tools.ID, Status: "built", Entry: name},
		products: make(map[string][]inputFile), runtimes: make(map[string][]inputFile),
		files: make(map[string]*bundledFile), binaries: make(map[string]*bundledFile),
		byName: make(map[string]*bundledFile),
	}
	// 调试版 MSVC 运行库只在本地开发时使用，单独标记状态，并避免改动调用方的工具链配置。
	// Debug MSVC runtimes are for local development only; mark status accordingly without
	// mutating the caller's toolchain configuration.
	if target == platformfs.MSVCTarget && product.CRT == "MDd" {
		state.manifest.Status = "local-debug"
		local := *tools
		local.RuntimeDirs = append(slices.Clone(tools.RuntimeDirs), tools.DebugRuntimeDirs...)
		tools = &local
	}
	// 先获取外层 dist.lock 共享租约；出错时由 defer 释放，成功时与内层应用锁一并交由调用方释放。
	// Acquire the outer shared dist.lock lease first; release it via defer on failure, or hand
	// both leases to the caller on success.
	base, releaseDist, err := distributionPath(ctx, root, target, profile)
	if err != nil {
		return "", nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, releaseDist())
		}
	}()
	dest := filepath.Join(base, product.Name)
	releaseProduct, err := publish(ctx, base, product.Name, func(stage string) error {
		if err := state.collect(root, product, tools); err != nil {
			return err
		}
		return state.write(ctx, stage, product)
	})
	if err != nil {
		return "", nil, fmt.Errorf("publish bundle %s: %w", dest, err)
	}
	// 按加锁逆序释放：先释放内层应用独占锁，再释放外层分发目录共享锁。
	// Release leases in reverse acquisition order: inner product exclusive lock, then outer shared dist lock.
	return filepath.Join(dest, filepath.FromSlash(name)), func() error {
		return errors.Join(releaseProduct(), releaseDist())
	}, nil
}

// RunEnvironment 清除会改变子进程动态库查找结果的宿主环境设置。Windows 重建系统搜索路径，
// Linux 去除加载器覆盖项。
//
// RunEnvironment strips host environment settings that alter dynamic library lookup in child
// processes, rebuilding a controlled system PATH on Windows and removing loader overrides on Linux.
func RunEnvironment(env []string, target string) []string {
	p, _ := platformFor(target)
	result := make([]string, 0, len(env))
	var root string
	// Windows 仅保留 SystemRoot 以供重建受控 PATH；Linux 移除会劫持动态装载的 LD_* 覆盖项。
	// Windows captures SystemRoot to rebuild a controlled PATH; Linux strips LD_* overrides that
	// could hijack dynamic loading.
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch p {
		case windows:
			if strings.EqualFold(key, "SystemRoot") {
				root = value
			}
			if strings.EqualFold(key, "PATH") {
				continue
			}
		case linux:
			switch key {
			case "LD_LIBRARY_PATH", "LD_PRELOAD", "LD_AUDIT":
				continue
			}
		}
		result = append(result, entry)
	}
	if p == windows {
		result = append(result, "PATH="+systemSearchPath(root))
	}
	return result
}

// collect 将入口、运行库及其传递导入加入分发集合，检查装载路径、部署基线和许可证来源。
//
// collect adds the entry point, runtime libraries, and their transitive imports to the bundle,
// validating loader search paths, deployment baselines, and license sources.
func (c *closure) collect(root string, product build.Product, tools *toolchain.Tools) error {
	// 本机 Linux 工具链可使用列出的宿主 C++ 运行库，清单仍明确记录这类导入。
	// 该例外不适用于发行工具链或其他宿主库。
	// Native host Linux toolchains may rely on the listed host C++ runtimes (still recorded in
	// the manifest). This exception does not apply to release toolchains or other host libraries.
	system := c.target.isSystem
	if c.target == linux && tools.HostGNU() {
		system = func(name string) bool {
			switch name {
			case "libstdc++.so.6", "libgcc_s.so.1", "libc++.so.1", "libc++abi.so.1", "libunwind.so.1":
				return true
			}
			return c.target.isSystem(name)
		}
	}
	appInput := inputFile{path: product.Path, root: filepath.Dir(product.Path)}
	// WASI 不使用原生共享库，入口模块和同名描述文件必须一起打包。
	// WASI does not use native shared libraries; bundle the entry module with its sibling JSON metadata.
	if c.target == wasi {
		if len(product.RuntimeFiles) != 0 || !strings.HasSuffix(c.manifest.Entry, ".wasm") {
			return fmt.Errorf("TARGET_UNSUPPORTED: WASI bundle requires a command module without native libraries")
		}
		for _, suffix := range []string{"", ".json"} {
			in := inputFile{path: product.Path + suffix, root: appInput.root}
			name, err := in.regular()
			if err != nil {
				return err
			}
			file, err := newBundledFile(name)
			if err != nil {
				return err
			}
			file.Path = c.manifest.Entry + suffix
			file.mode = 0644
			c.files[c.target.key(file.Path)] = file
		}
	} else if _, err := c.addBinary(c.manifest.Entry, appInput, true); err != nil {
		return err
	}
	// 登记项目声明的运行库：同时按磁盘基名与 ELF DT_SONAME 建索引，便于按实际依赖名匹配。
	// Index declared product runtimes under both their on-disk basename and ELF DT_SONAME so
	// imports match the actual loader dependency name.
	for _, filename := range product.RuntimeFiles {
		input := inputFile{path: filename, root: filepath.Dir(filename)}
		base := filepath.Base(filename)
		if !validLeaf(base) || system(base) {
			return fmt.Errorf("declared runtime %q would occupy a reserved or invalid name", filename)
		}
		name := c.runtimePath(base)
		file, err := c.addBinary(name, input, false)
		if err != nil {
			return err
		}
		c.indexProduct(base, input)
		if file.info.identity != "" {
			identity := path.Base(file.info.identity)
			if !validLeaf(identity) || system(identity) {
				return fmt.Errorf("runtime %s declares a reserved or invalid identity %q", filename, file.info.identity)
			}
			c.indexProduct(identity, input)
		}
	}
	if err := c.indexRuntimes(tools); err != nil {
		return err
	}
	// 解析导入时会向 pending 末尾追加新库。每轮重新读取长度，直到所有新发现的依赖都已检查。
	// Resolving imports appends newly discovered libraries to pending; re-check len(c.pending) each
	// iteration until every transitive dependency has been inspected.
	for i := 0; i < len(c.pending); i++ {
		file := c.pending[i]
		if err := c.target.validateBaseline(file, tools.CompilerTarget); err != nil {
			return err
		}
		if err := c.target.validateSearch(file); err != nil {
			return err
		}
		for _, dependency := range file.info.imports {
			if system(dependency) {
				// 命中宿主 GNU 例外（非标准系统基线库）时，将发行状态标记为依赖本地工具链。
				// When hitting a host GNU exception beyond the baseline system libs, mark the
				// distribution status as local-toolchain.
				if !c.target.isSystem(dependency) {
					c.manifest.Status = "local-toolchain"
				}
				file.SystemImports = append(file.SystemImports, dependency)
				continue
			}
			if err := c.resolve(dependency, file); err != nil {
				return fmt.Errorf("%s imports %q: %w", file.source, dependency, err)
			}
			file.Imports = append(file.Imports, dependency)
		}
	}
	for _, filename := range product.LicenseFiles {
		if err := c.addLicense("project", filename, filepath.Dir(filename), projectLicensePath(root, filename)); err != nil {
			return err
		}
	}
	// 仅在工具链实际贡献了随包运行库时强制要求声明许可文件，且所有路径必须留在 tools.Root 内。
	// Require toolchain license files only when the toolchain actually contributed bundled runtimes,
	// and confine all such files within tools.Root.
	if c.usesRuntime && len(tools.LicenseFiles) == 0 {
		return fmt.Errorf("toolchain %q supplies runtime libraries without declared license files", tools.ID)
	}
	for _, filename := range tools.LicenseFiles {
		relative, err := filepath.Rel(tools.Root, filename)
		if err != nil || !filepath.IsLocal(relative) {
			return fmt.Errorf("toolchain license %q is outside %q", filename, tools.Root)
		}
		if err := c.addLicense("toolchain", filename, tools.Root, relative); err != nil {
			return err
		}
	}
	return nil
}

// runtimePath 确定运行库相对于发行根目录的位置，Windows 与入口同级，Linux 放在 lib 中。
//
// runtimePath returns a runtime library's path relative to the bundle root: adjacent to the
// entry executable on Windows and inside lib/ on Linux.
func (c *closure) runtimePath(name string) string {
	if c.target == windows {
		return name
	}
	return path.Join("lib", name)
}

// indexProduct 将产品按目标平台的名称规则加入索引，允许同一库同时用磁盘名与装载名查找。
//
// indexProduct indexes a product runtime under the target platform's folding rules so the same
// library can be matched by both its on-disk name and its loader identity.
func (c *closure) indexProduct(name string, file inputFile) {
	key := c.target.key(name)
	c.products[key] = append(c.products[key], file)
}

// indexRuntimes 只索引工具链显式声明的运行库目录，保留所有同名候选供解析时核对内容。
//
// indexRuntimes indexes only directories explicitly declared by the toolchain, retaining all
// same-name candidates so content conflicts are caught during resolution.
func (c *closure) indexRuntimes(tools *toolchain.Tools) error {
	for _, dir := range tools.RuntimeDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read declared runtime directory %q: %w", dir, err)
		}
		// 若运行库目录在工具链根内，则允许符号链接解析到同一工具链根下的其他子目录。
		// When a runtime dir lies inside tools.Root, allow symlinks to resolve elsewhere within tools.Root.
		root := dir
		if tools.Root != "" && within(tools.Root, dir) {
			root = tools.Root
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !validLeaf(name) {
				continue
			}
			key := c.target.key(name)
			c.runtimes[key] = append(c.runtimes[key], inputFile{path: filepath.Join(dir, name), root: root})
		}
	}
	return nil
}

// resolve 根据引用方的装载规则定位直接依赖。逐项核对产品库和工具链库，
// 避免按搜索顺序掩盖同名冲突。
//
// resolve locates a direct dependency according to the importer's loader rules and checks every
// matching product and toolchain candidate so search order never hides same-name conflicts.
func (c *closure) resolve(dependency string, from *bundledFile) error {
	name, layout, err := c.target.location(dependency, from)
	if err != nil {
		return err
	}
	key := c.target.key(name)
	products, runtimes := c.products[key], c.runtimes[key]
	if len(products)+len(runtimes) == 0 {
		return errors.New("missing from declared product and toolchain runtime files")
	}
	// 逐个检查所有产品和工具链候选而不提前返回，使 addBinary 能捕获同名但内容不同的冲突。
	// Check every product and toolchain candidate without returning early so addBinary catches
	// same-name candidates with differing content.
	for _, file := range products {
		if _, err := c.addBinary(layout, file, false); err != nil {
			return err
		}
	}
	for _, file := range runtimes {
		if _, err := c.addBinary(layout, file, false); err != nil {
			return err
		}
	}
	// 只要产品未提供同名库，即认定该依赖由工具链运行库满足。
	// Whenever no product candidate supplies this name, mark the toolchain runtime as used.
	c.usesRuntime = c.usesRuntime || len(products) == 0
	return nil
}

// addBinary 登记入口或运行库，检查目标路径及文件名冲突。相同来源和摘要可复用解析结果，
// 新路径仍需检查其导入。
//
// addBinary registers the entry executable or a runtime library, checking destination and
// basename conflicts. Matching sources and digests reuse prior inspection results, while new
// paths still have their imports verified.
func (c *closure) addBinary(name string, input inputFile, isApp bool) (*bundledFile, error) {
	filename, err := input.regular()
	if err != nil {
		return nil, err
	}
	file, err := newBundledFile(filename)
	if err != nil {
		return nil, err
	}
	file.Path = name
	// 依次按分发路径和文件基名查重：禁止运行库覆盖入口，只允许摘要完全一致的副本复用同一名称。
	// Deduplicate by destination path and basename: forbid runtimes from colliding with the entry
	// point, and allow reuse only when SHA-256 digests match identically.
	key := c.target.key(name)
	if previous := c.files[key]; previous != nil {
		if previous.Path == c.manifest.Entry {
			return nil, fmt.Errorf("runtime %s conflicts with the entry point in %s", filename, previous.source)
		}
		return previous, sameContent(previous, file)
	}
	base := c.target.key(path.Base(name))
	if previous := c.byName[base]; previous != nil {
		if err := sameContent(previous, file); err != nil {
			return nil, err
		}
	}
	// 同一规范化路径且内容摘要未变时直接复用二进制解析结果。
	// Reuse cached binary inspection metadata when canonical path and digest are unchanged.
	if previous := c.binaries[filename]; previous != nil && previous.SHA256 == file.SHA256 {
		file.info = previous.info
	} else {
		file.info, err = c.target.inspect(filename, isApp)
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", filename, err)
		}
	}
	file.RequiredGLIBC, file.CodeSignature = file.info.glibc, file.info.signature
	if isApp && c.target != windows {
		file.mode = 0o755
	}
	c.files[key] = file
	c.byName[base] = file
	c.binaries[filename] = file
	c.pending = append(c.pending, file)
	return file, nil
}

// addLicense 将许可证按项目和工具链分别存放。无法表示为项目相对路径的文件使用摘要隔离，
// 防止同名覆盖。
//
// addLicense stores license notices under separate project and toolchain namespaces, isolating
// external licenses by content digest to prevent name collisions.
func (c *closure) addLicense(namespace, filename, sourceRoot, relative string) error {
	regular, err := (inputFile{path: filename, root: sourceRoot}).regular()
	if err != nil {
		return err
	}
	file, err := newBundledFile(regular)
	if err != nil {
		return err
	}
	if relative == "" {
		relative = filepath.Join("external", file.SHA256, filepath.Base(filename))
	}
	if !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("invalid license path %q", relative)
	}
	file.Path = path.Join("licenses", namespace, filepath.ToSlash(relative))
	key := c.target.key(file.Path)
	if previous := c.files[key]; previous != nil {
		return sameContent(previous, file)
	}
	c.files[key] = file
	return nil
}

// write 最后补齐资源并检查目录关系，按目标名称顺序复制，写入可选的物料清单，
// 再独占创建分发清单。
//
// write collects assets, validates directory relationships, copies all files in target-sorted
// order, emits the optional SBOM, and exclusively writes and syncs bundle.json.
func (c *closure) write(ctx context.Context, dir string, product build.Product) (resultErr error) {
	assetRoots := make(map[string]*os.Root)
	defer func() {
		for _, root := range assetRoots {
			resultErr = errors.Join(resultErr, root.Close())
		}
	}()
	// 收集完所有业务文件并排序落盘后再生成 SBOM，最后独占写出并同步 bundle.json。
	// Collect and copy all bundle files in sorted order before generating the SBOM, then
	// exclusively create and sync bundle.json last.
	if err := c.collectAssets(ctx, product.Assets, assetRoots); err != nil {
		return err
	}
	if err := c.validateBundleDirectories(); err != nil {
		return err
	}
	paths := make([]string, 0, len(c.files))
	for name := range c.files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		file := c.files[name]
		if err := file.copyTo(dir); err != nil {
			return err
		}
		c.manifest.Files = append(c.manifest.Files, *file)
	}
	if err := c.addSBOM(ctx, dir, product.SBOM); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c.manifest, "", "  ")
	if err != nil {
		return err
	}
	manifest, err := os.OpenFile(filepath.Join(dir, "bundle.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err = manifest.Write(append(data, '\n')); err != nil {
		return errors.Join(err, manifest.Close())
	}
	return errors.Join(manifest.Sync(), manifest.Close())
}

// copyTo 重新打开来源并独占创建目标，在复制过程中计算摘要，确保写出的字节仍与收集时一致。
//
// copyTo reopens the source, exclusively creates the destination, and hashes bytes while copying
// to confirm the written content still matches the digest recorded during collection.
func (file *bundledFile) copyTo(dir string) error {
	dest := filepath.Join(dir, filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	open := func() (*os.File, error) { return os.Open(file.source) }
	if file.asset != nil {
		open = file.asset.open
	}
	source, err := open()
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("bundle input %s is not a regular file", file.source)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, file.mode)
	if err != nil {
		return err
	}
	// 复制过程中同步计算 SHA-256，并在 Chmod、Sync、Close 后比对，捕获收集到写入期间的源文件修改。
	// Compute SHA-256 while copying and verify it after Chmod, Sync, and Close to catch source
	// modifications between collection and writing.
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, hash), source)
	if err == nil {
		err = out.Chmod(file.mode)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("bundle input changed while reading %s", file.source)
	}
	return nil
}

// regular 解析实际文件和允许的根目录，只接纳解析后仍在根内的普通文件。
//
// regular canonicalizes both the candidate file and its allowed root, accepting only regular
// files that remain confined within that root.
func (input inputFile) regular() (string, error) {
	filename, err := platformfs.CanonicalPath(input.path)
	if err != nil {
		return "", err
	}
	root, err := platformfs.CanonicalPath(input.root)
	if err != nil {
		return "", err
	}
	if !within(root, filename) {
		return "", fmt.Errorf("bundle input %s resolves outside declared directory %s", input.path, root)
	}
	info, err := os.Stat(filename)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("bundle input %s is not a regular file", filename)
	}
	return filename, nil
}

// newBundledFile 从路径打开并登记普通文件，返回后不继续持有源文件句柄。
//
// newBundledFile opens and records a regular file by path without retaining the file handle.
func newBundledFile(filename string) (*bundledFile, error) {
	source, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	return readBundledFile(source, filename)
}

// readBundledFile 使用已打开的句柄取得内容摘要与权限，
// 资源可借此复用先前经过身份检查的句柄。
//
// readBundledFile reads the SHA-256 digest and permission mode from an already-open file handle,
// allowing assets to reuse handles whose identity has already been verified.
func readBundledFile(source *os.File, filename string) (*bundledFile, error) {
	info, err := source.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("bundle input %s is not a regular file", filename)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, source); err != nil {
		return nil, err
	}
	return &bundledFile{SHA256: hex.EncodeToString(hash.Sum(nil)), source: filename, mode: info.Mode().Perm()}, nil
}

// sameContent 只允许内容摘要相同的来源共用一个分发名称，否则同时指出两个来源供诊断。
//
// sameContent allows two sources to share a bundle name only when their SHA-256 digests match,
// reporting both sources and digests on mismatch.
func sameContent(first, second *bundledFile) error {
	if first.SHA256 != second.SHA256 {
		return fmt.Errorf("conflicting bundle name %q: %s (%s) and %s (%s)", first.Path, first.source, first.SHA256, second.source, second.SHA256)
	}
	return nil
}

// within 用本地相对路径判断文件是否位于已解析的根目录中，避免字符串前缀误匹配。
//
// within checks via a local relative path whether filename resides inside root, avoiding false
// positives from plain string-prefix comparisons.
func within(root, filename string) bool {
	relative, err := filepath.Rel(root, filename)
	return err == nil && filepath.IsLocal(relative)
}

// projectLicensePath 为注册表或工作区中的许可证生成可迁移的分发路径。外部来源返回空串，
// 由调用方按摘要命名。
//
// projectLicensePath computes a relocatable bundle path for licenses located in registry source
// trees or the workspace, returning an empty string for external files so callers isolate them by digest.
func projectLicensePath(root, license string) string {
	// 注册表源码位于 sources/<宿主系统>/<64 位十六进制源码树摘要>/tree，许可证可能声明在其深层子目录中。
	// Registry sources live under sources/<host-os>/<64-hex-tree-digest>/tree, and licenses may be
	// declared inside nested subdirectories.
	for tree := filepath.Dir(license); tree != filepath.Dir(tree); tree = filepath.Dir(tree) {
		identity := filepath.Dir(tree)
		if filepath.Base(tree) == "tree" && filepath.Base(filepath.Dir(filepath.Dir(identity))) == "sources" {
			encoded := filepath.Base(identity)
			if digest, err := hex.DecodeString(encoded); err == nil && len(digest) == sha256.Size {
				rel, err := filepath.Rel(tree, license)
				if err == nil && filepath.IsLocal(rel) {
					return filepath.Join("registry", encoded, rel)
				}
			}
		}
	}
	if relative, err := filepath.Rel(root, license); err == nil && filepath.IsLocal(relative) {
		return filepath.Join("local", relative)
	}
	return ""
}

// validLeaf 检查名称是否为单个可移植文件名，排除目录分量、保留字符及末尾的点或空格。
//
// validLeaf reports whether name is a single portable filename, rejecting path separators,
// reserved characters, and trailing dots or spaces.
func validLeaf(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.IsLocal(name) &&
		!strings.ContainsAny(name, "/\\:\x00<>\"|?*") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}
