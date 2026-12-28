//go:build kaede_registry

// 本文件为启用 kaede_registry 构建标签的发行版嵌入离线官方仓库镜像包。
// This file embeds the offline official registry mirror archive for release builds tagged with kaede_registry.

package registry

import _ "embed"

// embeddedRegistry 保存发行版附带的离线镜像，首次访问时按普通镜像流程检查和导入。
// embeddedRegistry holds the offline mirror bundled with release builds; on first access it is verified and imported through the standard mirror flow.
//
//go:embed bundles/kaede-registry.zip
var embeddedRegistry string
