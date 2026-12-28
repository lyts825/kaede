// yank.go 实现稀疏仓库中指定配方修订的撤回（yank）与恢复（un-yank）操作，支持预览确认与证明保留。
// yank.go implements yanking and un-yanking specific recipe revisions in a sparse registry, with preview confirmation and proof preservation.

package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// YankOptions 指定要撤回或恢复的精确配方修订。未传 Apply 时只计算预览，
// 传入后要求当前计划与其摘要一致。
// YankOptions specifies the exact recipe revision to yank or restore.
// When Apply is empty only a preview is computed; when provided the current plan digest must match it.
type YankOptions struct {
	// 分别对应本地稀疏目录、仓库名、可选私钥、目标修订和预览确认摘要。
	// Respectively: local sparse directory, registry name, optional signing key, target revision, and preview confirmation digest.
	RegistryDir, RegistryName, SignKey, Revision, Apply string
	Undo                                                bool // 为 true 时执行撤销撤回（恢复为可用） / When true, un-yanks the revision (restores availability).
}

// YankPlan 记录可用状态的前后值、两个索引摘要和供确认的计划摘要。
// Applied 表示应用请求已经通过检查。
// YankPlan records the before/after availability state, both index digests, and the confirmation plan digest.
// Applied indicates whether the apply request passed verification and was executed.
type YankPlan struct {
	Registry string `json:"registry"`              // 仓库逻辑名称 / Logical registry name.
	ID       string `json:"id"`                    // 目标修订完整标识（registry/name@version#revision） / Full identifier of the target revision.
	From     bool   `json:"previously_yanked"`     // 变更前的撤回状态 / Yanked state prior to the change.
	To       bool   `json:"yanked"`                // 目标撤回状态 / Desired yanked state after the change.
	Index    string `json:"index_sha256"`          // 目标单包索引原文（或签名信封）摘要 / Digest of the target package index bytes (or signed envelope).
	Previous string `json:"previous_index_sha256"` // 当前磁盘单包索引原文摘要 / Digest of the current on-disk package index bytes.
	Plan     string `json:"plan_sha256"`           // 绑定镜像路径、修订、配置及新旧索引的预览确认摘要 / Preview confirmation digest binding mirror path, revision, config, and both indexes.
	Applied  bool   `json:"applied"`               // 本次调用是否已实际应用（预览时为 false） / Whether this call actually applied the change (false for preview).
}

