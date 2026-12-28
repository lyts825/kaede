// ip.hpp 解析、分类和格式化 IP 地址、端点及 CIDR 网段。
// ip.hpp parses, classifies, and formats IP addresses, endpoints, and CIDR blocks.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <cstddef>
#include <cstdint>
#include <string>
#include <string_view>

namespace kaede::ip {

using ipv4 = std::array<std::uint8_t, 4>;
using ipv6 = std::array<std::uint8_t, 16>;

namespace detail {

// 解析无前导零且不超过 limit 的十进制无符号整数（用于八位组、端口、CIDR 前缀）。
// Parses a strict decimal integer without leading zeros up to limit.
inline bool decimal(std::string_view s, unsigned limit, unsigned& value) {
    if (s.empty() || (s.size() > 1 && s[0] == '0')) return false;
    value = 0;
    for (char c : s) {
        if (c < '0' || c > '9') return false;
        value = value * 10 + static_cast<unsigned>(c - '0');
        if (value > limit) return false;
    }
    return true;
}

// 严格解析四段点分十进制 IPv4（每段 0–255、无前导零）。
// Parses strict dotted-quad IPv4 into 4 bytes.
inline bool dotted(std::string_view input, std::uint8_t* bytes) {
    for (int i = 0; i < 4; ++i) {
        auto end = input.find('.');
        unsigned octet;
        if ((end == input.npos) != (i == 3) || !decimal(input.substr(0, end), 255, octet))
            return false;
        bytes[i] = static_cast<std::uint8_t>(octet);
        if (i < 3) input.remove_prefix(end + 1);
    }
    return true;
}

// 将 4 字节格式化为规范点分十进制 IPv4 字符串。
// Formats 4 bytes as dotted-quad IPv4.
inline std::string dotted_string(const std::uint8_t* bytes) {
    std::string out = std::to_string(bytes[0]);
    for (int i = 1; i < 4; ++i) {
        out += '.';
        out += std::to_string(bytes[i]);
    }
    return out;
}

// 解析 IPv6 :: 一侧的十六进制分组（每组 1–4 位）。仅当 last == true 时允许末尾内嵌 IPv4
// 点分格式占最后 4 字节。
// Parses one side of an IPv6 :: split, allowing embedded IPv4 only at the end.
//
// Parse a side of "::". An IPv4 literal can occupy the final two groups only.
inline bool groups(std::string_view part, bool last, ipv6& bytes, std::size_t& used) {
    if (part.empty()) return true;
    if (part.back() == ':') return false;
    while (!part.empty()) {
        const auto end = part.find(':');
        auto group = part.substr(0, end);
        if (last && end == part.npos && group.find('.') != group.npos) {
            if (used > 12 || !dotted(group, bytes.data() + used)) return false;
            used += 4;
            return true;
        }
        if (used >= 16 || group.empty() || group.size() > 4) return false;
        unsigned n = 0;
        for (char c : group) {
            n *= 16;
            if (c >= '0' && c <= '9') n += c - '0';
            else if (c >= 'a' && c <= 'f') n += c - 'a' + 10;
            else if (c >= 'A' && c <= 'F') n += c - 'A' + 10;
            else return false;
        }
        bytes[used++] = static_cast<std::uint8_t>(n >> 8);
        bytes[used++] = static_cast<std::uint8_t>(n);
        if (end == part.npos) break;
        part.remove_prefix(end + 1);
    }
    return true;
}

} // namespace detail

// 在固定长度的缓冲区内保存 IPv4 或 IPv6 地址，用地址族标记区分。
// Stores an IPv4 or IPv6 address in a fixed-size buffer with a family flag.
class address {
    ipv6 bytes_{};
    bool v6_;
public:
    // 由 4 字节 IPv4 构造。
    // Constructs an IPv4 address.
    explicit address(ipv4 bytes) noexcept : v6_(false) {
        std::copy(bytes.begin(), bytes.end(), bytes_.begin());
    }
    // 由 16 字节 IPv6 构造。
    // Constructs an IPv6 address.
    explicit address(ipv6 bytes) noexcept : bytes_(bytes), v6_(true) {}
    bool is_v4() const noexcept { return !v6_; }
    bool is_v6() const noexcept { return v6_; }
    std::size_t size() const noexcept { return v6_ ? 16 : 4; }
    const std::uint8_t* data() const noexcept { return bytes_.data(); }
    bool is_unspecified() const noexcept { return bytes_ == ipv6{}; }
    bool is_loopback() const noexcept {
        if (!v6_) return bytes_[0] == 127;
        ipv6 loop{};
        loop[15] = 1;
        return bytes_ == loop;
    }
    bool is_multicast() const noexcept {
        return v6_ ? bytes_[0] == 255 : (bytes_[0] & 0xf0) == 0xe0;
    }
    bool is_v4_mapped() const noexcept {
        return v6_ && bytes_[10] == 255 && bytes_[11] == 255 &&
               std::all_of(data(), data() + 10, [](std::uint8_t b) { return b == 0; });
    }

