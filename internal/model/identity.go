// identity.go 定义组件与构建动作的来源及缓存键溯源证据类型。
// Defines provenance and action-key evidence types for components and build actions.

package model

// ComponentEvidence 记录组件的逻辑来源。
// 动作键还覆盖扫描发现的输入、生效配置和有序链接参数，
// 因此源码相同的两次构建也可能拥有不同的动作证据。
//
// ComponentEvidence records a component's logical origin. Action keys also cover scanned
// inputs, effective profiles, and ordered link flags, so two builds from identical source
// may carry different action evidence.
type ComponentEvidence struct {
	// SourceID 为组件的逻辑来源标识。
	// SourceID is the logical source identifier of the component.
	SourceID string `json:"source_id"`
	// SourceTree 为源码目录树摘要（存在源码时记录）。
	// SourceTree is the source directory tree digest when source files are present.
	SourceTree string `json:"source_tree_sha256,omitempty"`
	// Patches 为应用到源码的补丁及前后树摘要证据（未打补丁时为 nil）。
	// Patches holds applied source patches and before/after tree digest evidence (nil if unpatched).
	Patches *SourcePatches `json:"patches,omitempty"`
	// Prebuilt 为直接使用的预编译产物摘要（源码构建时为空）。
	// Prebuilt is the digest of the consumed prebuilt artifact (empty for source builds).
	Prebuilt string `json:"prebuilt_sha256,omitempty"`
	// Actions 按构建关联记录各动作的种类与缓存键。
	// Actions records the kind and cache key of each associated build action.
	Actions []ActionEvidence `json:"actions,omitempty"`
}

// ActionEvidence 将动作种类与缓存键配对，便于从组件追溯参与构建的具体动作。
//
// ActionEvidence pairs a build action kind with its cache key so a component can be
// traced back to the exact actions that produced it.
type ActionEvidence struct {
	// Kind 为构建动作类别标识。
	// Kind identifies the build action category.
	Kind string `json:"kind"`
	// Key 为该动作对应的缓存键摘要。
	// Key is the cache key digest for the action.
	Key string `json:"key"`
}
