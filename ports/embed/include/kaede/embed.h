// embed.h 查找和读取构建时嵌入的资源，并在启用时解压 Zstd 资源。
// embed.h finds and reads build-time embedded assets and decompresses Zstd assets when enabled.

#pragma once

#include <stddef.h>
#include <string.h>

// 内嵌资产描述符：name、data、原始大小 size、存储大小 stored_size、sha256 摘要及压缩标志
// compressed。
// Metadata descriptor for one embedded read-only asset.
typedef struct kaede_asset {
    const char *name;
    const unsigned char *data;
    size_t size;
    size_t stored_size;
    const char *sha256;
    int compressed;
} kaede_asset;

#ifdef __cplusplus
#define KAEDE_ASSET_DATA inline constexpr
#else
#define KAEDE_ASSET_DATA static const
#endif
#include <kaede/detail/assets.h>
#undef KAEDE_ASSET_DATA

#ifdef KAEDE_ASSET_ZSTD
#include <zstd.h>
#endif

// 返回编译期静态表元素总数减去结尾哨兵项（1）。
// Returns number of embedded assets excluding the sentinel.
static inline size_t kaede_embed_count(void) {
    return sizeof(kaede_asset_index) / sizeof(kaede_asset_index[0]) - 1;
}

// 线性匹配资产名查找描述符指针。
// Finds an embedded asset by exact C-string name.
static inline const kaede_asset *kaede_embed_find(const char *name) {
    for (const kaede_asset *a = kaede_asset_index; a->name; ++a)
        if (name && !strcmp(name, a->name)) return a;
    return NULL;
}

// 将资产读取/解压至调用方提供的缓冲。校验空指针、容量与解压后精确长度。未启用 Zstd 时拒绝
// compressed 资产。
// Copies or Zstd-decompresses an asset into caller-owned buffer with strict size checks.
//
// Caller owns the output buffer. The stored bytes always remain read-only.
static inline int kaede_embed_read(const kaede_asset *a, void *output, size_t capacity) {
    if (!a || capacity < a->size || (!output && a->size)) return 0;
    if (!a->size) return 1;
#ifdef KAEDE_ASSET_ZSTD
    if (a->compressed) {
        size_t n = ZSTD_decompress(output, capacity, a->data, a->stored_size);
        return !ZSTD_isError(n) && n == a->size;
    }
#endif
    if (a->compressed || a->size != a->stored_size) return 0;
    memcpy(output, a->data, a->size);
    return 1;
}
