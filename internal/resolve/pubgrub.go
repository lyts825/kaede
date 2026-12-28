// pubgrub.go 实现基于 PubGrub 算法的 CDCL 版本约束求解器，包含版本断言规范化、
// 单位传播、冲突消解与非时序回退逻辑。
// pubgrub.go implements a PubGrub-based CDCL version constraint solver with
// version term normalization, unit propagation, conflict resolution, and backjumping.

package resolve

import (
	"fmt"
	"sort"
	"strings"
)

// versionTerm 描述对一个包的版本断言。正项要求编号落在 versions 内，负项要求落在 versions 外。
// 经 termFor 规范化后，编号 0（不选包）不会出现在 versions 中：正项必然排除 0，负项必然包含 0。
// versionTerm describes a version assertion on a single package. A positive term requires the
// candidate rank to fall inside versions, while a negative term requires it to fall outside.
// After normalization via termFor, rank 0 (package absent) never appears in versions: positive
// terms always exclude 0, and negative terms always allow 0.
type versionTerm struct {
	// key 标识受约束的包变量（含上下文与包名）。
	// key identifies the constrained package variable (context and name).
	key packageKey
	// versions 保存规范化后的候选编号集合（不包含编号 0）。
	// versions holds the normalized set of candidate ranks (excluding rank 0).
	versions versionSet
	// positive 为 true 表示要求候选落在 versions 内，为 false 表示要求落在其补集内。
	// positive is true to require membership in versions, or false to require its complement.
	positive bool
}

// allowed 将正负两种写法统一成断言成立时允许的候选集合，供传播和冲突分析使用。
// allowed normalizes positive and negative forms into the set of candidate ranks permitted
// when this assertion holds, for use in unit propagation and conflict analysis.
func (t versionTerm) allowed() versionSet {
	if t.positive {
		return t.versions
	}
	return t.versions.complement()
}

// inverse 反转断言的真假，保留原区间。只剩一个未定项时，传播器会要求该项为假。
// inverse negates the assertion polarity while preserving the version interval. When only one
// undecided term remains in an incompatibility, the propagator forces its inverse.
func (t versionTerm) inverse() versionTerm {
	t.positive = !t.positive
	return t
}

// termFor 以“不选包”的编号 0 为分界规范化断言，
// 包含 0 的集合写成负项，确保相同条件具有一致的表示。
// termFor normalizes an assertion around rank 0 (package absent): sets containing 0 are
// represented as negative terms so logically identical constraints share a canonical form.
func termFor(key packageKey, allowed versionSet) versionTerm {
	if allowed.contains(0) {
		return versionTerm{key, allowed.complement(), false}
	}
	return versionTerm{key, allowed, true}
}

// incompatibility 表示一组不能同时成立的断言（合取为假）。原始规则保留依赖请求或错误，
// 推导出的规则记录两个父原因，最终诊断可以沿这些关系追溯到清单。
// incompatibility represents a set of assertions that cannot all hold simultaneously
// (a false conjunction). Leaf rules retain dependency requests or errors, while derived rules
// record two parent causes so final diagnostics can trace back to the manifest.
type incompatibility struct {
	// terms 经 normalizeTerms 去重并按 packageKey 排序，同一包至多出现一项。
	// terms is deduplicated and sorted by packageKey via normalizeTerms, with at most one term per package.
	terms []versionTerm
	// parents 仅对冲突消解学到的规则非空，指向本次消解的两个前提规则。
	// parents is non-nil only for rules learned via conflict resolution, referencing the two premise clauses.
	parents [2]*incompatibility
	// req 仅对由依赖边生成的规则非空，用于冲突报告聚合请求路径与特性。
	// req is non-nil only for rules generated from dependency edges, used to aggregate paths and features in reports.
	req *requirement
	// err 保存叶规则附带的原始错误，供诊断保留错误分类前缀（如 SOURCE_CONFLICT）。
	// err preserves the original error attached to leaf rules so diagnostics keep error category prefixes (e.g., SOURCE_CONFLICT).
	err error
}

