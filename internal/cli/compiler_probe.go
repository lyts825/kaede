// compiler_probe.go 计算编译器自检配置与缓存键，并串行执行和复用编译/链接自检记录。
// compiler_probe.go computes compiler probe profiles and cache keys, and serially executes and reuses compile/link self-check records.

package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"kaede/internal/build"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/toolchain"
	"kaede/internal/version"
)

// localProfile 优先使用命令入口已计算的自检配置，普通构建则从当前工程和成员重新选择。
// localProfile reuses the probe profile precomputed at command entry, or resolves it from the project and workspace member for regular builds.
func (o options) localProfile(root string) (model.Profile, error) {
	if o.probeProfile != nil {
		return *o.probeProfile, nil
	}
	return compilerProfile(root, o.values["profile"], o.values["workspace-package"])
}

// compilerProfile 读取编译器自检所用的有效配置。工作区成员合并根与自身的配置，
// 没有工程清单时按内置配置处理。
// compilerProfile loads the effective build profile used for compiler probing. Workspace members merge root and member profiles;
// missing manifests fall back to built-in profile defaults.
func compilerProfile(root, name, member string) (model.Profile, error) {
	name = cmp.Or(name, "debug")
	if root == "" {
		return model.EffectiveProfile(name, nil)
	}
	if _, err := os.Stat(filepath.Join(root, "kaede.toml")); errors.Is(err, os.ErrNotExist) {
		return model.EffectiveProfile(name, nil)
	}
	m, err := model.LoadManifest(root)
	if err != nil {
		return model.Profile{}, phase("MANIFEST_INVALID", err)
	}
	if member != "" && m.Package.Name != member {
		for _, path := range m.Workspace.Members {
			child, err := model.LoadManifest(filepath.Join(root, filepath.FromSlash(path)))
			if err != nil {
				return model.Profile{}, phase("MANIFEST_INVALID", err)
			}
			if child.Package.Name == member {
				return model.EffectiveWorkspaceProfile(name, m.Profiles, child.Profiles)
			}
		}
		return model.Profile{}, usageError("workspace has no member %q", member)
	}
	return model.EffectiveProfile(name, m.Profiles)
}

// probeKey 将成功的自检关联到安装代次、驱动参数、目标 ABI、有效工程配置和探测实现版本。
// 只有工具链自身已通过校验，才可考虑复用这份记录。
// probeKey ties a passed self-check to the installation generation, driver arguments, target ABI, effective profile, and probe implementation version.
// Reuse this record only after the toolchain itself has been verified.
func probeKey(t *toolchain.Tools, p model.Profile) (string, error) {
	var generation int64
	// 重新安装相同内容也可能改变安装代次。对持有发行版租约的工具链，将租约标记时间纳入自检键。
	// Reinstalling identical bytes can still change the installation generation; fold the lease marker timestamp into the probe key for leased releases.
	if t.LeasedRelease() {
		stamp, err := os.Stat(filepath.Join(t.Root, ".kaede-lease-v1"))
		if err != nil {
			return "", err
		}
		generation = stamp.ModTime().UnixNano()
	}
	// 键中纳入模式版本、当前 kaede 版本、安装代次、驱动描述及生效配置，确保任一因素变化都会重新探测。
	// Include schema version, kaede version, installation generation, driver descriptor, and effective profile so any change triggers a fresh probe.
	data, err := json.Marshal([]any{"kaede-compiler-probe/v2", version.String(), generation, t, p.Name, p})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// checkCompiler 串行核对同一身份下的编译与链接自检记录。返回值表示是否命中已有成功记录，
// 本轮实际执行成功也返回 false。
// checkCompiler serially verifies cached compile/link self-check records for a given identity.
// It returns true only when an existing passing record is reused; a fresh passing run returns false.
func (o options) checkCompiler(ctx context.Context, cache string, t *toolchain.Tools, p model.Profile, force bool, errOut io.Writer) (bool, error) {
	run := func() error {
		if o.showProgress() {
			fmt.Fprintf(errOut, "Checking C/C++ compilation and linking for the %s toolchain (%s)\n", t.Flavor, t.Target)
		}
		return build.CheckCompiler(ctx, cache, t, p)
	}
	// 本机 GNU 驱动还会从自身摘要未覆盖的宿主目录搜索头文件和库，每次都必须重新试编译。
	// Host GNU drivers also search system include and library directories outside their own digest, so always probe them freshly.
	if t.HostGNU() {
		return false, run()
	}
	key, err := probeKey(t, p)
	if err != nil {
		return false, err
	}
	dir := filepath.Join(cache, "tool-tmp", "compiler-checks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	file := filepath.Join(dir, key)
	// 对同一工具链/配置键加独占锁，串行化记录读取、清理与写入。
	// Hold an exclusive lock per toolchain/profile key to serialize reading, clearing, and writing the marker file.
	release, err := platform.LeaseFile(ctx, file+".lock", platform.ExclusiveLease)
	if err != nil {
		return false, err
	}
	defer release()
	// 标记文件内容为键本身加换行符，便于通过长度和逐字节比对快速核验未损坏。
	// The marker stores the key followed by a newline for fast size and byte-for-byte integrity verification.
	want := key + "\n"
	if info, err := os.Lstat(file); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("CACHE_FAILED: invalid compiler self-test record %s", file)
		}
		if !force && info.Size() == int64(len(want)) {
			if data, err := os.ReadFile(file); err == nil && string(data) == want {
				return true, nil
			}
		}
		// 强制检查前先清除原成功记录，防止本次检查失败后下一次仍复用旧结论。
		// Remove the previous passing marker before a forced probe so a failed run never leaves a stale pass behind.
		if err := platform.Remove(file); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := run(); err != nil {
		return false, err
	}
	// 执行完成后再次检查取消状态，避免把被中断的检查写入成功缓存。
	// Recheck context cancellation after probing to avoid persisting an interrupted check as a cached pass.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, platform.WriteFile(file, []byte(want), 0600)
}
