// inputs.go 负责声明输入摘要、搜索目录快照合并、依赖文件解析重基以及依赖路径安全校验。
// inputs.go handles declared input hashing, coalesced search-root snapshots, depfile parsing/rebasing, and dependency path validation.

package actioncache

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// errUntracked 表示现有证据不足以完整跟踪输入，是否允许无缓存执行由调用方的策略决定。
// errUntracked indicates available evidence cannot certify all inputs; caller policy decides between error and uncached fallback.
var errUntracked = errors.New("input discovery cannot be verified")

// treeEntry 记录影响头文件查找的目录项名称、类型和链接关系。
// 具体文件内容由实际依赖列表另行校验。
// treeEntry records a directory entry's name, type, and link target affecting header lookup; file contents are verified separately.
type treeEntry struct {
	Name     string // 相对于搜索根目录的斜杠路径。/ Slash-separated path relative to the search root.
	Type     string // 条目类型："directory"、"file" 或 "link"。/ Entry kind: "directory", "file", or "link".
	Link     string // 符号链接或重解析点的原始目标（若为绝对清理路径则转为逻辑路径）。/ Raw link target (mapped logically if clean and absolute).
	Resolved string // 链接最终解析位置的逻辑路径。/ Logical path of the link's final resolved destination.
}

// treeState 保存一次搜索目录遍历的结果。普通目录项与工程管理文件分别计算摘要，
// 让只有实际查询管理文件的动作才依赖后者。
// treeState holds the result of one search-root walk, separating metadata files from regular entries so only actions touching metadata depend on them.
type treeState struct {
	Management string     // 工作区顶层工程管理文件名称集合摘要（无匹配时为空）。/ Digest of top-level workspace metadata filenames (empty if none).
	Digest     string     // 搜索目录结构摘要，或哨兵值 "immutable" / "missing"。/ Directory structure digest, or sentinel "immutable" / "missing".
	Resolved   string     // 搜索根目录本身经解析后的物理路径。/ Physical resolved path of the search root itself.
	Links      []treeLink // 遍历中遇到的所有链接（同时包含直接目标和最终目标）供边界校验。/ All link direct and final targets for boundary checks.
	Err        error      // 枚举或路径检查失败原因。/ Enumeration or path-validation error.
}

// treeLink 同时保存链接所在位置及待验证的目标，便于按当前动作允许访问的目录重新判定。
// treeLink pairs a link path with a target to validate against each action's allowed tracked trees.
type treeLink struct {
	Path   string // 链接自身的物理路径（用于诊断信息）。/ Physical path of the link itself for diagnostics.
	Target string // 待检查是否仍在跟踪范围内的直接目标或最终解析路径。/ Direct or resolved target checked against tracked trees.
}

// treeRead 是一批并发请求共享的目录读取，写入 state 后关闭 done 通知所有等待方。
// treeRead represents one coalesced directory walk shared by concurrent waiters; closing done publishes state.
type treeRead struct {
	done  chan struct{} // 读取完成后关闭以唤醒所有等待该批次的协程。/ Closed when inspection completes to wake all waiters.
	state treeState     // 本批次完成后的目录枚举结果；仅在 done 关闭后可安全读取。/ Walk result, safe to read only after done closes.
}

// rootSnapshot 让同一目录的读取串行执行。latest 可供普通查询复用，
// pending 收集要求下一批重新读取的请求。
// rootSnapshot serializes reads for a single root: latest serves normal queries while pending collects fresh re-verification requests.
type rootSnapshot struct {
	latest  *treeRead // 最近完成（或首个进行中）且可被非强制查询复用的批次。/ Latest completed (or initial in-flight) batch reusable by non-fresh callers.
	pending *treeRead // 尚未开始执行、用于吸收 fresh 复核请求的下一批次。/ Queued batch not yet started, absorbing fresh re-verification callers.
	reading bool      // 是否有后台 readBatches 协程正在处理此目录。/ True while a readBatches goroutine is active for this root.
}

// SearchSnapshot 只在一次构建内共享目录名快照。多个复核请求可以合并，
// 但要等参与本批的调用方都到达验证点后再读取目录，避免用过早的扫描结果证明输入未变。
// SearchSnapshot shares directory-name snapshots within one build. Fresh callers coalesce into a batch that starts only after they arrive,
// preventing stale earlier scans from certifying unchanged inputs.
type SearchSnapshot struct {
	headers      *HeaderCache             // 可跨构建继承的按内容摘要索引词法缓存（可为 nil）。/ Optional cross-build content-addressed lexical cache.
	mu           sync.Mutex               // 保护 trees 映射及各 rootSnapshot 状态字段。/ Guards trees and rootSnapshot fields.
	trees        map[string]*rootSnapshot // 以目录视图键索引的并发读取控制器。/ Per-directory-view read controllers.
	preprocessor sync.Map                 // 键为 immutableKey 或 "mutable\x00"+digest，值为 *ppRead。/ Maps immutableKey or "mutable\x00"+digest to *ppRead.
	ppOnce       sync.Once                // 懒初始化并发预处理扫描信号量 ppSlots。/ Lazily initializes the ppSlots semaphore.
	ppSlots      chan struct{}            // 全快照共享的预处理扫描并发上限（最多 min(8, GOMAXPROCS)）。/ Shared concurrency limiter for preprocessor scans.
	traversals   sync.Map                 // 键为 immutableTraversal，值为 *traversalRead（仅保留 frozen 结果）。/ Maps immutableTraversal to frozen *traversalRead entries.
}

