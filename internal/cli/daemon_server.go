// daemon_server.go 实现本机常驻构建服务的监听、认证请求处理、并发控制与头文件缓存复用。
// daemon_server.go implements the local build daemon's listener, authenticated request handling, concurrency control, and header cache reuse.

package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"kaede/internal/actioncache"
	"kaede/internal/platform"
	"kaede/internal/version"
)

// daemonServer 保存一次服务进程的监听器、认证密钥和跨请求复用的头文件缓存。
// mu 保护状态与停止流程，slots 限制并发构建数。
// daemonServer holds the listener, authentication key, and shared header cache for one daemon process; mu guards status and shutdown, and slots bounds concurrent builds.
type daemonServer struct {
	endpoint             daemonEndpoint          // 本次实例绑定的套接字、认证密钥与租约路径 / Socket, auth key, and lease paths bound to this instance.
	listener             net.Listener            // AF_UNIX 监听器；停止流程或上下文取消时关闭 / AF_UNIX listener closed on stop or context cancellation.
	key                  [32]byte                // 启动时随机生成的 HMAC 双向认证密钥（仅本进程与 auth 文件持有） / Random HMAC key for mutual auth (held only by this process and auth file).
	executable, identity string                  // 当前可执行文件路径及发行文件身份摘要 / Executable path and binary identity digest.
	headers              actioncache.HeaderCache // 跨请求复用的内存头文件预处理缓存（自身并发安全） / Thread-safe in-memory header preprocessing cache shared across requests.
	mu                   sync.Mutex              // 保护 status、stopping 以及与 workers.Add 的原子协作 / Guards status, stopping, and atomic coordination with workers.Add.
	status               daemonStatus            // 运行期统计快照（Active/Builds 由构建协程更新） / Runtime statistics snapshot updated by build goroutines.
	stopping             bool                    // 为 true 后拒绝登记新构建，并触发优雅退出 / Rejects new builds and triggers graceful shutdown once true.
	workers              sync.WaitGroup          // 跟踪已通过停止检查并正在执行或排队的构建请求 / Tracks queued or running builds admitted before shutdown.
	slots                chan struct{}           // 信号量，限制同时执行的构建数（不超过 4 或 GOMAXPROCS） / Semaphore limiting concurrent builds to min(4, GOMAXPROCS).
}

// daemonIdentity 用发行系列、版本、程序路径及文件元数据识别客户端和常驻服务的差异。
// 该标记用于检测更换发行文件，不校验文件内容。
// daemonIdentity derives a digest from edition, version, executable path, and file metadata to detect swapped binaries without hashing file contents.
func daemonIdentity(exe string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	info, err := os.Stat(exe)
	if err != nil {
		return "", err
	}
	label := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", version.Edition, version.String(), exe, info.Size(), info.ModTime().UnixNano())
	return fmt.Sprintf("%x", sha256.Sum256([]byte(label))), nil
}

