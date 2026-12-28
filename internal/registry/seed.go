// 本文件负责在未配置外部仓库时惰性启用二进制内嵌的官方稀疏快照。
// This file lazily enables the embedded official sparse snapshot when no external registry is configured.

package registry

import (
	"fmt"
	"strings"
	"sync"
)

// enableBundledRegistry 用户未指定其他仓库时，允许使用与在线站点布局一致的内嵌稀疏快照。
// 通过首次访问时的一次性初始化，避免为不使用仓库的工程解包资源。
// enableBundledRegistry allows using the embedded sparse snapshot matching the online site layout
// when the user has not specified another registry. One-time initialization on first access avoids
// unpacking resources for projects that never touch the registry.
func (s *Store) enableBundledRegistry() {
	// 只要未嵌入镜像、已指定本地源、配置了显式仓库或选择了非官方默认仓库，就不启用内置快照。
	// Do not enable the built-in snapshot if no mirror is embedded, a local source is specified,
	// explicit registries are configured, or a non-official default registry is selected.
	if embeddedRegistry == "" || s.local != "" || len(s.config.Registries) > 0 || s.config.defaultRegistry != "" && s.config.defaultRegistry != officialRegistryName {
		return
	}
	s.config.builtInRegistry = officialRegistryName
	s.seed = sync.OnceValues(func() (*Store, error) {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		dir, err := importMirrorReader(s.cache, strings.NewReader(embeddedRegistry), int64(len(embeddedRegistry)))
		if err != nil {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: bundled registry: %w", err)
		}
		return &Store{cache: s.cache, local: dir, ctx: s.ctx, config: s.config, revocations: s.revocations}, nil
	})
}
