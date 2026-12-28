// Package actioncache 按构建动作的声明输入和实际读取内容复用输出。
// 声明键定位依赖发现记录，完整动作键定位输出清单，文件内容再按各自的摘要存放。
// Package actioncache reuses build outputs based on declared inputs and actually read dependencies.
// A declared key locates dependency discovery records, the full action key locates output manifests, and file contents are stored by digest.
package actioncache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/platform"
	"kaede/internal/timings"
)

// Input 表示原生命令的一个输入。LogicalPath 让临时文件能以稳定名称参与计算，
// 同一会话中的 Artifact 还可推迟到工具实际需要时才写入 Path。
// Input describes one input to a native command. LogicalPath lets temporary files participate under a stable name,
// and an Artifact in the same session may defer materialization into Path until the tool actually needs it.
type Input struct {
	Path        string    // 本机输入路径；调用 prepare 后会转为绝对清理路径。/ Native input path; normalized to a clean absolute path by prepare.
	Kind        string    // 输入角色（如 "source"、"module-bmi" 等），参与键计算和依赖核对。/ Input role (e.g. "source", "module-bmi") used in keying and dependency checks.
	LogicalPath string    // 可选的稳定逻辑路径；为空时由 Path 按根目录映射规则推导。/ Optional stable logical path; derived from Path via root mappings when empty.
	Artifact    *Artifact // 可选的同一会话上游产物；非空时须同时提供 Path，且必须在活动会话内使用。/ Optional upstream artifact from the active session; requires Path when non-nil.
	// 将调用方检查过的内容与本次计算键使用的字节绑定。这里使用不带算法前缀的小写十六进制。
	// Binds bytes inspected by the caller to the bytes hashed for this action key, as lowercase hex without algorithm prefix.
	ExpectedSHA256 string
}

// ImmutableRoot 指向已由调用方验证过内容和内部链接目标的只读目录，例如工具链或源码存储。
// 缓存可使用整个目录的摘要，前提是使用期间目录保持不变。
// ImmutableRoot references a read-only directory (such as a toolchain or source store) whose contents and internal link targets were verified by the caller.
// The cache may rely on the whole-tree digest provided the tree remains unchanged during use.
type ImmutableRoot struct {
	Path, Digest string // Path 为只读根目录；Digest 为空时动作会被降级为不可缓存。/ Path is the read-only root; an empty Digest forces uncached execution.
	LogicalPath  string // 该根目录在逻辑路径空间中的前缀；为空时仅标记树摘要，不参与路径映射。/ Logical prefix for this root; when empty it contributes only its tree digest.
}

// Setting 记录影响动作结果但没有直接出现在参数中的设置，
// 例如生成头的可见性和探测结果的写法。
// Setting records an implicit setting that affects action results without appearing directly in Args,
// such as generated-header visibility or probe result formatting.
type Setting struct {
	Name, Value string // 设置名与值；同名允许多条，prepare 中会按 (Name, Value) 稳定排序。/ Setting name and value; duplicates are allowed and sorted by (Name, Value) in prepare.
}

// PrebuiltDependencySetting 是消费方动作中记录 SDK 身份的设置名前缀。
// PrebuiltDependencySetting is the setting-name prefix recording prebuilt SDK identity in consumer actions.
const PrebuiltDependencySetting = "dependencies.prebuilt."

// OutputTransform finalizes a single output after the tool succeeds. ID
// identifies the transformation in the cache key. A non-nil result transfers
// ownership of the final bytes to this attempt. Nil keeps the staged file.
type OutputTransform struct {
	ID    string
	Apply func(context.Context, string) ([]byte, error)
}

