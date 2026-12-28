// native_stage.go 管理单次原生构建的惰性临时暂存目录及其关联的工具沙箱生命周期。
// native_stage.go manages the lazy temporary staging directory and associated tool sandbox lifecycle for a single native build.

package build

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"kaede/internal/platform"
)

// nativeStage 管理一次原生构建的临时目录与工具沙箱。缓存全部命中时可以省去目录创建。
// nativeStage manages a native build's temporary directory and tool sandbox, deferring directory creation so fully cached builds avoid touching disk.
type nativeStage struct {
	path    string            // 分配的随机暂存目录路径 / Allocated random staging directory path
	once    sync.Once         // 保证并发任务至多尝试创建一次 path / Ensures concurrent tasks attempt creating path at most once
	created bool              // 仅当本次成功创建了 path 时置为 true，决定 close 是否删除目录 / True only if this stage created path, controlling cleanup in close
	err     error             // 记住首次创建结果，避免后续任务误用未就绪目录 / Cached creation error so later tasks never use an unready directory
	sandbox nativeToolSandbox // 本次构建关联的原生工具沙箱 / Native tool sandbox bound to this build
}

// newNativeStage 在工作目录下分配随机名称，仅记录路径，首次需要写入时再创建。
// newNativeStage allocates a random staging path under work without creating it until first use.
func newNativeStage(work string) *nativeStage {
	var id [8]byte
	rand.Read(id[:])
	return &nativeStage{path: filepath.Join(work, "n-"+hex.EncodeToString(id[:]))}
}

// prepare 让所有并发任务共用一次创建结果。创建失败会被记住，避免部分任务误用同名目录。
// prepare lets all concurrent tasks share a single directory creation result, remembering failures so no task misuses a partial directory.
func (s *nativeStage) prepare() error {
	s.once.Do(func() {
		s.err = makeBuildDirectory(filepath.Dir(s.path))
		if s.err == nil {
			s.err = os.Mkdir(s.path, 0o755)
			s.created = s.err == nil
		}
	})
	return s.err
}

// close 只删除本次成功创建的目录。无论目录清理是否成功，都尝试关闭沙箱并合并错误。
// close removes the staging directory only if this stage created it, always closes the sandbox, and joins any cleanup errors.
func (s *nativeStage) close() error {
	if !s.created {
		return s.sandbox.close()
	}
	if err := platform.RemoveAll(s.path); err != nil {
		return errors.Join(fmt.Errorf("clean native staging directory %s: %w", s.path, err), s.sandbox.close())
	}
	s.created = false
	return s.sandbox.close()
}
