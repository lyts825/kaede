// config.go 实现仓库路由、镜像改写、用户配置分层合并、凭据绑定及根信任策略加载。
// config.go implements registry routing, mirror rewriting, layered user config merging, credential binding, and root trust-policy loading.

package registry

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"kaede/internal/model"
)

// Config 汇集工程路由、用户设置和发行版内置的信任配置。这里只保存凭据对应的环境变量名，
// 实际值在请求时才读取。
// Config combines project routes, user settings, and built-in release trust configuration.
// Only credential environment variable names are stored here; actual secret values are read at request time.
type Config struct {
	defaultRegistry string                    // 用户配置的默认仓库名 / User-configured default registry name
	builtInRegistry string                    // 发行版内置官方仓库名（未配置内置源时为空） / Built-in official registry name (empty when not embedded)
	offline         bool                      // 是否默认启用离线模式 / Whether offline mode is enabled by default
	Registries      map[string]model.Registry // 最终生效的仓库路由表（按名称索引） / Effective registry routing table keyed by name

	localDir    string                     // 配置或环境变量指定的默认本地镜像目录 / Default local mirror directory from config or environment
	mirrors     []mirrorRule               // 已按来源路径长度降序排列的镜像改写规则 / Mirror rewrite rules sorted by source path length descending
	transport   TransportOptions           // 合并后的 HTTP 传输参数 / Merged HTTP transport options
	credentials map[string]string          // HTTPS 源地址到 Bearer 凭据环境变量名的映射 / Map from HTTPS origin to Bearer credential env var name
	trust       map[string]SignaturePolicy // 小写仓库名到独立根验签策略的映射 / Map from lowercased registry name to root signature policy
}

// mirrorRule 将已规范化的来源前缀映射到镜像前缀，匹配时分别检查协议、主机和路径边界。
// mirrorRule maps a normalized source prefix to a mirror prefix, matching scheme, host, and path-segment boundaries.
type mirrorRule struct {
	from *url.URL // 规范化后的源前缀（无查询参数） / Normalized source prefix without query parameters
	to   *url.URL // 规范化后的目标镜像前缀 / Normalized destination mirror prefix
}

// userRegistry 在公开仓库路由之外保存用户指定的凭据与信任设置。
// 指针字段用来区分未设置与显式覆盖默认值。
// userRegistry extends public registry routing with user-specified credentials and trust policy.
// Pointer fields distinguish omitted settings from explicit overrides of default values.
type userRegistry struct {
	model.Registry
	TokenEnv           *string           `toml:"token-env"`           // nil 表示沿用上层；空串表示撤销绑定 / nil inherits prior layer; empty string clears binding
	TrustedKeys        map[string]string `toml:"trusted-keys"`        // 键 ID 到 Base64 公钥的映射 / Map from key ID to Base64 public key
	RequireSignature   *bool             `toml:"require-signature"`   // 是否强制验证签名 / Whether valid signatures are required
	SignatureThreshold *int              `toml:"signature-threshold"` // 至少需要的有效签名数（显式设置时须 >= 1） / Minimum required valid signatures (>= 1 when set)
}

// userTransport 表示一层用户传输选项。未出现的字段保留下层配置，
// 零次重试等显式设置仍然有效。
// userTransport represents one layer of user transport options; omitted fields keep lower layers while explicit values such as zero retries still apply.
type userTransport struct {
	Timeout       *string `toml:"timeout"`        // 正数 Go duration 字符串 / Positive Go duration string
	MaxConcurrent *int    `toml:"max-concurrent"` // 并发度，允许范围 1..128 / Concurrency limit in range 1..128
	Retries       *int    `toml:"retries"`        // 重试次数，允许范围 0..10 / Retry count in range 0..10
	CABundle      *string `toml:"ca-bundle"`      // CA 证书路径（相对路径基于所在配置文件目录） / CA bundle path (relative to the declaring config file's directory)
	Proxy         *string `toml:"proxy"`          // HTTP/HTTPS 无凭据源地址、"direct" 或空串 / Credential-free HTTP/HTTPS origin, "direct", or empty string
	AllowInsecure *bool   `toml:"allow-insecure"` // 是否允许不安全的明文 HTTP 传输 / Whether insecure plaintext HTTP transport is permitted
}