// Action 描述一次实际构建动作。Args 用稳定的逻辑路径描述暂存输入输出，
// Execute 必须写入调用方给出的路径。带扫描步骤的编译还要用 -MD 记录完整依赖，
// 供执行后与扫描结果交叉核对。
//
// Inputs 按文件内容计算摘要。启用扫描时还要检查 SearchRoots 中的名称变化，
// 因为新增的同名头文件可能遮蔽先前的选择。ImmutableRoots 由调用方保证不变，
// 可直接沿用已经校验的树摘要。
//
// Action describes one concrete build action. Args describes staged inputs/outputs using stable paths,
// and Execute must write to the paths supplied by the cache. Scanned compilations must also emit full dependencies via -MD
// for post-execution cross-checking against the scan result.
// Inputs are digested by file content; when Scan is enabled, SearchRoots entries are also snapshotted to catch shadowing headers.
// ImmutableRoots are guaranteed unchanged by the caller, allowing direct reuse of verified tree digests.
type Action struct {
	CacheDir       string          // 动作缓存根目录；为空时跳过缓存并直接执行。/ Action cache root directory; empty executes directly without caching.
	Workspace      string          // 工作区根目录，相对路径均以此为基准解析。/ Workspace root used to resolve relative paths.
	Directory      string          // 动作执行时的逻辑工作目录（同时用于解释 depfile 中的相对路径）。/ Logical working directory for execution and relative depfile entries.
	Package        string          // 诊断记录归属的包名。/ Package name owning diagnostic records.
	Name           string          // 诊断与错误信息中使用的动作名称。/ Action name used in diagnostics and error messages.
	Kind           string          // 动作类别（如编译、"link"、"archive"、"configure-*"），影响计时分类和诊断归并。/ Action kind affecting timing phase and diagnostic grouping.
	Target         string          // 按目标三元组区分诊断历史。/ Target triple separating diagnostic histories.
	Profile        string          // 按构建配置区分诊断历史。/ Build profile separating diagnostic histories.
	TargetName     string          // 标识包内的具体构建目标。/ Concrete build target name within the package.
	ToolID         string          // 已验证的工具链身份摘要；为空时不能构造可靠的动作键。/ Verified toolchain identity digest; empty prevents reliable keying.
	Features       []string        // 启用的构建特性集合；prepare 中会排序去重。/ Enabled build features; sorted and deduplicated by prepare.
	Settings       []Setting       // 未直接体现在命令行参数中的隐式设置。/ Implicit settings not represented directly in Args.
	Args           []string        // 保留顺序的命令参数，路径规范化后参与键计算。/ Order-preserving command arguments canonicalized for keying.
	Environment    []string        // 影响执行的环境变量；prepare 中按变量名保留最后一次赋值并排序。/ Relevant environment variables; last assignment per name kept and sorted in prepare.
	Inputs         []Input         // 显式声明的输入文件，按顺序参与键计算。/ Explicitly declared input files included in order.
	SearchRoots    []string        // 头文件搜索根目录；启用扫描时 prepare 会去重并补入源文件所在目录。/ Header search roots; deduplicated and augmented with source dirs by prepare.
	ImmutableRoots []ImmutableRoot // 调用方保证内容不变的只读根目录（工具链、sysroot 等）。/ Caller-guaranteed read-only roots (toolchains, sysroots, etc.).
	Outputs        []string        // 声明的输出文件路径列表，至少一项且不允许规范化后重复。/ Declared output paths; non-empty with no duplicates after normalization.
	Snapshot       *SearchSnapshot // 可选的构建级目录快照，用于在多个并发动作间合并目录枚举和词法扫描。/ Optional build-scoped snapshot coalescing directory walks and lexical scans.
	UncachedReason string          // 非空时强制走无缓存执行并以此作为诊断原因。/ When non-empty, forces uncached execution with this diagnostic reason.
	// 为不同原生构建暂存区中的生成输入提供稳定的相对位置。
	// Provides a stable relative location for generated inputs staged across distinct native directories.
	StagingRoot string
	// 要求所有输入都能核验。无法完整跟踪时必须报错，不允许转为无缓存执行。
	// Requires every input to be certified; untracked inputs fail with an error instead of falling back to uncached execution.
	RequireTracked bool
	// 仅用于输出与文件名无关的单源码编译。实际输入仍须与 ExpectedSHA256 一致。
	// Normalized content identifies the object only after raw snapshot verification.
	NormalizedSourceSHA256 string
	// 标记 Clang 的 -M -MG 探测。其相对条目可能对应查找失败，
	// 这类结果依赖搜索目录的快照。
	// Marks a Clang -M -MG probe whose relative depfile entries may represent missing headers covered by search-root snapshots.
	MissingDepfileTarget string
	// 无法证明依赖集合完整时，保留工具原有调用形式，不再额外请求依赖文件。
	// When dependencies cannot be certified complete, preserves the original tool invocation without requesting a depfile.
	OmitUncachedDepfile bool
	// 延迟把已缓存的输出复制到工程目录，改由当前会话返回 Artifact。
	// 仅 Session.Run 可使用此选项，无缓存执行仍须立即安装输出。
	// Defers copying cached outputs to project paths, returning Artifacts via the active session instead.
	// Supported only by Session.Run; uncached execution still installs outputs immediately.
	DeferOutputs bool
	Transform    *OutputTransform
	// 在首次需要真实输入或输出之前初始化调用方持有的暂存目录，完整命中时可能无需调用。
	// Initializes caller-owned staging directories before real inputs/outputs are first needed; skipped on full cache hits.
	PrepareStage func() error
	// 确认在本次语言、平台和配置下，编译器内置及命令行均未定义某个宏。
	// 没有回调或结论不明确时，不得据此跳过头文件验证。
	// Reports whether a macro is definitely undefined by both compiler builtins and command-line flags;
	// nil or uncertain results must never skip header verification.
	UndefinedByDriver func(string) bool
	// Scan 在给出 depfile 路径时执行依赖扫描；为空时仅依赖声明输入，不进行头文件快照和交叉核对。
	// Scan performs dependency scanning into the given depfile; when nil, only declared inputs are hashed without snapshots or cross-checks.
	Scan func(context.Context, string) error
	// Execute 执行实际构建命令，必须将产物写入传入的暂存输出路径，并在 depfile 非空时生成依赖文件。
	// Execute runs the real build command, writing outputs to the supplied staged paths and generating depfile when non-empty.
	Execute      func(context.Context, []string, string) error
	paths        []pathMapping    // 由 prepare 构建的物理根→逻辑根映射表（按路径长度降序）。/ Physical-to-logical root mappings built by prepare (descending length).
	inputState   *inputValidation // 动作及其重试共享的输入验证状态，避免重复词法证明。/ Shared input validation state across retries to avoid repeating lexical proofs.
	session      *Session         // 通过 Session.Run 传入的活动会话；独立 Run 时为 nil。/ Active session from Session.Run; nil for standalone Run calls.
	materialized bool             // 标记延迟 Artifact 输入是否已落盘到 Input.Path。/ Tracks whether deferred Artifact inputs have been materialized into Input.Path.
}

