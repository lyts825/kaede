// transport.go 定义仓库 HTTP 传输层配置、请求/结果/进度结构、TLS 与代理初始化以及重定向与 ETag 校验规则。
// transport.go defines HTTP transport configuration, request/result/progress types, TLS and proxy setup, and redirect and ETag validation rules.

package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"kaede/internal/model"
)

// 默认超时和并发数适用于同一个传输实例。重定向次数和 ETag 长度另设硬上限。
// Default timeouts and concurrency apply per transport instance; redirect count and ETag length have hard upper bounds.
const (
	defaultFetchTimeout     = 30 * time.Second // 未指定超时时的默认单次请求与建连超时 / Default per-request and dial timeout when unspecified.
	defaultFetchConcurrency = 4                // 未指定并发度时的默认最大并发下载对象数 / Default maximum concurrent object downloads when unspecified.
	maxFetchRedirects       = 5                // 单次请求允许的最大重定向跳数 / Maximum redirect hops allowed per request.
	maxETagLength           = 1024             // 可接受响应或请求 ETag 的最大字节长度 / Maximum acceptable byte length of a request or response ETag.
)

// 区分所有候选均未提供对象与请求违反传输策略，前者允许调用方按对象缺失处理。
// Distinguish objects missing from all candidates from requests rejected by transport policy; callers may treat the former as missing.
var (
	// ErrDownloadNotFound 表示所有候选来源均未提供目标对象。
	// ErrDownloadNotFound indicates that none of the candidate sources provided the target object.
	ErrDownloadNotFound = errors.New("DOWNLOAD_NOT_FOUND: object missing from all download candidates")
	// errDownloadPolicy 表示请求或重定向被传输安全策略拒绝。
	// errDownloadPolicy indicates that a request or redirect was refused by transport security policy.
	errDownloadPolicy = errors.New("DOWNLOAD_CONFIGURATION: request refused by transport policy")
)

// TransportOptions 控制显式仓库请求。Authorization 按精确 HTTPS 来源返回请求头值，
// 空串表示不发送凭据。进度回调串行执行，回调内不能再次调用 Fetch。
// TransportOptions controls explicit registry HTTP requests. Authorization returns a header value for an exact HTTPS origin
// (empty string sends no credentials). Progress callbacks execute serially and must not call Fetch re-entrantly.
type TransportOptions struct {
	AllowInsecure bool                                // 是否允许明文 HTTP 下载地址或跳转（默认仅允许 HTTPS） / Whether plaintext HTTP URLs or redirects are allowed (HTTPS only by default).
	Authorization func(origin string) (string, error) // 按规范化 HTTPS 来源返回 Authorization 头值，空串表示不附加 / Returns Authorization header value for a normalized HTTPS origin; empty omits it.
	Timeout       time.Duration                       // 单次请求、TLS 握手与响应头超时；0 表示采用 defaultFetchTimeout / Per-request, TLS handshake, and response header timeout; 0 uses defaultFetchTimeout.
	MaxConcurrent int                                 // 同时传输的最大对象数（1..128）；0 表示采用 defaultFetchConcurrency / Maximum concurrent object transfers (1..128); 0 uses defaultFetchConcurrency.
	Retries       int                                 // 单个候选地址允许的最大可重试失败次数（0..10） / Maximum retryable failures per candidate URL (0..10).
	CABundle      string                              // 可选的额外 PEM 证书文件路径（追加至系统根证书池） / Optional path to an extra PEM CA bundle appended to the system root pool.
	Proxy         string                              // 空串沿用环境代理，"direct" 禁用代理，其余须为纯源 HTTP/HTTPS 代理 URL / Empty uses environment proxy, "direct" disables proxying, otherwise must be an origin-only HTTP/HTTPS proxy URL.
	Progress      func(FetchProgress)                 // 串行触发的下载进度回调，回调内禁止再次调用 Fetch / Serially invoked download progress callback; must not call Fetch again.
}

