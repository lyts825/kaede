// local.go 负责发现、校验并打开宿主本机已安装的编译、归档与链接工具链。
// local.go discovers, validates, and opens locally installed compiler, archiver, and linker toolchains on the host.

package toolchain

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// Candidate 记录一套完整的本机编译、归档和链接工具。发现阶段按路径识别，
// 驱动参数由 kaede 决定，不接受项目或 PATH 中附带的参数。
// Candidate records a complete local set of compiler, archiver, and linker binaries identified by path;
// driver flags are controlled by kaede and never taken from project files or PATH entries.
type Candidate struct {
	// ID 由家族、目标和规范化工具路径生成短哈希，用于定位本机绑定而非内容摘要。
	// ID is a short hash of family, target, and canonical tool paths used to identify the binding rather than content.
	ID string `json:"id"`
	// Family 为工具链家族标识（gcc、clang、clang-msvc 或 msvc）。
	// Family identifies the toolchain family (gcc, clang, clang-msvc, or msvc).
	Family string `json:"family"`
	// Target 为该候选工具链产出的目标三元组。
	// Target is the target triple produced by this candidate toolchain.
	Target string `json:"target"`
	// CC、CXX、AR、Linker 均为已校验存在的绝对路径。
	// CC, CXX, AR, and Linker are verified absolute paths to existing executables.
	CC     string `json:"cc"`
	CXX    string `json:"cxx"`
	AR     string `json:"ar"`
	Linker string `json:"linker"`
}

// nativeFile 检查候选程序是否为非空常规文件。非 Windows 平台还要求至少存在一个执行权限位。
// nativeFile checks that path is a non-empty regular file and, off Windows, has at least one execute permission bit set.
func nativeFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 &&
		(runtime.GOOS == "windows" || info.Mode()&0111 != 0)
}

// paths 固定 C、C++、归档器和链接器的遍历顺序，
// 确保候选标识与后续内容摘要按相同次序处理工具。
// paths fixes the traversal order of C, C++, archiver, and linker so candidate identity and content digests match.
func (c Candidate) paths() []string { return []string{c.CC, c.CXX, c.AR, c.Linker} }

// identity 用工具家族、目标和四个规范化路径生成短标识。
// 原路径与解析链接后的路径都不得落在工程内，此标识只用于定位候选安装。
// identity derives a short identifier from family, target, and the four canonical paths.
// Neither raw nor symlink-resolved paths may lie inside the project directory.
func (c Candidate) identity(project, realProject string) (string, error) {
	// 用 NUL 分隔家族、目标和规范化工具路径，避免不同字段拼接产生哈希歧义。
	// Delimit family, target, and canonical paths with NUL bytes to avoid concatenation ambiguity in the hash.
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s", c.Family, c.Target)
	for _, p := range c.paths() {
		if !filepath.IsAbs(p) || !nativeFile(p) {
			return "", fmt.Errorf("compiler tool is missing or not executable: %q", p)
		}
		real, err := platform.CanonicalPath(p)
		if err != nil {
			return "", err
		}
		// 原始路径和解析符号链接后的真实路径都需排除工程目录，防止仓库通过链接夹带恶意编译器。
		// Reject paths inside the project both before and after symlink resolution to prevent repos from smuggling compilers.
		if compilerInside(project, p) || compilerInside(realProject, real) {
			return "", fmt.Errorf("cannot use compiler tool from the project directory: %q", p)
		}
		if runtime.GOOS == "windows" {
			real = strings.ToLower(real)
		}
		fmt.Fprintf(h, "\x00%s", real)
	}
	return fmt.Sprintf("%s-%x", c.Family, h.Sum(nil)[:8]), nil
}

// compilerInside 判断工具路径是否位于工程目录内。
// 未指定工程或工程本身是卷根时跳过这一层筛选。
// compilerInside reports whether path falls within project, skipping the check when project is empty or a filesystem root.
func compilerInside(project, path string) bool {
	if project == "" || filepath.Dir(project) == project {
		return false
	}
	// 使用 filepath.Rel + IsLocal 判定从属关系，避免 /proj 与 /proj2 之类的字符串前缀误判。
	// Use filepath.Rel and filepath.IsLocal to avoid false prefix matches like /proj vs /proj2.
	rel, err := filepath.Rel(project, path)
	return err == nil && filepath.IsLocal(rel)
}

// sameToolName 按宿主的名称比较规则匹配驱动，Windows 还接受大小写不同的等价名称。
// sameToolName compares driver names using host rules, matching case-insensitively on Windows.
func sameToolName(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
}

