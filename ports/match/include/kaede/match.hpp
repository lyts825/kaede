// match.hpp 提供单模式、多模式和回文匹配，并实现前缀字典树。
// match.hpp provides single-pattern, multi-pattern, and palindrome matching, along with a prefix
// trie.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <map>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace kaede::match {

// 计算 KMP 最长真前后缀长度表（π 函数）。
// Computes the KMP prefix function array (pi table).
//
// Strings are byte sequences. Offsets and lengths use the same units as
// std::string_view::substr, including for UTF-8 and embedded NULs.
inline std::vector<std::size_t> prefix_table(std::string_view pattern) {
    std::vector<std::size_t> prefix(pattern.size());
    for (std::size_t i = 1; i < pattern.size(); ++i) {
        auto k = prefix[i - 1];
        while (k && pattern[k] != pattern[i]) k = prefix[k - 1];
        if (pattern[k] == pattern[i]) ++k;
        prefix[i] = k;
    }
    return prefix;
}

// 默认命中数上限 1'000'000。
// Default match budget 1'000'000.
inline constexpr std::size_t default_hit_limit = 1'000'000;

// KMP 查找全部出现位置（含重叠匹配），空模式返 invalid_argument，命中超 limit 返 too_large，
// O(n+m)。
// Overlapping KMP search. Empty pattern returns invalid_argument, exceeding limit returns
// too_large. O(n+m).
//
// KMP, including overlapping matches.
inline result<std::vector<std::size_t>> find_all(std::string_view text, std::string_view pattern,
                                                 std::size_t limit = default_hit_limit) {
    if (pattern.empty()) return errc::invalid_argument;
    std::vector<std::size_t> out;
    if (pattern.size() > text.size()) return out;
    const auto prefix = prefix_table(pattern);
    std::size_t k = 0;
    for (std::size_t i = 0; i < text.size(); ++i) {
        while (k && text[i] != pattern[k]) k = prefix[k - 1];
        if (text[i] == pattern[k]) ++k;
        if (k == pattern.size()) {
            if (out.size() == limit) return errc::too_large;
            out.push_back(i + 1 - k);
            k = prefix[k - 1];
        }
    }
    return out;
}

// 计算 Z 函数数组（z[0] = n）。
// Computes Z-array where z[i] is LCP of text and text[i..] (z[0] = n).
inline std::vector<std::size_t> z_values(std::string_view text) {
    const auto n = text.size();
    std::vector<std::size_t> z(n);
    if (n) z[0] = n;
    std::size_t left = 0, right = 0;
    for (std::size_t i = 1; i < n; ++i) {
        if (i < right) z[i] = (std::min)(z[i - left], right - i);
        while (z[i] < n - i && text[z[i]] == text[i + z[i]]) ++z[i];
        if (i + z[i] > right) {
            left = i;
            right = i + z[i];
        }
    }
    return z;
}

// 字节子串范围：start 与 length。
// Byte substring span (start, length).
struct span {
    std::size_t start = 0, length = 0;
};

// 查找最长回文子串（等长取最左）。
// Finds longest palindromic substring (leftmost on ties).
//
// Manacher's algorithm, treating odd and even centers separately. Ties go left.
inline span longest_palindrome(std::string_view text) {
    const auto n = text.size();
    std::vector<std::size_t> radius(n);
    span best;
    for (std::size_t odd = 0; odd <= 1; ++odd) {
        std::size_t left = 0, right = 0;
        for (std::size_t i = 0; i < n; ++i) {
            auto k = odd;
            if (i < right) {
                const auto mirror = left + (right - i) - odd;
                k = (std::min)(radius[mirror], right - i);
            }
            while (k < n - i && k < i + odd && text[i + odd - 1 - k] == text[i + k]) ++k;
            radius[i] = k;
            const auto start = i + odd - k;
            const auto length = 2 * k - odd;
            if (length > best.length || (length == best.length && start < best.start))
                best = {start, length};
            if (i + k > right) {
                left = start;
                right = i + k;
            }
        }
    }
    return best;
}

