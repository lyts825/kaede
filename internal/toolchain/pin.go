// pin.go 负责导出工具链固定记录（pin）并在下载前或打开后校验其身份一致性。
// Exports toolchain pin identities and enforces them before download or after opening a toolchain.

package toolchain

import (
	"fmt"

	"kaede/internal/model"
)

// Pin 提取可写入项目工具链固定记录的身份，保留宿主、目标、种类、版本和内容摘要，
// 排除本机安装路径。
// Extracts the portable toolchain pin identity (host, target, flavor, version, and digest), excluding local install paths.
func (t *Tools) Pin() model.ToolchainPin {
	return model.ToolchainPin{Host: HostTarget(), Target: t.Target, Flavor: t.Flavor, Version: t.Version, SHA256: t.ID}
}

// RequirePin 下载前可用发布信息预检，打开后再核对实际工具的完整身份。
// Visual Studio 的身份依赖本机快照，必须等快照生成后才能核对。
// Validates the project's pinned toolchain before download (via release metadata) or after opening (via Tools).
// MSVC identity depends on the local snapshot and can only be verified once Tools is opened.
func RequirePin(root, cache, target string, t *Tools) error {
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return err
	}
	want := pins.ForTarget(target)
	if want == nil {
		return nil
	}
	var got model.ToolchainPin
	if t != nil {
		got = t.Pin()
	} else {
		// 预检阶段（t==nil）MSVC 尚无稳定摘要，须待宿主快照构建完成后再传入 Tools 核对。
		// During preflight (t == nil), MSVC lacks a stable digest until the host snapshot is built.
		if target == model.MSVCTarget {
			return nil
		}
		d, err := Describe(cache, target)
		if err != nil {
			return err
		}
		got = model.ToolchainPin{Host: HostTarget(), Target: target, Flavor: d.Flavor, Version: d.Version, SHA256: d.Digest}
	}
	// 严格比较宿主、目标、家族、版本和内容摘要五个字段，任一不符即阻断构建。
	// Strictly compare all five pin fields (host, target, flavor, version, SHA-256) and fail on any mismatch.
	if got != *want {
		return fmt.Errorf("TOOLCHAIN_MISMATCH: %s requires %s -> %s to use %s %s (%s). Selected %s %s (%s). Switch to the matching release or local binding, or confirm the upgrade and run kaede compiler pin --target %s",
			model.ToolchainFile, want.Host, want.Target, want.Flavor, want.Version, want.SHA256, got.Flavor, got.Version, got.SHA256, target)
	}
	return nil
}
