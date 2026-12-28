// net.hpp 为 TCP、UDP 和系统名称解析提供带截止时间的同步接口。
// net.hpp provides synchronous TCP, UDP, and system name resolution with deadlines.

#pragma once

#include <asio/io_context.hpp>
#include <asio/ip/tcp.hpp>
#include <asio/ip/udp.hpp>
#include <kaede/ip.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <chrono>
#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace kaede::net {

using ip::endpoint;
using timeout = std::chrono::milliseconds;
inline constexpr timeout default_timeout{5000};
inline constexpr std::size_t max_read = 16u << 20;
inline constexpr std::size_t max_datagram = 65507;

// 构造 IPv4 回环端点 127.0.0.1:port（默认临时端口 0）。
// Returns 127.0.0.1:port.
inline endpoint loopback(std::uint16_t port = 0) {
    return {ip::address(ip::ipv4{127, 0, 0, 1}), port};
}

// 精确判定 kaede::error 是否代表 Asio 超时错误。
// Checks whether e represents asio::error::timed_out.
inline bool timed_out(kaede::error e) noexcept {
    return e.code == errc::unavailable && e.native == static_cast<int>(asio::error::timed_out);
}

namespace detail {

using tcp = asio::ip::tcp;
using udp = asio::ip::udp;
using clock = std::chrono::steady_clock;
using status = asio::error_code;

// 校验超时值为正且不超过 24 小时。
// Validates 0 < limit <= 24h.
inline bool valid(timeout limit) {
    return limit.count() > 0 && limit <= std::chrono::hours(24);
}

// 将 asio::error_code 映射为 kaede::error（保留 native）。
// Maps asio::error_code to kaede::error.
inline error failure(status ec) {
    if (ec == asio::error::message_size) return {errc::too_large, ec.value()};
    if (ec == asio::error::timed_out || ec == asio::error::connection_refused ||
        ec == asio::error::network_unreachable || ec == asio::error::host_unreachable)
        return {errc::unavailable, ec.value()};
    if (ec == asio::error::access_denied) return {errc::permission_denied, ec.value()};
    if (ec == asio::error::address_in_use) return {errc::already_exists, ec.value()};
    return {errc::io_error, ec.value()};
}

// 将 kaede::ip::endpoint 转为 Asio tcp::endpoint / udp::endpoint。
// Converts portable endpoint to Asio native endpoint.
template<class Protocol>
inline typename Protocol::endpoint native(const endpoint& ep) {
    if (ep.host.is_v4()) {
        asio::ip::address_v4::bytes_type b;
        std::copy_n(ep.host.data(), 4, b.begin());
        return {asio::ip::address_v4(b), ep.port};
    }
    asio::ip::address_v6::bytes_type b;
    std::copy_n(ep.host.data(), 16, b.begin());
    return {asio::ip::address_v6(b), ep.port};
}

// 将 Asio 端点转回 kaede::ip::endpoint，拒绝带 scope_id 的链路本地 IPv6。
// Converts Asio endpoint back, rejecting scoped IPv6 addresses.
template<class End>
inline result<endpoint> from_native(const End& ep) {
    auto a = ep.address();
    if (a.is_v4()) return endpoint{ip::address(a.to_v4().to_bytes()), ep.port()};
    if (a.to_v6().scope_id()) return errc::invalid_data;
    return endpoint{ip::address(a.to_v6().to_bytes()), ep.port()};
}

// 单所有权 I/O 通道模板，封装独立 io_context 与套接字对象。
// Single-owner Asio io_context + socket bundle.
//
// One owner and one outstanding operation per channel. Cancel and drain before
// any buffer or captured reference goes out of scope. A completion racing the
// deadline may already have transferred bytes, so preserve a successful result.
template<class Socket>
struct channel {
    asio::io_context context;
    Socket socket{context};