// Result 区分是否复用产物和是否执行过依赖扫描。扫描之后仍可能命中缓存，
// Reason 用于解释未命中或无法缓存的具体原因。
// Result distinguishes output reuse from dependency scanning: a cache hit may still occur after scanning.
// Reason explains why the action hit, missed, or ran uncached.
type Result struct {
	Key     string // 完整动作键（带 sha256: 前缀）；无缓存执行时为空。/ Full action key (sha256:-prefixed); empty for uncached execution.
	Hit     bool   // 是否从缓存成功恢复/验证输出而跳过了 Execute。/ True when cached outputs were restored/verified and Execute was skipped.
	Scanned bool   // 本次调用（含重试）中是否至少执行过一次依赖扫描。/ True if dependency scanning ran at least once across attempts.
	Reason  string // 命中、未命中或无法缓存的原因说明。/ Human-readable reason for hit, miss, or uncached fallback.
	// 会话中的已验证产物与 Action.Outputs 按下标一一对应。
	// Verified session artifacts aligned index-for-index with Action.Outputs.
	Artifacts []*Artifact
	// 仅会话中成功跟踪的动作提供此回调，供下游动作完成后再次核验上游输入。
	// Provided only for certified session actions so downstream consumers can re-verify upstream inputs.
	Verify      func() error
	declaredKey string // 扫描前由声明输入与搜索根快照计算的声明键，用于关联 discovery 记录。/ Pre-scan declared key linking discovery records.
}

// fileInput 以逻辑路径、输入角色和内容摘要描述单个文件，避免仅凭文件名或修改时间复用结果。
// fileInput identifies a single file by logical path, role, and content digest so reuse never relies on names or timestamps alone.
type fileInput struct {
	Path   string // 逻辑路径；管理文件查找哨兵固定为 "@workspace-metadata"。/ Logical path; sentinel "@workspace-metadata" for metadata lookups.
	Kind   string // 输入角色（如 "source"、"header"、"immutable"、"lookup"）。/ Input role (e.g. "source", "header", "immutable", "lookup").
	Digest string // 带 sha256: 前缀的内容摘要，或不可变树的 "verified-tree" 哨兵。/ sha256:-prefixed content digest or "verified-tree" sentinel.
}

// rootInput 关联一个搜索目录或不可变输入根及其摘要，不同目录的同名文件仍能区分。
// rootInput pairs a search or immutable root path with its digest so identically named files in distinct roots remain distinguishable.
type rootInput struct {
	Path   string // 根目录的逻辑路径。/ Logical path of the root directory.
	Digest string // 目录结构摘要或不可变树摘要；无缓存诊断中的搜索根允许为空。/ Directory-structure or immutable-tree digest; may be empty in uncached diagnostics.
}

