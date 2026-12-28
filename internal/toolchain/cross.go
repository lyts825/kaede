//go:build kaede_cross

// cross.go 在启用 kaede_cross 构建标签时嵌入交叉编译工具链索引并与链接期摘要绑定。
// cross.go embeds cross-compilation toolchain indexes and binds them to link-time digests when the kaede_cross build tag is enabled.

package toolchain

import _ "embed"

// crossIndex 为跨目标工具链提供入口与关键文件索引，工具归档本身可以单独分发。
// crossIndex provides entry-point and critical-file indexes for the cross-target toolchain;
// the archive itself may be distributed separately.
//
//go:embed bundles/cross-kaede-toolchain.json
var crossIndex string

// crossTree 固定交叉编译工具链解包后的成员清单，独立于宿主默认工具链。
// crossTree pins the unpacked member manifest of the cross-compilation toolchain,
// independent of the host default toolchain.
//
//go:embed bundles/cross-kaede-toolchain-tree.json.zst
var crossTree string

// init 只在启用 kaede_cross 的构建中将嵌入索引与链接时注入的三个摘要配对。
// init pairs the embedded indexes with the three link-time injected digests only in kaede_cross builds.
func init() {
	crossRelease = distribution{index: crossIndex, tree: crossTree, digest: crossBundleSHA256,
		indexDigest: crossIndexSHA256, treeDigest: crossTreeSHA256}
}
