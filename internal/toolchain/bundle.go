//go:build kaede_bundle

// bundle.go 在启用 kaede_bundle 构建标签时嵌入宿主发行版工具链归档及索引资源。
// bundle.go embeds the host release toolchain archive and index assets when the kaede_bundle build tag is enabled.

package toolchain

import _ "embed"

// embeddedBundle 保存发布程序自带的原始压缩归档。用字符串保留只读字节，安装时再按流解压。
// embeddedBundle stores the raw compressed archive bundled with the release binary as a read-only string,
// which is decompressed as a stream during installation.
//
//go:embed bundles/toolchain.tar.zst
var embeddedBundle string

// embeddedIndex 描述工具入口、运行库、许可证和关键文件分块摘要，
// 读取前须与发布时注入的摘要比对。
// embeddedIndex describes tool entry points, runtime libraries, licenses, and chunk digests of critical files;
// it must be verified against the release-injected digest before being read.
//
//go:embed bundles/kaede-toolchain.json
var embeddedIndex string

// embeddedTree 保存压缩的完整成员清单，供安装与全量验证逐项核对目录树。
// embeddedTree stores the compressed full member manifest used by installation and full verification
// to check every entry in the directory tree.
//
//go:embed bundles/kaede-toolchain-tree.json.zst
var embeddedTree string