// 字节级字典树，支持插入、删除并回收空闲节点、前缀计数与字典序自动补全。
// Byte-indexed trie with free-list recycling, prefix counts, and iterative suggestions.
class trie {
    using branches = std::map<unsigned char, std::size_t>;
    // trie 内部节点：有序分支映射、子树终止计数、终结标志。
    // Internal trie node storing transitions, subtree word count, and terminal.
    struct node {
        branches next;
        std::size_t count = 0;
        bool terminal = false;
    };
    std::vector<node> nodes_;
    std::vector<std::size_t> free_;

    // 私有查找 key 对应节点 ID。
    // Private traversal returning node ID for key.
    std::size_t locate(std::string_view key) const {
        if (nodes_.empty()) return 0;
        std::size_t v = 0;
        for (unsigned char c : key) {
            auto it = nodes_[v].next.find(c);
            if (it == nodes_[v].next.end()) return nodes_.size();
            v = it->second;
        }
        return v;
    }

    // 私有节点分配器：优先复用 free_ 空闲池。
    // Private node allocator recycling erased slots from free_.
    std::size_t allocate() {
        if (free_.empty()) {
            nodes_.emplace_back();
            return nodes_.size() - 1;
        }
        auto id = free_.back();
        free_.pop_back();
        return id;
    }

public:
    std::size_t size() const noexcept { return nodes_.empty() ? 0 : nodes_[0].count; }
    bool empty() const noexcept { return size() == 0; }

    // 判断完整键是否存在于字典树。
    // Tests exact key membership.
    bool contains(std::string_view key) const {
        auto v = locate(key);
        return v < nodes_.size() && nodes_[v].terminal;
    }

    // 统计以 prefix 开头的键数量。
    // Counts stored keys sharing prefix.
    std::size_t prefix_count(std::string_view prefix) const {
        auto v = locate(prefix);
        return v < nodes_.size() ? nodes_[v].count : 0;
    }

    // 插入字节键（去重）。
    // Inserts key if absent.
    bool insert(std::string_view key) {
        if (nodes_.empty()) nodes_.emplace_back();
        std::vector<std::size_t> path{0};
        for (unsigned char c : key) {
            auto v = path.back();
            auto it = nodes_[v].next.find(c);
            if (it != nodes_[v].next.end()) path.push_back(it->second);
            else {
                auto child = allocate();
                nodes_[v].next.emplace(c, child);
                path.push_back(child);
            }
        }
        auto& leaf = nodes_[path.back()];
        if (leaf.terminal) return false;
        leaf.terminal = true;
        for (auto v : path) ++nodes_[v].count;
        return true;
    }

    // 删除键并将变为无子节点的空路径回收到 free_。
    // Deletes key and recycles emptied nodes back to free_.
    bool erase(std::string_view key) {
        if (empty()) return false;
        std::vector<std::size_t> path{0};
        for (unsigned char c : key) {
            const auto& row = nodes_[path.back()].next;
            auto it = row.find(c);
            if (it == row.end()) return false;
            path.push_back(it->second);
        }
        auto& leaf = nodes_[path.back()];
        if (!leaf.terminal) return false;
        leaf.terminal = false;
        for (auto v : path) --nodes_[v].count;
        for (auto i = key.size(); i && !nodes_[path[i]].count; --i) {
            nodes_[path[i - 1]].next.erase(static_cast<unsigned char>(key[i - 1]));
            free_.push_back(path[i]);
        }
        return true;
    }