// Yank 只改变指定修订参与新依赖解析的可用性。原始发布对象和历史证明仍按摘要保留，
// 已锁定的使用方仍可访问。
// Yank changes only whether the specified revision participates in new dependency resolution.
// Original published objects and historical proofs remain retained by digest so locked consumers can still access them.
func Yank(ctx context.Context, opt YankOptions) (_ YankPlan, resultErr error) {
	name, version, revision, ok := model.RegistryRevision(opt.Revision)
	if !ok || !safeComponent(name) || opt.RegistryDir == "" || opt.RegistryName != "" && !isRegistryName(opt.RegistryName) || opt.Apply != "" && !validDigest(opt.Apply) {
		return YankPlan{}, fmt.Errorf("USAGE: registry yank requires name@version#revision, --registry-dir and an optional --apply SHA256")
	}
	mirror, err := offlineDestination(opt.RegistryDir, nil)
	if err != nil {
		return YankPlan{}, err
	}
	info, err := os.Lstat(mirror)
	if err != nil || !info.IsDir() {
		return YankPlan{}, fmt.Errorf("USAGE: registry yank requires an existing local sparse directory")
	}
	// 加载私钥后立即注册退出擦除，避免密钥字节在返回后仍驻留内存。
	// Register key zeroing immediately after loading so private key bytes do not linger in memory after return.
	p := sparsePack{name: opt.RegistryName, options: PackOptions{SignKey: opt.SignKey}}
	if err := p.loadSigningKey(mirror, nil); err != nil {
		return YankPlan{}, err
	}
	defer clear(p.key)
	// 获取非阻塞目录租约并通过 openPublicationRoot 防止目录被并发替换。
	// Acquire a non-blocking directory lease and open via openPublicationRoot to prevent concurrent directory replacement.
	release, acquired, err := platform.TryDirectoryLease(mirror)
	if err != nil {
		return YankPlan{}, err
	}
	if !acquired {
		return YankPlan{}, fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", mirror)
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	root, err := openPublicationRoot(mirror, info)
	if err != nil {
		return YankPlan{}, err
	}
	defer root.Close()
	config, body, err := p.readConfig(mirror)
	if err != nil {
		return YankPlan{}, err
	}
	if body == nil || !slices.Contains(config.Packages, name) {
		return YankPlan{}, fmt.Errorf("USAGE: %q is not a package in the sparse catalog", name)
	}
	path := sparseIndexPath(name)
	index, prev, err := p.readIndex(mirror, path, name)
	if err != nil {
		return YankPlan{}, err
	}
	i := slices.IndexFunc(index.Versions, func(v Version) bool { return v.Version == version && v.Revision == revision })
	if i < 0 {
		return YankPlan{}, fmt.Errorf("USAGE: no such revision %s/%s", p.name, opt.Revision)
	}
	v := &index.Versions[i]
	plan := YankPlan{Registry: p.name, ID: v.id(p.name), From: v.Yanked, To: !opt.Undo, Previous: digestBytes(prev)}
	next := prev
	if plan.To != plan.From {
		v.Yanked = plan.To
		next, err = p.encodeMetadata("index", name, index, maxSparseIndex)
		if err != nil {
			return YankPlan{}, err
		}
	}
	plan.Index = digestBytes(next)
	// 预览绑定实际镜像路径、修订、根配置和新旧索引。确认后任一输入改变都要重新预览。
	// Bind the preview digest to the mirror path, revision, root config, and old/new indexes; any change requires a fresh preview.
	plan.Plan = digestBytes(fmt.Appendf(nil, "kaede-yank-v1\n%q\n%s\n%s\n%s\n%s\n%t", mirror, plan.ID, digestBytes(body), plan.Previous, plan.Index, plan.To))
	if opt.Apply == "" {
		return plan, nil
	}
	if opt.Apply != plan.Plan {
		return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: registry yank preview has changed, review it again")
	}
	if err := ctx.Err(); err != nil {
		return YankPlan{}, err
	}
	if plan.To != plan.From {
		stage := ".kaede-pack-" + rand.Text()
		if err := root.Mkdir(stage, 0700); err != nil {
			return YankPlan{}, err
		}
		defer func() { resultErr = errors.Join(resultErr, root.RemoveAll(stage)) }()
		// 发布新索引前保留新旧两份签名证明，保证仍引用旧索引的锁文件可以离线重放。
		// Preserve both old and new signature proofs before publishing so lockfiles referencing the old index remain replayable offline.
		if p.key != nil {
			for _, proof := range [][]byte{prev, next} {
				file := filepath.FromSlash(SignatureProofPath(digestBytes(proof)))
				if err := publishSparseProof(root, mirror, stage, file, proof); err != nil {
					return YankPlan{}, err
				}
			}
		}
		// 即将切换前再次逐字节核对两份可变元数据，防止覆盖预览之后的外部修改。
		// Re-verify both mutable metadata documents byte-for-byte immediately before switching to avoid overwriting external edits made after preview.
		current, err := readMetadataFile(mirror, path, signedSize(maxSparseIndex))
		if err != nil || !bytes.Equal(current, prev) {
			return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: package index changed")
		}
		current, err = readMetadataFile(mirror, "config.json", signedSize(maxSparseConfig))
		if err != nil || !bytes.Equal(current, body) {
			return YankPlan{}, fmt.Errorf("WORKSPACE_CHANGED: registry config changed")
		}
		if err := publishSparseIndex(ctx, root, mirror, stage, path, prev, next, body, body); err != nil {
			return YankPlan{}, err
		}
	}
	plan.Applied = true
	return plan, nil
}