// FetchRequest 描述单个待获取对象。有传输摘要时应传入 SHA256，
// 否则由调用方另行验证暂存字节。
// 断点续传要求固定摘要，且所有写入方共用同一对象租约，配套的 .json 文件由 Fetch 管理。
// IfNoneMatch 仅适用于单个候选地址，调用方须保留已核实的本地副本。
// FetchRequest describes a single object to retrieve. Pass SHA256 when a transfer digest is known; otherwise the caller validates staged bytes.
// Resumable downloads require a pinned digest and a shared object lease across writers, with the companion .json file managed by Fetch.
// IfNoneMatch applies only to a single candidate URL, and the caller must keep its verified local copy.
type FetchRequest struct {
	URLs        []string // 按优先级排列的候选 URL 或相对路径列表 / Ordered candidate URLs or relative paths.
	SHA256      string   // 期望的传输字节 SHA-256（未知时留空由调用方另行校验） / Expected SHA-256 of transferred bytes (empty if verified separately by caller).
	MaxBytes    int64    // 允许接收的最大字节数 / Maximum number of bytes allowed to be received.
	AllowEmpty  bool     // 是否允许 0 字节对象 / Whether zero-byte objects are permitted.
	IfNoneMatch string   // 条件请求使用的已验证 ETag（仅限单候选可变元数据） / Validated ETag for conditional requests (single-candidate mutable metadata only).
	PartialPath string   // 可选的断点续传前缀文件路径（须与暂存目标分离） / Optional resumable partial-file path (must differ from staging destination).
	Label       string   // 进度报告与诊断使用的可读对象标签 / Human-readable object label for progress reporting and diagnostics.
}

// FetchResult 描述实际传输的摘要、长度和可复用验证器。
// NotModified 为真时使用调用方已有的副本，暂存路径没有新文件。
// FetchResult describes the digest, length, and reusable validator of the fetched object.
// When NotModified is true the caller keeps its existing copy and no new file is created at the staging path.
type FetchResult struct {
	SHA256      string // 实际传输字节的小写 SHA-256 / Lowercase SHA-256 of the transferred bytes.
	Size        int64  // 实际传输字节长度 / Byte length of the transferred object.
	ETag        string // 仅在未重定向且格式合法时返回的可复用 ETag / Reusable ETag returned only when valid and not redirected.
	NotModified bool   // 是否命中 HTTP 304（或本地内容未变） / Whether HTTP 304 (or unchanged local content) was matched.
}

// FetchProgress 报告一个对象的累计下载量。断点续传时计数从已保存的前缀长度开始。
// FetchProgress reports cumulative download progress for an object; resumed downloads start from the saved prefix length.
type FetchProgress struct {
	Label      string // 正在下载的对象标签 / Label of the object being downloaded.
	Downloaded int64  // 累计已接收（含续传前缀）的字节数 / Cumulative bytes downloaded (including any resumed prefix).
	Total      int64  // 服务端未声明总长度时为 -1 / Total expected bytes, or -1 if unspecified by the server.
	Done       bool   // 传输以及要求的字节摘要检查均已成功 / True once both transfer and required digest verification succeeded.
}

// Transport 复用 HTTP 连接并限制同时传输的对象数量。不保存 Cookie，默认使用系统信任库，
// 可通过 CABundle 追加证书。
// Transport reuses HTTP connections and bounds concurrent object transfers. It stores no cookies and trusts the system CA pool plus optional CABundle certificates.
type Transport struct {
	client   http.Client      // 共享底层传输配置的 HTTP 客户端 / HTTP client sharing the underlying transport configuration.
	options  TransportOptions // 构造时验证并规范化的传输选项 / Validated and normalized transport options.
	slots    chan struct{}    // 限制并发下载对象数的有界信号量通道 / Bounded semaphore channel limiting concurrent object downloads.
	progress sync.Mutex       // 保护进度回调串行执行 / Mutex serializing progress callback invocations.
}

