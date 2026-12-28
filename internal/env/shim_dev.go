//go:build !kaede_bundle

// shim_dev.go 为未启用 kaede_bundle 标签的开发构建提供空的 shimBundle 占位常量。
// shim_dev.go provides an empty shimBundle placeholder constant for development builds without the kaede_bundle tag.

package env

// shimBundle 在开发构建中留空，使环境安装流程改用显式指定或当前运行的可执行文件。
// shimBundle is empty in development builds so environment setup uses an explicitly configured or currently running executable.
const shimBundle = ""
