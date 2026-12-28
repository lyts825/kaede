// compiler_info.go 实现 kaede compiler info 输出逻辑，在不执行编译器或安装工具链的前提下展示绑定与约束状态。
// compiler_info.go implements kaede compiler info output, reporting binding and pin status without executing compilers or installing toolchains.

package cli

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/model"
	"kaede/internal/toolchain"
)

// compilerInfo 不运行编译器或安装工具链，
// 仅根据本机绑定、文件状态和缓存描述报告所选目标的配置与版本约束。
// compilerInfo reports configuration and version pin status for the selected target using only local bindings,
// file status, and cached descriptions, without executing compilers or installing toolchains.
func compilerInfo(root string, b *compilerBinding, o options, out io.Writer) error {
	cache, err := cacheDirectory(o.values["cache-dir"])
	if err != nil {
		return err
	}
	target := o.values["target"]
	if target != "" && !model.SupportedTarget(target) {
		return fmt.Errorf("TARGET_UNSUPPORTED: %s", target)
	}
	var d toolchain.Description
	// 工程存在绑定并不代表本次目标会使用它。显式选择其他目标时展示相应的默认工具链。
	// A project binding does not apply to every target; when a different target is selected explicitly, show its default toolchain instead.
	active := b != nil && (target == "" || target == b.Compiler.Target)
	if active {
		c := b.Compiler
		d = toolchain.Description{Target: c.Target, Flavor: c.Family, Version: b.Version, Digest: b.Digest, Status: "bound", Root: filepath.Dir(c.CC), CC: c.CC, CXX: c.CXX, AR: c.AR, Linker: c.Linker}
		// 将候选族名映射到 kaede-toolchain.toml 使用的工具链 flavor 名称，便于后续与 pin 比对。
		// Map candidate family names to the toolchain flavor identifiers used in kaede-toolchain.toml for pin comparison.
		switch c.Family {
		case "clang-msvc":
			d.Flavor = "msvc"
		case "msvc":
			d.Flavor = "msvc-cl"
		}
		// 任一绑定工具路径丢失或不是普通文件时将状态降级为 missing，不执行这些文件。
		// Downgrade status to missing when any bound tool path is absent or not a regular file, without executing the files.
		for _, file := range []string{c.CC, c.CXX, c.AR, c.Linker} {
			if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
				d.Status = "missing"
				break
			}
		}
	} else {
		d, err = toolchain.Describe(cache, cmp.Or(target, toolchain.HostTarget()))
		if err != nil {
			return err
		}
	}
	pins, err := model.ReadToolchainPins(root)
	if err != nil {
		return err
	}
	pin := pins.ForTarget(d.Target)
	// 只有版本和摘要都可用时才比较约束，缺少证据时保持“待校验”，避免将未知状态显示为不匹配。
	// Compare pins only when both version and digest are available; keep unknown states as pending verification rather than mismatch.
	var matches *bool
	if pin != nil && d.Digest != "" && d.Version != "" {
		ok := pin.SHA256 == d.Digest && pin.Version == d.Version && pin.Flavor == d.Flavor
		matches = &ok
	}
	if o.values["json"] != "" {
		return writeJSON(out, struct {
			toolchain.Description
			Project string              `json:"project"`
			Bound   bool                `json:"bound"`
			Binding *compilerBinding    `json:"binding"`
			Active  bool                `json:"binding_active"`
			Pin     *model.ToolchainPin `json:"pin,omitempty"`
			Matches *bool               `json:"pin_matches,omitempty"`
		}{d, root, b != nil, b, active, pin, matches})
	}
	if active {
		fmt.Fprintln(out, "Current project binding", b.Compiler.ID)
	} else {
		fmt.Fprintln(out, "The current project uses the default toolchain")
	}
	labels := map[string]string{"installed": "installed", "not_installed": "not installed", "damaged": "incomplete installation", "unavailable": "unavailable in this release", "requires_host": "requires local Visual Studio and Windows SDK", "bound": "bound", "missing": "bound path missing"}
	fmt.Fprintf(out, "Target %s\nStatus %s\n", d.Target, labels[d.Status])
	if d.Archive != "" && !d.Embedded {
		fmt.Fprintln(out, "Standalone toolchain package", d.Archive)
	}
	if pin != nil {
		status := "verification pending"
		if matches != nil {
			status = "mismatch"
			if *matches {
				status = "match"
			}
		}
		fmt.Fprintf(out, "Project requires %s %s %s (%s)\n", pin.Flavor, pin.Version, pin.SHA256, status)
	}
	for _, item := range [][2]string{{"Toolchain", d.Flavor}, {"Version", d.Version}, {"C compiler", d.CC}, {"C++ compiler", d.CXX}, {"Archiver", d.AR}, {"Linker", d.Linker}, {"Toolchain digest", d.Digest}} {
		if item[1] != "" {
			if _, err := fmt.Fprintln(out, item[0], item[1]); err != nil {
				return err
			}
		}
	}
	return nil
}