    // 核心限时调度器：运行至 until，未完成则取消/关闭并 drain context.run()，
    // 保留与超时竞态成功的真实完成状态。
    // Runs one async op until deadline, cancelling and draining on timeout.
    template<class Start>
    status wait(clock::time_point until, Start start) {
        if (clock::now() >= until) return asio::error::timed_out;
        context.restart();
        status result;
        bool done = false;
        start([&](status ec) { result = ec; done = true; });
        context.run_until(until);
        if (!done) {
            status ignored;
            socket.cancel(ignored);
            if (ignored) socket.close(ignored);
            context.restart();
            context.run();
            if (result == asio::error::operation_aborted) return asio::error::timed_out;
        }
        return result;
    }

    // 查询套接字本地绑定端点并转换回 kaede::ip::endpoint。
    // Returns local bound endpoint.
    result<endpoint> local() const {
        status ec;
        auto ep = socket.local_endpoint(ec);
        if (ec) return failure(ec);
        return from_native(ep);
    }
};

} // namespace detail

// 同步解析 IP 字面量或合法 ASCII DNS 名（端口 1–65535），跳过带 scope 的地址并对结果按 IP 去重。
// Resolves an IP literal or strict DNS name to deduplicated endpoints.
//
// Name service is synchronous. Socket deadlines start after the resolver returns.
inline result<std::vector<endpoint>> resolve(std::string_view host, unsigned port) {
    if (!port || port > 65535) return errc::invalid_argument;
    auto a = ip::parse(host);
    if (a) return std::vector<endpoint>{{*a, static_cast<std::uint16_t>(port)}};
    if (!ip::is_dns_name(host)) return errc::invalid_argument;
    asio::io_context context;
    detail::tcp::resolver resolver(context);
    detail::status ec;
    auto list = resolver.resolve(std::string(host), std::to_string(port),
                                 asio::ip::resolver_base::numeric_service, ec);
    if (ec) {
        if (ec == asio::error::host_not_found) return {errc::not_found, ec.value()};
        return {errc::unavailable, ec.value()};
    }
    std::vector<endpoint> out;
    for (const auto& entry : list) {
        auto ep = detail::from_native(entry.endpoint());
        if (ep && std::none_of(out.begin(), out.end(), [&](const endpoint& old) {
                return old.host == ep->host;
            })) out.push_back(*ep);
    }
    if (out.empty()) return errc::not_found;
    return out;
}

// 仅可移动的同步限时 TCP 连接流（支持 connect 双重载、
// read_some/read_exact/write_all/shutdown_send/close）。
// Move-only deadline-aware TCP client/accepted stream.
class tcp_stream {
    using channel = detail::channel<detail::tcp::socket>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    tcp_stream() = default;
    friend class tcp_listener;

    // 私有拨号函数：拒绝端口 0 或未指定地址，在 deadline 前执行 async_connect。
    // Internal connect helper with absolute deadline.
    static result<tcp_stream> dial(const endpoint& peer, detail::clock::time_point deadline) {
        if (!peer.port || peer.host.is_unspecified()) return errc::invalid_argument;
        tcp_stream out;
        auto dest = detail::native<detail::tcp>(peer);
        auto ec = out.p_->wait(deadline, [&](auto done) { out.p_->socket.async_connect(dest, done); });
        if (ec) return detail::failure(ec);
        return out;
    }

    // 统一读取实现（max_read = 16 MiB）。exact 为 false 时遇 EOF 返回已有字节（空串代表正常 EOF），
    // exact 为 true 时部分读失败会立即 close()。
    // Shared read loop for read_some and read_exact.
    result<std::string> receive(std::size_t count, timeout limit, bool exact) {
        if (!p_ || !detail::valid(limit) || (!exact && !count)) return errc::invalid_argument;
        if (count > max_read) return errc::too_large;
        auto end = detail::clock::now() + limit;
        std::string data(count, '\0');
        std::size_t used = 0;
        while (used < count) {
            const auto before = used;
            auto ec = p_->wait(end, [&](auto done) {
                p_->socket.async_read_some(asio::buffer(data.data() + used, count - used),
                    [&, done](detail::status status, std::size_t n) { used += n; done(status); });
            });
            if (ec || used == before) {
                if (!ec) ec = asio::error::eof;
                if (!exact && ec == asio::error::eof) break;
                if (exact && used) close();
                return detail::failure(ec);
            }
            if (!exact) break;
        }
        data.resize(used);
        return data;
    }

public:
    // 校验超时并连接指定端点（另有按主机名+端口解析并均分超时预算的重载见 L183）。
    // Connects to an endpoint within limit (default 5 s. Hostname+port overload at L183).
    static result<tcp_stream> connect(const endpoint& peer, timeout limit = default_timeout) {
        if (!detail::valid(limit)) return errc::invalid_argument;
        return dial(peer, detail::clock::now() + limit);
    }