// compilerPreference 按 CC、CXX 与已识别驱动的匹配数评分。
// 环境变量可指定程序名或绝对路径，始终作为单个提示值处理，不按 shell 命令拆分。
// compilerPreference scores a candidate by how many of CC and CXX match its drivers.
// Hints may be a binary name or absolute path and are treated as single values without shell splitting.
func compilerPreference(c Candidate, cc, cxx string) int {
	matches := func(path, hint string) bool {
		if hint == "" {
			return false
		}
		if filepath.IsAbs(hint) {
			return sameToolName(path, filepath.Clean(hint))
		}
		name := filepath.Base(path)
		return sameToolName(name, hint) || runtime.GOOS == "windows" && sameToolName(name, hint+".exe")
	}
	score := 0
	if matches(c.CC, cc) {
		score++
	}
	if matches(c.CXX, cxx) {
		score++
	}
	return score
}

// Discover 按稳定顺序查找本机安装，不递归扫描用户目录，也不运行候选编译器来识别类型。
// Discover searches local installations in a stable order without recursing user directories or executing candidate compilers.
func Discover(ctx context.Context, project string) ([]Candidate, error) {
	return discover(ctx, project, "")
}

// DiscoverAt 将结果限制为 C 或 C++ 驱动路径与指定值匹配的完整工具组合，
// 仍执行常规路径和来源检查。
// DiscoverAt restricts discovery to complete tool sets whose C or C++ driver matches path,
// still enforcing all standard path and origin checks.
func DiscoverAt(ctx context.Context, project, path string) ([]Candidate, error) {
	return discover(ctx, project, path)
}

// discover 合并环境变量、PATH、平台常用目录和 Visual Studio 候选。先按用户偏好稳定排序，
// 再按规范路径标识去重。
// discover combines env hints, PATH, standard platform directories, and Visual Studio candidates,
// stably sorts by user preference, and deduplicates by canonical ID.
func discover(ctx context.Context, project, path string) ([]Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject := ""
	if project != "" {
		var err error
		realProject, err = platform.CanonicalPath(project)
		if err != nil {
			return nil, err
		}
	}
	cc, cxx := os.Getenv("CC"), os.Getenv("CXX")
	var dirs []string
	// 候选目录顺序：绝对且非 UNC 的 CC/CXX 所在目录 -> PATH -> 平台常见安装目录。
	// Candidate directory order: absolute non-UNC CC/CXX dirs -> PATH -> standard platform installation dirs.
	for _, file := range []string{cc, cxx} {
		if filepath.IsAbs(file) && !strings.HasPrefix(file, "\\\\") {
			dirs = append(dirs, filepath.Dir(file))
		}
	}
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	dirs = append(dirs, localToolDirs()...)
	// 显式指定目标路径（DiscoverAt）时仅扫描该驱动所在目录。
	// When an explicit path is requested (DiscoverAt), inspect only that driver's directory.
	if path != "" {
		dirs = []string{filepath.Dir(path)}
	}
	var result []Candidate
	seen := map[string]bool{}
	add := func(c Candidate) {
		if path != "" && !sameToolName(c.CC, path) && !sameToolName(c.CXX, path) {
			return
		}
		id, err := c.identity(project, realProject)
		if err != nil {
			return
		}
		c.ID = id
		result = append(result, c)
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 跳过相对路径与 UNC 网络共享路径，避免搜索结果依赖工作目录或触发慢速远程访问。
		// Skip relative and UNC network paths so discovery neither depends on cwd nor triggers slow remote probes.
		if !filepath.IsAbs(dir) || strings.HasPrefix(dir, "\\\\") {
			continue
		}
		dir = filepath.Clean(dir)
		key := dir
		if runtime.GOOS == "windows" {
			key = strings.ToLower(dir)
		}
		if seen[key] || compilerInside(project, dir) {
			continue
		}
		seen[key] = true
		for _, candidate := range compilerPairs(dir) {
			add(candidate)
		}
	}
	if runtime.GOOS == "windows" {
		for _, candidate := range studioCandidates(ctx) {
			add(candidate)
		}
	}
	if cc != "" || cxx != "" {
		slices.SortStableFunc(result, func(a, b Candidate) int {
			return compilerPreference(b, cc, cxx) - compilerPreference(a, cc, cxx)
		})
	}
	// 同一驱动可能同时有版本名和链接别名。排序后保留排在前面的写法，使用户选中的名称优先。
	// 此处复用 seen 对 c.ID 去重：ID 形如 "<family>-<16hex>"，不会与上面的绝对目录路径键冲突。
	// A driver may appear under both versioned and symlinked names; keep the earliest after sorting so user preferences win.
	// Reusing seen for c.ID is safe because IDs look like "<family>-<16hex>" and cannot collide with absolute directory keys.
	result = slices.DeleteFunc(result, func(c Candidate) bool {
		duplicate := seen[c.ID]
		seen[c.ID] = true
		return duplicate
	})
	return result, ctx.Err()
}