// inputValidation 保存一个已准备动作及其重试共用的验证状态，
// 包含路径绑定、已证明的读取列表和需复查的目录遍历。
// inputValidation holds validation state shared across attempts of a prepared action, including path bindings, proven reads, and local traversals.
type inputValidation struct {
	managementNames  string                     // 当前搜索根中工程管理文件集合的汇总摘要。/ Aggregate digest of workspace metadata names across search roots.
	managementLookup bool                       // 任一依赖或查找是否涉及工程管理文件（含 Windows 短名保守标记）。/ True if any lookup touches metadata files (or Windows 8.3 names).
	bound            map[string]dependencyPath  // 逻辑路径→物理路径及不可变标识的缓存。/ Cached logical-to-physical and immutable-key bindings.
	proven           []fileInput                // 最近一次通过全部预处理拼写证明的依赖列表。/ Last dependency list that passed all spelling proofs.
	traversals       []localTraversal           // 涉及可变目录且带 ".." 的相对查找，复用证明时须逐条复查。/ Mutable ".." traversals re-checked on proof reuse.
	excluded         []string                   // 缓存的默认排除路径列表（.git、.kaede、工作区内缓存目录）。/ Cached default excluded paths (.git, .kaede, internal CacheDir).
	dirs             map[string]headerDirectory // 单个动作内普通头文件目录覆盖范围缓存。/ Per-action cache of regular header directory coverage.
}

// dependencyPath 将依赖的逻辑名和本次访问的物理路径绑定。
// 不可变文件额外以树摘要和树内路径标识。
// dependencyPath binds a dependency's logical name to its native physical path, plus an immutable identity key when inside an immutable tree.
type dependencyPath struct {
	physical     string // 本机文件系统上的实际路径。/ Actual path on the host filesystem.
	logical      string // 动作键和诊断使用的稳定逻辑路径。/ Stable logical path used in action keys and diagnostics.
	immutableKey string // 若属于不可变树则为 root.Digest+"\x00"+pathID(rel)，否则为空。/ Non-empty immutable identifier root.Digest+"\x00"+pathID(rel).
}

// dependencyRead 为预处理检查保留本次计算摘要时读取的同一份字节，
// 避免两次读取跨越文件变化。
// dependencyRead retains the exact bytes read while hashing so preprocessor checks do not re-read across concurrent edits.
type dependencyRead struct {
	path dependencyPath // 对应依赖的路径绑定。/ Path binding for the dependency.
	data []byte         // 可变依赖读取时保留的原始字节；不可变依赖此处为 nil，按需再读。/ Raw bytes kept for mutable files; nil for immutable files.
}

// NewSearchSnapshot 建立一次构建独享的空快照，目录批次与并发扫描资源在首次使用时分配。
// NewSearchSnapshot creates an empty per-build snapshot; directory controllers and scan slots are allocated lazily.
func NewSearchSnapshot() *SearchSnapshot {
	return &SearchSnapshot{}
}

// actionPath 相对于工作区解析非绝对路径，并统一清理路径分量，供后续身份比较。
// actionPath resolves relative paths against workspace and cleans path segments for consistent identity comparisons.
func actionPath(workspace, path string) string {
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	return filepath.Clean(path)
}