    // 先调用 resolve 再按剩余候选数均分时间预算逐一尝试拨号。
    // Resolves host and evenly splits remaining timeout budget across candidate addresses.
    static result<tcp_stream> connect(std::string_view host, unsigned port,
                                      timeout limit = default_timeout) {
        if (!detail::valid(limit)) return errc::invalid_argument;
        auto peers = resolve(host, port);
        if (!peers) return peers.error();
        auto end = detail::clock::now() + limit;
        error last{errc::unavailable};
        auto remaining = static_cast<detail::clock::duration::rep>(peers->size());
        for (const auto& peer : *peers) {
            // Leave time for the next address family even when the first one
            // does not respond. An early refusal returns its unused time.
            auto now = detail::clock::now();
            if (now >= end) return detail::failure(asio::error::timed_out);
            auto stream = dial(peer, now + (end - now) / remaining);
            if (stream) return stream;
            last = stream.error();
            --remaining;
        }
        return last;
    }

    // 返回 TCP 本地端点。
    // Returns local TCP endpoint.
    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }
    // 返回 TCP 对端端点。
    // Returns remote TCP peer endpoint.
    result<endpoint> remote() const {
        if (!p_) return errc::invalid_argument;
        detail::status ec;
        auto peer = p_->socket.remote_endpoint(ec);
        if (ec) return detail::failure(ec);
        return detail::from_native(peer);
    }

    // 读取至多 capacity 字节。返回成功空串表示对端有序 EOF。
    // Reads up to capacity bytes (empty success = orderly EOF).
    //
    // A successful empty read means orderly EOF. Exact reads never return short data.
    result<std::string> read_some(std::size_t capacity = 8192, timeout limit = default_timeout) {
        return receive(capacity, limit, false);
    }
    // 精确读取 count 字节，绝不返回短数据。
    // Reads exactly count bytes or fails (closing on partial read).
    result<std::string> read_exact(std::size_t count, timeout limit = default_timeout) {
        return receive(count, limit, true);
    }

    // 循环写完所有字节。任何失败或零字节进展立即 close() 以防半截消息重试污染流。
    // Writes all bytes or closes connection on error/short failure.
    result<void> write_all(std::string_view data, timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        auto end = detail::clock::now() + limit;
        while (!data.empty()) {
            std::size_t sent = 0;
            auto ec = p_->wait(end, [&](auto done) {
                p_->socket.async_write_some(asio::buffer(data.data(), data.size()),
                    [&, done](detail::status status, std::size_t n) { sent = n; done(status); });
            });
            if (ec || !sent) {
                close(); // Do not retry a partially written message on this connection.
                if (ec) return detail::failure(ec);
                return errc::io_error;
            }
            data.remove_prefix(sent);
        }
        return {};
    }

    // 半关闭发送方向（发送 FIN），保留接收能力。
    // Half-closes the send side (shutdown_send).
    result<void> shutdown_send() {
        if (!p_) return errc::invalid_argument;
        detail::status ec;
        p_->socket.shutdown(asio::socket_base::shutdown_send, ec);
        if (ec) return detail::failure(ec);
        return {};
    }
    // 释放通道并关闭底层套接字。
    // Closes and resets the underlying channel.
    void close() noexcept { p_.reset(); }
};

// 同步限时 TCP 服务端监听器。
// Move-only TCP acceptor wrapper.
class tcp_listener {
    using channel = detail::channel<detail::tcp::acceptor>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    tcp_listener() = default;

public:
    // 打开、绑定并开始监听指定端点（backlog > 0）。
    // Opens, binds, and listens on bind_to.
    static result<tcp_listener> listen(const endpoint& bind_to = loopback(), int backlog = 64) {
        if (backlog <= 0) return errc::invalid_argument;
        tcp_listener out;
        auto ep = detail::native<detail::tcp>(bind_to);
        detail::status ec;
        auto& socket = out.p_->socket;
        socket.open(ep.protocol(), ec);
        if (!ec) socket.bind(ep, ec);
        if (!ec) socket.listen(backlog, ec);
        if (ec) return detail::failure(ec);
        return out;
    }