// compilerName 识别带目标前缀或版本后缀的驱动名。由同一个匹配结果构造 C++ 驱动路径，
// 避免混用不同版本的安装。
// 捕获组依次为：1) 可选目标三元组前缀；2) 家族 gcc 或 clang；3) 可选数字/点分版本后缀。
// compilerName matches driver names with optional target prefixes or version suffixes so the paired C++ driver is derived from the same match.
// Capture groups: 1) optional target triple prefix; 2) family (gcc or clang); 3) optional numeric/dotted version suffix.
var compilerName = regexp.MustCompile(`^((?:x86_64-(?:w64-mingw32|linux-gnu)-)?)(gcc|clang)(-[0-9]+(?:\.[0-9]+)*)?$`)

// compilerPairs 在候选目录中配对 GCC 或 Clang 驱动，并为每一对找到可用的归档器和链接器。
// 任一工具缺失即跳过该组合。
// compilerPairs pairs GCC or Clang drivers in dir with matching archivers and linkers, skipping any incomplete tuple.
func compilerPairs(dir string) []Candidate {
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
		// Windows 只暂存具有明确安装根的工具链，不能把任意 PATH 目录整体当作 MinGW 前缀。
		// On Windows, accept only toolchains with a clear install root rather than treating arbitrary PATH dirs as MinGW prefixes.
		if !strings.EqualFold(filepath.Base(dir), "bin") {
			return nil
		}
		prefix := filepath.Dir(dir)
		if filepath.Dir(prefix) == prefix {
			return nil
		}
		if !hasMinGWHeaders(prefix) {
			if c, ok := standaloneLLVM(dir); ok {
				return []Candidate{c}
			}
			return nil
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := []string{"gcc", "clang"}
	for _, entry := range entries {
		name := entry.Name()
		if runtime.GOOS == "windows" {
			name = strings.ToLower(name)
		}
		if strings.HasSuffix(name, suffix) {
			name = strings.TrimSuffix(name, suffix)
			if name != "gcc" && name != "clang" && compilerName.MatchString(name) {
				names = append(names, name)
			}
		}
	}
	var found []Candidate
	for _, name := range names {
		match := compilerName.FindStringSubmatch(name)
		if match == nil {
			continue
		}
		prefix, family, version := match[1], match[2], match[3]
		// 带目标前缀的驱动必须与当前宿主平台一致，避免误把交叉编译器识别为本机工具。
		// Target-prefixed drivers must match the host platform so cross-compilers are not mistaken for native tools.
		if prefix != "" && (runtime.GOOS == "windows") != strings.Contains(prefix, "mingw") {
			continue
		}
		cxx := "g++"
		if family == "clang" {
			cxx = "clang++"
		}
		// 沿用同一 prefix 和 version 推导 C++ 驱动，防止混用不同版本的 gcc/g++ 或 clang/clang++。
		// Reuse the same prefix and version for the C++ driver to avoid mixing mismatched versions.
		c := Candidate{Family: family, Target: HostTarget(), CC: filepath.Join(dir, name+suffix), CXX: filepath.Join(dir, prefix+cxx+version+suffix)}
		if !nativeFile(c.CC) || !nativeFile(c.CXX) {
			continue
		}
		// 优先采用驱动所在目录的配套工具。非 Windows 安装还可从固定系统目录补齐归档器和链接器。
		// Prefer sibling tools beside the driver; off Windows, fall back to fixed system directories for AR and linker.
		find := func(options ...string) string {
			for _, base := range []string{dir, "/usr/bin", "/bin"} {
				if base != dir && runtime.GOOS == "windows" {
					break
				}
				for _, option := range options {
					path := filepath.Join(base, option+suffix)
					if nativeFile(path) {
						return path
					}
				}
			}
			return ""
		}
		// Clang 优先匹配同版本 LLVM 工具再回退到 GNU 工具；GCC 优先匹配带前缀或常规 GNU 工具。
		// Clang prefers matching LLVM tools before GNU fallbacks; GCC prefers prefixed or standard GNU tools.
		if family == "clang" {
			c.AR = find("llvm-ar"+version, "llvm-ar", prefix+"ar", "ar")
			c.Linker = find("ld.lld"+version, "ld.lld", prefix+"ld", "ld")
		} else {
			c.AR = find(prefix+"ar", "ar", prefix+"gcc-ar"+version, "gcc-ar")
			c.Linker = find(prefix+"ld", "ld")
		}
		if c.AR != "" && c.Linker != "" {
			found = append(found, c)
		}
	}
	return found
}

// standaloneLLVM 检查能否将独立 LLVM 与另行安装的 Visual C++ 工具集及 SDK 组合。
// 除 Clang 外仍须同时具备归档器和 COFF 链接器。
// standaloneLLVM checks whether a standalone LLVM install can pair with a separately installed Visual C++ toolset and SDK.
// Both the archiver and COFF linker must be present alongside clang.exe.
func standaloneLLVM(bin string) (Candidate, bool) {
	c := Candidate{Family: "clang-msvc", Target: platform.MSVCTarget,
		CC: filepath.Join(bin, "clang.exe"), CXX: filepath.Join(bin, "clang.exe"),
		AR: filepath.Join(bin, "llvm-ar.exe"), Linker: filepath.Join(bin, "lld-link.exe")}
	return c, nativeFile(c.CC) && nativeFile(c.AR) && nativeFile(c.Linker)
}

// hasMinGWHeaders 查找几种常见目录布局中的 _mingw.h，用以区分 MinGW 前缀和独立 LLVM 安装。
// hasMinGWHeaders checks common layouts for _mingw.h to distinguish a MinGW prefix from a standalone LLVM install.
func hasMinGWHeaders(prefix string) bool {
	for _, rel := range []string{"include/_mingw.h", "x86_64-w64-mingw32/include/_mingw.h", "x86_64-w64-windows-gnu/include/_mingw.h"} {
		if info, err := os.Stat(filepath.Join(prefix, rel)); err == nil && info.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// OpenLocal 每次打开都重新核对已绑定的路径。绑定记录不能注入命令参数，
// 改变 PATH 顺序也不会替换已选程序。
// OpenLocal re-verifies bound tool paths on every open; binding records cannot inject flags,
// and changing PATH order will not substitute selected binaries.
func OpenLocal(ctx context.Context, cache, project string, c Candidate) (*Tools, error) {
	return OpenLocalSnapshot(ctx, cache, project, c, false)
}

// OpenLocalSnapshot 重新验证工具组合并生成内容身份。MSVC 可按 repair 要求重建私有快照，
// 宿主安装保持不变。
// OpenLocalSnapshot revalidates a candidate tuple and computes its content identity.
// For MSVC, repair rebuilds the managed private snapshot without modifying the host install.
func OpenLocalSnapshot(ctx context.Context, cache, project string, c Candidate, repair bool) (*Tools, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	realProject, err := platform.CanonicalPath(project)
	if err != nil {
		return nil, err
	}
	id, err := c.identity(project, realProject)
	if err != nil {
		return nil, err
	}
	if id != c.ID {
		return nil, fmt.Errorf("compiler path changed: %s", c.ID)
	}
	if c.Target == platform.MSVCTarget {
		t, err := openStudio(ctx, cache, c, repair)
		if err != nil {
			return nil, err
		}
		t.Local = &c
		return t, nil
	}
	// 非 MSVC 目标需重新发现同目录组合并要求完全相等，确保配套的归档器和链接器未被替换。
	// For non-MSVC targets, rediscover the sibling tuple and require exact equality so AR and linker cannot be swapped.
	if c.Target != HostTarget() || !slices.ContainsFunc(compilerPairs(filepath.Dir(c.CC)), func(item Candidate) bool {
		item.ID = id
		return c == item
	}) {
		return nil, fmt.Errorf("local compiler combination changed: %s", c.CC)
	}
	// 候选 ID 只描述安装位置。本次使用的工具链摘要还包括每个工具的路径与实际内容，
	// 以识别原地更新并使关联构建缓存失效。
	// The candidate ID only identifies location; the runtime digest also hashes each tool's path and contents
	// to detect in-place upgrades and invalidate dependent build caches.
	h := sha256.New()
	fmt.Fprintf(h, "kaede-local-v1\x00%s", id)
	for _, p := range c.paths() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sum := sha256.New()
		_, err = io.Copy(sum, file)
		file.Close()
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(h, "\x00%s\x00%x", p, sum.Sum(nil))
	}
	t := &Tools{Local: &c, Root: filepath.Dir(c.CC), ID: fmt.Sprintf("%x", h.Sum(nil)), Target: c.Target, CompilerTarget: c.Target,
		Flavor: c.Family, CC: c.CC, CXX: c.CXX, AR: c.AR, Linker: c.Linker}
	// Windows 下工具位于 <prefix>/bin，因此 Root 需上移一级作为 sysroot。
	// On Windows, binaries live under <prefix>/bin, so move Root up one level to act as sysroot.
	if runtime.GOOS == "windows" {
		t.Root = filepath.Dir(t.Root)
		if c.Family == "clang" {
			t.CCArgs = []string{"--target=" + platform.WindowsTarget, "--sysroot=" + t.Root, "-no-canonical-prefixes", "-fintegrated-cc1", "-gen-reproducer=off"}
			t.CXXArgs = slices.Clone(t.CCArgs)
		}
	}
	return t, nil
}