// normalizeTerms 同包的断言需要同时成立，因此取允许集合的交集。
// 交集为空表示这一组合本来就不可能出现，可以丢弃。恒真的项则从组合里移除。
// normalizeTerms intersects allowed sets for assertions targeting the same package because they
// must hold together. An empty intersection indicates an impossible combination that can be
// discarded, while tautological terms (matching all versions) are dropped from the conjunction.
func normalizeTerms(terms []versionTerm) ([]versionTerm, bool) {
	byPackage := make(map[packageKey]versionSet, len(terms))
	for _, term := range terms {
		allowed := term.allowed()
		if prior, ok := byPackage[term.key]; ok {
			allowed = allowed.intersection(prior)
		}
		if len(allowed) == 0 {
			return nil, false
		}
		byPackage[term.key] = allowed
	}
	result := make([]versionTerm, 0, len(byPackage))
	for _, key := range orderedPackages(byPackage) {
		if allowed := byPackage[key]; !allVersions.subsetOf(allowed) {
			result = append(result, termFor(key, allowed))
		}
	}
	return result, true
}

// versionAssignment 记录一次选择或传播后的剩余集合、决策层级和推导原因。
// 保留每一步的结果，回退时就能直接恢复较早的状态。
// versionAssignment records the remaining candidate set, decision level, and derivation cause
// after a single decision or propagation step. Retaining every step allows backjumping to
// restore earlier states directly.
type versionAssignment struct {
	// term 是本次赋值施加的版本断言。
	// term is the version assertion imposed by this assignment.
	term versionTerm
	// remaining 是叠加本次断言后的单调收缩候选域，供 satisfier 二分查找。
	// remaining is the monotonically shrinking domain after applying term, enabling binary search in satisfier.
	remaining versionSet
	// level 为 0 表示根条件或无前提推导；主动决策会使 level 递增。
	// level is 0 for root or premise-free derivations; explicit decisions increment level.
	level int
	// cause 为 nil 表示根赋值或主动决策，非 nil 表示由该冲突规则单位传播得出。
	// cause is nil for root assignments or explicit decisions, and non-nil when unit-propagated from that clause.
	cause *incompatibility
	// choice 仅在显式选定某个候选时非 nil，纯区间传播时保持为 nil。
	// choice is non-nil only when a concrete candidate is selected; it remains nil for pure domain narrowing.
	choice *choice
}

// solveMetrics 统计搜索中的选择、传播和冲突消解次数，另记跨层回退的最大距离。
// solveMetrics tracks decision, propagation, and conflict resolution counts during search,
// along with partial satisfiers, backjumps, and the largest level jump distance.
type solveMetrics struct {
	decisions, propagations, resolutions, partialSatisfiers, backjumps, maxJump int
}

// pubgrub 保存一次求解的搜索状态。trail 按时间记录赋值，assignments 按包索引这些记录。
// 已知约束跨回退保留，只有涉及变动包的约束才需要在常规传播中重新检查。
// pubgrub holds the search state for a single solve run. trail logs assignments chronologically
// while assignments indexes them per package. Known incompatibilities persist across backjumps,
// and normal propagation re-checks only clauses referencing modified packages.
type pubgrub struct {
	// trail 与 assignments[key] 均按赋值先后严格递增，是回退与 satisfier 二分查找的不变量。
	// trail and assignments[key] are strictly ordered chronologically, an invariant for backjumping and binary search in satisfier.
	trail       []versionAssignment
	assignments map[packageKey][]int
	// selected 记录当前决策路径上已显式选定候选的包。
	// selected maps each package with an explicit candidate choice along the current path.
	selected map[packageKey]*choice
	// level 是当前的决策层级，0 保留给根条件和无前提推导。
	// level is the current decision level; 0 is reserved for root conditions and premise-free derivations.
	level int
	// incompat 按规范化指纹去重，clauses 保存全部规则，byPackage 为受影响的包建立反向索引。
	// incompat deduplicates clauses by canonical fingerprint, clauses stores all rules, and byPackage indexes rules per referenced package.
	incompat  map[string]*incompatibility
	clauses   []*incompatibility
	byPackage map[packageKey][]*incompatibility
	// queue 与 queued 配合，保证每条待检查规则在同一时刻至多入队一次。
	// queue and queued cooperate so each pending clause appears in the propagation queue at most once.
	queue  []*incompatibility
	queued map[*incompatibility]bool
	// metrics 汇总本次求解的搜索统计信息。
	// metrics aggregates search statistics for this solve run.
	metrics solveMetrics
}

