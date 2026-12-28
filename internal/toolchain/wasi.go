// wasi.go 管理 WASI 与 WASI-threads SDK 的内嵌规格、获取/下载、解包、完整性校验和租约打开。
// Manages embedded specs, acquisition/download, extraction, manifest verification, and leased opening for WASI and WASI-threads SDKs.

package toolchain

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"kaede/internal/platform"
)

// wasiSpec 固定各宿主的 SDK 归档摘要、目标选择规则及安装清单身份。
// Embeds pinned per-host SDK archive digests, target selection rules, and manifest identities.
//
//go:embed wasi.json
var wasiSpec []byte

// wasiLicenses 保存随 SDK 安装的许可文件，解包前逐一核对其内嵌摘要。
// Embeds license notice files installed with the SDK; each digest is verified before extraction.
//
//go:embed wasi-licenses
var wasiLicenses embed.FS

// wasiArchive 固定当前宿主使用的压缩包和工具重命名规则。
// 单线程与多线程目标各有独立的安装文件数与清单摘要。
// Pins the host-specific archive and tool rename map; single-threaded and threads targets have separate file counts and manifest digests.
type wasiArchive struct {
	// Tools 将归档内相对工具路径重命名为安装目录中的统一路径（如 bin/clang）。
	// Tools maps archive-relative tool paths to canonical installed paths (e.g. bin/clang).
	Tools    map[string]string
	Filename string
	Size     int64
	SHA256   string
	// Index 与 Count 为单线程 wasi 目标的安装文件清单 SHA-256 及文件总数。
	// Index and Count are the manifest SHA-256 and file count for the single-threaded wasi target.
	Index string `json:"index_sha256"`
	Count int
	// ThreadsIndex 与 ThreadsCount 为多线程 wasi-threads 目标的独立清单摘要与文件总数。
	// ThreadsIndex and ThreadsCount are the separate manifest digest and file count for wasi-threads.
	ThreadsIndex string `json:"threads_index_sha256"`
	ThreadsCount int    `json:"threads_count"`
}

// wasiRelease 描述一版 SDK 的目标、编译器参数、文件选择规则、许可材料及各宿主对应的归档。
// Describes a WASI SDK release including target, compiler triple, extraction rules, licenses, and per-host archives.
type wasiRelease struct {
	Version, Target string
	Compiler        string `json:"compiler_target"`
	// Include 与 ThreadsInclude 为解包白名单（精确路径或以 "/" 结尾的目录前缀）。
	// Include and ThreadsInclude are extraction allowlists (exact paths or directory prefixes ending in "/").
	Include        []string
	ThreadsInclude []string `json:"threads_include"`
	Licenses       map[string]struct{ SHA256, URL string }
	Hosts          map[string]wasiArchive
}

// wasiPackage 按运行 kaede 的宿主选择归档，再按目标选择编译器目标、解包范围与校验清单。
// Selects the archive for the running host, then chooses compiler target, include allowlist, and verification manifest for target.
func wasiPackage(target string) (wasiRelease, wasiArchive) {
	var spec wasiRelease
	if err := json.Unmarshal(wasiSpec, &spec); err != nil {
		return spec, wasiArchive{}
	}
	pin := spec.Hosts[runtime.GOOS+"-"+runtime.GOARCH]
	// 线程版系统根与原有库必须分开。保留原单线程清单身份，使已安装的单线程 SDK 仍可复用。
	// Keep the threads sysroot distinct while preserving the single-threaded manifest identity so existing installs remain reusable.
	if target == platform.WASIThreadsTarget {
		spec.Target, spec.Compiler = target, target
		spec.Include = spec.ThreadsInclude
		pin.Index, pin.Count = pin.ThreadsIndex, pin.ThreadsCount
	}
	return spec, pin
}

// DigestForTarget 返回目标对应的缓存身份。WASI 使用选定文件集的索引摘要，
// 普通发行版使用归档摘要，MSVC 需等宿主快照生成后才能确定。
// Returns the cache identity digest for target: manifest digest for WASI, archive digest for standard releases, or empty for MSVC until snapshot build.
func DigestForTarget(target string) string {
	if platform.IsWASI(target) {
		_, pin := wasiPackage(target)
		return pin.Index
	}
	if target == platform.MSVCTarget {
		return ""
	}
	return distributionFor(target).digest
}

