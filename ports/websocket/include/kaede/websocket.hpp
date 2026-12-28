// websocket.hpp 通过同步客户端收发 WebSocket 消息，并校验文本、关闭状态和长度上限。
// websocket.hpp sends and receives WebSocket messages synchronously with text, close status, and
// size checks.

#pragma once

#include <kaede/http.hpp>
#include <kaede/result.hpp>
#include <kaede/url.hpp>
#include <utf8.h>
#include <cstddef>
#include <cstdint>
#include <memory>
#include <string>
#include <string_view>
#include <utility>

namespace kaede::websocket {

using options = http::options;
// WebSocket 入站事件类型：文本帧、二进制帧或对端关闭帧。
// Received frame/event kind.
enum class kind { text, binary, closed };

// 收到的消息。当 type == kind::closed 时 data 存关闭原因、close_code 存状态码。
// Incoming WebSocket message or close frame.
struct message {
    kind type;
    std::string data; // For kind::closed this is the peer's close reason.
    std::uint16_t close_code = 0;
};

// 识别读超时错误（调用方可安全重试 receive()）。
// Checks whether an error is a recoverable WebSocket read timeout.
inline bool timed_out(kaede::error e) noexcept {
    return e.code == errc::unavailable && e.native == static_cast<int>(httplib::Error::Timeout);
}

// 仅可移动的同步 WebSocket 客户端句柄。
// Move-only synchronous WebSocket client.
//
// A move-only, synchronous connection. Send and receive on one thread at a time.
class client {
    using transport = httplib::ws::WebSocketClient;
    std::unique_ptr<transport> socket_;
    std::size_t limit_;

    // 私有构造函数，接管已完成握手的传输对象与消息上限。
    // Private constructor taking an open transport and message size limit.
    client(std::unique_ptr<transport> socket, std::size_t limit)
        : socket_(std::move(socket)), limit_(limit) {}

public:
    // 仅接受无 #fragment 的 ws/wss URI，调用 http::detail::prepare(..., websocket=true) 禁用
    // Sec-WebSocket-* 伪造头后完成升级握手。
    // Accepts only fragment-free ws/wss URIs. Invokes http::detail::prepare(..., websocket=true) to
    // block forged Sec-WebSocket-* headers before upgrading.
    static result<client> connect(std::string_view uri, const options& opts = {}) {
        auto dest = url::parse(uri);
        if (!dest) return dest.error();
        if ((dest->scheme() != "ws" && dest->scheme() != "wss") || uri.find('#') != uri.npos)
            return errc::invalid_argument;
        auto fields = http::detail::prepare(opts, dest->secure(), true);
        if (!fields) return fields.error();
        auto socket = std::make_unique<transport>(dest->str(), *fields);
        if (!socket->is_valid()) return errc::unavailable;
        http::detail::configure(*socket, opts, dest->secure());
        socket->set_websocket_max_message_length(opts.max_bytes);
        auto handshake = socket->connect();
        if (!handshake) return http::detail::transport_error(handshake.error());
        return client(std::move(socket), opts.max_bytes);
    }

    // 检查连接对象存在且底层套接字仍处于打开状态。
    // Checks if connection is currently open.
    bool is_open() const { return socket_ && socket_->is_open(); }

    // 发送 UTF-8 文本帧：校验连接打开、长度 <= limit_ 与 utf8::is_valid。
    // Sends a validated UTF-8 text frame within limit_.
    result<void> send_text(std::string_view text) {
        if (!is_open()) return errc::unavailable;
        if (text.size() > limit_) return errc::too_large;
        if (!utf8::is_valid(text.begin(), text.end())) return errc::invalid_data;
        if (!socket_->send(std::string(text))) return errc::io_error;
        return {};
    }

    // 发送二进制帧（校验连接打开与长度 <= limit_）。
    // Sends a binary frame within limit_.
    result<void> send_binary(std::string_view bytes) {
        if (!is_open()) return errc::unavailable;
        if (bytes.size() > limit_) return errc::too_large;
        if (!socket_->send(bytes.empty() ? "" : bytes.data(), bytes.size())) return errc::io_error;
        return {};
    }

    // 阻塞读一帧：超时返回 Timeout（不断开）。正常关闭时释放 socket_ 并返回一次 kind::closed。
    // 异常断开返回 io_error。
    // Reads one frame. Timeouts stay open, peer close resets socket and reports kind::closed once.
    //
    // A read timeout is recoverable. A peer close is delivered exactly once.
    result<message> receive() {
        if (!is_open()) return errc::unavailable;
        std::string data;
        switch (socket_->read(data)) {
        case httplib::ws::Text: return message{kind::text, std::move(data)};
        case httplib::ws::Binary: return message{kind::binary, std::move(data)};
        case httplib::ws::Timeout: return http::detail::transport_error(httplib::Error::Timeout);
        case httplib::ws::Fail: break;
        }
        const auto status = socket_->close_status();
        auto reason = socket_->close_reason();
        socket_.reset();
        if (status == httplib::ws::CloseStatus::Abnormal) return errc::io_error;
        return message{kind::closed, std::move(reason), static_cast<std::uint16_t>(status)};
    }

    // 若仍打开则发送关闭握手并释放底层套接字。
    // Closes the connection if open and resets socket_.
    void close() {
        if (is_open()) socket_->close();
        socket_.reset();
    }
};

} // namespace kaede::websocket