// pathID 生成宿主文件名比较键。Windows 忽略大小写，其他平台保留原始拼写。
// pathID returns a host-appropriate comparison key (case-folded on Windows, exact elsewhere).
func pathID(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// under 判断清理后的绝对路径是否落在指定根下，前缀匹配必须止于目录分隔符或路径末尾。
// under reports whether a clean absolute path lies beneath root, enforcing directory-separator boundaries.
func under(root, path string) bool {
	// 常见路径直接比较前缀。非 ASCII 字符折叠大小写后字节数可能变化，
	// Windows 上遇到这种情况再用相对路径判断。
	// Fast prefix check for ASCII paths; fall back to filepath.Rel on Windows when non-ASCII case folding may change byte length.
	if len(path) >= len(root) && root != "" {
		prefix := path[:len(root)]
		if prefix == root || runtime.GOOS == "windows" && strings.EqualFold(prefix, root) {
			return len(path) == len(root) || root[len(root)-1] == os.PathSeparator || path[len(root)] == os.PathSeparator
		}
	}
	if runtime.GOOS == "windows" && (strings.IndexFunc(root, nonASCII) >= 0 || strings.IndexFunc(path, nonASCII) >= 0) {
		relative, err := filepath.Rel(pathID(root), pathID(path))
		return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
	}
	return false
}

// nonASCII 标识大小写折叠时不能假设字节数固定的字符。
// nonASCII matches runes whose UTF-8 byte length may change under case folding.
func nonASCII(r rune) bool { return r > 127 }

// immutable 判断文件能否由调用方已验证的整棵只读树覆盖。
// immutable reports whether path is covered by one of the action's caller-verified immutable roots.
func immutable(a Action, path string) bool {
	for _, root := range a.ImmutableRoots {
		if under(root.Path, path) {
			return true
		}
	}
	return false
}

// reserved 判断路径是否落入默认排除的工程管理区或工作区内的缓存目录。
// reserved reports whether path lies inside default-excluded workspace metadata or internal cache directories.
func reserved(a Action, path string) bool {
	for _, excluded := range excludedPaths(a) {
		if under(excluded, path) {
			return true
		}
	}
	return false
}

// excludedPaths 缓存本次动作的排除列表，
// 防止搜索工作区时把版本管理、临时构建和缓存文件当作输入。
// excludedPaths computes and caches default excluded paths so VCS, temp build state, and cache files are ignored during workspace walks.
func excludedPaths(a Action) []string {
	if a.inputState != nil && a.inputState.excluded != nil {
		return a.inputState.excluded
	}
	paths := []string{filepath.Join(a.Workspace, ".git"), filepath.Join(a.Workspace, ".kaede")}
	if a.CacheDir != "" && pathID(a.CacheDir) != pathID(a.Workspace) && under(a.Workspace, a.CacheDir) {
		paths = append(paths, a.CacheDir)
	}
	if a.inputState != nil {
		a.inputState.excluded = paths
	}
	return paths
}

// mutable 只接受处于可跟踪搜索根中的可变路径。保留区必须被明确列为搜索根，
// 单纯搜索外层工作区不能隐式纳入它。
// mutable accepts paths within tracked search roots; reserved areas are included only when explicitly listed as a search root.
func mutable(a Action, path string) bool {
	for _, root := range a.SearchRoots {
		if under(root, path) && (!reserved(a, path) || reserved(a, root)) {
			return true
		}
	}
	return false
}

// searchRoots 按原顺序去重搜索根，然后补入尚未覆盖的源文件目录。
// 带引号的包含指令可能先在源文件旁查找，即使该目录没有写进编译参数。
// searchRoots deduplicates SearchRoots in order and appends uncovered source directories because quoted #include searches beside the source first.
func searchRoots(a Action) []string {
	var roots []string
	seen := make(map[string]bool)
	for _, root := range a.SearchRoots {
		path := actionPath(a.Workspace, root)
		if !seen[pathID(path)] {
			roots = append(roots, path)
			seen[pathID(path)] = true
		}
	}
	for _, input := range a.Inputs {
		if input.Kind != "source" {
			continue
		}
		dir := filepath.Dir(input.Path)
		if !slices.ContainsFunc(roots, func(root string) bool {
			return under(root, dir) && (!reserved(a, dir) || reserved(a, root))
		}) {
			roots = append(roots, dir)
		}
	}
	return roots
}

// declaredBase 构造无需读文件即可确定的键字段。不可变目录使用已核验的树摘要，
// 输出只记录基本名，避免暂存位置影响动作身份。
// declaredBase populates key fields known without reading input files, using immutable tree digests and output basenames only.
func declaredBase(a Action) baseKey {
	base := baseKey{
		Workspace: a.logicalPath(a.Workspace), Directory: a.logicalPath(a.Directory), Kind: a.Kind, ToolID: a.ToolID,
		Args: a.keyArguments(), Environment: a.keyEnvironment(), Features: a.Features, Settings: a.Settings,
	}
	for _, root := range a.ImmutableRoots {
		base.ImmutableRoots = append(base.ImmutableRoots, rootInput{Path: a.logicalPath(root.Path), Digest: root.Digest})
	}
	for _, out := range a.cacheOutputs() {
		base.OutputNames = append(base.OutputNames, filepath.Base(out))
	}
	return base
}

// readBase 读取声明输入的实际摘要，核对调用方给出的预期值。
// 有扫描步骤时还记录搜索目录的名称快照，以识别新增头文件遮蔽旧结果的情况。
// readBase hashes declared inputs, validates ExpectedSHA256 bindings, and snapshots search roots when scanning is enabled.
func readBase(a Action, fresh bool) (baseKey, error) {
	// 阶段 1：逐个计算声明输入摘要并校验可选的 ExpectedSHA256 审计绑定。
	// Phase 1: Digest declared inputs and verify optional ExpectedSHA256 audit bindings.
	base := declaredBase(a)
	for _, input := range a.Inputs {
		if a.Scan != nil && input.Kind == "source" {
			if err := verifyDepfilePath(input.Path); err != nil {
				return base, err
			}
		}
		path := input.LogicalPath
		if path == "" {
			path = a.logicalPath(input.Path)
		} else if filepath.IsAbs(path) {
			path = a.logicalPath(path)
		}
		digest, err := a.inputDigest(input)
		if err != nil {
			return base, fmt.Errorf("hash %s input %s: %w", input.Kind, input.Path, err)
		}
		if input.ExpectedSHA256 != "" && digest != digestPrefix+input.ExpectedSHA256 {
			return base, fmt.Errorf("%w: audited input %s changed", errUntracked, input.Path)
		}
		if a.NormalizedSourceSHA256 != "" {
			// Keep the expected raw hash check above on every read, including
			// deferred verification, even when the token stream is unchanged.
			digest = digestPrefix + a.NormalizedSourceSHA256
		}
		base.Inputs = append(base.Inputs, fileInput{Path: path, Kind: input.Kind, Digest: digest})
	}
	// 阶段 2：启用扫描时核对路径可被 depfile 无歧义表示，并枚举所有搜索根的目录快照。
	// Phase 2: When scanning, verify depfile representability and snapshot every search root.
	if a.Scan != nil {
		if err := verifyDepfilePath(a.Directory); err != nil {
			return base, err
		}
		for _, root := range a.ImmutableRoots {
			if err := verifyDepfilePath(root.Path); err != nil {
				return base, err
			}
		}
		var names []rootInput
		for _, root := range a.SearchRoots {
			digest, management, err := rootDigest(a, root, fresh)
			if err != nil {
				return base, err
			}
			// 工程管理文件另存一组名称摘要，等预处理检查发现相关查找时再纳入依赖证据。
			// Keep metadata filenames in a separate digest, attached only when preprocessing actually probes them.
			if management != "" {
				names = append(names, rootInput{Path: a.logicalPath(root), Digest: management})
			}
			base.SearchRoots = append(base.SearchRoots, rootInput{Path: a.logicalPath(root), Digest: digest})
		}
		a.inputState.managementNames = fingerprint("workspace-metadata/v1", names)
	}
	return base, nil
}

// rootDigest 在相同工作区、缓存目录和不可变根配置下共享目录枚举结果，
// 每个动作仍需单独核对解析后的路径是否落在自己的跟踪范围内。
// rootDigest shares directory walks across actions with identical workspace/cache/immutable-root views,
// while validating resolved targets per action.
func rootDigest(a Action, root string, fresh bool) (string, string, error) {
	validate := func(state treeState) (string, string, error) {
		digest, err := validateTree(a, root, state)
		return digest, state.Management, err
	}
	if a.Snapshot == nil || immutable(a, root) {
		return validate(readTree(a, root))
	}
	key := fingerprint("directory-view/v1", struct {
		Workspace string
		CacheDir  string
		Root      string
		Immutable []ImmutableRoot
	}{a.Workspace, a.CacheDir, root, a.ImmutableRoots})
	state := a.Snapshot.read(key, fresh, func() treeState { return readTree(a, root) })
	return validate(state)
}

// read 普通查询可等待或复用最近一批。强制复核只加入尚未开始的批次，
// 避免在检查点之后仍然拿到检查点之前枚举的目录。
// read lets non-fresh callers wait on or reuse latest, whereas fresh callers join a pending batch that starts after they arrive.
func (s *SearchSnapshot) read(key string, fresh bool, inspect func() treeState) treeState {
	s.mu.Lock()
	if s.trees == nil {
		s.trees = make(map[string]*rootSnapshot)
	}
	root := s.trees[key]
	if root == nil {
		root = &rootSnapshot{}
		s.trees[key] = root
	}
	// 非强制查询直接复用或等待 latest 批次。
	// Non-fresh queries wait on or reuse the latest batch directly.
	if batch := root.latest; batch != nil && !fresh {
		s.mu.Unlock()
		<-batch.done
		return batch.state
	}
	// 强制复核或首次读取加入尚未启动的 pending 批次，确保枚举时刻不早于调用点。
	// Fresh queries (or initial reads) join an unstarted pending batch so inspection happens no earlier than this call.
	batch := root.pending
	if batch == nil {
		batch = &treeRead{done: make(chan struct{})}
		root.pending = batch
	}
	if root.latest == nil {
		root.latest = batch
	}
	if !root.reading {
		root.reading = true
		go s.readBatches(root, inspect)
	}
	s.mu.Unlock()
	<-batch.done
	return batch.state
}

// readBatches 对一个根逐批读取。锁内只切换请求批次和发布结果，耗时的目录遍历在锁外执行。
// readBatches drains pending batches sequentially for one root, holding mu only to swap batches and publish completion.
func (s *SearchSnapshot) readBatches(root *rootSnapshot, inspect func() treeState) {
	for {
		s.mu.Lock()
		batch := root.pending
		root.pending = nil
		if batch == nil {
			// 在持锁状态下清除 reading 标记，防止新请求与协程退出之间丢失唤醒。
			// Clear reading under lock so new arrivals cannot miss starting a worker.
			root.reading = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()

		// 遍历期间到达的复核请求可能晚于某个目录的枚举时刻，必须等下一批。
		// Fresh requests arriving during inspect() wait for the next batch because this walk may already have passed changed dirs.
		batch.state = inspect()
		s.mu.Lock()
		if batch.state.Err == nil {
			root.latest = batch
		} else if root.latest == batch {
			// 失败结果不能长期停留在 latest；若已有后续 pending 则顺延，否则置空等待重试。
			// Do not pin failed reads in latest; advance to pending or clear for the next attempt.
			root.latest = root.pending
		}
		close(batch.done)
		s.mu.Unlock()
	}
}

// validateTree 对搜索根和链接的真实位置补做边界检查，
// 任何跳出跟踪范围的目标都会使快照失效。
// validateTree enforces tracked-tree boundaries on the resolved search root and every recorded link target.
func validateTree(a Action, root string, state treeState) (string, error) {
	if state.Err != nil {
		return "", state.Err
	}
	if state.Resolved != "" && pathID(state.Resolved) != pathID(root) && !immutable(a, state.Resolved) && !mutable(a, state.Resolved) {
		return "", fmt.Errorf("%w: include root %s resolves outside tracked trees", errUntracked, root)
	}
	for _, link := range state.Links {
		if !immutable(a, link.Target) && !mutable(a, link.Target) {
			return "", fmt.Errorf("%w: include link %s points outside tracked trees", errUntracked, link.Path)
		}
	}
	return state.Digest, nil
}

// managementFile 识别通常与编译无关的工程管理文件。若宏、包含指令或存在性检查引用了它们，
// 即使文件不存在，也要跟踪这组名称的变化。
// managementFile identifies workspace metadata files normally irrelevant to compilation unless referenced by preprocessing or existence checks.
func managementFile(name string) bool {
	switch strings.ToLower(name) {
	case "kaede.lock", "kaede.toml", "kaede-toolchain.toml", ".gitignore", ".gitattributes", ".editorconfig", "readme.md", "changelog.md", "project_status.md", "design.md", "agents.md":
		return true
	}
	return false
}

// noteManagementLookup 标记动作是否依赖工程管理文件。Windows 短文件名可能隐藏实际名称，
// 遇到波浪号时保守处理。
// noteManagementLookup marks the action when a lookup touches metadata files, conservatively flagging '~' on Windows for 8.3 short names.
func (a Action) noteManagementLookup(name string) {
	if a.inputState != nil && !a.inputState.managementLookup &&
		(managementFile(filepath.Base(name)) || runtime.GOOS == "windows" && strings.Contains(name, "~")) {
		a.inputState.managementLookup = true
	}
}

// readTree 枚举会改变头文件选择的目录项。缺失目录与空目录分别表示，
// 不可变根已有整体摘要，普通文件只记名称和类型，链接另记原目标及解析结果。
// readTree enumerates directory entries affecting header lookup, distinguishing missing vs empty roots,
// skipping immutable roots, and recording both raw and resolved link targets.
func readTree(a Action, root string) treeState {
	var entries []treeEntry
	var management []string
	if err := verifyDepfilePath(root); err != nil {
		return treeState{Err: err}
	}
	if immutable(a, root) {
		return treeState{Digest: "immutable"}
	}
	// 用独立哨兵区分"搜索根不存在"和"搜索根存在但为空目录"。
	// Distinguish a missing search root from an existing empty directory with distinct sentinels.
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return treeState{Digest: "missing"}
	} else if err != nil {
		return treeState{Err: fmt.Errorf("inspect include root %s: %w", root, err)}
	}
	// WalkDir 不会沿搜索根的链接遍历。解析后的目标必须另有搜索根覆盖，或属于不可变树。
	// WalkDir does not traverse symlinked roots; the resolved target must be covered by another tracked root.
	resolved, err := resolvePath(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return treeState{Err: fmt.Errorf("resolve include root %s: %w", root, err)}
	}
	state := treeState{Resolved: resolved}
	err = filepath.WalkDir(root, func(path string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != root && (immutable(a, path) || (reserved(a, path) && !reserved(a, root))) {
			if item.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := verifyDepfilePath(item.Name()); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := treeEntry{Name: filepath.ToSlash(rel)}
		switch {
		case item.IsDir():
			entry.Type = "directory"
		case item.Type().IsRegular():
			// 工作区顶层的工程管理文件单独摘要，避免改动 README 或配置使无关编译动作全部失效。
			// Digest top-level metadata files separately so editing README/config does not invalidate unrelated compilations.
			if managementFile(item.Name()) && pathID(filepath.Dir(path)) == pathID(a.Workspace) {
				management = append(management, entry.Name)
				return nil
			}
			entry.Type = "file"
		case item.Type()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && item.Type()&os.ModeIrregular != 0):
			// Windows 上目录联接等重解析点在 DirEntry.Type 中可能表现为 ModeIrregular。
			// Windows junctions and reparse points may report ModeIrregular via DirEntry.Type.
			entry.Type = "link"
			entry.Link, err = os.Readlink(path)
			if err != nil {
				if errors.Is(err, os.ErrPermission) {
					return err
				}
				return fmt.Errorf("%w: cannot resolve include link %s (%v)", errUntracked, path, err)
			}
			target := actionPath(filepath.Dir(path), entry.Link)
			// 同时登记链接直接指向的位置和最终解析位置，防止多级跳转绕过搜索范围检查。
			// Record both direct and final targets so chained links cannot escape tracked trees.
			state.Links = append(state.Links, treeLink{Path: path, Target: target})
			if filepath.IsAbs(entry.Link) && cleanArgumentPath(entry.Link) {
				entry.Link = a.logicalPath(entry.Link)
			}
			resolvedTarget, err := resolvePath(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: cannot verify include link %s (%v)", errUntracked, path, err)
			}
			if resolvedTarget != "" {
				state.Links = append(state.Links, treeLink{Path: path, Target: resolvedTarget})
				entry.Resolved = a.logicalPath(resolvedTarget)
			}
		default:
			return fmt.Errorf("%w: special file %s in include tree", errUntracked, path)
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return treeState{Err: fmt.Errorf("enumerate include root %s: %w", root, err)}
	}
	logicalResolved := ""
	if state.Resolved != "" {
		logicalResolved = a.logicalPath(state.Resolved)
	}
	if len(management) != 0 {
		state.Management = fingerprint("management-entries/v1", management)
	}
	state.Digest = fingerprint("directory-entries/v3", struct {
		Resolved string
		Entries  []treeEntry
	}{logicalResolved, entries})
	return state
}

// errDepfile 表示工具未给出可解释的单目标依赖文件，不能把缺失的依赖证据当作空列表。
// errDepfile reports a missing or unsupported depfile so absent dependency evidence is never treated as empty.
var errDepfile = errors.New("dependency file is unavailable or unsupported")

// readDependencies 读取扫描或真实编译生成的依赖文件，
// 验证路径往返映射、源码覆盖和预处理查找范围。
// 结果中的文件顺序用于比较扫描与编译是否观察到同一组输入。
// readDependencies parses a scan or compile depfile, verifies round-trip path mapping, source coverage, and spelling proofs,
// and preserves read order for cross-checking.
func readDependencies(a Action, depfile string) ([]fileInput, error) {
	// 阶段 1：读取并解析 depfile，同时登记动作已声明的模块 BMI 集合。
	// Phase 1: Read and parse the depfile while collecting declared module-bmi inputs.
	data, err := os.ReadFile(depfile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", errUntracked, errDepfile)
		}
		return nil, err
	}
	paths, err := parseDepfile(string(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUntracked, err)
	}
	seen := make(map[string]bool)
	declaredModules := make(map[string]bool)
	for _, input := range a.Inputs {
		if input.Kind == "module-bmi" {
			declaredModules[pathID(input.Path)] = true
		}
	}
	// 阶段 2：逐条归一化、验证逻辑↔物理往返映射，并在同一个打开句柄上读取和校验依赖。
	// Phase 2: Normalize each entry, verify logical/physical round-tripping, and read/check via a single open handle.
	var files []fileInput
	var reads []dependencyRead
	allowMissing := a.MissingDepfileTarget != "" && strings.HasPrefix(string(data), a.MissingDepfileTarget+":")
	for _, path := range paths {
		if allowMissing && !filepath.IsAbs(path) {
			if !filepath.IsLocal(path) || filepath.Clean(path) == "." {
				return nil, fmt.Errorf("%w: unsupported missing dependency %q", errUntracked, path)
			}
			// 只有约定的 -MG 探测使用相对名称表示未找到的头文件。
			// 不存在的事实由搜索目录快照证明，不能尝试把它当作实际文件打开。
			// Only designated -MG probes emit relative names for missing headers; directory snapshots prove absence.
			a.noteManagementLookup(path)
			continue
		}
		path = actionPath(a.Directory, path)
		if seen[pathID(path)] {
			continue
		}
		seen[pathID(path)] = true
		// 部分 Clang 版本会把已导入的模块文件也写入依赖表。显式模块输入已经计入键，无需重复跟踪。
		// Some Clang versions emit imported module BMIs into depfiles; skip them because declared module inputs are already keyed.
		if declaredModules[pathID(path)] {
			continue
		}
		logical := a.logicalPath(path)
		rebound, ok := a.physicalPath(logical)
		if !ok || pathID(rebound) != pathID(path) {
			return nil, fmt.Errorf("%w: depfile path %s cannot be rebound to its original root", errUntracked, path)
		}
		binding := bindDependency(a, path, logical)
		state, data, err := dependency(a, binding)
		if err != nil {
			return nil, err
		}
		files = append(files, state)
		reads = append(reads, dependencyRead{path: binding, data: data})
	}
	// 阶段 3：核对源文件覆盖与预处理间接拼写；若涉及工程管理文件则追加合成 lookup 条目。
	// 依赖表若漏掉声明的源文件，即使其他条目都可读，也不能据此证明本次扫描完整。
	// Phase 3: Require declared source coverage, verify indirect spellings, and append synthetic lookup entry if metadata was probed.
	for _, input := range a.Inputs {
		if input.Kind == "source" && !seen[pathID(input.Path)] {
			return nil, fmt.Errorf("%w: depfile omitted source %s", errUntracked, input.Path)
		}
	}
	if err := verifyDependencySpellings(a, files, reads); err != nil {
		return nil, err
	}
	if a.inputState != nil && a.inputState.managementLookup {
		files = append(files, fileInput{Path: "@workspace-metadata", Kind: "lookup", Digest: a.inputState.managementNames})
	}
	return files, nil
}

// bindDependency 缓存已还原的路径。不可变输入以树摘要和相对路径区分，
// 同一份工具链搬迁后仍可共享词法结果。
// bindDependency caches resolved path bindings; immutable inputs are keyed by tree digest and relative path for relocation-safe lexical reuse.
func bindDependency(a Action, path, logical string) dependencyPath {
	binding := dependencyPath{physical: path, logical: logical}
	for _, root := range a.ImmutableRoots {
		if under(root.Path, path) {
			relative, _ := filepath.Rel(root.Path, path)
			binding.immutableKey = root.Digest + "\x00" + pathID(relative)
			break
		}
	}
	if a.inputState != nil {
		if a.inputState.bound == nil {
			a.inputState.bound = make(map[string]dependencyPath)
		}
		a.inputState.bound[logical] = binding
	}
	return binding
}

// dependency 不可变输入由整棵树的已验证身份覆盖。可变输入则需检查文件类型、解析后的位置，
// 并从同一个已打开的文件中取得字节与摘要。
// dependency returns the verified sentinel for immutable inputs, or opens mutable inputs once to check type, canonical path, bytes, and digest.
func dependency(a Action, binding dependencyPath) (fileInput, []byte, error) {
	// 阶段 1：不可变输入直接由已验证树摘要覆盖；可变输入须确认落在受跟踪搜索根内并按非阻塞方式打开。
	// Phase 1: Trust immutable tree digests directly; verify mutable paths are tracked and open them non-blocking.
	path := binding.physical
	a.noteManagementLookup(path)
	result := fileInput{Path: binding.logical, Kind: "header"}
	if binding.immutableKey != "" {
		result.Kind, result.Digest = "immutable", "verified-tree"
		return result, nil, nil
	}
	if !mutable(a, path) {
		return result, nil, fmt.Errorf("%w: depfile path %s lies outside tracked trees", errUntracked, path)
	}
	file, err := openDependency(path)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	if !stat.Mode().IsRegular() {
		return result, nil, fmt.Errorf("%w: dependency %s is not a regular file", errUntracked, path)
	}
	// 阶段 2：从同一打开句柄解析最终物理路径，防止符号链接跳出受跟踪范围，再读取字节并复核未被替换。
	// Phase 2: Resolve canonical path from the open handle, check bounds, read bytes, and verify the path was not replaced.
	resolved, err := resolveOpenPath(file, stat)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	if path != resolved && !mutable(a, resolved) && !immutable(a, resolved) {
		return result, nil, fmt.Errorf("%w: depfile path %s lies outside tracked trees", errUntracked, path)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return result, nil, dependencyError(path, err)
	}
	// 读取期间路径可能已被替换。句柄内的字节可读，不代表原文件名仍指向这个文件。
	// Confirm the directory entry still refers to the same inode/file after reading all bytes.
	if err := verifyDependencyPath(file, stat); err != nil {
		return result, nil, dependencyError(path, err)
	}
	result.Digest = bytesDigest(data)
	return result, data, nil
}

// verifyDependencyPath 比较打开时的文件身份和当前路径所指的对象，
// 发现替换时通知调用方重新扫描。
// verifyDependencyPath compares the opened FileInfo against the current path target and returns errChanged on replacement.
func verifyDependencyPath(file *os.File, opened os.FileInfo) error {
	current, err := os.Stat(file.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(opened, current) {
		return fmt.Errorf("%w: dependency path %s was replaced", errChanged, file.Name())
	}
	return nil
}

// dependencyError 文件消失可能由并发编辑造成，按输入变化重试。权限等其他错误保留原始原因。
// dependencyError converts disappearance errors into errChanged for retry while preserving permission and other errors.
func dependencyError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: dependency path %s disappeared (%v)", errChanged, path, err)
	}
	return err
}

// verifyDepfilePath 检查依赖文件能否无歧义地表示给定路径，无法往返还原的名称不得参与缓存。
// verifyDepfilePath ensures path can be represented unambiguously in compiler depfiles without round-trip loss.
func verifyDepfilePath(path string) error {
	// POSIX 文件名可以包含反斜杠，Clang 写入依赖文件时可能将它解释成目录分隔符，
	// 指向另一个文件。
	// POSIX filenames may contain backslashes, which Clang depfiles can misinterpret as directory separators.
	if runtime.GOOS != "windows" && strings.ContainsRune(path, '\\') {
		return fmt.Errorf("%w: compiler dependency paths cannot represent a literal backslash in %q", errUntracked, path)
	}
	return nil
}

// filesMatch 重新绑定并读取已有依赖，分别验证文件摘要和可选的工程管理文件查找记录。
// 即使复用当前动作的预处理证明，仍须逐个检查实际文件。
// filesMatch re-binds and re-reads prior dependencies to verify digests and optional metadata lookups.
// Every actual file is still checked even when reusing this action's preprocessor proof.
func filesMatch(a Action, prior []fileInput) bool {
	if len(prior) == 0 {
		return true
	}
	// 末尾若附带 "@workspace-metadata" 条目，先校验工程管理文件集合摘要再从普通文件列表剥离。
	// Validate and strip a trailing synthetic "@workspace-metadata" lookup entry before checking real files.
	trackedNames := prior[len(prior)-1].Kind == "lookup"
	if trackedNames {
		last := prior[len(prior)-1]
		if last.Path != "@workspace-metadata" || a.inputState == nil || last.Digest != a.inputState.managementNames || len(prior) == 1 {
			return false
		}
		prior = prior[:len(prior)-1]
	}
	// 若 prior 与本动作已证明的依赖列表完全一致，则无需保留文件内容字节用于重做词法检查。
	// Skip buffering file bytes when prior matches the list already proven by this action.
	var reads []dependencyRead
	reuseProof := a.inputState != nil && slices.Equal(a.inputState.proven, prior)
	if !reuseProof {
		reads = make([]dependencyRead, 0, len(prior))
	}
	for _, file := range prior {
		var binding dependencyPath
		if a.inputState != nil {
			binding = a.inputState.bound[file.Path]
		}
		if binding.physical == "" {
			path, ok := a.physicalPath(file.Path)
			if !ok {
				return false
			}
			binding = bindDependency(a, path, file.Path)
		}
		current, data, err := dependency(a, binding)
		if err != nil || current != file {
			return false
		}
		if !reuseProof {
			reads = append(reads, dependencyRead{path: binding, data: data})
		}
	}
	return verifyDependencySpellings(a, prior, reads) == nil &&
		(a.inputState == nil || !a.inputState.managementLookup || trackedNames)
}

// parseDepfile 按 GCC 和 Clang 的单目标 Make 依赖语法解析路径。先合并续行，
// 再区分目标分隔符、转义冒号和 Windows 盘符，遇到额外规则时拒绝猜测。
// parseDepfile parses GCC/Clang single-target Make depfiles by folding continuations, distinguishing drive letters from target colons, and rejecting extra rules.
func parseDepfile(data string) ([]string, error) {
	// 阶段 1：将 Make 续行符折成空格，再定位目标与依赖列表间的首个未转义冒号。
	// Phase 1: Fold Make line continuations and locate the first unescaped target separator colon.
	data = strings.NewReplacer("\\\r\n", " ", "\\\n", " ").Replace(data)
	start := -1
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\\':
			if i+1 < len(data) && (data[i+1] == ':' || data[i+1] == '\\') {
				i++
			}
		case ':':
			// 紧跟反斜杠或斜杠的冒号视为 Windows 盘符（如 C:\），继续向后寻找目标分隔符。
			// Treat colons followed by '/' or '\' as Windows drive letters (e.g. C:\) and keep scanning.
			if i+1 < len(data) && (data[i+1] == '\\' || data[i+1] == '/') {
				continue
			}
			start = i + 1
		}
		if start >= 0 {
			break
		}
	}
	if start < 0 {
		return nil, errDepfile
	}
	// 阶段 2：逐字节切分依赖路径，处理 Make 转义规则并拒绝多规则、注释或 NUL 字节。
	// Phase 2: Tokenize dependency paths with Make unescaping, rejecting extra rules, comments, and NUL bytes.
	var paths []string
	var word strings.Builder
	flush := func() {
		if word.Len() != 0 {
			paths = append(paths, word.String())
			word.Reset()
		}
	}
	for i := start; i < len(data); i++ {
		ch := data[i]
		switch ch {
		case ' ', '\t':
			flush()
		case '\r', '\n':
			flush()
			// 首条规则换行后若仍有非空白内容，视作不受支持的多规则依赖文件。
			// Non-whitespace content after the first rule's newline indicates an unsupported multi-rule depfile.
			if strings.TrimSpace(data[i:]) != "" {
				return nil, errDepfile
			}
			i = len(data)
		case '\\':
			if i+1 < len(data) && strings.ContainsRune(" \t#:\\", rune(data[i+1])) {
				// UNC 路径开头的双反斜杠属于路径本身，不能像普通转义那样合并成一个。
				// Preserve leading double backslashes for UNC paths instead of collapsing them as an escape.
				if word.Len() == 0 && data[i+1] == '\\' {
					word.WriteByte(ch)
				}
				i++
				ch = data[i]
			}
			word.WriteByte(ch)
		case '$':
			// Make 规则中的 "$$" 表示单个字面 '$'。
			// "$$" encodes a single literal '$' in Make syntax.
			if i+1 < len(data) && data[i+1] == '$' {
				i++
			}
			word.WriteByte(ch)
		case '#', 0:
			return nil, errDepfile
		default:
			word.WriteByte(ch)
		}
	}
	flush()
	if len(paths) == 0 {
		return nil, errDepfile
	}
	return paths, nil
}

// RebaseDepfile 将工具看到的路径逐项还原为动作缓存使用的拼写，
// 然后按 Make 语法重新转义特殊字符并写成一条目标规则。
// RebaseDepfile maps tool-observed depfile paths via restore, re-escapes Make special characters, and emits a single target rule.
func RebaseDepfile(data, target string, restore func(string) (string, error)) (string, error) {
	paths, err := parseDepfile(data)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(target)
	out.WriteByte(':')
	escape := strings.NewReplacer("$", "$$", " ", "\\ ", "\t", "\\\t", "#", "\\#")
	for _, path := range paths {
		path, err = restore(path)
		if err != nil {
			return "", err
		}
		out.WriteByte(' ')
		out.WriteString(escape.Replace(filepath.ToSlash(path)))
	}
	out.WriteByte('\n')
	return out.String(), nil
}
