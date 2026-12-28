// netnote 示例演示在回环地址上通过 HTTP+WebSocket、TCP 或 UDP 收发一条 UTF-8 便笺。
// netnote example demonstrates sending and receiving a UTF-8 note over loopback HTTP+WebSocket, TCP, or UDP.
#include <kaede/net.hpp>
#include <kaede/http.hpp>
#include <kaede/process_args.hpp>
#include <kaede/url.hpp>
#include <kaede/websocket.hpp>
#include <httplib.h>
#include <utf8.h>
#include <iostream>
#include <mutex>
#include <string>
#include <thread>
#include <utility>

namespace net = kaede::net;
namespace ws = kaede::websocket;
using kaede::errc;
using kaede::result;

// publish 通过 HTTP POST 提交便笺，再连接 WebSocket 端读回服务端保存的最新文本。
// Posts the note via HTTP POST and reads back the latest stored text over a WebSocket connection.
result<std::string> publish(int port, const std::string& text) {
    const auto host = "127.0.0.1:" + std::to_string(port);
    // 发送表单 POST /notes 并期望服务端返回 201 Created。
    // Submit form POST /notes and expect HTTP 201 Created.
    auto posted = kaede::http::post_form("http://" + host + "/notes", {{"text", text}});
    if (!posted) return posted.error();
    if (posted->status != 201) return {errc::io_error, posted->status};

    // 通过 WebSocket /latest 接收单条文本帧并校验消息类型。
    // Connect to WebSocket /latest, receive one text frame, and verify its payload kind.
    auto events = ws::client::connect("ws://" + host + "/latest");
    if (!events) return events.error();
    auto note = events->receive();
    events->close();
    if (!note) return note.error();
    if (note->type != ws::kind::text) return errc::invalid_data;
    return std::move(note->data);
}

// web_note 启动一个仅在本次调用期间存活、只监听回环地址的临时 HTTP+WebSocket 服务完成自检。
// Starts an ephemeral loopback-only HTTP+WebSocket server for the duration of this call to complete the self-test.
result<std::string> web_note(const std::string& text) {
    std::mutex mutex;
    std::string latest;
    httplib::Server server;
    // 限制线程池规模和请求体上限，防止示例占用过多资源。
    // Bound thread pool size and max payload length to keep resource usage modest.
    server.new_task_queue = [] { return new httplib::ThreadPool(2, 2, 8); };
    server.set_payload_max_length(kaede::url::max_length);
    // POST /notes 只接受单个名为 text 且内容为合法 UTF-8 的表单字段。
    // POST /notes accepts only a single form field named "text" containing valid UTF-8.
    server.Post("/notes", [&](const httplib::Request& req, httplib::Response& res) {
        auto fields = kaede::url::parse_form(req.body);
        if (!fields || fields->size() != 1 || fields->front().first != "text") {
            res.status = 400;
            return;
        }
        const auto& value = fields->front().second;
        if (!utf8::is_valid(value.begin(), value.end())) {
            res.status = 400;
            return;
        }
        std::lock_guard<std::mutex> lock(mutex);
        latest = value;
        res.status = 201;
    });
    // WebSocket /latest 在持锁拷贝最新便笺后立刻释放锁再发送，避免网络阻塞拖住 POST 处理。
    // WebSocket /latest copies the latest note under the lock, then releases it before sending to avoid blocking POSTs.
    server.WebSocket("/latest", [&](const httplib::Request&, httplib::ws::WebSocket& socket) {
        std::string note;
        {
            std::lock_guard<std::mutex> lock(mutex);
            note = latest;
        }
        socket.send(note);
    });

    // 绑定回环随机空闲端口，待监听线程就绪后再发起客户端请求，最后统一停服并回收线程。
    // Bind an ephemeral loopback port, wait for the server thread to be ready, run publish(), then stop and join cleanly.
    const int port = server.bind_to_any_port("127.0.0.1");
    if (port <= 0) return errc::unavailable;
    std::thread worker([&] { server.listen_after_bind(); });
    server.wait_until_ready();
    auto received = server.is_running() ? publish(port, text) : result<std::string>(errc::unavailable);
    server.stop();
    worker.join();
    return received;
}

// tcp_note 在本机监听 TCP 端口，发起回环连接后发送并按已知长度精确读回文本。
// Listens on a local TCP port, connects over loopback, sends the text, and reads back the exact byte length.
result<std::string> tcp_note(const std::string& text) {
    auto inbox = net::tcp_listener::listen();
    if (!inbox) return inbox.error();
    auto address = inbox->local();
    if (!address) return address.error();
    auto sender = net::tcp_stream::connect(*address);
    if (!sender) return sender.error();
    auto receiver = inbox->accept();
    if (!receiver) return receiver.error();
    auto sent = sender->write_all(text);
    if (!sent) return sent.error();
    // 本示例仅发送单条定长消息，因此直接按已知字节数读取即可省去分帧协议。
    // Only a single known-length message is sent, so read_exact avoids needing a framing protocol.
    return receiver->read_exact(text.size());
}

// udp_note 绑定两个本地 UDP 套接字，将文本作为单个数据报发送并按 4096 字节上限接收。
// Binds two local UDP sockets, sends the text as one datagram, and receives it with a 4096-byte buffer cap.
result<std::string> udp_note(const std::string& text) {
    auto receiver = net::udp_socket::bind();
    if (!receiver) return receiver.error();
    auto address = receiver->local();
    if (!address) return address.error();
    auto sender = net::udp_socket::bind();
    if (!sender) return sender.error();
    auto sent = sender->send_to(*address, text);
    if (!sent) return sent.error();
    auto note = receiver->receive(4096);
    if (!note) return note.error();
    return std::move(note->data);
}

// main 解析传输模式和便笺内容，执行回环传输自检并验证收发内容完全一致。
// Parses the transport mode and note text, runs the loopback exchange, and asserts byte-for-byte equality.
int main(int argc, char** argv) {
    constexpr auto usage = "Usage: netnote [web|tcp|udp] [--] [UTF-8 text, 1-4096 bytes]\n";
    auto args = kaede::args::parse_main(argc, argv, {});
    if (!args || args->positionals().size() > 2) {
        std::cerr << usage;
        return 2;
    }
    const auto& values = args->positionals();
    const std::string mode = values.empty() ? "web" : values[0];
    const std::string text = values.size() < 2 ? "Build #42 + review" : values[1];
    // 统一限制模式名以及文本长度（1..4096 字节）和 UTF-8 合法性。
    // Validate the mode name, payload byte length (1..4096), and UTF-8 well-formedness.
    if ((mode != "web" && mode != "tcp" && mode != "udp") || text.empty() ||
        text.size() > 4096 || !utf8::is_valid(text.begin(), text.end())) {
        std::cerr << usage;
        return 2;
    }
    // 按所选模式分发至对应的回环传输实现。
    // Dispatch to the requested loopback transport implementation.
    auto received = mode == "web" ? web_note(text)
                  : mode == "tcp" ? tcp_note(text) : udp_note(text);
    if (!received) {
        std::cerr << mode << " failed (code " << static_cast<int>(received.error().code)
                  << ", native " << received.error().native << ")\n";
        return 1;
    }
    // 校验回环收到的数据与原文逐字节一致。
    // Verify the received loopback payload matches the original text byte for byte.
    if (*received != text) {
        std::cerr << "Received different text\n";
        return 1;
    }
    std::cout << mode << " | " << *received << '\n';
}