// newPubgrub 为新的求解创建独立的候选选择、规则索引和传播队列，初始层级 0 留给根条件。
// newPubgrub initializes isolated assignment tracking, clause indices, and propagation queue
// for a new solve run, reserving initial decision level 0 for root conditions.
func newPubgrub() *pubgrub {
	return &pubgrub{
		assignments: make(map[packageKey][]int), selected: make(map[packageKey]*choice),
		incompat: make(map[string]*incompatibility), byPackage: make(map[packageKey][]*incompatibility),
		queued: make(map[*incompatibility]bool),
	}
}

// add 规范化并按内容去重冲突规则。只为首次出现的规则建立反向索引，
// 随后立即安排传播，以便它也能约束已经选定的包。
// add normalizes and deduplicates an incompatibility by content. It indexes and enqueues only
// newly discovered clauses so they can immediately constrain packages that are already assigned.
func (p *pubgrub) add(clause *incompatibility) bool {
	terms, possible := normalizeTerms(clause.terms)
	if !possible {
		return false
	}
	clause.terms = terms
	// terms 已按包排序并经 termFor 规范化，拼接后的指纹可稳定识别语义相同的规则。
	// Because terms are sorted by package and normalized via termFor, the concatenated
	// fingerprint stably identifies semantically equivalent clauses.
	var fingerprint strings.Builder
	for _, term := range terms {
		fmt.Fprintf(&fingerprint, "%q/%q/%t/%v;", term.key.context, term.key.name, term.positive, term.versions)
	}
	key := fingerprint.String()
	if _, exists := p.incompat[key]; exists {
		return false
	}
	p.incompat[key] = clause
	p.clauses = append(p.clauses, clause)
	for _, term := range terms {
		p.byPackage[term.key] = append(p.byPackage[term.key], clause)
	}
	p.enqueue(clause)
	return true
}

// enqueue 让同一条规则至多在队列中等待一次，实际处理时会读取最新的候选集合。
// enqueue adds a clause to the propagation queue at most once; it reads the latest domains when processed.
func (p *pubgrub) enqueue(clause *incompatibility) {
	if !p.queued[clause] {
		p.queued[clause] = true
		p.queue = append(p.queue, clause)
	}
}

// remaining 取该包最近一次赋值后的范围。尚无约束的包允许任意编号，也允许不选。
// remaining returns the candidate domain after a package's most recent assignment, or allVersions
// (including absence) when the package has not yet been constrained.
func (p *pubgrub) remaining(key packageKey) versionSet {
	indices := p.assignments[key]
	if len(indices) == 0 {
		return allVersions
	}
	return p.trail[indices[len(indices)-1]].remaining
}

// assign 收紧单个包的候选范围并记录原因。只有明确选定候选时才写入 selected，
// 区间传播本身无需读取候选的配方。
// assign narrows a package's remaining domain and records the cause on the trail. It updates
// selected only for explicit candidate choices, so range propagation needs no recipe metadata.
func (p *pubgrub) assign(term versionTerm, reason *incompatibility, choice *choice) {
	remaining := p.remaining(term.key).intersection(term.allowed())
	p.assignments[term.key] = append(p.assignments[term.key], len(p.trail))
	p.trail = append(p.trail, versionAssignment{term, remaining, p.level, reason, choice})
	if choice != nil {
		p.selected[term.key] = choice
	}
	for _, clause := range p.byPackage[term.key] {
		p.enqueue(clause)
	}
}

