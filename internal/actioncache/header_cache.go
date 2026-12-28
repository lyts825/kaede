// header_cache.go 提供跨构建共享的按内容摘要索引的预处理词法结果缓存。
// header_cache.go provides a cross-build cache of preprocessor lexical scan results keyed by content digest.

package actioncache

import (
	"context"
	"crypto/sha256"
	"sync"
)

// HeaderCache 仅跨构建保留按内容摘要索引的预处理词法结果。每轮仍要重新读取文件，
// 目录列表、依赖证明、工具失败或构建成功状态都不能跨构建复用。
// HeaderCache retains only content-addressed preprocessor lexical results across builds.
// Files must still be re-read each build; directory listings, dependency proofs, tool failures, and build status are never reused.
type HeaderCache struct {
	mu      sync.Mutex                     // 保护 entries、bytes 和 hits 的并发访问。/ Guards concurrent access to entries, bytes, and hits.
	entries map[[sha256.Size]byte]ppSource // 以文件原始字节 SHA-256 为键的词法扫描结果。/ Lexical scan results keyed by raw file byte SHA-256.
	bytes   int                            // 当前缓存条目对应的累计原始输入字节数（并非 ppSource 的内存占用）。/ Total raw input bytes across cached entries (not ppSource memory usage).
	hits    uint64                         // 累计复用命中次数，仅在持锁状态下读写。/ Cumulative cache hit count, accessed only under mu.
}

// headerCacheKey 是上下文中的私有键，避免与其他阶段的缓存设置冲突。
// headerCacheKey is a private context key that prevents collisions with cache settings from other stages.
type headerCacheKey struct{}

// WithHeaderCache 把可共享的词法缓存传给后续构建，不延长单轮目录快照的生命周期。
// WithHeaderCache attaches a shareable lexical cache to ctx for subsequent builds without extending a per-build directory snapshot.
func WithHeaderCache(ctx context.Context, cache *HeaderCache) context.Context {
	return context.WithValue(ctx, headerCacheKey{}, cache)
}

// SearchSnapshotFor 为本轮构建创建新的搜索快照，只从上下文继承按文件内容复用的词法缓存。
// SearchSnapshotFor creates a fresh search snapshot for the current build, inheriting only the content-addressed lexical cache from ctx.
func SearchSnapshotFor(ctx context.Context) *SearchSnapshot {
	snapshot := NewSearchSnapshot()
	snapshot.headers, _ = ctx.Value(headerCacheKey{}).(*HeaderCache)
	return snapshot
}

// Stats 在同一把锁下读取现有条目数和累计命中次数，便于判断连续构建是否复用了扫描结果。
// Stats reads the current entry count and cumulative hit count under the same lock to observe reuse across consecutive builds.
func (h *HeaderCache) Stats() (entries int, reused uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.entries), h.hits
}

// scan 按输入字节的摘要查找词法结果。大文件直接扫描，条目数或累计输入字节超限时重建映射。
// scan looks up lexical results by raw byte SHA-256. Oversized files bypass the cache, and the map is rebuilt when entry or byte limits are exceeded.
func (h *HeaderCache) scan(data []byte) ppSource {
	// 总输入字节上限 16 MiB；单文件超过 4 MiB 时直接扫描，避免单个超大头把整个缓存冲掉。
	// Cap total cached raw input at 16 MiB; scan files over 4 MiB directly so one huge header does not flush the entire cache.
	const maxBytes = 16 << 20
	if h == nil || len(data) > maxBytes/4 {
		return scanPreprocessor(string(data))
	}
	key := sha256.Sum256(data)
	h.mu.Lock()
	result, ok := h.entries[key]
	if ok {
		h.hits++
	}
	h.mu.Unlock()
	if ok {
		return result
	}
	// 解析在锁外执行。其他协程可能已插入同一条目，重新加锁后只为首次插入累计大小；
	// 条目数达 4096 或累计字节超限时整表清空重建，避免维护复杂淘汰结构。
	// Scanning runs outside the lock. Another goroutine may insert the same key first, so count bytes only on first insertion;
	// reset the whole map at 4096 entries or above maxBytes to avoid complex eviction bookkeeping.
	result = scanPreprocessor(string(data))
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.entries[key]; !ok {
		if h.entries == nil || len(h.entries) >= 4096 || h.bytes+len(data) > maxBytes {
			h.entries = make(map[[sha256.Size]byte]ppSource)
			h.bytes = 0
		}
		h.entries[key] = result
		h.bytes += len(data)
	}
	return result
}