// userRegistryFile 对应 registries.toml 顶层结构，
// 凭据和信任策略只从受支持的用户配置层读取。
// userRegistryFile models the top-level registries.toml document; credentials and trust policies are read only from supported user configuration layers.
type userRegistryFile struct {
	DefaultRegistry *string                 `toml:"default-registry"` // 可选默认仓库名 / Optional default registry name
	Offline         *bool                   `toml:"offline"`          // 可选离线模式开关 / Optional offline mode toggle
	Registries      map[string]userRegistry `toml:"registries"`       // 仓库路由、凭据绑定与信任策略 / Registry routes, credential bindings, and trust policies
	Mirrors         map[string]string       `toml:"mirrors"`          // URL 前缀镜像改写映射 / URL prefix mirror rewrite mappings
	Transport       userTransport           `toml:"transport"`        // 传输层选项覆盖 / Transport option overrides
}

// credentialBinding 将凭据环境变量名绑定到声明时的 HTTPS 源，
// 避免后续路由变更把该凭据发往另一个站点。
// credentialBinding pins a credential env var name to the HTTPS origin active when it was declared so later route changes cannot leak it elsewhere.
type credentialBinding struct {
	origin string // 声明 token-env 时仓库路由对应的 HTTPS 源（scheme://host[:port]） / HTTPS origin (scheme://host[:port]) bound when token-env was declared
	env    string // 仅保存环境变量名，不保存令牌值 / Environment variable name only, never the token value
}

// officialRegistryName 是发行版内嵌镜像和官方在线入口共用的仓库名称。
// officialRegistryName is the shared name for the release-embedded mirror and official online registry endpoint.
const officialRegistryName = "kaede"

// officialRegistryURL 与 officialRegistryKey 由发布流程成对注入，
// 分别提供官方 HTTPS 基址和经 Base64 编码的 Ed25519 原始公钥。
// officialRegistryURL and officialRegistryKey are injected as a pair by the release process,
// supplying the official HTTPS base URL and the Base64-encoded raw Ed25519 public key.
var officialRegistryURL, officialRegistryKey string

// LoadConfig 依次合并默认用户文件、根清单及环境变量指定的覆盖项。这个阶段只读取本地配置，
// 不访问网络。
// LoadConfig merges the default user file, project manifest, and environment-specified overrides using local reads only without network access.
func LoadConfig(project *model.Manifest) (Config, error) {
	userPath := ""
	if dir, err := os.UserConfigDir(); err == nil {
		userPath = filepath.Join(dir, "kaede", "registries.toml")
	}
	return loadRegistryConfig(project, userPath, os.Getenv("KAEDE_REGISTRY_CONFIG"), os.Getenv("KAEDE_MIRROR"), os.Getenv("KAEDE_REGISTRY_DIR"))
}