// read 优先读取 KAEDE_WASI_SDK 或程序旁的归档。仅默认位置缺失且允许下载时才联网。
// 返回前核实长度与摘要并回到文件开头，布尔值表示调用方是否需要删除临时文件。
// Prefers KAEDE_WASI_SDK or a sibling archive beside the executable, downloading only when absent and allowed.
// Verifies size and SHA-256, seeks to start, and returns true if the caller must remove a temporary download file.
func (pin wasiArchive) read(ctx context.Context, version, target string, download bool) (*os.File, bool, error) {
	source := os.Getenv("KAEDE_WASI_SDK")
	explicit := source != ""
	if !explicit {
		exe, err := os.Executable()
		if err != nil {
			return nil, false, err
		}
		source = filepath.Join(filepath.Dir(exe), pin.Filename)
	}
	var in io.ReadCloser
	file, err := os.Open(source)
	switch {
	case err == nil:
		in = file
	// 显式指定 KAEDE_WASI_SDK 或非“默认位置不存在”类错误，均不回退到联网下载。
	// Never fall back to downloading when KAEDE_WASI_SDK is set explicitly or the error is not ErrNotExist.
	case explicit || !download || !errors.Is(err, os.ErrNotExist):
		return nil, false, fmt.Errorf("TOOLCHAIN_MISSING: set KAEDE_WASI_SDK to %s or run kaede fetch --target %s: %w", pin.Filename, target, err)
	default:
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://github.com/WebAssembly/wasi-sdk/releases/download/wasi-sdk-"+version+"/"+pin.Filename, nil)
		if err != nil {
			return nil, false, err
		}
		resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, false, fmt.Errorf("TOOLCHAIN_MISSING: %s: %s", pin.Filename, resp.Status)
		}
		in = resp.Body
	}
	// 本地文件直接复用原句柄，下载数据边计算摘要边写入临时文件，
	// 避免峰值内存随 SDK 归档大小增长。
	// Reuse the handle for local files; stream downloads to a temp file while hashing to bound peak memory.
	var data *os.File
	if file != nil {
		data = file
	} else {
		defer in.Close()
		data, err = os.CreateTemp("", "kaede-sdk-*.tar.gz")
		if err != nil {
			return nil, false, err
		}
	}
	// 后续任意校验或 Seek 失败时清理句柄，且仅删除本函数创建的下载临时文件。
	// Clean up on any subsequent error, deleting only temp files created by this download path.
	defer func() {
		if err != nil {
			_ = data.Close()
			if file == nil {
				_ = os.Remove(data.Name())
			}
		}
	}()
	h := sha256.New()
	var dest io.Writer = h
	if file == nil {
		dest = io.MultiWriter(data, h)
	}
	// 多读 1 字节上限以检测超出预期大小的归档流。
	// Allow one extra byte in LimitReader to detect oversized archives.
	n, err := io.Copy(dest, io.LimitReader(in, pin.Size+1))
	if err != nil {
		return nil, false, err
	}
	if n != pin.Size || fmt.Sprintf("%x", h.Sum(nil)) != pin.SHA256 {
		err = fmt.Errorf("%w: archive %s differs from the pinned release", ErrUntrusted, pin.Filename)
		return nil, false, err
	}
	_, err = data.Seek(0, io.SeekStart)
	return data, file == nil, err
}

// selected 以完整名称匹配单个文件，以带尾斜杠的规则匹配目录下的所有成员。
// Matches single files by exact name and directory subtrees by rules ending with "/".
func (spec wasiRelease) selected(name string) bool {
	for _, rule := range spec.Include {
		if name == rule || strings.HasSuffix(rule, "/") && strings.HasPrefix(name, rule) {
			return true
		}
	}
	return false
}

// unpack 将核实过的许可文件、选定工具和目标系统根解到暂存区。只提取允许的常规文件，
// 按宿主映射重命名工具并拒绝重复写入。
// Extracts verified licenses, selected tools, and target sysroot into stage, accepting only allowlisted regular files and rejecting overwrites.
func (spec wasiRelease) unpack(ctx context.Context, stage string, data io.Reader, pin wasiArchive) error {
	write := func(name string, r io.Reader) error {
		if !validPath(name) {
			return fmt.Errorf("%w: invalid WASI SDK path %s", ErrUntrusted, name)
		}
		dest := filepath.Join(stage, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		mode := fs.FileMode(0644)
		if strings.HasPrefix(name, "bin/") {
			mode = 0755
		}
		// O_CREATE|O_EXCL 拒绝归档中出现重复条目或意外覆盖已有文件。
		// O_CREATE|O_EXCL rejects duplicate archive entries and prevents unintended overwrites.
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, r)
		return errors.Join(err, out.Close())
	}
	// 先落盘并校验随二进制内嵌的许可文件摘要。
	// Write and verify embedded license notices first.
	for name, info := range spec.Licenses {
		body, err := wasiLicenses.ReadFile("wasi-licenses/" + name)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != info.SHA256 {
			return fmt.Errorf("%w: missing or modified WASI notice %q", ErrUntrusted, name)
		}
		if err := write("licenses/"+name, bytes.NewReader(body)); err != nil {
			return err
		}
	}
	decoded, err := gzip.NewReader(data)
	if err != nil {
		return err
	}
	defer decoded.Close()
	archive := tar.NewReader(decoded)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		// 剥离官方 SDK 压缩包的顶层版本目录名，仅提取白名单或工具映射表中的常规文件。
		// Strip the top-level version directory from the official archive and extract only allowlisted or mapped tool regular files.
		_, name, _ := strings.Cut(item.Name, "/")
		dest, tool := pin.Tools[name]
		if item.Typeflag == tar.TypeReg && (tool || spec.selected(name)) {
			if tool {
				name = dest
			}
			if err := write(name, archive); err != nil {
				return err
			}
		}
	}
}