    // 按 RFC 5952 规范格式化：IPv4-mapped 输出 ::ffff:x.x.x.x，其余 IPv6
    // 压缩首个最长连续零组（至少 2 组）。
    // Canonical formatter implementing RFC 5952 zero compression.
    std::string str() const {
        if (!v6_) return detail::dotted_string(data());
        if (is_v4_mapped()) return "::ffff:" + detail::dotted_string(data() + 12);
        // Compress the first longest run of at least two zero groups.
        std::size_t start = 8, count = 1, run = 0;
        for (std::size_t i = 0; i < 8; ++i) {
            run = (bytes_[2*i] || bytes_[2*i+1]) ? 0 : run + 1;
            if (run > count) { count = run; start = i + 1 - run; }
        }
        std::string out;
        for (std::size_t i = 0; i < 8;) {
            if (i == start) { out += "::"; i += count; continue; }
            if (!out.empty() && out.back() != ':') out += ':';
            unsigned n = (bytes_[2*i] << 8) | bytes_[2*i+1];
            for (int shift = 12; shift >= 0; shift -= 4)
                if ((n >> shift) || !shift) out += "0123456789abcdef"[(n >> shift) & 15];
            ++i;
        }
        return out;
    }

    friend bool operator==(const address& a, const address& b) noexcept {
        return a.v6_ == b.v6_ && a.bytes_ == b.bytes_;
    }
    friend bool operator!=(const address& a, const address& b) noexcept { return !(a == b); }
};

// 解析 IPv4 或 IPv6 字面量（长度 1–45），仅允许至多一个 :: 压缩段。
// Strictly parses IPv4 or IPv6 literals.
inline result<address> parse(std::string_view input) {
    if (input.empty() || input.size() > 45) return errc::invalid_data;
    if (input.find(':') == input.npos) {
        ipv4 bytes{};
        if (!detail::dotted(input, bytes.data())) return errc::invalid_data;
        return address(bytes);
    }
    ipv6 bytes{};
    std::size_t used = 0;
    const auto split = input.find("::");
    if (split == input.npos) {
        if (!detail::groups(input, true, bytes, used) || used != 16) return errc::invalid_data;
    } else {
        if (!detail::groups(input.substr(0, split), false, bytes, used)) return errc::invalid_data;
        ipv6 tail{};
        std::size_t n = 0;
        if (!detail::groups(input.substr(split + 2), true, tail, n) || used + n >= 16)
            return errc::invalid_data;
        std::copy_n(tail.begin(), n, bytes.end() - n);
    }
    return address(bytes);
}

// 校验 ASCII DNS 主机名（允许单个尾随根点 .，总长 1–253，每标签 1–63 字母/数字/- 且首尾非 -），并
// 排除纯数字或 0x 十六进制标签 以防冒充 IP。
// Validates ASCII DNS names while rejecting numeric/hex pseudo-IP hostnames.
//
// ASCII DNS names only. Numeric hosts must pass the strict address parser
// instead of being reinterpreted by a platform resolver (e.g. "127.1").
inline bool is_dns_name(std::string_view s) {
    if (s.empty()) return false;
    if (s.back() == '.') s.remove_suffix(1);
    if (s.empty() || s.size() > 253 || s.back() == '.') return false;
    bool numeric = true;
    auto digit = [](char c) { return '0' <= c && c <= '9'; };
    auto hex = [&](char c) { return digit(c) || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F'); };
    while (!s.empty()) {
        const auto dot = s.find('.');
        auto label = s.substr(0, dot);
        if (label.empty() || label.size() > 63 || label.front() == '-' || label.back() == '-')
            return false;
        for (char c : label)
            if (!digit(c) && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') && c != '-')
                return false;
        const bool hex_number = label.size() > 2 && label[0] == '0' &&
                                (label[1] == 'x' || label[1] == 'X') &&
                                std::all_of(label.begin() + 2, label.end(), hex);
        numeric = numeric && (hex_number || std::all_of(label.begin(), label.end(), digit));
        if (dot == s.npos) break;
        s.remove_prefix(dot + 1);
    }
    return !numeric;
}

// IP 地址 + 16 位端口对。
// Address and TCP/UDP port pair.
struct endpoint {
    address host;
    std::uint16_t port;

    // 格式化端点：IPv6 自动加方括号 [addr]:port。
    // Formats endpoint with brackets around IPv6 hosts.
    std::string str() const {
        return (host.is_v6() ? "[" + host.str() + "]:" : host.str() + ":") + std::to_string(port);
    }
};

// 严格解析 0–65535 无前导零端口号。
// Parses a strict port number (0–65535).
inline result<std::uint16_t> parse_port(std::string_view value) {
    unsigned n;
    if (!detail::decimal(value, 65535, n)) return errc::invalid_data;
    return static_cast<std::uint16_t>(n);
}

// 解析 ipv4:port 或 [ipv6]:port，强制 IPv6 必须带方括号且 IPv4 不得带方括号。
// Parses endpoint requiring brackets iff host is IPv6.
inline result<endpoint> parse_endpoint(std::string_view s) {
    const auto sep = s.rfind(':');
    if (sep == s.npos || !sep) return errc::invalid_data;
    auto host = s.substr(0, sep);
    const bool bracketed = host.front() == '[';
    if (bracketed) {
        if (host.back() != ']') return errc::invalid_data;
        host = host.substr(1, host.size() - 2);
    }
    auto a = parse(host);
    auto port = parse_port(s.substr(sep + 1));
    if (!a || !port || bracketed != a->is_v6()) return errc::invalid_data;
    return endpoint{*a, *port};
}

// CIDR 网段（构造时已按掩码归一化 base_），暴露 base()、prefix()、contains(ip)。
// Masked CIDR network supporting containment checks.
class network {
    address base_;
    unsigned prefix_;

    // 按前 prefix 位保留网络位并清零主机位。
    // Applies CIDR prefix mask to an address.
    static address masked(const address& ip, unsigned prefix) noexcept {
        ipv6 b{};
        for (std::size_t i = 0; prefix; ++i) {
            const auto bits = prefix < 8 ? prefix : 8;
            b[i] = static_cast<std::uint8_t>(ip.data()[i] & (0xffu << (8 - bits)));
            prefix -= bits;
        }
        if (ip.is_v4()) return address(ipv4{b[0], b[1], b[2], b[3]});
        return address(b);
    }

    // 私有构造函数，保证 base_ 始终处于归一化状态。
    // Private constructor storing masked base address.
    network(const address& ip, unsigned prefix) : base_(masked(ip, prefix)), prefix_(prefix) {}
    friend result<network> parse_cidr(std::string_view);

public:
    address base() const noexcept { return base_; }
    unsigned prefix() const noexcept { return prefix_; }
    bool contains(const address& ip) const noexcept {
        return ip.is_v6() == base_.is_v6() && masked(ip, prefix_) == base_;
    }
    // 格式化为 <base>/<prefix>。
    // Formats as canonical CIDR notation.
    std::string str() const { return base_.str() + "/" + std::to_string(prefix_); }
};

// 解析 ip/prefix（IPv4 前缀 0–32，IPv6 前缀 0–128）。
// Parses an IPv4 or IPv6 CIDR block.
inline result<network> parse_cidr(std::string_view s) {
    const auto slash = s.find('/');
    if (slash == s.npos) return errc::invalid_data;
    auto ip = parse(s.substr(0, slash));
    unsigned bits;
    if (!ip || !detail::decimal(s.substr(slash + 1), ip->is_v4() ? 32 : 128, bits))
        return errc::invalid_data;
    return network(*ip, bits);
}

} // namespace kaede::ip