// loadRegistryConfig 以发行版默认值为起点叠加各层设置。
// 等最终路由确定后再生成签名策略、筛选凭据绑定并排序镜像规则。
// loadRegistryConfig layers configuration starting from built-in release defaults,
// then builds signature policies, filters credential bindings, and sorts mirror rules once final routes are known.
func loadRegistryConfig(project *model.Manifest, userPath, overridePath, mirror, localDir string) (Config, error) {
	config := Config{
		Registries:  make(map[string]model.Registry),
		localDir:    localDir,
		transport:   TransportOptions{Timeout: defaultFetchTimeout, MaxConcurrent: defaultFetchConcurrency, Retries: 2},
		credentials: make(map[string]string),
	}
	mirrors := make(map[string]mirrorRule)
	bindings := make(map[string]credentialBinding)
	trust := make(map[string]userRegistry)
	// 叠加顺序（后者覆盖前者）：内置官方源 -> 默认用户配置 -> 工程清单路由 -> 覆盖配置文件 -> KAEDE_MIRROR。
	// 工程清单不能修改用户信任策略或凭据绑定。
	// Layering order (later wins): built-in official source -> default user config -> project manifest routes -> override config file -> KAEDE_MIRROR.
	// Project manifests cannot modify user trust policies or credential bindings.
	if err := config.setBuiltInRegistry(officialRegistryURL, officialRegistryKey, trust); err != nil {
		return Config{}, err
	}
	if err := config.loadUserFile(userPath, true, mirrors, bindings, trust); err != nil {
		return Config{}, err
	}
	if project != nil {
		if err := mergeRegistryRoutes(config.Registries, mirrors, project.Registries, project.Mirrors); err != nil {
			return Config{}, err
		}
	}
	if err := config.loadUserFile(overridePath, false, mirrors, bindings, trust); err != nil {
		return Config{}, err
	}
	if mirror != "" {
		from, to, ok := strings.Cut(mirror, "=")
		if !ok {
			return Config{}, fmt.Errorf("KAEDE_MIRROR must specify a FROM=TO URL prefix mapping")
		}
		if err := mergeRegistryRoutes(config.Registries, mirrors, nil, map[string]string{from: to}); err != nil {
			return Config{}, fmt.Errorf("KAEDE_MIRROR: %w", err)
		}
	}
	if err := model.ValidateRegistryRoutes(config.Registries, nil); err != nil {
		return Config{}, err
	}
	config.trust = make(map[string]SignaturePolicy, len(trust))
	for _, name := range slices.Sorted(maps.Keys(trust)) {
		entry := trust[name]
		required := entry.RequireSignature != nil && *entry.RequireSignature
		threshold := 0
		if entry.SignatureThreshold != nil {
			threshold = *entry.SignatureThreshold
			if threshold < 1 {
				return Config{}, fmt.Errorf("registries.%s.signature-threshold: expected a positive integer", name)
			}
		}
		policy, err := NewSignaturePolicy(required, threshold, entry.TrustedKeys)
		if err != nil {
			return Config{}, fmt.Errorf("registries.%s: %w", name, err)
		}
		config.trust[name] = policy
	}
	// 只保留与最终源一致的凭据绑定。同一个 HTTPS 源不能同时指定两个不同的凭据环境变量。
	// Keep only credential bindings whose origin still matches the final route; one HTTPS origin cannot bind two distinct env vars.
	for _, name := range slices.Sorted(maps.Keys(bindings)) {
		binding := bindings[name]
		origin, err := TransportOrigin(config.Registries[name].URL)
		if err != nil || binding.origin != origin {
			continue
		}
		if prior := config.credentials[origin]; prior != "" && prior != binding.env {
			return Config{}, fmt.Errorf("registries.%s.token-env: conflicting credentials for the same HTTPS origin", name)
		}
		config.credentials[origin] = binding.env
	}
	// 优先匹配更长的路径前缀，长度相同时按来源 URL 排序，避免依赖映射的遍历顺序。
	// Prefer longer path prefixes and break ties by source URL string for deterministic matching regardless of map iteration order.
	config.mirrors = slices.Collect(maps.Values(mirrors))
	slices.SortFunc(config.mirrors, func(a, b mirrorRule) int {
		if length := len(b.from.Path) - len(a.from.Path); length != 0 {
			return length
		}
		return strings.Compare(a.from.String(), b.from.String())
	})
	return config, nil
}

