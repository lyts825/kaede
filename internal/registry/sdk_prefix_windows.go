// sdk_prefix_windows.go 实现 Windows 平台上的 SDK 目录树句柄固定与权限/内容复核。
// sdk_prefix_windows.go implements Windows SDK directory-tree handle pinning and permission/content re-verification.

package registry

import "kaede/internal/model"

// holdSDKPrefix 固定 SDK 根及其子项，核对权限和清单内容。任一步失败都关闭已获取的句柄，
// 成功后移交统一释放函数。
// holdSDKPrefix pins the SDK root and its descendants, verifying permissions and manifest contents.
// On failure it closes all acquired handles; on success it returns the unified release function.
func holdSDKPrefix(pkg *model.PrebuiltPackage) (_ func() error, err error) {
	pins := new(sourcePins)
	defer func() {
		if err != nil {
			_ = pins.close()
		}
	}()
	// parent=0 表示按绝对路径打开 SDK 根目录；随后校验其自身属性和受保护 DACL，再固定并复核全部子项。
	// parent=0 opens the SDK root by absolute path; verify its attributes and protected DACL before pinning and re-checking descendants.
	root, attributes, err := pins.openEntry(0, pkg.Root, true)
	if err != nil {
		return nil, err
	}
	if _, err := verifyPinnedEntry(root, attributes); err != nil {
		return nil, err
	}
	if err := verifyPinnedSDK(pkg, root, pins); err != nil {
		return nil, err
	}
	return pins.close, nil
}