// daemonEnvironment 按固定顺序汇总影响工具选择、仓库和网络访问的环境变量。
// 服务只比较摘要，不把客户端的环境写入常驻进程。
// daemonEnvironment hashes environment variables affecting tool selection, registries, and networking in fixed order so the server compares digests without mutating its own environment.
func daemonEnvironment() string {
	h := sha256.New()
	for _, key := range []string{"PATH", "CC", "CXX", "PATHEXT", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME",
		"KAEDE_REGISTRY_CONFIG", "KAEDE_REGISTRY_DIR", "KAEDE_MIRROR", "KAEDE_TOOLCHAIN_SOURCE", "KAEDE_WASI_SDK", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		fmt.Fprintf(h, "%s=%s\x00", key, os.Getenv(key))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// serve 为当前端点持有独占租约，创建监听器和本次实例的密钥。
// 退出时先等待已接受的连接结束，再清理密钥并释放租约。
// serve holds the exclusive endpoint lease, creates the listener and per-instance key, waits for accepted connections to finish on exit, and then removes the key and releases the lease.
func (e daemonEndpoint) serve(ctx context.Context, exe string) (resultErr error) {
	release, acquired, err := platform.TryLeaseFile(e.lease, platform.ExclusiveLease)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("DAEMON_UNAVAILABLE: a daemon already serves this cache")
	}
	defer releaseAfter(&resultErr, release)
	identity, err := daemonIdentity(exe)
	if err != nil {
		return err
	}
	// 崩溃可能留下套接字路径。即使没有进程在监听，也要先确认私有目录并取得生命周期租约，
	// 且不能删除该位置的普通文件。Windows 上 AF_UNIX 套接字文件可能报告为 ModeIrregular。
	// A crash may leave a stale socket path; remove it only after confirming the private directory and lease, and never delete a regular file (Windows AF_UNIX sockets may report ModeIrregular).
	if info, err := os.Lstat(e.socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 && (runtime.GOOS != "windows" || info.Mode()&os.ModeIrregular == 0) {
			return fmt.Errorf("unexpected file at %s", e.socket)
		}
		if err := platform.Remove(e.socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.Listen("unix", e.socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	s := daemonServer{endpoint: e, executable: exe, identity: identity, listener: ln, slots: make(chan struct{}, min(4, runtime.GOMAXPROCS(0))),
		status: daemonStatus{Running: true, PID: os.Getpid(), Edition: version.Edition, Version: version.String(), Cache: e.cache, Started: time.Now().UTC()}}
	// 仅在 0600 权限下发布本次实例密钥，退出前删除以使客户端立即感知服务已停止。
	// Publish the per-instance key with mode 0600 and delete it before exit so clients immediately observe shutdown.
	rand.Read(s.key[:])
	if err := platform.WriteFile(e.key, s.key[:], 0600); err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.Remove(e.key)) }()
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	// 连接数量与构建并行度分别受限，认证和查询请求无需占用构建名额，连接过多时直接关闭新连接。
	// Bound concurrent connections separately from build slots so status and auth do not block behind builds; drop excess connections immediately.
	peers := make(chan struct{}, 32)
	var requests sync.WaitGroup
	// 在删除密钥和释放独占租约之前等待所有连接处理函数返回，确保没有悬空构建访问状态。
	// Wait for all connection handlers to return before deleting the key and releasing the lease so no build accesses torn-down state.
	defer requests.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case peers <- struct{}{}:
			requests.Go(func() {
				defer func() { <-peers }()
				defer conn.Close()
				s.handle(ctx, conn)
			})
		default:
			conn.Close()
		}
	}
}

// handle 在限定时间内完成认证并读取一条请求。执行阶段解除握手时限，
// 最终通过独立响应帧返回状态或诊断。
// handle authenticates and reads a single request under a deadline, clears the deadline during execution, and sends the final status or diagnostic frame.
func (s *daemonServer) handle(ctx context.Context, conn net.Conn) {
	// 握手与请求读取限定在 5s 内完成，避免空闲或异常连接长期占用 peers 名额。
	// Bound handshake and request reading to 5s so idle or malformed clients cannot hold peer slots.
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := authenticateDaemon(conn, s.key[:], true); err != nil {
		return
	}
	kind, data, err := receiveFrame(conn, maxRequest)
	if err != nil || kind != requestFrame {
		return
	}
	var req daemonRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	// 请求体读取完毕后解除整体时限；构建/停止由上下文或客户端断连控制。
	// Clear the connection deadline after reading the request; cancellation is driven by ctx or client disconnect.
	conn.SetDeadline(time.Time{})
	var response daemonResponse
	switch req.Operation {
	case "status", "stop":
		s.mu.Lock()
		if req.Operation == "stop" {
			// 与构建登记共用同一把锁。设为停止后新构建无法再加入等待组，
			// 因此可以在解锁后等待已有构建完成。
			// Share s.mu with build admission so once stopping is set no new build can join workers before Wait runs.
			s.stopping = true
			s.listener.Close()
		}
		s.mu.Unlock()
		if req.Operation == "stop" {
			s.workers.Wait()
		}
		s.mu.Lock()
		status := s.status
		status.Running = !s.stopping
		s.mu.Unlock()
		status.Headers, status.Reused = s.headers.Stats()
		response.Status = &status
	case "build":
		response = responseFor(s.build(ctx, req, conn))
	default:
		response = responseFor(usageError("the daemon accepts only build, status, and stop"))
	}
	data, err = json.Marshal(response)
	if err != nil || len(data) > maxResponse {
		data, _ = json.Marshal(responseFor(fmt.Errorf("DAEMON_UNAVAILABLE: build result is too large. Build directly to see the diagnostics")))
	}
	conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_ = sendFrame(conn, responseFrame, data)
}

// daemonBuildKey 标识上下文内由服务端注入的构建请求，防止普通命令误用守护进程的路径规则。
// daemonBuildKey marks a daemon-injected build context so normal commands do not apply daemon path rules.
type daemonBuildKey struct{}