// setBuiltInRegistry 允许发行版不提供内置仓库。
// 启用时要求 HTTPS 入口与规范编码的公钥同时有效，并为该仓库默认开启强制验签。
// setBuiltInRegistry allows releases without a built-in registry; when configured, both the HTTPS endpoint and canonical Base64 Ed25519 key must be valid,
// and mandatory signature verification is enabled by default.
func (c *Config) setBuiltInRegistry(endpoint, encoded string, trust map[string]userRegistry) error {
	if endpoint == "" && encoded == "" {
		return nil
	}
	route, err := model.RegistryURL(endpoint)
	if err != nil || route.Scheme != "https" {
		return fmt.Errorf("built-in registry requires an HTTPS base URL")
	}
	// 与规范重编码结果比对，拒绝带多余空白或非规范填充位的 Base64 公钥。
	// Compare against canonical re-encoding to reject Base64 public keys with extra whitespace or non-canonical padding.
	key, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize || encoded != base64.StdEncoding.EncodeToString(key) {
		return fmt.Errorf("built-in registry requires a base64 Ed25519 public key")
	}
	c.builtInRegistry = officialRegistryName
	c.Registries[officialRegistryName] = model.Registry{Kind: SparseKind, URL: route.String()}
	required := true
	trust[officialRegistryName] = userRegistry{
		RequireSignature: &required,
		TrustedKeys:      map[string]string{VerificationKeyID(key): encoded},
	}
	return nil
}

// RegistryDir 优先采用本次调用显式提供的离线目录，未指定时沿用配置中的本地输入。
// RegistryDir prefers the explicit override directory for this call and falls back to the configured local directory.
func (c Config) RegistryDir(override string) string {
	if override != "" {
		return override
	}
	return c.localDir
}

// TrustFor 按不区分大小写的仓库名查询独立于远端元数据的根信任策略。
// TrustFor looks up the root trust policy independent of remote metadata by lowercased registry name.
func (c Config) TrustFor(name string) SignaturePolicy {
	return c.trust[strings.ToLower(name)]
}

// RewriteURL 以来源和完整路径边界为条件替换最长的镜像前缀。
// 带查询参数的 URL 只能在同源内改写，避免把参数泄露给另一站点。
// RewriteURL replaces the longest matching mirror prefix on origin and path-segment boundaries.
// URLs carrying query strings are rewritten only within the same origin to avoid leaking query parameters to another host.
func (c Config) RewriteURL(raw string) string {
	if len(c.mirrors) == 0 {
		return raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || model.ValidateSourceURL(raw) != nil {
		return raw
	}
	base := *parsed
	base.RawQuery, base.ForceQuery = "", false
	source, err := model.RegistryURL(base.String())
	if err != nil {
		return raw
	}
	for _, rule := range c.mirrors {
		if source.Scheme != rule.from.Scheme || source.Host != rule.from.Host {
			continue
		}
		// 必须落在完整路径段边界上，避免 /mirror 误匹配 /mirror-other。
		// Require a full path-segment boundary so /mirror does not match /mirror-other.
		if source.Path != rule.from.Path && !strings.HasPrefix(source.Path, rule.from.Path+"/") {
			continue
		}
		// 带查询参数的 URL 仅允许同源改写，防止签名 URL 参数泄露给第三方镜像主机。
		// Allow query-bearing URLs to be rewritten only on the same origin to prevent leaking signed URL parameters to third-party mirrors.
		if (parsed.RawQuery != "" || parsed.ForceQuery) && (source.Scheme != rule.to.Scheme || source.Host != rule.to.Host) {
			return raw
		}
		rewrite := *rule.to
		rewrite.Path += strings.TrimPrefix(source.Path, rule.from.Path)
		if strings.HasSuffix(parsed.Path, "/") {
			rewrite.Path += "/"
		}
		rewrite.RawQuery, rewrite.ForceQuery = parsed.RawQuery, parsed.ForceQuery
		return rewrite.String()
	}
	return raw
}

// TransportOptions 返回本次传输配置的副本。只有匹配已绑定的来源时才读取环境变量，
// 凭据为空或含不可用字符时不生成请求头。
// TransportOptions returns a copy of transport settings whose Authorization callback reads env vars only for bound origins
// and rejects empty tokens or invalid header characters.
func (c Config) TransportOptions() TransportOptions {
	options := c.transport
	if len(c.credentials) != 0 {
		options.Authorization = func(origin string) (string, error) {
			env := c.credentials[origin]
			if env == "" {
				return "", nil
			}
			token := os.Getenv(env)
			// 拒绝空令牌及空白、控制字符或非 ASCII 字符，防止注入 HTTP 头。
			// Reject empty tokens, whitespace, control characters, and non-ASCII bytes to prevent HTTP header injection.
			if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) {
				return "", fmt.Errorf("invalid or missing registry credential in %s", env)
			}
			return "Bearer " + token, nil
		}
	}
	return options
}