    // 按字节字典序返回最多 limit 条以 prefix 开头的补全结果。
    // Lists up to limit lexicographically smallest keys with prefix.
    //
    // Iterate explicitly so a very long key does not consume the call stack.
    std::vector<std::string> suggest(std::string_view prefix, std::size_t limit = 10) const {
        std::vector<std::string> out;
        auto root = locate(prefix);
        if (root == nodes_.size() || !limit) return out;
        std::string key(prefix);
        // trie::suggest 函数局部显式 DFS 栈帧。
        // Local stack frame inside trie::suggest.
        struct frame { std::size_t id; branches::const_iterator next; };
        std::vector<frame> stack{{root, nodes_[root].next.begin()}};
        if (nodes_[root].terminal) out.push_back(key);
        while (!stack.empty() && out.size() < limit) {
            auto& f = stack.back();
            if (f.next == nodes_[f.id].next.end()) {
                stack.pop_back();
                if (!stack.empty()) key.pop_back();
                continue;
            }
            auto [c, v] = *f.next++;
            key.push_back(static_cast<char>(c));
            if (nodes_[v].terminal) out.push_back(key);
            stack.push_back({v, nodes_[v].next.begin()});
        }
        return out;
    }
};

// 多模式匹配命中记录：pattern 原下标与字节 offset。
// Multi-pattern match record (pattern_id, byte_offset).
struct hit {
    std::size_t pattern, offset;
};

// 不可变 Aho-Corasick 多模式匹配自动机。
// Immutable Aho-Corasick automaton.
class multi_pattern {
    // multi_pattern 状态节点。
    // Automaton state holding transitions, matched pattern ids, fail, and output link.
    struct node {
        std::map<unsigned char, std::size_t> next;
        std::vector<std::size_t> ids;
        std::size_t fail = 0, output = 0;
    };
    std::vector<node> nodes_;
    std::vector<std::size_t> lengths_;
    multi_pattern() = default;

    // 私有状态转移：沿 fail 链回退直到命中字节 c 或回到根。
    // Private automaton transition following fail links on mismatch.
    std::size_t step(std::size_t v, unsigned char c) const {
        for (;;) {
            const auto& row = nodes_[v].next;
            auto it = row.find(c);
            if (it != row.end()) return it->second;
            if (v == 0) return 0;
            v = nodes_[v].fail;
        }
    }

public:
    // 构建 Trie 并通过 BFS 计算全部 fail 与 output 链。
    // Builds trie and computes BFS failure/output links for Aho-Corasick.
    //
    // Aho-Corasick. Keep one output link per node instead of copying all
    // suffixes to each state. Duplicate patterns retain distinct input IDs.
    static result<multi_pattern> build(const std::vector<std::string>& patterns) {
        multi_pattern out;
        auto& nodes = out.nodes_;
        nodes.emplace_back();
        for (const auto& pattern : patterns) {
            if (pattern.empty()) return errc::invalid_argument;
            std::size_t v = 0;
            for (unsigned char c : pattern) {
                const auto [it, added] = nodes[v].next.emplace(c, nodes.size());
                v = it->second;
                if (added) nodes.emplace_back();
            }
            nodes[v].ids.push_back(out.lengths_.size());
            out.lengths_.push_back(pattern.size());
        }
        std::vector<std::size_t> queue;
        for (const auto& entry : nodes.front().next) queue.push_back(entry.second);
        for (std::size_t i = 0; i < queue.size(); ++i) {
            const auto parent = queue[i];
            for (const auto& [c, v] : nodes[parent].next) {
                const auto fail = out.step(nodes[parent].fail, c);
                nodes[v].fail = fail;
                nodes[v].output = nodes[fail].ids.empty() ? nodes[fail].output : fail;
                queue.push_back(v);
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return lengths_.size(); }

    // 扫描文本并沿 output 链收集全部 hit，超 limit 返 too_large，O(n log Σ + hits)。
    // Budgeted AC scan along output chains. Exceeding limit returns too_large. O(n log Σ + hits).
    result<std::vector<hit>> search(std::string_view text,
                                    std::size_t limit = default_hit_limit) const {
        std::vector<hit> matches;
        if (nodes_.empty()) return matches;
        std::size_t state = 0;
        for (std::size_t i = 0; i < text.size(); ++i) {
            state = step(state, static_cast<unsigned char>(text[i]));
            for (auto v = state; v; v = nodes_[v].output) {
                for (auto id : nodes_[v].ids) {
                    if (matches.size() == limit) return errc::too_large;
                    matches.push_back({id, i + 1 - lengths_[id]});
                }
            }
        }
        return matches;
    }
};

} // namespace kaede::match