// decide 为主动选择开启新的决策层，后续由此推导出的赋值都记在当前层。
// decide opens a new decision level for an explicit candidate choice; all subsequent
// propagations derived from it are recorded at this level.
func (p *pubgrub) decide(key packageKey, candidate *choice) {
	p.level++
	p.metrics.decisions++
	p.assign(versionTerm{key, exactVersion(candidate.rank), true}, nil, candidate)
}

// propagate 逐条检查禁止同时成立的组合。所有项都已成立就返回冲突，
// 只剩一个未定项时强制它的反面成立，直到队列为空或发现矛盾。
// propagate inspects queued incompatibilities one by one. It returns a conflict if all terms
// are satisfied, or unit-propagates the inverse of the sole remaining undecided term, until
// the queue drains or a contradiction is found.
func (p *pubgrub) propagate() *incompatibility {
clauses:
	for len(p.queue) > 0 {
		clause := p.queue[0]
		// 置空队首元素以释放指针引用，避免底层数组在队列收缩前持续持有规则对象。
		// Clear the popped slot to release the pointer reference before the backing array shrinks.
		p.queue[0] = nil
		p.queue = p.queue[1:]
		delete(p.queued, clause)
		var undecided *versionTerm
		for i := range clause.terms {
			term := &clause.terms[i]
			domain, allowed := p.remaining(term.key), term.allowed()
			if domain.subsetOf(allowed) {
				// 当前候选域已完全满足该项，继续检查规则中的其他项。
				// The current domain already satisfies this term; keep checking the remaining terms.
				continue
			}
			if !domain.overlaps(allowed) || undecided != nil {
				// 某项必为假或尚有多项未定时无法继续推导，等相关包的范围改变后再检查。
				// Cannot deduce when a term is falsified or multiple terms are undecided; wait for domain changes.
				continue clauses
			}
			undecided = term
		}
		if undecided == nil {
			// 规则中所有项均已被满足，说明当前赋值触发了矛盾。
			// Every term in the clause is satisfied, so the current assignments trigger a contradiction.
			return clause
		}
		// 仅剩一项未定：为避免规则成立，强制其反面成立并记入当前决策层。
		// Only one term is undecided: assert its inverse at the current level to prevent the clause from holding.
		p.metrics.propagations++
		p.assign(undecided.inverse(), clause, nil)
	}
	return nil
}

// satisfier 查找首次使剩余集合完全落入指定范围的赋值。调用方已确认断言成立，
// 同一条决策路径上的集合只会缩小，因此可以二分查找。
// satisfier finds the earliest trail index whose remaining domain is a subset of wanted.
// Because domains shrink monotonically along the trail and the caller knows wanted holds, binary search applies.
func (p *pubgrub) satisfier(key packageKey, wanted versionSet) int {
	indices := p.assignments[key]
	position := sort.Search(len(indices), func(i int) bool {
		return p.trail[indices[i]].remaining.subsetOf(wanted)
	})
	return indices[position]
}