// verify 单独验证解包后的完整文件清单。压缩包摘要不涵盖安装后的改动，
// 枚举全部文件还能发现搜索路径中新加入的内容。
// Independently verifies the full extracted file manifest so post-install edits or stray files in search paths are detected.
func (pin wasiArchive) verify(ctx context.Context, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// 各文件可以并行计算摘要，最终必须按规范路径排序。依据可信文件数预分配并限制条目数量，
	// 保证发送给工作协程的元素地址在追加时保持有效。
	// Preallocate to pin.Count and cap entries so element pointers sent to workers stay valid while appending; sort after Wait.
	// entry 保存单个 SDK 文件的相对路径、元数据以及并发计算得到的 SHA-256 摘要。
	// entry holds one SDK file's relative path, metadata, and concurrently computed SHA-256 digest.
	type entry struct {
		name string
		info fs.FileInfo
		sum  [sha256.Size]byte
	}
	rows := make([]entry, 0, pin.Count)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	workers := min(8, runtime.GOMAXPROCS(0), pin.Count)
	tasks := make(chan *entry, 2*workers)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			h := sha256.New()
			buffer := make([]byte, 128<<10)
			for row := range tasks {
				if ctx.Err() != nil {
					return
				}
				f, err := openRegular(root, filepath.FromSlash(row.name), row.info)
				if err != nil {
					cancel(err)
					return
				}
				h.Reset()
				stream := &boundedStream{ctx: ctx, source: f, limit: row.info.Size()}
				n, err := io.CopyBuffer(h, stream, buffer)
				if err = errors.Join(err, f.Close()); err != nil {
					cancel(err)
					return
				}
				if n != row.info.Size() {
					cancel(fmt.Errorf("%w: changed SDK file %s", ErrUntrusted, row.name))
					return
				}
				h.Sum(row.sum[:0])
			}
		})
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == readyName || name == leaseName {
			return nil
		}
		if !d.Type().IsRegular() || !validPath(name) || len(rows) >= pin.Count {
			return fmt.Errorf("%w: unrecognized SDK file %s", ErrUntrusted, name)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rows = append(rows, entry{name: name, info: info})
		select {
		case tasks <- &rows[len(rows)-1]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err != nil {
		cancel(err)
	}
	close(tasks)
	group.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	// 所有工作协程完成后才能移动切片中的元素。按发布端相同的顺序和行格式组合路径与文件摘要。
	// Sort only after all workers finish, then hash lines in the exact release format "<sha256>  <path>\n".
	slices.SortFunc(rows, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	hash := sha256.New()
	for _, row := range rows {
		fmt.Fprintf(hash, "%x  %s\n", row.sum, row.name)
	}
	if actual := fmt.Sprintf("%x", hash.Sum(nil)); len(rows) != pin.Count || actual != pin.Index {
		return fmt.Errorf("%w: WASI SDK %s (%d files) does not match %s", ErrUntrusted, actual, len(rows), pin.Index)
	}
	return nil
}

// installWASI 仅在安装位置确实不存在时首次安装。已存在但不完整的目录交给显式修复流程处理。
// Performs initial installation only when root does not exist; existing incomplete directories require explicit repair.
func installWASI(ctx context.Context, root string, spec wasiRelease, pin wasiArchive, download bool, progress func(InstallEvent)) error {
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: incomplete WASI SDK %s", ErrUntrusted, root)
	}
	return replaceWASI(ctx, root, spec, pin, download, false, progress)
}

// replaceWASI 在目标同级目录暂存、解包并验证文件清单，写入两个身份标记后发布。
// 仅对本次下载创建的临时归档负责删除。
// Stages, unpacks, and verifies the manifest in a sibling directory, writes both markers, and atomically publishes; removes only downloaded temp files.
func replaceWASI(ctx context.Context, root string, spec wasiRelease, pin wasiArchive, download, hasDest bool, progress func(InstallEvent)) error {
	start := time.Now()
	if progress != nil {
		progress(InstallEvent{Target: spec.Target, Flavor: "wasi-sdk", External: true, Total: pin.Count})
	}
	data, temporary, err := pin.read(ctx, spec.Version, spec.Target, download)
	if err != nil {
		return err
	}
	defer func() {
		_ = data.Close()
		if temporary {
			_ = os.Remove(data.Name())
		}
	}()
	stage, err := os.MkdirTemp(filepath.Dir(root), ".wasi-")
	if err != nil {
		return err
	}
	defer platform.RemoveAll(stage)
	if err := spec.unpack(ctx, stage, data, pin); err != nil {
		return err
	}
	if err := pin.verify(ctx, stage); err != nil {
		return err
	}
	// 先写入绑定清单摘要的租约与完成标记，再通过 PublishDirectory 原子切换至正式目录。
	// Write manifest-bound lease and completion markers before atomically swapping into root via PublishDirectory.
	for _, name := range []string{leaseName, readyName} {
		if err := platform.WriteFile(filepath.Join(stage, name), []byte(pin.Index+"\n"), 0600); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := platform.PublishDirectory(stage, root, root+".previous", hasDest); err != nil {
		return err
	}
	if progress != nil {
		progress(InstallEvent{Target: spec.Target, Flavor: "wasi-sdk", External: true, Files: pin.Count, Total: pin.Count, Done: true, Duration: time.Since(start)})
	}
	return nil
}

// OpenWASI 在读租约下复核 SDK，缺失时尝试独占安装。只有显式允许在线获取时才能联网，
// 成功后由返回的工具对象保留租约。
// Verifies the WASI SDK under a shared lease, installing exclusively when absent (downloading only when allowed); returns Tools holding the lease.
func OpenWASI(ctx context.Context, cache, target string, download bool, progress func(InstallEvent)) (*Tools, error) {
	spec, pin := wasiPackage(target)
	if !validDigest(pin.Index) || !platform.IsWASI(target) || spec.Target != target || cache == "" || len(spec.Licenses) == 0 {
		return nil, fmt.Errorf("TARGET_UNSUPPORTED: WASI SDK on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	root, err := filepath.Abs(filepath.Join(cache, "toolchains", pin.Index))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0700); err != nil {
		return nil, err
	}
	for {
		release, err := platform.LeaseFile(ctx, root+".lock", platform.SharedLease)
		if err != nil {
			return nil, err
		}
		if published(root, pin.Index) {
			if err := pin.verify(ctx, root); err != nil {
				return nil, errors.Join(err, release())
			}
			now := time.Now()
			_ = os.Chtimes(filepath.Join(root, readyName), now, now)
			suffix := ""
			if runtime.GOOS == "windows" {
				suffix = ".exe"
			}
			bin := func(name string) string { return filepath.Join(root, "bin", name+suffix) }
			var licenses []string
			for _, name := range slices.Sorted(maps.Keys(spec.Licenses)) {
				licenses = append(licenses, filepath.Join(root, "licenses", filepath.FromSlash(name)))
			}
			// 显式固定 sysroot 与 Clang 23 资源目录；多线程目标额外追加 -pthread。
			// Pin sysroot and the Clang 23 resource directory explicitly; append -pthread for the threads target.
			driver := []string{"--target=" + spec.Compiler, "--sysroot=" + filepath.Join(root, "share", "wasi-sysroot"), "-resource-dir=" + filepath.Join(root, "lib", "clang", "23"), "-no-canonical-prefixes", "-fintegrated-cc1"}
			if target == platform.WASIThreadsTarget {
				driver = append(driver, "-pthread")
			}
			// WASI C++ 驱动默认禁用异常与 RTTI，匹配随 wasi-sdk 分发的运行库构建选项。
			// Disable C++ exceptions and RTTI by default to match the runtime libraries shipped with wasi-sdk.
			return &Tools{Root: root, ID: pin.Index, Target: spec.Target, Flavor: "wasi-sdk", Version: spec.Version, CompilerTarget: spec.Compiler,
				CC: bin("clang"), CXX: bin("clang"), AR: bin("llvm-ar"), Linker: bin("wasm-ld"), CCArgs: driver, LicenseFiles: licenses,
				CXXArgs: append([]string{"--driver-mode=g++", "-fno-exceptions", "-fno-rtti"}, driver...), release: release}, nil
		}
		if err := release(); err != nil {
			return nil, err
		}
		// 释放读锁后尝试独占安装，拿不到写锁就稍后回到读锁检查，避免等待其他执行方结束整个构建。
		// Try an exclusive lease after releasing the shared lease; if busy, sleep briefly and recheck under shared lease instead of blocking on another build.
		write, ok, err := platform.TryLeaseFile(root+".lock", platform.ExclusiveLease)
		if err != nil {
			return nil, err
		}
		if !ok {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(30 * time.Millisecond):
			}
			continue
		}
		if !published(root, pin.Index) {
			err = installWASI(ctx, root, spec, pin, download, progress)
		}
		if err := errors.Join(err, write()); err != nil {
			return nil, err
		}
	}
}