// NewTransport 校验重试与并发边界，为零值超时和并发度填入默认值。禁用 HTTP 自动解压，
// 确保后续直接校验传输字节。
// NewTransport validates retry and concurrency bounds, fills defaults for zero timeout/concurrency,
// and disables automatic HTTP decompression so transferred bytes can be verified directly.
func NewTransport(options TransportOptions) (*Transport, error) {
	if options.Timeout < 0 || options.MaxConcurrent < 0 || options.MaxConcurrent > 128 ||
		options.Retries < 0 || options.Retries > 10 {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid timeout, concurrency or retry limit")
	}
	if options.Timeout == 0 {
		options.Timeout = defaultFetchTimeout
	}
	if options.MaxConcurrent == 0 {
		options.MaxConcurrent = defaultFetchConcurrency
	}
	tlsConfig, err := fetchTLS(options.CABundle)
	if err != nil {
		return nil, err
	}
	proxy, err := fetchProxy(options.Proxy)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                  proxy,
		DialContext:            (&net.Dialer{Timeout: options.Timeout, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    options.Timeout,
		ResponseHeaderTimeout:  options.Timeout,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		MaxIdleConns:           options.MaxConcurrent * 2,
		IdleConnTimeout:        60 * time.Second,
	}
	return &Transport{
		client:  http.Client{Transport: transport, Timeout: options.Timeout},
		options: options,
		slots:   make(chan struct{}, options.MaxConcurrent),
	}, nil
}

// fetchTLS 要求 TLS 1.2 或更新版本。自定义 CA 文件须为受限大小的常规文件，
// 打开后复核身份，再将有效 PEM 证书追加到系统证书池。
// fetchTLS requires TLS 1.2 or newer. A custom CA bundle must be a size-bounded regular file whose identity
// is re-checked after opening before appending valid PEM certificates to the system root pool.
func fetchTLS(caBundle string) (*tls.Config, error) {
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if caBundle == "" {
		return config, nil
	}
	const maxCABundle = 8 << 20
	expected, err := os.Stat(caBundle)
	if err != nil || !expected.Mode().IsRegular() || expected.Size() == 0 || expected.Size() > maxCABundle {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle must be a regular PEM file of at most 8 MiB")
	}
	file, err := os.Open(caBundle)
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot open the CA bundle")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle changed before opening")
	}
	pem, err := readFetchLimit(file, maxCABundle)
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot read the CA bundle")
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: cannot load system certificates")
	}
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: CA bundle contains no valid PEM certificates")
	}
	config.RootCAs = roots
	return config, nil
}

// fetchProxy 空配置沿用环境代理，direct 禁用代理，其余值须是合法的 HTTP 或 HTTPS 源地址。
// fetchProxy uses environment proxies when empty, disables proxying for "direct", and otherwise requires an origin-only HTTP/HTTPS URL.
func fetchProxy(value string) (func(*http.Request) (*url.URL, error), error) {
	switch value {
	case "":
		return http.ProxyFromEnvironment, nil
	case "direct":
		return nil, nil
	}
	if model.ValidateSourceURL(value) != nil {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid HTTP proxy URL")
	}
	proxy, _ := url.Parse(value)
	if proxy.ForceQuery || proxy.RawQuery != "" || (proxy.Path != "" && proxy.Path != "/") {
		return nil, fmt.Errorf("DOWNLOAD_CONFIGURATION: HTTP proxy URL must contain only an origin")
	}
	return http.ProxyURL(proxy), nil
}

// TransportOrigin 验证 HTTP 或 HTTPS URL 并提取规范化来源，
// 凭据按协议、主机和有效端口共同匹配。
// TransportOrigin validates an HTTP or HTTPS URL and returns its normalized origin,
// matching credentials by scheme, host, and effective port.
func TransportOrigin(value string) (string, error) {
	if model.ValidateSourceURL(value) != nil {
		return "", errDownloadPolicy
	}
	u, _ := url.Parse(value)
	return fetchOrigin(u), nil
}

// fetchOrigin 统一主机大小写和 IPv6 表示，省去协议默认端口，
// 非默认端口转换为规范的十进制形式。
// fetchOrigin normalizes host casing and IPv6 formatting, omits default scheme ports, and formats non-default ports in canonical decimal.
func fetchOrigin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
		host = "[" + ip.String() + "]"
	}
	port := u.Port()
	if port != "" {
		number, _ := strconv.Atoi(port)
		if (u.Scheme == "https" && number != 443) || (u.Scheme == "http" && number != 80) {
			host += ":" + strconv.Itoa(number)
		}
	}
	return u.Scheme + "://" + host
}

// validURL 在通用来源地址规则之外，默认要求 HTTPS。
// 只有显式设置 AllowInsecure 时才接受 HTTP。
// validURL enforces HTTPS by default on top of the general source URL rules, accepting HTTP only when AllowInsecure is explicitly set.
func (t *Transport) validURL(value string) bool {
	return model.ValidateSourceURL(value) == nil && (t.options.AllowInsecure || strings.HasPrefix(value, "https://"))
}

