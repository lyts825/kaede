// 本文件内嵌随 SDK 一同安装的 CMake Config 桥接脚本。
// This file embeds the CMake config bridge script installed alongside exported SDKs.

package build

import _ "embed"

// cmakeConfig 是 SDK 随附的 CMake 桥接文件，供使用方调用 find_package 时加载。
// 常规导出启用桥接时只将文件安装到 lib/cmake/kaede。
// export --from-cmake 还会调用外部 CMake，采集原工程的安装接口。
//
// 桥接脚本从自身位置推算安装前缀，根据 share/kaede/install.json 创建导入目标。
// 头文件路径和宏定义按字面值传递。非共享库的私有依赖通过 LINK_ONLY 传递链接需求，
// 避免将这些依赖的编译选项暴露给使用方。
//
// cmakeConfig embeds the CMake bridge file shipped with exported SDKs for find_package consumers.
// Standard bridge exports install it under lib/cmake/kaede; export --from-cmake also runs external CMake to capture install interfaces.
// The script derives the install prefix from its own location and constructs IMPORTED targets from share/kaede/install.json,
// passing include paths and defines literally and wrapping non-shared private deps with LINK_ONLY so compile options do not leak.
//
//go:embed cmake/kaedeConfig.cmake
var cmakeConfig []byte