// resolve 从冲突中最后成立的项逆推其原因，直到能回到较早的层级，
// 让学到的规则只剩一项未定。返回 nil 表示可以继续搜索，返回冲突则表示无解。
// resolve performs conflict-driven clause learning by resolving the latest-satisfied term
// against its cause until it can backjump to an earlier level where the learned clause is
// unit. It returns nil to continue searching, or the root conflict if unsatisfiable.
func (p *pubgrub) resolve(conflict *incompatibility) *incompatibility {
	for len(conflict.terms) > 0 {
		// latest 指向 trail 上最后使冲突某项成立的赋值（关键项 pivot）；
		// previous 记录其余所有前提中最高的决策层，用作可能的回退目标层。
		// latest points to the trail entry that most recently satisfied a conflict term (pivot);
		// previous tracks the highest decision level among all other premises as the backjump target.
		latest, previous := -1, 0
		var pivot versionTerm
		for _, term := range conflict.terms {
			index := p.satisfier(term.key, term.allowed())
			if index > latest {
				if latest >= 0 {
					previous = max(previous, p.trail[latest].level)
				}
				latest, pivot = index, term
			} else {
				previous = max(previous, p.trail[index].level)
			}
		}
		assignment := p.trail[latest]
		// 最后一次赋值本身可能还允许冲突项以外的版本。
		// 是更早的赋值排除了这部分差集，因此计算回退层级和合并原因时都要保留这个前提。
		// The latest assignment alone may still permit versions outside the pivot term.
		// Earlier assignments ruled out that difference, so it must be accounted for in both
		// the backjump level and the resolved clause.
		difference := assignment.term.allowed().intersection(pivot.allowed().complement())
		if len(difference) > 0 {
			p.metrics.partialSatisfiers++
			previous = max(previous, p.trail[p.satisfier(pivot.key, difference.complement())].level)
		}
		// 若关键项本身在 0 层且无推导原因，说明矛盾独立于任何决策，整个问题无解。
		// If the pivot assignment is at level 0 with no cause, the conflict is decision-independent (unsatisfiable).
		if assignment.level == 0 && assignment.cause == nil {
			return conflict
		}
		// 当其他前提层级严格更低，或关键项本身无可消解的父原因时，
		// 回退到 previous 并学习 conflict，使它在 previous 层只剩一项未定从而触发反向传播。
		// When all other premises sit strictly lower, or the pivot has no parent cause to resolve,
		// backjump to previous and learn conflict so it becomes unit and propagates there.
		if previous < assignment.level || assignment.cause == nil {
			p.metrics.backjumps++
			p.metrics.maxJump = max(p.metrics.maxJump, p.level-previous)
			p.backjump(previous)
			p.add(conflict)
			return nil
		}
		// 用本次推导的原因替换冲突中的关键项，合并两边其余前提，必要时补回对差集的排除。
		// Resolve the pivot against its cause, merge all other premises, and retain the excluded difference if non-empty.
		var terms []versionTerm
		for _, parent := range []*incompatibility{conflict, assignment.cause} {
			for _, term := range parent.terms {
				if term.key != pivot.key {
					terms = append(terms, term)
				}
			}
		}
		if len(difference) > 0 {
			// 若差集非空，只有当 pivot.key 也排除了 difference 时本次消解才成立。
			// When difference is non-empty, this resolution step holds only while pivot.key also excludes difference.
			terms = append(terms, versionTerm{pivot.key, difference, false})
		}
		terms, _ = normalizeTerms(terms)
		p.metrics.resolutions++
		conflict = &incompatibility{terms: terms, parents: [2]*incompatibility{conflict, assignment.cause}}
	}
	return conflict
}

// backjump 逆序撤销目标层之后的赋值和具体选择。保留已经学到的约束，
// 由于多个包的范围可能同时放宽，需要重建传播队列。
// backjump reverts assignments and explicit choices above the target level in reverse order.
// Learned clauses remain intact, and the propagation queue is rebuilt because multiple domains may widen.
func (p *pubgrub) backjump(level int) {
	for i := len(p.trail) - 1; i >= 0 && p.trail[i].level > level; i-- {
		a := p.trail[i]
		key := a.term.key
		indices := p.assignments[key]
		p.assignments[key] = indices[:len(indices)-1]
		if a.choice != nil {
			delete(p.selected, key)
		}
		// 清空已弹出槽位，避免 trail 底层数组继续引用已撤销的规则或候选对象。
		// Zero the popped slot so trail's backing array does not retain reverted clauses or choices.
		p.trail[i] = versionAssignment{}
		p.trail = p.trail[:i]
	}
	p.level = level
	p.queue = p.queue[:0]
	clear(p.queued)
	// 回退可能重新打开此前已证伪的规则，因此需要把全部已知规则重新入队检查。
	// Backjumping may reopen previously falsified clauses, so re-enqueue all known clauses.
	for _, clause := range p.clauses {
		p.enqueue(clause)
	}
}