// mergeRegistryRoutes 先整体验证本层仓库与镜像路由，
// 再按规范化基址覆盖同名配置或相同来源前缀。
// mergeRegistryRoutes validates this layer's registry and mirror routes as a unit before overwriting entries by normalized base URL.
func mergeRegistryRoutes(result map[string]model.Registry, rules map[string]mirrorRule, registries map[string]model.Registry, mirrors map[string]string) error {
	if err := model.ValidateRegistryRoutes(registries, mirrors); err != nil {
		return err
	}
	for name, entry := range registries {
		base, _ := model.RegistryURL(entry.URL)
		entry.Kind, entry.URL = "sparse", base.String()
		result[name] = entry
	}
	for from, to := range mirrors {
		source, _ := model.RegistryURL(from)
		destination, _ := model.RegistryURL(to)
		rules[source.String()] = mirrorRule{from: source, to: destination}
	}
	return nil
}

// credentialVariable 限制 token-env 只能填写环境变量名，禁止把令牌值或表达式当作配置引用。
// credentialVariable restricts token-env to valid environment variable identifiers so raw tokens or expressions cannot be embedded.
var credentialVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// loadUserFile 读取指定层的配置，默认用户文件缺失时可以跳过，
// 显式指定的覆盖文件无法打开则报错。
// loadUserFile opens and parses one config layer, ignoring a missing default user file when optional is true while failing on explicit overrides.
func (c *Config) loadUserFile(name string, optional bool, mirrors map[string]mirrorRule, bindings map[string]credentialBinding, trust map[string]userRegistry) error {
	if name == "" {
		return nil
	}
	file, err := os.Open(name)
	if optional && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("registry configuration: %w", err)
	}
	defer file.Close()
	if err := c.readUserFile(file, mirrors, bindings, trust); err != nil {
		return fmt.Errorf("registry configuration %s: %w", name, err)
	}
	return nil
}

