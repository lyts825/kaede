//go:build !kaede_registry

// 本文件为未启用 kaede_registry 构建标签的开发构建提供空的内置仓库占位变量。
// This file provides an empty embedded-registry placeholder for builds without the kaede_registry tag.

package registry

// embeddedRegistry 在未启用 kaede_registry 时保持为空，仓库选择逻辑据此跳过内置来源。
// embeddedRegistry remains empty when kaede_registry is disabled so registry selection skips the built-in source.
var embeddedRegistry string
