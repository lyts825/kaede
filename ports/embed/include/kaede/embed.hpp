// embed.hpp 遍历嵌入资源目录并返回文本或字节。
// embed.hpp enumerates the embedded asset catalog and reads assets as text or bytes.

#pragma once

#include <kaede/embed.h>
#include <kaede/result.hpp>
#include <string>
#include <string_view>
#include <vector>

namespace kaede::embed {

// 零开销视图范围，暴露 begin()、end()、size() 指向 kaede_asset_index。
// Lightweight iterable view over kaede_asset_index.
struct catalog {
    const kaede_asset* begin() const noexcept { return kaede_asset_index; }
    const kaede_asset* end() const noexcept { return begin() + size(); }
    size_t size() const noexcept { return kaede_embed_count(); }
};

// 返回 catalog 实例供遍历所有内嵌资产。
// Returns the embedded asset catalog.
inline catalog entries() noexcept { return {}; }

// 以 std::string_view 按名称精确查找资产。
// Finds an asset by std::string_view.
inline const kaede_asset* find(std::string_view name) noexcept {
    for (auto& asset : entries())
        if (name == asset.name) return &asset;
    return nullptr;
}

// 泛型读取函数，static_assert 约束单字节元素容器。查无返回 not_found，解压/大小校验失败返回
// invalid_data。
// Reads an asset into any 1-byte-element container.
template<class Container>
result<Container> read(std::string_view name) {
    static_assert(sizeof(typename Container::value_type) == 1);
    auto asset = find(name);
    if (!asset) return errc::not_found;
    Container value;
    value.resize(asset->size);
    if (!kaede_embed_read(asset, value.data(), value.size())) return errc::invalid_data;
    return value;
}

// read<std::string>(name) 的便捷封装。
// Reads an embedded asset as std::string.
inline result<std::string> text(std::string_view name) {
    return read<std::string>(name);
}

// read<std::vector<unsigned char>>(name) 的便捷封装。
// Reads an embedded asset as raw byte vector.
inline result<std::vector<unsigned char>> bytes(std::string_view name) {
    return read<std::vector<unsigned char>>(name);
}

} // namespace kaede::embed
