// registry.go 定义稀疏索引注册表声明、路由冲突校验以及基址 URL 规范化逻辑。
// registry.go defines sparse-index registry declarations, route conflict validation, and base URL normalization.

package model

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// Registry 把逻辑注册表名映射到稀疏索引入口，省略 Kind 时也使用 sparse。
// Registry maps a logical registry name to a sparse-index endpoint; an empty Kind defaults to "sparse".
type Registry struct {
	// Kind 为注册表索引协议类型，目前仅支持留空或 "sparse"。
	// Kind is the registry index protocol type; currently only empty or "sparse" is supported.
	Kind string `toml:"kind,omitempty"`
	// URL 为注册表稀疏索引的规范化 HTTP/HTTPS 基址。
	// URL is the normalized HTTP/HTTPS base URL for the sparse index.
	URL string `toml:"url"`
}

// ValidateRegistryRoutes 仅校验路由语法和规范化后的重名冲突。
// 能否访问 HTTP 地址由本机传输策略决定。
// ValidateRegistryRoutes checks only route syntax and normalized duplicate conflicts.
// Whether HTTP endpoints may be accessed is governed by local transport policy.
func ValidateRegistryRoutes(registries map[string]Registry, mirrors map[string]string) error {
	// 校验注册表定义：名称大小写不敏感唯一，且基址可安全规范化。
	// Validate registry entries: names must be unique case-insensitively and base URLs must normalize safely.
	names := make(map[string]bool, len(registries))
	for _, name := range sortedKeys(registries) {
		if !ValidName(name) {
			return fmt.Errorf("registries: invalid registry name")
		}
		folded := strings.ToLower(name)
		if names[folded] {
			return fmt.Errorf("registries.%s: duplicate registry name", name)
		}
		names[folded] = true
		entry := registries[name]
		if entry.Kind != "" && entry.Kind != "sparse" {
			return fmt.Errorf("registries.%s.kind: expected sparse", name)
		}
		if _, err := RegistryURL(entry.URL); err != nil {
			return fmt.Errorf("registries.%s.url: %w", name, err)
		}
	}
	// 校验镜像映射：按规范化后的源前缀 URL 去重，避免等价写法（如默认端口或尾部斜杠）重复配置。
	// Validate mirror mappings: deduplicate by normalized source prefix so equivalent URLs (default port, trailing slash) cannot collide.
	prefixes := make(map[string]bool, len(mirrors))
	for _, from := range sortedKeys(mirrors) {
		prefix, err := RegistryURL(from)
		if err != nil {
			return fmt.Errorf("mirrors: invalid source prefix: %w", err)
		}
		if _, err := RegistryURL(mirrors[from]); err != nil {
			return fmt.Errorf("mirrors: invalid destination prefix: %w", err)
		}
		key := prefix.String()
		if prefixes[key] {
			return fmt.Errorf("mirrors: duplicate URL prefix")
		}
		prefixes[key] = true
	}
	return nil
}

// RegistryURL 规范化注册表或镜像的基址，统一主机名、IP 写法和默认端口。
// 基址必须能安全地追加对象路径，因此不接受凭据、查询参数或片段。
// RegistryURL normalizes a registry or mirror base URL across hostname casing, IP formatting, and default ports.
// Because object paths are safely appended to it, credentials, queries, and fragments are rejected.
func RegistryURL(raw string) (*url.URL, error) {
	badURL := fmt.Errorf("expected a normalized HTTP or HTTPS base URL without credentials, query or fragment")
	if err := ValidateSourceURL(raw); err != nil {
		return nil, badURL
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.ForceQuery || parsed.RawQuery != "" {
		return nil, badURL
	}
	// 拒绝编码的斜杠、反斜杠和冗余路径段，避免镜像匹配与实际请求使用不同的路径边界。
	// Reject encoded slashes, backslashes, and redundant separators so mirror matching agrees with request paths.
	escaped := strings.ToLower(parsed.EscapedPath())
	if strings.Contains(escaped, "%2f") || strings.Contains(parsed.Path, "\\") || strings.Contains(parsed.Path, "//") {
		return nil, badURL
	}
	// 去除单个尾部斜杠后要求路径已规范化，并清空 RawPath 以免保留非规范编码形式。
	// After trimming a single trailing slash, require a clean path and clear RawPath to drop non-canonical encodings.
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	if parsed.Path != "" && path.Clean(parsed.Path) != parsed.Path {
		return nil, badURL
	}
	parsed.RawPath = ""
	// 统一主机名小写，剥离对应协议的默认端口，并将 IP 字面量规范化（IPv6 无端口时保留方括号）。
	// Lowercase the hostname, strip scheme default ports, and canonicalize IP literals (retaining brackets for portless IPv6).
	host := strings.ToLower(parsed.Hostname())
	port, _ := strconv.Atoi(parsed.Port())
	if parsed.Scheme == "https" && port == 443 || parsed.Scheme == "http" && port == 80 {
		port = 0
	}
	ip, err := netip.ParseAddr(host)
	if err == nil {
		host = ip.String()
	}
	if port != 0 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	} else if ip.Is6() {
		host = "[" + host + "]"
	}
	parsed.Host = host
	return parsed, nil
}
