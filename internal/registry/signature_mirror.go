// 本文件实现精简签名镜像中索引证明清单的读取与快照重建。
// This file implements loading index proof manifests from projected signed mirrors and reconstructing snapshots.

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// signedMirrorIndex 将精简镜像中的包名映射到原始签名索引的证明摘要，
// 并保留对应的仓库配置摘要。
// signedMirrorIndex maps package names in a projected mirror to the proof digests of their
// original signed indices while retaining the corresponding registry config digest.
type signedMirrorIndex struct {
	Format   int               `json:"format"`        // 清单格式版本，固定为 1。Manifest format version, fixed at 1.
	Config   string            `json:"config-sha256"` // 对应的稀疏仓库配置摘要。Corresponding sparse registry configuration SHA-256 digest.
	Packages map[string]string `json:"index-proofs"`  // 包名到其签名索引证明 SHA-256 的映射。Map from package name to its signed index proof SHA-256 digest.
}

// signedMirrorSnapshot 读取镜像保留的版本子集并补回各包的索引证明。要求包名集合恰好匹配，
// 再按锁定快照的流程核实所有原始证明。
// signedMirrorSnapshot reads the version subset retained by a mirror, restores each package's
// index proof digest, verifies the package set matches exactly, and validates all original proofs
// via the locked snapshot flow.
func (s *Store) signedMirrorSnapshot(name string) (*Snapshot, error) {
	root := filepath.Join("registries", name)
	data, err := readMetadataFile(s.local, filepath.Join(root, "signed.json"), maxSparseIndex)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var proofs signedMirrorIndex
	if err := decodeRegistryJSON(data, &proofs); err != nil || proofs.Format != 1 || !validDigest(proofs.Config) || len(proofs.Packages) == 0 {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid signed mirror references for %s", name)
	}
	data, err = readMetadataFile(s.local, filepath.Join(root, "index.json"), maxSparseIndex)
	if err != nil {
		return nil, err
	}
	var index indexDocument
	if err := decodeRegistryJSON(data, &index); err != nil || index.Format != 1 || index.Name != name || len(index.Versions) == 0 {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid signed mirror projection for %s", name)
	}
	// 逐个版本补回所属包的索引证明，并核对镜像中的包集合与 index-proofs 双向完全一致。
	// Attach each package's index proof to every version and confirm the mirror package set matches index-proofs bidirectionally.
	seen := make(map[string]bool, len(proofs.Packages))
	for i := range index.Versions {
		version := &index.Versions[i]
		digest := proofs.Packages[version.Name]
		if !validDigest(digest) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: mirror package %s lacks an exact signature proof", version.id(name))
		}
		version.IndexProofSHA256 = digest
		seen[version.Name] = true
	}
	if len(seen) != len(proofs.Packages) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: signed mirror references unexpected packages")
	}
	return s.LockedSparseSnapshotWithProofs(LockRegistryReference{Name: name, SHA256: proofs.Config, Kind: SparseKind, Signed: true}, index.Versions)
}
