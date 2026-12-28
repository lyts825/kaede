// pack.go 实现 `kaede registry pack` 命令入口，将本地配方、源码、预编译产物和签名参数
// 交给稀疏注册表打包器并输出各对象摘要。
//
// pack.go implements the `kaede registry pack` command entry point, forwarding recipe, source,
// prebuilt artifact, and signing options to the sparse registry packer and printing resulting digests.

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"kaede/internal/registry"
)

// packPortCommand 将配方、源码、预编译产物和签名选项交给稀疏仓库打包流程。
// 按实际生成的对象报告摘要和各变体的收据证据。
// packPortCommand passes the recipe, source, prebuilt artifacts, and signing options to the sparse registry packer,
// then reports the resulting object digests and per-variant receipt evidence.
func packPortCommand(ctx context.Context, recipeDir string, o options, out io.Writer) error {
	// 显式 --registry-dir 优先，否则回退至 KAEDE_REGISTRY_DIR 环境变量。
	// Prefer explicit --registry-dir and fall back to the KAEDE_REGISTRY_DIR environment variable.
	destination := o.values["registry-dir"]
	if destination == "" {
		destination = os.Getenv("KAEDE_REGISTRY_DIR")
	}
	result, err := registry.PackPort(ctx, registry.PackOptions{
		Directory: recipeDir, RegistryDir: destination, RegistryName: o.values["registry-name"],
		Source: o.values["source"], ArtifactsDir: o.values["artifacts-dir"], SignKey: o.values["sign-key"],
	})
	if err != nil {
		return err
	}
	if o.values["json"] != "" {
		return writeJSON(out, result)
	}
	// 仅打印非空的摘要字段，避免在未签名或无补丁时输出空白行。
	// Only print non-empty digest fields so unsigned or unpatched packs stay concise.
	var report strings.Builder
	fmt.Fprintf(&report, "%s/%s@%s#%d\n%s\n", result.Registry, result.Name, result.Version.Version, result.Revision, result.Path)
	for _, item := range [][2]string{
		{"archive-sha256", result.ArchiveSHA256}, {"source-tree-sha256", result.SourceTreeSHA256},
		{"patched-tree-sha256", result.PatchedTreeSHA256}, {"port-tree-sha256", result.PortTreeSHA256},
		{"port-archive-sha256", result.PortArchiveSHA256}, {"snapshot-sha256", result.SnapshotSHA256},
		{"index-sha256", result.IndexSHA256}, {"signing-key", result.SigningKey},
	} {
		if item[1] != "" {
			fmt.Fprintf(&report, "%s %s\n", item[0], item[1])
		}
	}
	// 预编译产物同时输出压缩包、安装树与收据摘要（含可选的收据证明摘要）以便验证可复现性。
	// Print archive, installed-tree, and receipt digests (plus optional receipt-proof digest) for each prebuilt variant to aid reproducibility checks.
	for _, artifact := range result.Artifacts {
		fmt.Fprintf(&report, "artifact %s\n  sha256 %s\n  tree-sha256 %s\n  receipt-sha256 %s\n",
			artifact.Variant, artifact.SHA256, artifact.TreeSHA256, artifact.ReceiptSHA256)
		if artifact.ReceiptProofSHA256 != "" {
			fmt.Fprintf(&report, "  receipt-proof-sha256 %s\n", artifact.ReceiptProofSHA256)
		}
	}
	_, err = io.WriteString(out, report.String())
	return err
}
