// prebuilt.go 实现预编译 SDK 归档的发布前检查、解包加载、身份与 ABI 契约校验及缓存物化。
// prebuilt.go implements pre-publish inspection, unpacking, identity and ABI contract verification,
// and cache materialization for prebuilt SDK archives.

package registry

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"kaede/internal/model"
	"kaede/internal/sdk"
)

// ArtifactPin 提取锁文件所需的变体与各层摘要，不把可替换的下载地址当作产物身份。
// ArtifactPin extracts the variant ID and layered content digests required for lockfiles,
// excluding replaceable download URLs from artifact identity.
func ArtifactPin(a *model.PrebuiltArtifact) ArtifactReference {
	return ArtifactReference{Variant: a.VariantID(), SHA256: a.SHA256, TreeSHA256: a.TreeSHA256,
		ReceiptSHA256: a.ReceiptSHA256, ReceiptProofSHA256: a.ReceiptProofSHA256}
}

// InspectPrebuiltArchive 在全新的私有暂存目录中检查待发布 SDK。
// 只有归档、目录树、回执、包身份、ABI 和许可文件均验证通过，才把补齐的摘要写回调用方。
// InspectPrebuiltArchive inspects a candidate SDK archive in a fresh private staging directory.
// It writes populated digests back to the caller only after archive, tree, receipt, package identity, ABI, and license checks all pass.
func InspectPrebuiltArchive(ctx context.Context, archivePath, scratchDir, name, version string, revision int, artifact *model.PrebuiltArtifact, verifyReceipt func([]byte) ([]byte, error)) error {
	// 先在副本上补齐与核验摘要，全部检查通过后才写回调用方传入的 artifact。
	// Populate and verify digests on a copy first; write back to the caller's artifact only after every check succeeds.
	verified := *artifact
	if err := model.ValidatePrebuiltArtifactDraft(&verified); err != nil {
		return err
	}
	file, err := openRegular(filepath.Dir(archivePath), filepath.Base(archivePath))
	if err != nil {
		return err
	}
	actual, _, err := hashSourceArchive(file)
	file.Close()
	if err != nil {
		return err
	}
	if verified.SHA256 != "" && verified.SHA256 != actual {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt archive SHA-256 mismatch: expected %s, got %s", verified.SHA256, actual)
	}
	verified.SHA256 = actual
	if err := unpackPrebuiltArchive(archivePath, scratchDir, &verified); err != nil {
		return err
	}
	pkg, err := loadPrebuiltSDK(ctx, filepath.Join(scratchDir, "tree"), name, version, revision, &verified, verifyReceipt)
	if err != nil {
		return err
	}
	// 发布前要求目标包至少包含一个可访问且非空的许可文件。
	// Require the target package to include at least one accessible, non-empty license file before publishing.
	for _, component := range pkg.Components {
		if component.Package != name {
			continue
		}
		for _, license := range component.Licenses {
			info, err := os.Stat(filepath.Join(pkg.Root, filepath.FromSlash(license)))
			if err != nil {
				return err
			}
			if info.Size() > 0 {
				*artifact = verified
				return nil
			}
		}
	}
	return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt SDK package %q has no verified license files", name)
}

