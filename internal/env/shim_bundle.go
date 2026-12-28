//go:build kaede_bundle

// shim_bundle.go 在发行构建（kaede_bundle 标签）中嵌入压缩后的 kaede-shim 可执行文件。
// shim_bundle.go embeds the compressed kaede-shim executable for release builds with the kaede_bundle tag.

package env

import _ "embed"

// shimBundle 随发行构建嵌入压缩的独立工具入口，安装时先检查摘要再解压。
// shimBundle embeds the compressed standalone tool shim binary in release builds; its digest is verified before decompression.
//
//go:embed bundles/kaede-shim.zst
var shimBundle string
