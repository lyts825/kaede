// timeline.hpp 离线处理有边增删的无向图连通性查询。
// timeline.hpp answers offline connectivity queries for an undirected graph with edge additions and
// removals.

#pragma once

#include <kaede/collections.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <map>
#include <utility>
#include <vector>

namespace kaede::timeline {

// 离线事件操作枚举：加边、删边、查连通、查分量大小、查分量总数。
// Offline event action enum.
enum class action { add, remove, connected, component_size, components };

// 单条输入事件：op、a、b。
// Input event record (op, a, b).
struct event {
    action op;
    std::size_t a = 0, b = 0;
};

// 查询事件的输出结果：index、op 与 value（连通为 0/1）。
// Query output pairing original event index, op, and value (0/1 for connected).
struct answer {
    std::size_t index; // Original event index.
    action op;
    std::size_t value; // 0 or 1 for connected, a count for the other queries.
};

// 将边的活跃区间分配到时间线段树。遍历时用可回滚并查集回答该时间点的查询。
// Assigns active edge intervals to a segment tree over time and answers queries with rollback
// union-find.
//
// Offline undirected connectivity. Multiple copies of the same unordered
// edge stay active until the last copy is removed. Group lifetimes by query
// index so bursts of updates without queries use no segment tree entries.
inline result<std::vector<answer>> evaluate(std::size_t vertices, const std::vector<event>& events,
                                            std::size_t max_entries = 4'000'000) {
    using edge = std::pair<std::size_t, std::size_t>;
    // evaluate() 局部结构：当前活跃无序边的起始查询槽与重边计数。
    // Local struct in evaluate() tracking first active query slot and multiedge copy count.
    struct active { std::size_t first = 0, copies = 0; };
    // evaluate() 局部结构：一条边在查询时间轴上的存活半开区间 [first, last)。
    // Local struct in evaluate() recording edge active span over query indices [first, last).
    struct lifetime { std::size_t first, last; edge endpoints; };
    std::map<edge, active> live;
    std::vector<lifetime> runs;
    std::vector<answer> out;

    for (std::size_t i = 0; i < events.size(); ++i) {
        const auto [op, a, b] = events[i];
        if (op == action::components) {
            out.push_back({i, op, 0});
            continue;
        }
        if (a >= vertices || (op != action::component_size && b >= vertices))
            return errc::invalid_argument;
        if (op == action::connected || op == action::component_size) {
            out.push_back({i, op, 0});
            continue;
        }
        const edge e = std::minmax(a, b);
        if (op == action::add) {
            auto& info = live[e];
            if (!info.copies++) info.first = out.size();
        } else if (op == action::remove) {
            auto it = live.find(e);
            if (it == live.end()) return errc::invalid_data;
            if (!--it->second.copies) {
                if (it->second.first < out.size()) runs.push_back({it->second.first, out.size(), e});
                live.erase(it);
            }
        } else return errc::invalid_argument;
    }
    const auto n = out.size();
    if (!n) return out;
    if (vertices > std::vector<std::size_t>{}.max_size() ||
        n > std::vector<std::vector<edge>>{}.max_size() / 2) return errc::too_large;
    for (const auto& [e, info] : live)
        if (info.first < n) runs.push_back({info.first, n, e});

    // The n leaves at [n, 2*n) are query slots. The iterative cover works
    // for any n. Traversal order is immaterial since answers have fixed slots.
    std::vector<std::vector<edge>> tree(n * 2);
    std::size_t stored = 0;
    for (const auto& run : runs) {
        auto l = run.first + n, r = run.last + n;
        while (l < r) {
            if (l & 1) {
                if (stored == max_entries) return errc::too_large;
                ++stored;
                tree[l++].push_back(run.endpoints);
            }
            if (r & 1) {
                if (stored == max_entries) return errc::too_large;
                ++stored;
                tree[--r].push_back(run.endpoints);
            }
            l /= 2;
            r /= 2;
        }
    }
    collections::rollback_dsu groups(vertices);
    auto visit = [&](auto& self, std::size_t node) -> void {
        const auto snapshot = groups.snapshot();
        for (auto [a, b] : tree[node]) (void)groups.unite(a, b);
        if (node < n) {
            self(self, node * 2);
            self(self, node * 2 + 1);
        } else {
            auto& result = out[node - n];
            const auto& e = events[result.index];
            if (e.op == action::connected) result.value = *groups.connected(e.a, e.b);
            else if (e.op == action::component_size) result.value = *groups.component_size(e.a);
            else result.value = groups.components();
        }
        (void)groups.rollback(snapshot);
    };
    visit(visit, 1);
    return out;
}

} // namespace kaede::timeline
