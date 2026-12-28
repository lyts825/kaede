// prefix.go 处理通过本地 SDK 安装前缀引用的依赖，将其已安装组件还原为可供求解器使用的包选择。
// prefix.go resolves dependencies referencing local SDK install prefixes by reconstructing solver-usable package choices from installed components.

package resolve

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"kaede/internal/model"
	"kaede/internal/sdk"
)

// prefixSource 标记直接引用的 SDK 安装前缀，避免与注册表名或路径依赖混淆。
// prefixSource prefixes direct local SDK install paths so they cannot be confused with registry names or path dependencies.
const prefixSource = "prefix:"

// prefixChoice 打开已验证的 SDK，并从已安装的组件还原可供求解的包清单。
// 同一前缀可以包含多个包，复用前缀时仍要检查所选包、目标平台和锁定身份。
// prefixChoice opens a verified local SDK prefix and reconstructs a solver manifest from its installed components.
// One prefix may host multiple packages, so package presence, target platform, and pinned lock identity are still checked on reuse.
func (s *solver) prefixChoice(key packageKey, source, requestedAt string) (*choice, error) {
	prefix := strings.TrimPrefix(source, prefixSource)
	var expected string
	if s.pinned != nil {
		id := s.preferred[key]
		// 锁定标识形如 "prefix:<name>@<version>#<sha256>"，据此提取并校验预期摘要。
		// Pinned identities have the form "prefix:<name>@<version>#<sha256>"; parse and validate the expected digest.
		identity, digest, ok := strings.Cut(id, "#")
		if !ok || !strings.HasPrefix(identity, prefixSource+key.name+"@") || !digestValid(digest) {
			return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s has no pinned SDK prefix", requestedAt)}
		}
		expected = digest
	}
	if s.workspace.sdk == nil {
		s.workspace.sdk = make(map[string]*model.PrebuiltPackage)
	}
	pkg := s.workspace.sdk[prefix]
	if pkg == nil {
		if _, err := os.Lstat(prefix); errors.Is(err, os.ErrNotExist) {
			return nil, unavailableMetadata{fmt.Errorf("OFFLINE_OBJECT_MISSING: %s SDK prefix %s: %w", requestedAt, prefix, err)}
		}
		var err error
		pkg, err = s.store.OpenSDKPrefix(prefix, expected, s.workspace.sdkHold)
		if errors.Is(err, sdk.ErrOwnerMismatch) {
			return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s: %w", requestedAt, err)}
		}
		if err != nil {
			return nil, unavailableMetadata{fmt.Errorf("%s: %w", requestedAt, err)}
		}
		s.workspace.sdk[prefix] = pkg
	}
	_, target := s.platform(key)
	if pkg.Target != target {
		return nil, unavailableMetadata{fmt.Errorf("PREBUILT_INCOMPATIBLE: %s SDK target %s differs from %s", requestedAt, pkg.Target, target)}
	}
	// 复制包描述再设置所选名称，避免改变同一前缀下其他包共用的缓存对象。
	// Copy the package descriptor before setting Package so cached objects shared by other packages in the same prefix stay untouched.
	selected := *pkg
	selected.Package, selected.LocalPrefix = key.name, true
	manifest := &model.Manifest{Features: make(map[string][]string)}
	for _, id := range sortedKeys(pkg.Components) {
		component := pkg.Components[id]
		if component.Package != key.name {
			continue
		}
		manifest.Package = model.Package{Name: component.Package, Version: component.Version, ABI: component.ABI}
		if component.Revision != 0 {
			manifest.Port = model.Port{Name: component.Package, Version: component.Version, ABI: component.ABI, Revision: component.Revision}
		}
		manifest.Targets = append(manifest.Targets, model.Target{Name: component.Name, Kind: component.Kind, DefaultExport: component.DefaultExport})
		for _, feature := range component.Features {
			// 已安装组件的特性可能带有 "<pkg>:" 命名空间前缀，只保留特性短名用于清单建模。
			// Installed component features may carry a "<pkg>:" namespace prefix; keep only the short feature name for manifest modeling.
			if suffix := strings.LastIndexByte(feature, ':'); suffix != -1 {
				feature = feature[suffix+1:]
			}
			if !model.ValidName(feature) || feature == "default" {
				return nil, unavailableMetadata{fmt.Errorf("ARTIFACT_UNTRUSTED: %s has invalid installed feature %q", id, feature)}
			}
			manifest.Features[feature] = nil
		}
	}
	if len(manifest.Targets) == 0 {
		return nil, unavailableMetadata{fmt.Errorf("SOURCE_CONFLICT: %s: SDK prefix %s does not contain package %q", requestedAt, prefix, key.name)}
	}
	// SDK 已经按一组特性编译完成，把记录的特性作为默认集合，反映已安装接口。
	// Because the SDK is already compiled with a fixed feature set, expose recorded features as the default set to reflect the installed interface.
	features := sortedKeys(manifest.Features)
	if len(features) != 0 {
		manifest.Features["default"] = features
	}
	version := manifest.Package.Version
	id := prefixSource + key.name + "@" + version + "#" + pkg.SHA256
	if expected != "" && s.preferred[key] != id {
		return nil, unavailableMetadata{fmt.Errorf("LOCK_INVALID: %s SDK identity differs from the lock", requestedAt)}
	}
	return &choice{id: id, source: source, version: version, prefix: &selected, manifest: manifest}, nil
}
