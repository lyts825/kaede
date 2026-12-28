// 文件 download_gc.go 负责枚举可重新获取的下载临时对象与 HTTP 校验元数据，供缓存回收按时间独立清理。
// File download_gc.go enumerates refetchable HTTP validation metadata and in-progress download
// directories so cache pruning can reclaim them independently by age.

package registry

import (
	"path/filepath"
	"strings"
)

// downloadObjects 列出可重新获取的 HTTP 校验信息和未完成的下载，
// 供 clean --cache 按 --max-age 单独回收。锁文件只保护实际内容，不延长这些临时对象的寿命。
// downloadObjects lists refetchable HTTP validation metadata and unfinished download directories
// for separate age-based reclamation by clean --cache. Lock files only protect committed content
// and do not extend the lifetime of these transient objects.
func (s *Store) downloadObjects() ([]cachedObject, error) {
	var found []cachedObject
	// 遍历四类可重新拉取的临时目录：HTTP 元数据及三类断点续传下载状态。
	// Walk the four refetchable transient roots: HTTP metadata and three resumable download areas.
	for _, kind := range []string{"metadata", "downloads/archives", "downloads/port-archives", "downloads/proofs"} {
		dir := filepath.Join(s.cache, filepath.FromSlash(kind))
		entries, err := registryDirEntries(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name, detached := strings.CutPrefix(entry.Name(), collectedPrefix)
			// 元数据是以摘要命名的 JSON 文件，续传状态则各占一个目录。
			// 两类对象都可能已在上次回收时改名。
			// Metadata entries are digest-named JSON files, while resumable downloads occupy
			// per-digest directories; either may already carry the detached prefix from an interrupted prune.
			if kind == "metadata" {
				var ok bool
				name, ok = strings.CutSuffix(name, ".json")
				if !ok || !entry.Type().IsRegular() {
					continue
				}
			} else if !entry.IsDir() {
				continue
			}
			if !validDigest(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			found = append(found, cachedObject{kind + "/" + name, filepath.Join(dir, entry.Name()), info.ModTime(), detached})
		}
	}
	return found, nil
}