    // 返回监听器的实际绑定端点（适合 port = 0 获取系统分配端口）。
    // Returns bound listening endpoint.
    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }

    // 在限时内接受一条入站 TCP 连接并返回 tcp_stream。
    // Accepts one incoming connection within limit.
    result<tcp_stream> accept(timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        tcp_stream peer;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_accept(peer.p_->socket, done);
        });
        if (ec) return detail::failure(ec);
        return peer;
    }
    // 关闭监听器。
    // Closes the listener.
    void close() noexcept { p_.reset(); }
};

// UDP 接收数据报结构体，包含来源端点 from 与负载 data。
// Received UDP datagram (from, data).
struct datagram {
    endpoint from;
    std::string data;
};

// 同步限时 UDP 套接字（单报上限 max_datagram = 65507 字节）。
// Move-only deadline-aware UDP socket.
class udp_socket {
    using channel = detail::channel<detail::udp::socket>;
    std::unique_ptr<channel> p_ = std::make_unique<channel>();
    udp_socket() = default;
public:
    // 创建并绑定 UDP 套接字。
    // Opens and binds a UDP socket.
    static result<udp_socket> bind(const endpoint& bind_to = loopback()) {
        udp_socket out;
        auto ep = detail::native<detail::udp>(bind_to);
        detail::status ec;
        out.p_->socket.open(ep.protocol(), ec);
        if (!ec) out.p_->socket.bind(ep, ec);
        if (ec) return detail::failure(ec);
        return out;
    }

    // 返回 UDP 本地绑定端点。
    // Returns local bound endpoint.
    result<endpoint> local() const {
        if (!p_) return errc::invalid_argument;
        return p_->local();
    }

    // 向指定端点发送完整 UDP 报（拒绝端口 0、未指定地址与超过 65507 字节数据）。
    // Sends one full UDP datagram (rejects port 0, unspecified address, and payloads over 65507
    // bytes).
    result<void> send_to(const endpoint& peer, std::string_view data,
                         timeout limit = default_timeout) {
        if (!p_ || !peer.port || peer.host.is_unspecified() || !detail::valid(limit))
            return errc::invalid_argument;
        if (data.size() > max_datagram) return errc::too_large;
        auto dest = detail::native<detail::udp>(peer);
        std::size_t sent = 0;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_send_to(asio::buffer(data.data(), data.size()), dest,
                [&, done](detail::status status, std::size_t n) { sent = n; done(status); });
        });
        if (ec) return detail::failure(ec);
        if (sent != data.size()) return errc::io_error;
        return {};
    }

    // 预分配 capacity + 1 字节缓冲，即使在短成功截断的 OS 上也能精确检出超长数据报并返回
    // too_large。
    // Receives one datagram using a +1 sentinel byte to detect truncation.
    result<datagram> receive(std::size_t capacity = max_datagram, timeout limit = default_timeout) {
        if (!p_ || !detail::valid(limit)) return errc::invalid_argument;
        if (capacity > max_datagram) return errc::too_large;
        // One extra byte detects truncation even on systems returning a short success.
        std::string data(capacity + 1, '\0');
        detail::udp::endpoint from;
        std::size_t received = 0;
        auto ec = p_->wait(detail::clock::now() + limit, [&](auto done) {
            p_->socket.async_receive_from(asio::buffer(data), from,
                [&, done](detail::status status, std::size_t n) { received = n; done(status); });
        });
        if (ec) return detail::failure(ec);
        if (received > capacity) return errc::too_large;
        auto ep = detail::from_native(from);
        if (!ep) return ep.error();
        data.resize(received);
        return datagram{*ep, std::move(data)};
    }
    // 关闭 UDP 套接字。
    // Closes the UDP socket.
    void close() noexcept { p_.reset(); }
};

} // namespace kaede::net
