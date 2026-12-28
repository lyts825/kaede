// artifact_reference.go 定义预编译产物锁定引用类型及其摘要格式校验逻辑。
// artifact_reference.go defines the pinned prebuilt artifact reference type and its digest format validation logic.

package registry

import "fmt"

// PrebuiltSourceKind 标识直接消费预编译产物、无需展开源码的包来源。
// PrebuiltSourceKind identifies package sources that consume prebuilt artifacts directly without unpacking source code.
const PrebuiltSourceKind = "prebuilt"

// ArtifactReference 同时固定构建变体、传输归档、展开后的 SDK 目录树和原始回执。
// 启用签名时还可绑定回执证明。所有字段均为小写十六进制 SHA-256 摘要。
// ArtifactReference pins the build variant, transfer archive, extracted SDK tree, and raw build receipt.
// When signing is enabled it can also bind the detached receipt proof. All fields are lowercase hexadecimal SHA-256 digests.
type ArtifactReference struct {
	Variant            string `toml:"variant" json:"variant"`                                               // 目标与 ABI 条件派生的变体标识摘要 / Variant identifier digest derived from target and ABI conditions
	SHA256             string `toml:"sha256" json:"sha256"`                                                 // 预编译归档的原始传输字节摘要 / Raw transfer-byte digest of the prebuilt archive
	TreeSHA256         string `toml:"tree-sha256" json:"tree-sha256"`                                       // 归档展开后 SDK 目录树的逻辑摘要 / Logical digest of the extracted SDK directory tree
	ReceiptSHA256      string `toml:"receipt-sha256" json:"receipt-sha256"`                                 // SDK 内原始构建回执的摘要 / Digest of the raw build receipt inside the SDK
	ReceiptProofSHA256 string `toml:"receipt-proof-sha256,omitempty" json:"receipt-proof-sha256,omitempty"` // 可选的分离回执签名证明摘要 / Optional digest of the detached receipt signature proof
}

// Validate 检查四个必需摘要的格式，并对非空的回执证明应用同一规则。
// 对象内容由获取流程另行核实。
// Validate checks the format of the four required digests and applies the same rule to any non-empty receipt proof digest.
// Actual object contents are verified separately during fetch.
func (a ArtifactReference) Validate() error {
	if !validDigest(a.Variant) || !validDigest(a.SHA256) || !validDigest(a.TreeSHA256) || !validDigest(a.ReceiptSHA256) ||
		a.ReceiptProofSHA256 != "" && !validDigest(a.ReceiptProofSHA256) {
		return fmt.Errorf("invalid locked prebuilt archive, tree or receipt SHA-256")
	}
	return nil
}