// baseKey 汇总扫描前已经知道的输入。参数和输出名保留顺序，特性与设置按确定顺序记录，
// 供依赖发现阶段定位可复核的先前读取列表。
// baseKey summarizes pre-scan declared inputs. Args and OutputNames keep order, while Features and Settings are canonically sorted
// so discovery can locate prior read lists to re-verify.
type baseKey struct {
	Workspace      string      // 工作区逻辑路径。/ Logical workspace path.
	Directory      string      // 动作工作目录逻辑路径。/ Logical working directory path.
	Kind           string      // 动作类别。/ Action kind.
	ToolID         string      // 工具链身份摘要。/ Toolchain identity digest.
	Args           []string    // 逻辑化后的命令行参数（保留顺序）。/ Canonical logical arguments in order.
	Environment    []string    // 逻辑化并排序后的有效环境变量。/ Canonical logical environment variables, sorted.
	Inputs         []fileInput // 声明输入文件摘要（保留顺序）。/ Declared input digests in order.
	SearchRoots    []rootInput // 有序头文件搜索根目录及其目录项快照摘要。/ Ordered header search roots and their entry snapshot digests.
	ImmutableRoots []rootInput // 只读输入根目录及其已验证树摘要。/ Read-only roots and their verified tree digests.
	OutputNames    []string    // 仅记录输出基本名（保留顺序），屏蔽暂存目录差异。/ Output basenames only (in order), hiding staging-path differences.
	Features       []string    `json:",omitempty"` // 排序去重后的构建特性。/ Sorted, deduplicated build features.
	Settings       []Setting   `json:",omitempty"` // 排序后的隐式设置。/ Sorted implicit settings.
}

// evidence 在声明输入上补充编译器实际读取的文件，二者共同决定最终动作键。
// evidence combines declared inputs with the actual files read by the compiler to form the final action key.
type evidence struct {
	Base  baseKey     // 扫描前声明的输入与配置快照。/ Pre-scan declared inputs and configuration snapshot.
	Reads []fileInput // 依赖文件解析出的实际读取集合（按观察顺序保存，供与编译结果逐项比对）。/ Observed dependency reads in order for exact cross-checking.
}

// errChanged 标记扫描、执行或恢复期间发生的输入变化，外层据此丢弃暂存结果并重试。
// errChanged signals that inputs changed during scanning, execution, or restoration, prompting a discard and retry.
var errChanged = errors.New("action inputs changed during execution")

// ErrTimeMacro 表示扫描无法证明日期或时间宏的展开可复现，此时不能发布可复用的动作记录。
// ErrTimeMacro indicates scanning could not prove date/time macro expansion is reproducible, forbidding cache publication.
var ErrTimeMacro = errors.New("time-dependent preprocessor macro")

// UnverifiedInput 让扫描器保留无法验证的原因，调用方再按跟踪策略选择报错或跳过缓存。
// UnverifiedInput lets scanners report why inputs cannot be certified so callers can either fail or fall back uncached.
func UnverifiedInput(reason string) error { return fmt.Errorf("%w: %s", errUntracked, reason) }

// Run 在独立调用中查找或执行动作并安装独立的输出副本。
// 延迟写出依赖会话持有的缓存保护，不能由此入口返回。
// Run looks up or executes an action in a standalone call and installs independent output copies.
// Deferred outputs require session-held cache protection and are disallowed through this entry point.
func Run(ctx context.Context, a Action) (Result, error) {
	if a.DeferOutputs {
		return Result{}, errors.New("deferred action outputs require an action cache session")
	}
	return runAction(ctx, a)
}