// daemonBuild 保存请求发起时的绝对工作目录和当前服务实际绑定的缓存目录（dir 为客户端绝对 cwd，cache 为服务绑定的缓存目录）。
// daemonBuild stores the client's absolute working directory (dir) and the cache directory bound to the running daemon (cache).
type daemonBuild struct{ dir, cache string }

// build 核实客户端身份和编译环境，登记构建后等待并发名额。复用内存中的头文件缓存，
// 其他执行逻辑仍由普通命令入口处理。
// build verifies client identity and environment, admits the build under workers, waits for a concurrency slot, and runs the normal command entry point with the shared header cache.
func (s *daemonServer) build(ctx context.Context, req daemonRequest, conn net.Conn) error {
	if req.Identity != s.identity || req.Environment != daemonEnvironment() {
		return fmt.Errorf("DAEMON_UNAVAILABLE: the release files or compiler environment used by the daemon changed. Run kaede daemon stop and kaede daemon start")
	}
	if !filepath.IsAbs(req.Dir) {
		return usageError("daemon builds require an absolute working directory")
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return fmt.Errorf("DAEMON_UNAVAILABLE: the daemon is stopping")
	}
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.workers.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 客户端只应发送一帧请求。等待或构建期间再次读到数据或连接关闭，都应取消该请求，
	// 避免客户端退出后构建继续占用资源。
	// Clients send only one request frame; any subsequent data or EOF cancels the build so exited clients do not waste resources.
	go func() {
		var b [1]byte
		_, _ = conn.Read(b[:])
		cancel()
	}()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	s.status.Active++
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.status.Active--; s.status.Builds++; s.mu.Unlock() }()
	ctx = actioncache.WithHeaderCache(ctx, &s.headers)
	ctx = context.WithValue(ctx, daemonBuildKey{}, daemonBuild{req.Dir, s.endpoint.cache})
	inv := Invocation{Args: append([]string{"build"}, req.Args...), JSON: req.DiagnosticJSON, ResultJSON: req.ResultJSON, Color: req.Color, Executable: s.executable}
	// 标准输出和错误输出共享连接，两个写入器共用一把锁，确保帧头与数据连续写出。
	// stdout and stderr share conn and a mutex so frame headers and payloads are never interleaved.
	var mu sync.Mutex
	return inv.RunContext(ctx, daemonWriter{conn, &mu, stdoutFrame}, daemonWriter{conn, &mu, stderrFrame})
}

// apply 用客户端的工作目录解释相对路径并固定服务的缓存目录。整个过程不切换进程工作目录，
// 其他并发请求不受影响。
// apply resolves relative paths against the client's working directory and pins the daemon's cache directory without changing the process cwd.
func (b daemonBuild) apply(o *options) error {
	if o.values["daemon"] == "" {
		return usageError("missing --daemon")
	}
	delete(o.values, "daemon")
	o.values["cache-dir"] = b.cache
	for _, name := range []string{"project", "registry-dir"} {
		value := o.values[name]
		if name == "registry-dir" && value == "" {
			value = os.Getenv("KAEDE_REGISTRY_DIR")
			if value == "" {
				continue
			}
		}
		if !filepath.IsAbs(value) {
			// Windows 上带盘符的相对路径（如 C:foo）或无盘符的根路径（如 \foo）依赖盘符上下文，无法安全拼接到 b.dir。
			// On Windows, drive-relative paths (e.g. C:foo) or drive-less rooted paths (e.g. \foo) depend on drive context and cannot be safely joined to b.dir.
			if filepath.VolumeName(value) != "" || runtime.GOOS == "windows" && len(value) > 0 && os.IsPathSeparator(value[0]) {
				return usageError("provide an absolute path for --%s", name)
			}
			value = filepath.Join(b.dir, value)
		}
		o.values[name] = value
	}
	// 这些环境变量在常驻进程内读取，无法靠客户端目录安全还原相对路径。
	// 工具链源还允许明确的 HTTPS 地址。
	// These environment variables are read inside the daemon and cannot safely be resolved from the client directory; toolchain source may also be an HTTPS URL.
	for _, name := range []string{"KAEDE_REGISTRY_CONFIG", "KAEDE_WASI_SDK", "KAEDE_TOOLCHAIN_SOURCE"} {
		value := os.Getenv(name)
		if value != "" && !filepath.IsAbs(value) && !(name == "KAEDE_TOOLCHAIN_SOURCE" && strings.HasPrefix(value, "https://")) {
			return usageError("set %s to an absolute path when using the daemon", name)
		}
	}
	return nil
}