// readUserFile 严格解析用户 TOML 并按字段合并。诊断只报告错误类型或位置，
// 避免把配置内容带入错误消息。
// readUserFile strictly decodes user TOML and merges fields into the config.
// Diagnostics report only error categories or line/column positions so config values never leak into error messages.
func (c *Config) readUserFile(file *os.File, mirrors map[string]mirrorRule, bindings map[string]credentialBinding, trust map[string]userRegistry) error {
	var doc userRegistryFile
	// 严格禁止未知字段；返回错误时刻意隐去原始配置值与内部报错详情，避免敏感内容进入诊断日志。
	// Reject unknown fields strictly and intentionally omit raw config values or internal decode details from errors to keep secrets out of logs.
	if err := toml.NewDecoder(file).DisallowUnknownFields().Decode(&doc); err != nil {
		var unknown *toml.StrictMissingError
		var invalid *toml.DecodeError
		switch {
		case errors.As(err, &unknown):
			return fmt.Errorf("unsupported TOML field in registries.toml")
		case errors.As(err, &invalid):
			line, column := invalid.Position()
			return fmt.Errorf("invalid TOML at line %d, column %d", line, column)
		default:
			return fmt.Errorf("could not read registries.toml")
		}
	}
	if err := doc.Transport.apply(&c.transport, filepath.Dir(file.Name())); err != nil {
		return err
	}
	if doc.DefaultRegistry != nil {
		if *doc.DefaultRegistry != "" && !isRegistryName(*doc.DefaultRegistry) {
			return fmt.Errorf("default-registry: expected a registry name")
		}
		c.defaultRegistry = *doc.DefaultRegistry
	}
	if doc.Offline != nil {
		c.offline = *doc.Offline
	}
	registries := make(map[string]model.Registry, len(doc.Registries))
	names := make(map[string]bool, len(doc.Registries))
	for _, name := range slices.Sorted(maps.Keys(doc.Registries)) {
		entry := doc.Registries[name]
		key := strings.ToLower(name)
		if !isRegistryName(name) || names[key] {
			return fmt.Errorf("invalid or duplicate registry name")
		}
		names[key] = true
		// 信任配置与路由分层处理，允许只更新某仓库的公钥、阈值或签名要求而不重写其地址。
		// Merge trust settings independently of routing so users may update keys, thresholds, or signature requirements without repeating the URL.
		if entry.TrustedKeys != nil || entry.RequireSignature != nil || entry.SignatureThreshold != nil {
			layer := trust[key]
			if entry.TrustedKeys != nil {
				layer.TrustedKeys = entry.TrustedKeys
			}
			if entry.RequireSignature != nil {
				layer.RequireSignature = entry.RequireSignature
			}
			if entry.SignatureThreshold != nil {
				layer.SignatureThreshold = entry.SignatureThreshold
			}
			trust[key] = layer
			// 只覆盖信任策略时跳过路由合并，避免以空 URL 触发路由校验失败或抹除已有地址。
			// Skip route merging for trust-only overrides so an empty URL does not fail validation or erase an existing endpoint.
			if entry.URL == "" && entry.Kind == "" && entry.TokenEnv == nil {
				continue
			}
		}
		registries[name] = entry.Registry
	}
	if err := mergeRegistryRoutes(c.Registries, mirrors, registries, doc.Mirrors); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(doc.Registries)) {
		entry := doc.Registries[name]
		if entry.TokenEnv == nil {
			continue
		}
		// 显式空串用于撤销前一层的凭据绑定，省略字段则保留原设置。
		// An explicit empty string clears a credential binding from earlier layers; omitting the field preserves it.
		if *entry.TokenEnv == "" {
			delete(bindings, name)
			continue
		}
		origin, err := TransportOrigin(c.Registries[name].URL)
		if err != nil || !strings.HasPrefix(origin, "https://") || !credentialVariable.MatchString(*entry.TokenEnv) {
			return fmt.Errorf("registries.%s.token-env: expected an environment variable name for an HTTPS endpoint", name)
		}
		bindings[name] = credentialBinding{origin: origin, env: *entry.TokenEnv}
	}
	return nil
}

// apply 检查超时、并发度和重试次数并应用本层选项。
// 相对 CA 文件路径以声明它的配置文件为基准，代理必须是无凭据的源地址或 direct。
// apply validates and merges timeout, concurrency, retry, CA bundle, proxy, and insecure flags.
// Relative CA bundle paths resolve against the declaring config file's directory; proxy must be a credential-free origin or "direct".
func (t userTransport) apply(options *TransportOptions, dir string) error {
	if t.Timeout != nil {
		value, err := time.ParseDuration(*t.Timeout)
		if err != nil || value <= 0 {
			return fmt.Errorf("transport.timeout: expected a positive duration")
		}
		options.Timeout = value
	}
	if t.MaxConcurrent != nil {
		if *t.MaxConcurrent < 1 || *t.MaxConcurrent > 128 {
			return fmt.Errorf("transport.max-concurrent: expected an integer from 1 to 128")
		}
		options.MaxConcurrent = *t.MaxConcurrent
	}
	if t.Retries != nil {
		if *t.Retries < 0 || *t.Retries > 10 {
			return fmt.Errorf("transport.retries: expected an integer from 0 to 10")
		}
		options.Retries = *t.Retries
	}
	if t.CABundle != nil {
		options.CABundle = *t.CABundle
		if options.CABundle != "" && !filepath.IsAbs(options.CABundle) {
			options.CABundle = filepath.Join(dir, options.CABundle)
		}
	}
	if t.Proxy != nil {
		if *t.Proxy != "" && *t.Proxy != "direct" {
			base, err := model.RegistryURL(*t.Proxy)
			if err != nil || base.Path != "" {
				return fmt.Errorf("transport.proxy: expected an HTTP or HTTPS origin without credentials, or direct")
			}
		}
		options.Proxy = *t.Proxy
	}
	if t.AllowInsecure != nil {
		options.AllowInsecure = *t.AllowInsecure
	}
	return nil
}