// runAction 规范化输入后为单次调用或已有会话安排缓存访问。
// 未提供工具身份时不能构造可靠的动作键，输入发生变化时则用新快照有限重试。
// runAction normalizes inputs and coordinates cache access for a standalone call or active session.
// Missing toolchain identity forces uncached execution, and concurrent input changes trigger bounded retries with fresh snapshots.
func runAction(ctx context.Context, a Action) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := prepare(&a); err != nil {
		return Result{}, err
	}
	// 独立调用需自行获取缓存共享锁；通过 Session.Run 进入时由会话统一持有，避免重复加锁。
	// Standalone calls acquire a shared cache lease; Session.Run holds one for the whole session to avoid relocking.
	if a.CacheDir != "" && a.session == nil {
		release, err := (store{a.CacheDir}).lease(ctx, platform.SharedLease)
		if err != nil {
			return Result{}, err
		}
		defer release()
	}
	staged := actionStage{destinations: a.cacheOutputs(), prepare: a.PrepareStage}
	defer staged.cleanup()
	// 显式禁止缓存或缺少缓存目录/工具链身份时直接走暂存执行，不构造动作键。
	// Skip keying and run via staging when caching is explicitly disabled or lacks CacheDir/ToolID.
	if a.UncachedReason != "" {
		return executeUncached(ctx, a, &staged, false, a.UncachedReason)
	}
	if a.CacheDir == "" || a.ToolID == "" {
		return executeUncached(ctx, a, &staged, false, "no verified cache directory or toolchain identity")
	}
	var scanned bool
	var changed error
	fresh := false
	// 输入在扫描/恢复/编译期间发生变化时最多重试 3 次；累计 scanned 以保留先前轮次的扫描事实。
	// Retry up to 3 times if inputs change mid-flight; accumulate scanned to preserve whether any attempt scanned.
	for range 3 {
		result, err := run(ctx, a, &staged, fresh)
		scanned = scanned || result.Scanned
		if !errors.Is(err, errChanged) {
			result.Scanned = scanned
			return result, err
		}
		// 本轮暂存文件与已失效的输入对应。下一次必须重新检查目录，并清除旧扫描和编译输出。
		// Staged files belong to invalidated inputs; force a fresh directory read and clear prior staged outputs.
		changed = err
		fresh = true
		if err := staged.clear(); err != nil {
			return Result{Scanned: scanned}, err
		}
	}
	return Result{Scanned: scanned}, fmt.Errorf("%s: %w after 3 attempts", a.Name, changed)
}

// prepare 在动作副本上统一路径和集合顺序，检查同一输出是否存在多个路径别名。
// 来自其他会话的产物可能已失去保护，不能作为延迟输入。
// prepare normalizes paths and collection ordering on an Action copy and rejects aliased duplicate outputs.
// Artifacts from foreign sessions may lack lease protection and cannot be used as deferred inputs.
func prepare(a *Action) error {
	if a.Execute == nil || len(a.Outputs) == 0 {
		return errors.New("action needs an execution function and at least one output")
	}
	var err error
	a.Workspace, err = filepath.Abs(a.Workspace)
	if err != nil {
		return err
	}
	if a.CacheDir != "" {
		a.CacheDir, err = filepath.Abs(a.CacheDir)
		if err != nil {
			return err
		}
	}
	a.Directory = actionPath(a.Workspace, a.Directory)
	if a.StagingRoot != "" {
		a.StagingRoot = actionPath(a.Workspace, a.StagingRoot)
	}
	// 将声明集合克隆并归一化，避免修改调用方切片；不可变根缺少摘要时退回无缓存执行。
	// Clone and normalize declared slices without mutating caller memory; missing immutable digests disable caching.
	if a.NormalizedSourceSHA256 != "" {
		if a.Kind != "compile" || !a.RequireTracked || a.Scan != nil || len(a.Outputs) != 1 ||
			len(a.Inputs) != 1 || a.Inputs[0].Kind != "source" || a.Inputs[0].Artifact != nil ||
			!validDigest(digestPrefix+a.Inputs[0].ExpectedSHA256) || !validDigest(digestPrefix+a.NormalizedSourceSHA256) {
			return errors.New("normalized compilation needs one audited source and one path-independent output")
		}
	}
	a.Inputs = slices.Clone(a.Inputs)
	for i := range a.Inputs {
		input := &a.Inputs[i]
		if input.Artifact != nil && (a.session == nil || input.Artifact.session != a.session || input.Path == "") {
			return fmt.Errorf("action input %q requires a path and an artifact from the active session", input.Path)
		}
		input.Path = actionPath(a.Workspace, input.Path)
	}
	a.ImmutableRoots = slices.Clone(a.ImmutableRoots)
	for i := range a.ImmutableRoots {
		a.ImmutableRoots[i].Path = actionPath(a.Workspace, a.ImmutableRoots[i].Path)
		if a.ImmutableRoots[i].Digest == "" {
			a.UncachedReason = "immutable input tree has no verified digest"
		}
	}
	// 环境变量、特性和设置转为确定顺序，输出按宿主路径等价规则检查重复别名。
	// Canonicalize env, features, and settings ordering, and reject outputs that alias under host path rules.
	a.Environment = effectiveEnvironment(a.Environment)
	a.Features = slices.Compact(slices.Sorted(slices.Values(a.Features)))
	a.Settings = slices.Clone(a.Settings)
	if t := a.Transform; t != nil {
		if t.ID == "" || t.Apply == nil || len(a.Outputs) != 1 || a.Scan != nil {
			return errors.New("output transform requires an ID, a function and one output without scanning")
		}
		a.Settings = append(a.Settings, Setting{Name: "output.transform", Value: t.ID})
	}
	slices.SortFunc(a.Settings, func(a, b Setting) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
	})
	a.Outputs = slices.Clone(a.Outputs)
	outputs := make(map[string]bool)
	for i := range a.Outputs {
		a.Outputs[i] = actionPath(a.Workspace, a.Outputs[i])
		if outputs[pathID(a.Outputs[i])] {
			return fmt.Errorf("duplicate action output %s", a.Outputs[i])
		}
		outputs[pathID(a.Outputs[i])] = true
	}
	// 先补齐 SearchRoots 再构建路径映射与独立验证状态，供本轮及重试共享。
	// Populate SearchRoots before building path mappings and per-action validation state shared across retries.
	a.SearchRoots = searchRoots(*a)
	a.paths = pathMappings(*a)
	a.inputState = &inputValidation{}
	return nil
}

