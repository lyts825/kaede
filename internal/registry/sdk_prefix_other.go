//go:build !windows

// sdk_prefix_other.go 提供非 Windows 平台上的 SDK 句柄固定占位实现。
// sdk_prefix_other.go provides the non-Windows stub implementation for SDK handle pinning.

package registry

import (
	"fmt"

	"kaede/internal/model"
)

// holdSDKPrefix 在非 Windows 宿主报告不支持句柄固定，SDK 的保护由常规封存和权限核验提供。
// holdSDKPrefix reports that handle pinning is unsupported on non-Windows hosts, where SDK protection relies on sealing and mode checks.
func holdSDKPrefix(*model.PrebuiltPackage) (func() error, error) {
	return nil, fmt.Errorf("SDK file pins are only used on Windows")
}