// request 构造不经透明解压的 GET 请求，为本次调用单独设置重定向策略。
// 每次跳转都重新判断目标、敏感头和续传范围。
// request builds a GET request without transparent decompression and attaches a per-call redirect policy
// that re-evaluates destination validity, sensitive headers, and resume ranges on every hop.
func (t *Transport) request(ctx context.Context, value, validator string, part fetchPartial) (*http.Response, error) {
	if !t.validURL(value) {
		return nil, errDownloadPolicy
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, value, nil)
	if err != nil {
		return nil, errDownloadPolicy
	}
	// 仅对 HTTPS 目标索取授权头，并拒绝控制字符或非可见 ASCII，防止请求头注入。
	// Request Authorization only for HTTPS targets and reject control or non-printable ASCII characters to prevent header injection.
	if t.options.Authorization != nil && req.URL.Scheme == "https" {
		auth, err := t.options.Authorization(fetchOrigin(req.URL))
		if err != nil || strings.ContainsFunc(auth, func(r rune) bool { return r < ' ' || r > '~' }) {
			return nil, errDownloadPolicy
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}
	req.Header.Set("Accept-Encoding", "identity")
	if validator != "" {
		req.Header.Set("If-None-Match", validator)
	}
	part.setRange(req)
	// 复制 client 结构体以便为本次请求单独设置 CheckRedirect，不污染共享实例。
	// Copy the client struct so CheckRedirect can be customized per request without mutating the shared instance.
	client := t.client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		last := via[len(via)-1]
		if len(via) > maxFetchRedirects || !t.validURL(next.URL.String()) {
			return errDownloadPolicy
		}
		// net/http 可能向子域转发敏感头，还可能在 Referer 中带入原始签名地址。先清除这些字段，
		// 只有来源完全相同时才恢复授权头。
		// net/http may forward sensitive headers to subdomains or leak signed URLs in Referer; strip them all and restore Authorization only for identical origins.
		next.Header.Del("Referer")
		next.Header.Del("Cookie")
		next.Header.Del("Proxy-Authorization")
		next.Header.Del("Authorization")
		if auth := last.Header.Get("Authorization"); auth != "" && fetchOrigin(last.URL) == fetchOrigin(next.URL) {
			next.Header.Set("Authorization", auth)
		}
		next.Header.Del("If-None-Match")
		next.Header.Del("If-Range")
		next.Header.Del("Range")
		if last.URL.Scheme == "https" && next.URL.Scheme == "http" {
			// 即使策略允许转向明文 HTTP，也不能带上查询参数或上一个响应的验证器。
			// Even when policy permits downgrading to plaintext HTTP, strip query parameters and the prior response's validators.
			next.URL.RawQuery = ""
			next.URL.ForceQuery = false
		} else {
			part.setRange(next)
		}
		return nil
	}
	return client.Do(req)
}

// validFetchETag 检查 ETag 的长度、可选弱标记、双引号和内部字节。
// 通过此检查的弱标签仍不能用于续传。
// validFetchETag validates ETag length, optional weak prefix, surrounding double quotes, and inner bytes.
// Weak tags passing this check still cannot be used for resumable downloads.
func validFetchETag(value string) bool {
	if len(value) > maxETagLength {
		return false
	}
	value = strings.TrimPrefix(value, "W/")
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	// ETag 内部仅允许可见 ASCII（0x21..0x7e）且不含双引号，拒绝空白和控制字符。
	// Inside the quotes allow only visible ASCII (0x21..0x7e) excluding double quotes, rejecting whitespace and control bytes.
	for i := 1; i < len(value)-1; i++ {
		if ch := value[i]; ch < 0x21 || ch == '"' || ch == 0x7f {
			return false
		}
	}
	return true
}

// responseFetchETag 仅接受唯一且格式合法的 ETag，
// 多个或无效的响应值视为没有可复用的验证器。
// responseFetchETag accepts only a single syntactically valid ETag header; multiple or invalid values are treated as unusable.
func responseFetchETag(resp *http.Response) string {
	values := resp.Header.Values("ETag")
	if len(values) == 1 && validFetchETag(values[0]) {
		return values[0]
	}
	return ""
}