// Only private staging and the cache manifest use the stable name. Install
// and downstream consumers still use the caller's actual output path.
func (a Action) cacheOutputs() []string {
	if a.NormalizedSourceSHA256 != "" {
		return []string{filepath.Join(filepath.Dir(a.Outputs[0]), "unit.o")}
	}
	return a.Outputs
}

// effectiveEnvironment 从后向前保留每个变量最后一次赋值，再排序得到稳定的环境表示。
// 名称按宿主的大小写规则比较。
// effectiveEnvironment keeps the last assignment for each variable name (using host case rules) and sorts entries deterministically.
func effectiveEnvironment(env []string) []string {
	var effective []string
	seen := make(map[string]bool)
	for i := len(env) - 1; i >= 0; i-- {
		entry := env[i]
		key, _, ok := strings.Cut(entry, "=")
		if key == "" || !ok {
			// Windows 的驱动器状态键以等号开头，需要从第二个等号处分隔变量值。
			// Windows drive-state env keys start with '=', so split at the second '=' instead.
			key = entry
			if strings.HasPrefix(entry, "=") {
				if n := strings.IndexByte(entry[1:], '='); n >= 0 {
					key = entry[:n+1]
				}
			}
		}
		key = pathID(key)
		if !seen[key] {
			effective = append(effective, entry)
			seen[key] = true
		}
	}
	slices.Sort(effective)
	return effective
}