// unpackPrebuiltArchive 仅接受目录和常规文件构成的 SDK，解包时拒绝链接。
// 未提供树摘要的发布草稿从实际逻辑条目计算该值。
// unpackPrebuiltArchive accepts only SDK archives composed of directories and regular files, rejecting links during extraction.
// Drafts without a tree digest compute it from the extracted logical entries.
func unpackPrebuiltArchive(archivePath, stage string, artifact *model.PrebuiltArtifact) error {
	err := extractArchiveWithLayout(archivePath, stage, 0, artifact.SHA256, artifact.TreeSHA256, true, func(archive *extractor) error {
		for name, entry := range archive.entries {
			if entry.Kind != directoryEntry && entry.Kind != fileEntry {
				return fmt.Errorf("prebuilt SDK member %q must be a regular file or directory", name)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if artifact.TreeSHA256 == "" {
		entries, err := loadSourceTreeRecord(stage)
		if err != nil {
			return err
		}
		artifact.TreeSHA256 = treeDigest(entries)
	}
	return nil
}

// loadPrebuiltSDK 加载 SDK 时先比对原始回执摘要，再调用可选的签名验证器。
// 随后检查目标条件和组件 ABI，并记录本次选择的变体。
// loadPrebuiltSDK checks the raw build receipt digest before invoking the optional signature verifier,
// then validates target conditions and component ABI compatibility and records the selected variant.
func loadPrebuiltSDK(ctx context.Context, prefix, name, version string, revision int, artifact *model.PrebuiltArtifact, verifyReceipt func([]byte) ([]byte, error)) (*model.PrebuiltPackage, error) {
	pkg, err := sdk.LoadWithReceipt(ctx, prefix, "", func(data []byte) ([]byte, error) {
		actual := digestBytes(data)
		if artifact.ReceiptSHA256 != "" && artifact.ReceiptSHA256 != actual {
			return nil, fmt.Errorf("build receipt SHA-256 mismatch: expected %s, got %s", artifact.ReceiptSHA256, actual)
		}
		if verifyReceipt != nil {
			return verifyReceipt(data)
		}
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	artifact.ReceiptSHA256 = pkg.Files[sdk.BuildReceiptPath].SHA256
	for _, condition := range []struct{ key, actual string }{
		{"target", pkg.Target}, {"os", model.OSForTarget(pkg.Target)}, {"arch", model.ArchForTarget(pkg.Target)},
	} {
		if want := artifact.When[condition.key]; want != "" && want != condition.actual {
			return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt SDK target %s does not satisfy artifact condition %s=%s", pkg.Target, condition.key, want)
		}
	}
	if err := verifyPrebuiltIdentity(pkg, name, version, revision, artifact.ABIContract); err != nil {
		return nil, err
	}
	pkg.Package = name
	pkg.Artifact = artifact
	return pkg, nil
}

// verifyPrebuiltIdentity 要求 SDK 至少提供一个对应包的组件，核对版本与已声明的修订号。
// C 接口需有明确边界，非纯头文件的 C++ 组件还要匹配运行库。
// verifyPrebuiltIdentity requires the SDK to provide at least one component for the package and match its version
// and declared revision. C ABI contracts require an explicit C boundary, and non-header-only C++ components must match the runtime.
func verifyPrebuiltIdentity(pkg *model.PrebuiltPackage, name, version string, revision int, abi model.PrebuiltABI) error {
	found := false
	for _, component := range pkg.Components {
		if component.Package != name {
			continue
		}
		found = true
		// 仅在组件声明了非零修订号时强制匹配配方修订，兼容未填写修订号的构建回执。
		// Enforce revision matching only when the component declares a non-zero revision, keeping compatibility with older receipts.
		if component.Version != version || component.Revision != 0 && component.Revision != revision {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s/%s has a different package version or revision", name, component.Name)
		}
		// C ABI 合同禁止暴露未声明 CABI 边界的 C++ 组件。
		// A C ABI contract forbids exposing C++ components without an explicit C ABI boundary.
		if abi.ABI == "c" && component.CXX && !component.CABI {
			return fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt component %s/%s does not establish a C ABI boundary", name, component.Name)
		}
		// 纯头文件 C++ 组件不链接运行库，其余 C++ 组件必须匹配约定的运行库。
		// Header-only C++ components do not link a runtime; all other C++ components must match the contracted runtime.
		if abi.ABI == "c++" && component.CXX && component.Kind != "header-only" && component.Runtime != abi.CXXRuntime {
			return fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt component %s/%s uses C++ runtime %q, wanted %q", name, component.Name, component.Runtime, abi.CXXRuntime)
		}
	}
	if !found {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK does not provide recipe package %q", name)
	}
	return nil
}

// MaterializePrebuilt 只打开属于该已认证配方的预编译变体。
// 校验归档、目录树、回执和目标接口，调用方通过 hold 将保护资源保留到依赖图使用结束。
// MaterializePrebuilt opens only prebuilt variants belonging to the authenticated recipe, verifying the archive,
// tree, receipt, and target interface. Callers pass hold to keep protection handles alive for the dependency graph's lifetime.
func (s *Snapshot) MaterializePrebuilt(recipe *Recipe, variant *model.PrebuiltArtifact, target string, hold func(func() error)) (*model.PrebuiltPackage, error) {
	if err := s.checkRecipe(recipe); err != nil {
		return nil, err
	}
	if variant == nil {
		return nil, fmt.Errorf("LOCK_INVALID: no prebuilt artifact selected for %s", recipe.version.id(s.Name))
	}
	// 先在配方列表里按变体 ID 和完整摘要指纹双重复核，拒绝来自其他配方或被篡改的锁记录。
	// Double-check both variant ID and full digest pin against the recipe list to reject foreign or tampered lock entries.
	index := slices.IndexFunc(recipe.artifacts, func(a model.PrebuiltArtifact) bool {
		return a.VariantID() == variant.VariantID() && ArtifactPin(&a) == ArtifactPin(variant)
	})
	if index < 0 {
		return nil, fmt.Errorf("LOCK_INVALID: prebuilt artifact does not belong to recipe %s", recipe.version.id(s.Name))
	}
	// 后续使用配方中保留的原始变体，复制可变条件和下载地址，避免调用方替换获取来源。
	// Use the original recipe variant thereafter and clone mutable maps/slices so callers cannot substitute fetch sources.
	artifact := recipe.artifacts[index]
	artifact.When, artifact.URLs = maps.Clone(artifact.When), slices.Clone(artifact.URLs)
	if err := ArtifactPin(&artifact).Validate(); err != nil {
		return nil, err
	}
	verifyReceipt := func(data []byte) ([]byte, error) {
		return recipe.VerifyArtifactReceipt(artifact.VariantID(), artifact.ReceiptProofSHA256, data)
	}
	load := func(prefix string) (*model.PrebuiltPackage, error) {
		pkg, err := loadPrebuiltSDK(s.store.ctx, prefix, recipe.version.Name, recipe.version.Version, recipe.version.Revision, &artifact, verifyReceipt)
		if err != nil {
			return nil, err
		}
		if target != "" && pkg.Target != target {
			return nil, fmt.Errorf("RUNTIME_ABI_CONFLICT: prebuilt SDK %s was built for %s, wanted %s", recipe.version.id(s.Name), pkg.Target, target)
		}
		return pkg, verifyPrebuiltPaths(pkg, recipe.Port.Targets)
	}
	dest := filepath.Join(s.store.cache, "prebuilt", artifact.TreeSHA256)
	// 首次落盘前在暂存目录内完整加载校验，避免未通过回执或接口核查的树进入共享缓存。
	// Fully load and verify inside staging before committing to disk so unverified trees never enter the shared cache.
	prefix, err := s.store.cacheVerifiedTree(recipe.version.id(s.Name), artifact.TreeSHA256, []string{dest}, hold, func(stage string) error {
		archive, err := s.prebuiltArchive(recipe, &artifact)
		if err != nil {
			return err
		}
		if err := unpackPrebuiltArchive(archive, stage, &artifact); err != nil {
			return err
		}
		_, err = load(filepath.Join(stage, "tree"))
		return err
	})
	if err != nil {
		return nil, err
	}
	// 不论新安装还是缓存命中，都需按本次目标和配方接口重新加载 SDK。
	// Reload the SDK against the requested target and recipe interface whether newly installed or served from cache.
	return load(prefix)
}

// verifyPrebuiltPaths 对配方与 SDK 同时提供的目标，
// 核对头文件和库等路径是否与已验证的组件接口一致。
// verifyPrebuiltPaths checks that header and library paths match the verified SDK component interface
// for every target provided by both the recipe and the SDK.
func verifyPrebuiltPaths(pkg *model.PrebuiltPackage, targets []model.Target) error {
	for _, target := range targets {
		component, exists := pkg.Components[pkg.Package+"/"+target.Name]
		if !exists {
			continue
		}
		if !target.MatchesPrebuiltFiles(component) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: prebuilt paths for %s/%s differ from the verified SDK interface", pkg.Package, target.Name)
		}
	}
	return nil
}

// prebuiltArchive 按预编译包的传输摘要和配方允许的候选地址获取原始 SDK 归档。
// prebuiltArchive fetches the raw SDK archive by its transport digest from candidate URLs permitted by the recipe.
func (s *Snapshot) prebuiltArchive(recipe *Recipe, variant *model.PrebuiltArtifact) (string, error) {
	return s.store.sourceObjectFrom(s.Name, recipe.version.id(s.Name)+" prebuilt SDK", variant.SHA256, false, variant.URLs)
}
