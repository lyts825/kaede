//go:build !kaede_bundle

// development.go 在未启用 kaede_bundle 的开发构建中为内嵌发行资源提供空占位值。
// development.go provides empty placeholders for embedded release assets in development builds without the kaede_bundle tag.

package toolchain

// embeddedBundle 在未启用 kaede_bundle 的开发构建中保持为空，
// 使打开内置工具链的请求报告缺少发行资源。
// embeddedBundle stays empty in development builds without kaede_bundle so requests for
// the bundled toolchain report missing release assets.
var embeddedBundle string

// embeddedIndex 与发布构建共用索引入口。开发构建没有可信索引时不从本地缓存推断。
// embeddedIndex shares the index entry point with release builds; development builds without
// a trusted index never infer metadata from local cache.
var embeddedIndex string

// embeddedTree 是完整目录树索引的空值，与工具链归档和关键文件索引同时缺省。
// embeddedTree is the empty value for the full directory tree index, omitted alongside the archive and critical-file index.
var embeddedTree string