// run 处理一次缓存查找或执行。先用声明键串行化同一组输入，再合并已核验的实际读取列表，
// 只有完整键和产物内容都匹配时才可跳过执行。
// run performs one cache lookup or execution attempt: serialize by declared key, merge verified actual reads,
// and skip execution only when both the full action key and output contents verify.
func run(ctx context.Context, a Action, staged *actionStage, fresh bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// 阶段 1：读取声明输入摘要与搜索目录快照，并按声明键加锁（锁顺序：缓存共享锁 → 逐键独占锁）。
	// Phase 1: Hash declared inputs and snapshot search roots, then lock by declared key (order: shared cache lease -> per-key lock).
	readDone := timings.Start(ctx, timings.CacheRead)
	before, err := readBase(a, fresh)
	readDone()
	if errors.Is(err, errUntracked) {
		return executeUncached(ctx, a, staged, false, err.Error())
	}
	if err != nil {
		return Result{}, err
	}
	preliminary := fingerprint(declaredKeyDomain, before)
	s := store{a.CacheDir}
	release, err := s.lock(ctx, preliminary)
	if err != nil {
		return Result{}, err
	}
	defer release()

	// 阶段 2：优先复核先前发现的读取列表，未命中或内容变化时执行依赖扫描。
	// Phase 2: Re-verify any previously discovered read list; run the dependency scanner when absent or stale.
	result := Result{Reason: "verified action unavailable", declaredKey: preliminary}
	current := evidence{Base: before}
	// 发现记录只是待验证的线索。文件内容变化或记录缺失时，仍须运行依赖扫描。
	// Discovery records are only hints to verify; missing records or changed contents still trigger scanning.
	if a.Scan != nil {
		readDone = timings.Start(ctx, timings.CacheRead)
		current.Reads = s.discovered(preliminary)
		reuse := current.Reads != nil && filesMatch(a, current.Reads)
		readDone()
		if !reuse {
			result.Scanned = true
			if err := a.prepareExecution(ctx, staged); err != nil {
				return result, err
			}
			if err := timings.Command(ctx, timings.Scan, func(ctx context.Context) error { return a.Scan(ctx, staged.scan) }); err != nil {
				if ctx.Err() != nil {
					return result, ctx.Err()
				}
				if a.RequireTracked {
					return result, err
				}
				// 时间宏或显式不可跟踪原因直接保留给诊断；其余扫描器失败统一归为扫描不可用。
				// Preserve time-macro and explicit untracked reasons for diagnostics; collapse other scan failures.
				if errors.Is(err, ErrTimeMacro) || errors.Is(err, errUntracked) {
					return executeUncached(ctx, a, staged, true, err.Error())
				}
				return executeUncached(ctx, a, staged, true, "dependency scan was unavailable")
			}
			current.Reads, err = readDependencies(a, staged.scan)
			if errors.Is(err, errUntracked) {
				return executeUncached(ctx, a, staged, true, err.Error())
			}
			if err != nil {
				return result, err
			}
		}
	}
	// 阶段 3：将本轮读取集合纳入最终键（使用独立摘要域）。同一键曾产生不同输出时，隔离记录优先于现有缓存映射。
	// Phase 3: Compute the final key over declared inputs plus verified reads; conflict quarantine overrides existing entries.
	result.Key = fingerprint("action/v2", current)
	if s.conflicted(result.Key) {
		return executeUncached(ctx, a, staged, result.Scanned, errConflictingOutputs.Error())
	}
	readDone = timings.Start(ctx, timings.CacheRead)
	manifest, hit := s.matchOutputs(result.Key, staged.destinations)
	// 延迟输出模式也必须验证所有内容对象，不能仅凭清单存在就报告命中。
	// Deferred output mode still verifies every CAS object rather than trusting manifest existence alone.
	if hit && a.DeferOutputs {
		hit = s.verifyOutputs(manifest)
	} else if hit {
		if err := staged.ensure(); err != nil {
			return result, err
		}
		hit = s.restore(manifest, staged.outputs)
	}
	readDone()
	if hit {
		// 恢复输出时输入也可能变化。复核成功且未取消，才可把暂存结果放入工程目录。
		// Inputs may change during restore; install staged outputs only after re-verification succeeds and ctx is active.
		if err := verifyInputs(a, preliminary, current.Reads); err != nil {
			return result, err
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !a.DeferOutputs {
			if err := staged.install(a.Outputs); err != nil {
				return result, err
			}
		}
		result.Hit = true
		result.Reason = "verified action restored"
		a.attachArtifacts(&result, manifest)
		a.attachVerifier(&result, preliminary, current.Reads)
		defer timings.Start(ctx, timings.CacheWrite)()
		return result, s.finish(a, preliminary, result, current)
	}
	// 阶段 4：未命中则真正执行动作。等待同键锁期间原始输入可能已变，在启动编译器之前重新检查。
	// Phase 4: Execute on cache miss; re-verify inputs before invoking the compiler in case they changed while waiting on the lock.
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	// 阶段 5：交叉核对扫描依赖与编译实读依赖。先运行 verifyInputs 再判断 depErr，
	// 确保并发修改触发 errChanged 重试，而不是被误降级为无缓存执行。
	// Phase 5: Cross-check scanned vs compiled dependencies. Run verifyInputs before inspecting depErr
	// so concurrent edits trigger errChanged retries rather than a false uncached downgrade.
	var observed []fileInput
	var depErr error
	if a.Scan != nil {
		observed, depErr = readDependencies(a, staged.depfile)
	}
	if err := verifyInputs(a, preliminary, current.Reads); err != nil {
		return result, err
	}
	if a.Scan != nil {
		if !a.RequireTracked && errors.Is(depErr, errUntracked) {
			uncached := Result{Scanned: result.Scanned, Reason: depErr.Error()}
			if err := staged.install(a.Outputs); err != nil {
				return uncached, err
			}
			return uncached, s.record(a, uncached, evidence{})
		}
		if depErr != nil {
			return result, depErr
		}
		if !slices.Equal(current.Reads, observed) {
			return result, fmt.Errorf("%w: scan and compiler dependency lists differ", errChanged)
		}
	}
	// 阶段 6：所有输入校验完成后才允许发布。遇到同键异结果时，只有宽松模式可继续使用本次私有输出。
	// Phase 6: Publish only after all checks pass; on conflicting outputs, permissive mode still installs its private output.
	defer timings.Start(ctx, timings.CacheWrite)()
	manifest, err = s.publish(result.Key, staged.stage)
	if !a.RequireTracked && errors.Is(err, errConflictingOutputs) {
		uncached := Result{Scanned: result.Scanned, Reason: err.Error()}
		if err := staged.install(a.Outputs); err != nil {
			return uncached, err
		}
		return uncached, s.record(a, uncached, evidence{})
	} else if err != nil {
		return result, err
	}
	if !a.DeferOutputs {
		if err := staged.install(a.Outputs); err != nil {
			return result, err
		}
	}
	a.attachArtifacts(&result, manifest)
	a.attachVerifier(&result, preliminary, current.Reads)
	return result, s.finish(a, preliminary, result, current)
}

// attachVerifier 把本次验证的声明键和读取列表留给会话，方便发布最终视图之前再次检查。
// attachVerifier attaches a re-verification closure to result for session checks before publishing final views.
func (a Action) attachVerifier(result *Result, preliminary string, reads []fileInput) {
	if a.session != nil {
		result.Verify = func() error { return verifyInputs(a, preliminary, reads) }
	}
}

// execute 将链接和归档计入链接阶段，其余动作计入编译阶段，沙箱准备由计时器单独扣除。
// execute charges link/archive actions to timings.Link and all others to timings.Compile, excluding sandbox setup time.
func (a Action) execute(ctx context.Context, staged *actionStage, depfile string) error {
	phase := timings.Compile
	if a.Kind == "link" || a.Kind == "archive" {
		phase = timings.Link
	}
	return timings.Command(ctx, phase, func(ctx context.Context) error {
		if err := a.Execute(ctx, staged.outputs, depfile); err != nil {
			return err
		}
		if a.Transform == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := a.Transform.Apply(ctx, staged.outputs[0])
		if err == nil {
			staged.content = data
		}
		return err
	})
}

// executeUncached 在允许放弃跟踪时仍通过暂存目录执行并安装输出，只记录诊断原因，
// 不把缺少输入证据的结果发布为可复用动作。
// executeUncached runs via staging and installs outputs when uncached fallback is allowed, recording the reason without publishing reusable entries.
func executeUncached(ctx context.Context, a Action, staged *actionStage, scanned bool, reason string) (Result, error) {
	result := Result{Reason: reason, Scanned: scanned}
	if a.RequireTracked {
		return result, fmt.Errorf("%s cannot certify action inputs: %s", a.Name, reason)
	}
	if err := a.prepareExecution(ctx, staged); err != nil {
		return result, err
	}
	if err := staged.clearOutputs(); err != nil {
		return result, err
	}
	depfile := ""
	if a.Scan != nil && !a.OmitUncachedDepfile {
		depfile = staged.depfile
	}
	if err := a.execute(ctx, staged, depfile); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := staged.install(a.Outputs); err != nil {
		return result, err
	}
	if a.CacheDir != "" {
		return result, (store{a.CacheDir}).record(a, result, evidence{})
	}
	return result, nil
}

// verifyInputs 强制更新声明输入的快照，并重新核对发现的依赖。
// 文件消失、目录成员变化或依赖内容改变都应触发整次动作重试。
// verifyInputs refreshes declared input snapshots and re-checks discovered dependencies.
// Missing files, directory-entry changes, or altered dependency contents trigger a full action retry.
func verifyInputs(a Action, want string, reads []fileInput) error {
	base, err := readBase(a, true)
	// 将文件缺失或无法跟踪都折算为 errChanged，交由外层用新快照重新判定是临时竞争还是持续不可跟踪。
	// Map missing or untracked errors to errChanged so the outer loop re-evaluates transient races vs persistent issues.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errUntracked) {
		return errChanged
	}
	if err != nil {
		return err
	}
	if fingerprint(declaredKeyDomain, base) != want {
		return fmt.Errorf("%w: declared files or search directory names changed", errChanged)
	}
	if !filesMatch(a, reads) {
		return fmt.Errorf("%w: a discovered dependency changed", errChanged)
	}
	return nil
}

// declaredKeyDomain 为扫描前的声明键指定独立的摘要域，避免与相同编码的完整动作键混用。
// declaredKeyDomain isolates pre-scan declared keys from full action keys that share similar encoding.
const declaredKeyDomain = "action-declared/v2"
