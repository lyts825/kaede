// 预处理依赖证明：验证包含指令、条件探测、头文件拼写、搜索根覆盖与相对 ".." 路径遍历。
// Preprocessor dependency proof verifying includes, conditional probes, header spellings, search-root coverage, and local ".." traversals.

package actioncache

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ppProof 保存一次预处理依赖检查的上下文。递归展开时复制当前宏栈，
// 各分支共享工作量预算和需要再次验证的相对路径记录。
// ppProof holds context for verifying one action's preprocessor dependencies; recursive calls copy objectStack while sharing budget and record.
type ppProof struct {
	objectStack []string             // 当前递归路径上的对象式宏栈，避免自引用无限展开（蓝漆规则）。 / Active object-like macro stack preventing self-recursion (blue-paint rule).
	action      Action               // 被验证的动作及其搜索根、不可变根和驱动回调。 / Action under verification with its roots and driver callbacks.
	macros      map[string][]ppMacro // 从全部实读文件与命令行 -D 收集的候选宏定义。 / Candidate macros gathered from all read files and -D flags.
	sensitive   map[string]bool      // 可能直接或间接产生文件探测/拼接的宏名集合。 / Macro names that may directly or indirectly expand to probes or pasting.
	command     map[string]bool      // 记录由命令行 -D 定义的宏名（用于守卫求值与插件裁剪）。 / Names defined via command-line -D flags.
	budget      *int                 // 共享工作量预算：>=0 为剩余步数，-1 为单次超长，-2 为总预算耗尽。 / Shared work budget: >=0 remaining, -1 token limit hit, -2 work limit hit.
	record      func(localTraversal) // 回调登记涉及可变目录的相对 ".." 查找，供复核阶段重检。 / Callback recording mutable local ".." lookups for re-validation.
}

// maxPPProofSteps 限制整个检查过程的累计工作量，避免许多各自很小的宏展开组合耗尽资源。
// maxPPProofSteps bounds cumulative proof steps across all expansions to prevent combinatorial blow-up.
const maxPPProofSteps = 1 << 22

// reserve 先为本次展开扣除预算，即使没有生成记号也至少计一步。
// 负值区分单次展开超长与累计预算耗尽，便于说明停止验证的原因。
// reserve deducts max(tokens, 1) from the shared proof budget, setting -1 for token-limit overflow and -2 for total-work exhaustion.
func (p ppProof) reserve(tokens int) bool {
	if tokens > maxPPMacroTokens {
		if p.budget != nil {
			*p.budget = -1
		}
		return false
	}
	if p.budget == nil {
		return true
	}
	steps := max(tokens, 1)
	if *p.budget < steps {
		if *p.budget >= 0 {
			*p.budget = -2
		}
		return false
	}
	*p.budget -= steps
	return true
}

// unprovedHeader 把超限或无法确定的头文件名转为不可跟踪的诊断，让调用方决定是否允许跳过缓存。
// unprovedHeader converts budget exhaustion or indirect/unprovable header spellings into an errUntracked error.
func (p ppProof) unprovedHeader(path string) error {
	if p.budget != nil {
		switch *p.budget {
		case -1:
			return fmt.Errorf("%w: preprocessing result exceeds the token limit in %s", errUntracked, path)
		case -2:
			return fmt.Errorf("%w: preprocessing proof exceeds the work limit in %s", errUntracked, path)
		}
	}
	return fmt.Errorf("%w: indirect header spelling in %s", errUntracked, path)
}

// verifyDependencySpellings 从编译器实际读取的文件和命令行中收集宏定义，逐一检查可能形成的头文件名。
// 依赖文件只列出成功读取的文件，存在性探测和未命中的查找也必须落在有快照的目录内。
// verifyDependencySpellings gathers macros from all read files and -D flags and proves every reachable include/probe lookup stays within tracked roots.
func verifyDependencySpellings(a Action, files []fileInput, reads []dependencyRead) error {
	// 阶段 1：快速复用路径。若文件摘要列表与上次已证明结果一致，仅重检可变的相对 ".." 查找。
	// Stage 1: Fast reuse path when file digests match the last proof; re-check mutable local ".." traversals only.
	if a.inputState != nil && slices.Equal(a.inputState.proven, files) {
		// 调用方已重新读取所有可变输入。字节和命令未变时可以复用词法分析，
		// 但经过可变目录的相对查找仍需逐条核验。
		// Mutable inputs are already re-read; reuse lexical proof while still re-checking relative lookups through mutable dirs.
		for _, lookup := range a.inputState.traversals {
			if !trackedLocalTraversal(a, lookup) {
				return fmt.Errorf("%w: relative header lookup from %s changed", errChanged, lookup.dir)
			}
		}
		return nil
	}
	// 阶段 2：并发扫描全部实读文件，拒绝时间宏或不支持的词法构造，并汇总全文件候选宏。
	// Stage 2: Concurrently scan all read files, reject volatile/unsupported tokens, and aggregate candidate macros.
	budget := maxPPProofSteps
	var traversals []localTraversal
	p := ppProof{
		action: a, macros: make(map[string][]ppMacro), command: make(map[string]bool), budget: &budget,
		record: func(lookup localTraversal) { traversals = append(traversals, lookup) },
	}
	sources, err := readPPSources(a.Snapshot, files, reads)
	if err != nil {
		return err
	}
	for i, read := range reads {
		path := read.path.physical
		s := sources[i]
		if s.volatile {
			return fmt.Errorf("%w: time-dependent preprocessor macro in %s", errUntracked, path)
		}
		if s.unsupported {
			return fmt.Errorf("%w: unsupported preprocessing token in %s", errUntracked, path)
		}
		for _, m := range s.macros {
			p.macros[m.name] = append(p.macros[m.name], m)
		}
	}
	// 阶段 3：补充命令行宏、计算敏感宏集合，再逐一验证未被剪枝的包含指令和全部条件表达式。
	// 汇总全部文件后再检查指令，跨头文件转发的宏也可能间接触发文件查询。
	// Stage 3: Add -D macros, compute probe-sensitive macro closure, and verify active includes and all conditions.
	p.addCommandMacros()
	p.sensitive = probeMacros(p.macros)
	for i, s := range sources {
		path := reads[i].path.physical
		for _, include := range s.includes {
			if slices.ContainsFunc(include.guards, p.alwaysFalse) || p.inactivePlugin(include) {
				continue
			}
			if err := p.verifyHeader(path, include.operand, include.next, false, 0); err != nil {
				return fmt.Errorf("%w (include %s)", err, describePPTokens(include.operand))
			}
		}
		for _, condition := range s.conditions {
			if err := p.verifyCondition(path, condition, 0, false); err != nil {
				return fmt.Errorf("%w (condition %s)", err, describePPTokens(condition))
			}
		}
	}
	// 只有所有包含指令和条件表达式都通过检查，才能为本次动作保存可复用的验证结果。
	// Persist reusable proof state only after every include and condition succeeds.
	if a.inputState != nil {
		a.inputState.proven = slices.Clone(files)
		a.inputState.traversals = traversals
	}
	return nil
}

// inactivePlugin 只跳过由同名宏是否定义直接控制的间接包含。要求驱动确认该宏未定义，
// 且源码和命令行没有能产生文件名的定义。空标记本身不能形成有效的包含操作数。
// inactivePlugin skips an indirect #include guarded by #ifdef/defined of the same name when the driver confirms it is undefined and no non-empty definition exists.
func (p ppProof) inactivePlugin(include ppInclude) bool {
	if len(include.operand) != 1 || p.action.UndefinedByDriver == nil {
		return false
	}
	name := include.operand[0].text
	if !ppName(name) || ppPredefinedName(name) || p.command[name] {
		return false
	}
	for _, m := range p.macros[name] {
		if m.opaque || m.function || len(m.body) != 0 {
			return false
		}
	}
	for _, guard := range include.guards {
		if len(guard) == 2 && (guard[0].text == "ifdef" || guard[0].text == "defined") && guard[1].text == name ||
			len(guard) == 4 && guard[0].text == "defined" && guard[1].text == "(" && guard[2].text == name && guard[3].text == ")" {
			return p.action.UndefinedByDriver(name)
		}
	}
	return false
}

// describePPTokens 为失败信息保留有限长度的记号片段，按原有空白边界拼接，避免输出整个宏体。
// describePPTokens formats a bounded token snippet preserving spacing for error diagnostics.
func describePPTokens(tokens []ppToken) string {
	var text strings.Builder
	for i, token := range tokens {
		if text.Len() >= 120 {
			text.WriteString("...")
			break
		}
		if i > 0 && token.space {
			text.WriteByte(' ')
		}
		text.WriteString(token.text[:min(120, len(token.text))])
	}
	return text.String()
}

// readPPSource 可变输入复用计算摘要时读取的字节，不可变输入在首次需要词法信息时才读取。
// readPPSource scans a dependency's bytes (reusing buffered bytes for mutable files and reading immutable files on demand).
func readPPSource(read dependencyRead, cache *HeaderCache) (ppSource, error) {
	data := read.data
	if read.path.immutableKey != "" {
		var err error
		data, err = os.ReadFile(read.path.physical)
		if err != nil {
			return ppSource{}, dependencyError(read.path.physical, err)
		}
	}
	return cache.scan(data), nil
}

// ppRead 通过关闭 done 发布共享扫描的结果，其他协程等待完成后才能读取 source 和 err。
// ppRead coordinates single-flight preprocessor scanning; waiters block on done before reading source and err.
type ppRead struct {
	done   chan struct{} // 扫描完成后关闭以唤醒等待方。 / Closed once scanning completes to unblock waiters.
	source ppSource      // 扫描得到的预处理摘要。 / Scanned preprocessor summary.
	err    error         // 读取或扫描错误（仅在 done 关闭后可读）。 / Read or scan error, valid after done closes.
}

// readPPSources 在一轮构建中合并内容相同的预处理扫描。不可变文件按目录摘要与相对路径复用，
// 可变文件按内容摘要复用。返回值仍与原始依赖列表逐项对应。
// readPPSources deduplicates concurrent preprocessor scans across a snapshot, returning results aligned with reads.
func readPPSources(snapshot *SearchSnapshot, files []fileInput, reads []dependencyRead) ([]ppSource, error) {
	sources := make([]ppSource, len(reads))
	if snapshot == nil {
		for i, read := range reads {
			source, err := readPPSource(read, nil)
			if err != nil {
				return nil, err
			}
			sources[i] = source
		}
		return sources, nil
	}
	// pendingRead 记录尚未在快照缓存中命中的扫描任务及其在 reads 中的下标。
	// pendingRead pairs a deduplication cache key with its index in reads for worker scheduling.
	type pendingRead struct {
		key   string // 缓存去重键（不可变路径键或可变内容摘要键）。 / Deduplication key (immutable path key or mutable digest key).
		index int    // 在 reads/results 切片中的原始位置。 / Original index in the reads/results slices.
	}
	// 阶段 1：为每个依赖计算去重键（不可变树用树摘要+相对路径，可变文件用内容摘要），合并并发扫描请求。
	// Stage 1: Compute per-dependency dedup keys and coalesce concurrent scan requests.
	var pending []pendingRead
	results := make([]*ppRead, len(reads))
	for i, read := range reads {
		key := read.path.immutableKey
		if key == "" {
			key = "mutable\x00" + files[i].Digest
		}
		if existing, ok := snapshot.preprocessor.Load(key); ok {
			results[i] = existing.(*ppRead)
			continue
		}
		value, loaded := snapshot.preprocessor.LoadOrStore(key, &ppRead{done: make(chan struct{})})
		results[i] = value.(*ppRead)
		if !loaded {
			pending = append(pending, pendingRead{key: key, index: i})
		}
	}
	// 阶段 2：使用整个快照共享的并发上限，避免多个编译动作分别启动大量扫描任务。
	// 每个协程只处理自己负责的条目，先完成本批工作再等其他批次的共享结果。
	// Stage 2: Run pending scans under the snapshot-wide worker semaphore before waiting on peers' entries.
	if len(pending) > 0 {
		snapshot.ppOnce.Do(func() { snapshot.ppSlots = make(chan struct{}, min(8, runtime.GOMAXPROCS(0))) })
		workers := min(len(pending), cap(snapshot.ppSlots))
		var group sync.WaitGroup
		for worker := range workers {
			group.Go(func() {
				for i := worker; i < len(pending); i += workers {
					item := pending[i]
					result := results[item.index]
					snapshot.ppSlots <- struct{}{}
					result.source, result.err = readPPSource(reads[item.index], snapshot.headers)
					<-snapshot.ppSlots
					// 失败只通知已经等待该条目的调用方，下次请求应有机会重新读取。
					// Evict failed entries so subsequent requests retry reading instead of caching transient errors.
					if result.err != nil {
						snapshot.preprocessor.CompareAndDelete(item.key, result)
					}
					close(result.done)
				}
			})
		}
		group.Wait()
	}
	// 阶段 3：按原始依赖下标顺序收集已完成结果。
	// Stage 3: Wait for all coalesced results and gather them in original reads order.
	for i, result := range results {
		<-result.done
		if result.err != nil {
			return nil, result.err
		}
		sources[i] = result.source
	}
	return sources, nil
}

// addCommandMacros 同时识别紧接 -D 和单独传参的宏定义，省略值时按 1 处理。
// 转换成定义指令后复用源码扫描逻辑，并单独标记命令行来源。
// addCommandMacros parses -DFOO[=VAL] and -D FOO[=VAL] compiler flags (defaulting omitted values to 1) and records them as command-origin macros.
func (p ppProof) addCommandMacros() {
	args := p.action.Args
	for i := 0; i < len(args); i++ {
		body, ok := strings.CutPrefix(args[i], "-D")
		if !ok {
			continue
		}
		if body == "" && i+1 < len(args) {
			i++
			body = args[i]
		}
		name, value, found := strings.Cut(body, "=")
		if !found {
			value = "1"
		}
		source := scanPreprocessor("#define " + name + " " + value)
		for _, m := range source.macros {
			p.command[m.name] = true
			p.macros[m.name] = append(p.macros[m.name], m)
		}
	}
}

// alwaysFalse 仅在能证明简单守卫对所有可能取值都为假时跳过其包含指令。分支内的文件存在性探测仍要单独检查。
// alwaysFalse returns true only when checkGuard proves the guard evaluates to false for all known candidate values.
func (p ppProof) alwaysFalse(tokens []ppToken) bool {
	valid, falseGuard := p.checkGuard(tokens, 0)
	return valid && falseGuard
}

// checkGuard 只解释可确定的括号、合取、数字和简单比较。第一个返回值表示语法是否可分析，
// 第二个表示是否必为假。未知值不能用来排除一条查找路径。
// checkGuard evaluates simple parenthesized conjunctions, integer literals, and comparisons; unknown constructs fail open (valid=false).
func (p ppProof) checkGuard(tokens []ppToken, depth int) (valid, falseGuard bool) {
	if depth == maxPPExpansionDepth || len(tokens) > maxPPMacroTokens {
		return false, false
	}
	// 剥离最外层成对括号（须通过 ppArguments 确认左括号一直配对到末尾）。
	// Strip outer balanced parentheses only when the opening "(" matches the final ")".
	for len(tokens) > 1 && tokens[0].text == "(" {
		_, end, ok := ppArguments(tokens)
		if !ok || end != len(tokens) {
			break
		}
		tokens = tokens[1 : len(tokens)-1]
	}
	// 顶层仅允许由两个相邻 '&' 组成的合取运算符 "&&"，其余组合运算符一律放弃推断。
	// At top level accept only adjacent "&&" conjunctions; abandon proof on other combining operators.
	nesting, conjunction := 0, -1
	for i, token := range tokens {
		switch token.text {
		case "(":
			nesting++
		case ")":
			nesting--
		case "?", "|", "&", "or", ",":
			if nesting == 0 {
				if token.text == "&" && i+1 < len(tokens) && tokens[i+1].text == "&" && !tokens[i+1].space {
					conjunction = i
				} else if conjunction != i-1 || token.text != "&" {
					return false, false
				}
			}
		}
	}
	// 合取两侧都必须是支持的表达式。只要一侧恒假，整个合取就不会启用包含指令。
	// Both sides of "&&" must be analyzable; if either is always false, the whole conjunction is false.
	if conjunction >= 0 {
		validLeft, falseLeft := p.checkGuard(tokens[:conjunction], depth+1)
		validRight, falseRight := p.checkGuard(tokens[conjunction+2:], depth+1)
		return validLeft && validRight, falseLeft || falseRight
	}
	if len(tokens) == 2 && tokens[0].text == "defined" && ppName(tokens[1].text) ||
		len(tokens) == 4 && tokens[0].text == "defined" && tokens[1].text == "(" && ppName(tokens[2].text) && tokens[3].text == ")" {
		return true, false
	}
	if len(tokens) == 1 {
		values := p.numericValues(tokens[0].text)
		return len(values) != 0, slices.Equal(values, []int64{0})
	}
	if len(tokens) != 3 && len(tokens) != 4 {
		return false, false
	}
	op := tokens[1].text
	if len(tokens) == 4 {
		if tokens[2].space || tokens[2].text != "=" {
			return false, false
		}
		op += "="
	}
	left, right := p.numericValues(tokens[0].text), p.numericValues(tokens[len(tokens)-1].text)
	if len(left) == 0 || len(right) == 0 {
		return false, false
	}
	// 所有候选值的组合都必须让比较失败，只要有一组可能为真就保留此分支。
	// Every candidate pair must fail the comparison; keep the branch if any pair could succeed.
	for _, a := range left {
		for _, b := range right {
			if !falseComparison(op, a, b) {
				return true, false
			}
		}
	}
	return true, true
}

// falseComparison 按运算符判断比较能否确定为假。遇到未知运算符时返回 false，保留原分支。
// falseComparison reports whether "a operator b" is definitely false; unknown operators return false conservatively.
func falseComparison(operator string, a, b int64) bool {
	switch operator {
	case ">=":
		return a < b
	case "<=":
		return a > b
	case ">":
		return a <= b
	case "<":
		return a >= b
	case "==":
		return a != b
	case "!=":
		return a == b
	default:
		return false
	}
}

// numericValues 只枚举非负整数字面量和已知命令行宏的简单整数定义。
// 为宏未定义的情形保留 0，遇到复杂替换则放弃推断。
// numericValues enumerates non-negative integer literals and simple -D integer definitions (including 0 for undefined).
func (p ppProof) numericValues(token string) []int64 {
	if n, err := strconv.ParseInt(token, 0, 64); err == nil && n >= 0 {
		return []int64{n}
	}
	if !p.command[token] {
		return nil
	}
	values := []int64{0}
	for _, m := range p.macros[token] {
		if m.function || len(m.body) != 1 {
			return nil
		}
		n, err := strconv.ParseInt(m.body[0].text, 0, 64)
		if err != nil || n < 0 {
			return nil
		}
		if !slices.Contains(values, n) {
			values = append(values, n)
		}
	}
	return values
}

// probeName 识别会根据文件是否存在改变条件值的内置探测，即使目标文件最后未被读入也要验证。
// probeName reports whether name is a filesystem-probing operator (__has_include, __has_include_next, or __has_embed).
func probeName(name string) bool {
	return name == "__has_include" || name == "__has_include_next" || name == "__has_embed"
}

// probeMacros 从文件探测和记号拼接运算符出发，沿宏引用关系反向标记可能间接触发探测的宏。
// 其余普通宏无需为检查条件表达式而逐个展开。
// probeMacros computes the reverse dependency closure of macros that may expand to file probes or "##" token pasting.
func probeMacros(macros map[string][]ppMacro) map[string]bool {
	// 构建反向引用图并做广度优先传播，标记所有可能直接或间接展开出探测/拼接的宏。
	// Build a reverse reference graph and BFS-propagate sensitivity from probe operators and "##".
	reverse := make(map[string][]string)
	queued := make(map[string]bool)
	queue := []string{"__has_include", "__has_include_next", "__has_embed", "##"}
	for _, name := range queue {
		queued[name] = true
	}
	for name, definitions := range macros {
		for _, m := range definitions {
			for _, token := range m.body {
				if _, defined := macros[token.text]; defined || queued[token.text] {
					reverse[token.text] = append(reverse[token.text], name)
				}
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, name := range reverse[queue[i]] {
			if !queued[name] {
				queued[name] = true
				queue = append(queue, name)
			}
		}
	}
	return queued
}

// maxPPExpansionDepth 约束嵌套条件、宏调用和头文件别名的递归深度，超限时停止证明。
// maxPPExpansionDepth caps recursion depth across conditions, macro expansions, and header alias chains.
const maxPPExpansionDepth = 24

// verifyCondition 递归检查条件中的文件探测。defined 的参数只是要查询的宏名，
// 直接探测的实参则按包含指令的文件名规则校验。
// verifyCondition recursively scans conditional expressions for file-probing operators and probe-sensitive macro expansions.
func (p ppProof) verifyCondition(path string, tokens []ppToken, depth int, expanded bool) error {
	if !p.reserve(len(tokens)) {
		return p.unprovedHeader(path)
	}
	for i := 0; i < len(tokens); i++ {
		name := tokens[i].text
		tail := tokens[i+1:]
		if timeMacro(name) {
			return fmt.Errorf("%w: time-dependent preprocessor macro in %s", errUntracked, path)
		}
		// defined 的参数仅查询宏是否存在，不能作为普通宏展开或文件探测处理。
		// Skip defined's argument so it is never expanded as a macro or treated as a file probe.
		if name == "defined" && len(tail) > 0 {
			if tail[0].text == "(" && len(tail) >= 3 && tail[2].text == ")" {
				i += 3
			} else {
				i++
			}
			continue
		}
		if probeName(name) {
			args, end, ok := ppArguments(tail)
			if !ok || len(args) != 1 {
				return p.unprovedHeader(path)
			}
			if err := p.verifyHeader(path, args[0], name == "__has_include_next", expanded, depth); err != nil {
				return err
			}
			i += end
			continue
		}
		if !p.sensitive[name] {
			continue
		}
		if depth == maxPPExpansionDepth {
			return p.unprovedHeader(path)
		}
		for _, m := range p.macros[name] {
			// 对象式宏重新扫描时不能再次展开自身。多个头文件中的备选定义可能互相引用，
			// 只在当前展开路径中阻止自引用，其他备选和调用方提供的参数仍须检查。
			// Apply blue-paint suppression only along the current object-like expansion path so sibling overloads and arguments remain checked.
			nested := p
			if !m.function && (len(tail) == 0 || tail[0].text != "(") {
				if slices.Contains(p.objectStack, name) {
					continue
				}
				nested.objectStack = append(p.objectStack, name)
			}
			bodies, remaining, applies, ok := p.expandPPMacro(m, tail, depth)
			if !applies {
				continue
			}
			if !ok {
				return p.unprovedHeader(path)
			}
			for _, body := range bodies {
				// 包装宏可能只展开出探测名称，实参来自调用方后续的括号组。
				// 把相邻参数一起交给下一轮扫描，避免漏掉转发后的文件查询。
				// Attach adjacent parenthesized argument groups so wrapper macros forwarding to __has_include are verified completely.
				if len(remaining) > 0 && remaining[0].text == "(" && slices.ContainsFunc(body, func(t ppToken) bool { return p.sensitive[t.text] }) {
					end := 0
					for end < len(remaining) && remaining[end].text == "(" {
						_, length, ok := ppArguments(remaining[end:])
						if !ok {
							return p.unprovedHeader(path)
						}
						end += length
					}
					if !p.reserve(len(body) + end) {
						return p.unprovedHeader(path)
					}
					body = append(append([]ppToken(nil), body...), remaining[:end]...)
				}
				if err := nested.verifyCondition(path, body, depth+1, true); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// verifyHeader 区分引号、尖括号和宏给出的文件名。
// 间接形式需要检查每一个适用定义的替换结果，遇到无法解析的分支就不能证明文件查找范围完整。
// verifyHeader validates quoted, angle-bracketed, and macro-indirect header operands across every applicable macro definition.
func (p ppProof) verifyHeader(path string, tokens []ppToken, next, expanded bool, depth int) error {
	if len(tokens) == 0 || depth == maxPPExpansionDepth || !p.reserve(len(tokens)) {
		return p.unprovedHeader(path)
	}
	name := tokens[0].text
	var spelling string
	quoted := len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"'
	switch {
	case quoted:
		spelling = name[1 : len(name)-1]
	case name == "<":
		for i, token := range tokens[1:] {
			if token.text == ">" {
				return p.verifyAngleHeader(path, tokens[1:i+1], next, expanded, token.space)
			}
		}
		return p.unprovedHeader(path)
	default:
		checked := false
		for _, m := range p.macros[name] {
			bodies, remaining, applies, ok := p.expandPPMacro(m, tokens[1:], depth)
			if !applies {
				continue
			}
			if !ok {
				return p.unprovedHeader(path)
			}
			checked = true
			for _, body := range bodies {
				if !p.reserve(len(body) + len(remaining)) {
					return p.unprovedHeader(path)
				}
				combined := append(append([]ppToken(nil), body...), remaining...)
				if err := p.verifyHeader(path, combined, next, true, depth+1); err != nil {
					return err
				}
			}
		}
		if checked {
			return nil
		}
		return p.unprovedHeader(path)
	}
	return p.verifySpelling(path, spelling, quoted, next)
}

// verifySpelling 拒绝过长、包含非法字符或可能超出已跟踪目录的头文件拼写。
// verifySpelling rejects empty, oversized, control-character, or untracked header spellings.
func (p ppProof) verifySpelling(path, spelling string, quoted, next bool) error {
	if len(spelling) > maxHeaderSpellingBytes {
		return p.unprovedHeader(path)
	}
	if spelling == "" || strings.ContainsAny(spelling, "\"\x00\r\n") || !trackedHeader(p.action, path, spelling, quoted, next, p.record) {
		return fmt.Errorf("%w: header lookup %q in %s may leave tracked trees", errUntracked, spelling, path)
	}
	return nil
}

// 分别限制一个查找表达式可能产生的路径数量和每条路径的字节长度。
// Bounds on the number of expanded spellings and byte length per spelling.
const (
	maxHeaderSpellings     = 64      // 单次尖括号宏展开允许的最大候选头文件名数量。 / Max candidate spellings per expanded angle header.
	maxHeaderSpellingBytes = 1 << 15 // 单个头文件拼写允许的最大字节长度（32 KiB）。 / Max byte length of a single header spelling (32 KiB).
)

// verifyAngleHeader 直接写出的尖括号内容按字面拼接。
// 由宏展开形成的尖括号名称还可能包含别名，此时逐段枚举可能的拼写组合，并对每一种结果验证搜索范围。
// verifyAngleHeader joins literal angle headers directly and enumerates bounded alias combinations when formed by macro expansion.
func (p ppProof) verifyAngleHeader(path string, tokens []ppToken, next, expanded, endSpace bool) error {
	if !expanded {
		var spelling strings.Builder
		for _, token := range tokens {
			if spelling.Len()+len(token.text) > maxHeaderSpellingBytes {
				return p.unprovedHeader(path)
			}
			if token.space {
				spelling.WriteByte(' ')
			}
			spelling.WriteString(token.text)
		}
		return p.verifyAngleSpelling(path, spelling.String(), next, endSpace)
	}
	// 先前已在 verifyHeader 中确认展开来源；此处逐段枚举简单宏别名并按笛卡尔积组合候选尖括号拼写。
	// Enumerate simple identifier aliases per segment and take their bounded cartesian product.
	spellings := []string{""}
	for i, token := range tokens {
		followedByParen := i+1 < len(tokens) && tokens[i+1].text == "("
		fragments, ok := p.headerFragments(token.text, followedByParen, 0)
		if !ok || len(spellings)*len(fragments) > maxHeaderSpellings {
			return p.unprovedHeader(path)
		}
		var combined []string
		for _, spelling := range spellings {
			if token.space {
				spelling += " "
			}
			for _, fragment := range fragments {
				if len(spelling)+len(fragment) > maxHeaderSpellingBytes || !p.reserve(1) {
					return p.unprovedHeader(path)
				}
				combined = append(combined, spelling+fragment)
			}
		}
		spellings = combined
	}
	for _, spelling := range spellings {
		if err := p.verifyAngleSpelling(path, spelling, next, endSpace); err != nil {
			return err
		}
	}
	return nil
}

// verifyAngleSpelling 将结束分隔符前的空白还原到文件名中，同时核对去掉首尾空白后的写法。
// verifyAngleSpelling validates both the trailing-space-preserved and trimmed spellings of an angle-bracket header.
func (p ppProof) verifyAngleSpelling(path, spelling string, next, endSpace bool) error {
	if endSpace {
		spelling += " "
	}
	// 两种写法都必须留在已跟踪目录中，不能依赖特定工具对空白的处理方式。
	// Both variants must stay within tracked roots regardless of tool-specific whitespace trimming.
	if err := p.verifySpelling(path, spelling, false, next); err != nil {
		return err
	}
	if trimmed := strings.TrimSpace(spelling); trimmed != spelling {
		return p.verifySpelling(path, trimmed, false, next)
	}
	return nil
}

// headerFragments 在已展开的尖括号文件名中递归枚举简单标识符别名，同时保留宏未生效时的原名。
// 只接受有界且能穷举的形式，不能把任意函数式宏当成普通路径片段。
// headerFragments enumerates bounded simple-identifier macro alias chains for a token inside an expanded angle header.
func (p ppProof) headerFragments(name string, followedByParen bool, depth int) ([]string, bool) {
	if depth == maxPPExpansionDepth || isPPBuiltin(name) || !p.reserve(1) {
		return nil, false
	}
	fragments := []string{name}
	for _, m := range p.macros[name] {
		if m.function && !followedByParen {
			continue
		}
		if m.function || len(m.body) != 1 || !ppName(m.body[0].text) {
			return nil, false
		}
		if m.body[0].text == name {
			continue
		}
		alternative, ok := p.headerFragments(m.body[0].text, followedByParen, depth+1)
		if !ok {
			return nil, false
		}
		for _, spelling := range alternative {
			if !slices.Contains(fragments, spelling) {
				fragments = append(fragments, spelling)
			}
		}
		if len(fragments) > maxHeaderSpellings {
			return nil, false
		}
	}
	return fragments, true
}

// isPPBuiltin 标记可能随文件、编译器版本或时间变化的内置值，防止将它们作为固定的路径片段。
// isPPBuiltin reports whether name is a file-, version-, or time-dependent compiler builtin macro.
func isPPBuiltin(name string) bool {
	switch name {
	case "__FILE__", "__BASE_FILE__", "__FILE_NAME__", "__VERSION__", "__clang_version__":
		return true
	default:
		return timeMacro(name)
	}
}

// trackedHeader 检查一次头文件查询可能到达的所有位置。
// 带引号的名称通常先查包含文件所在目录，include_next 会改变起始位置，绝对路径则无法按普通搜索根证明。
// trackedHeader verifies that every candidate directory reached by a header lookup (local or search roots) is covered by snapshots.
func trackedHeader(a Action, including, spelling string, quoted, next bool, record func(localTraversal)) bool {
	if verifyDepfilePath(spelling) != nil {
		return false
	}
	spelling = strings.ReplaceAll(spelling, "\\", "/")
	a.noteManagementLookup(spelling)
	if strings.HasPrefix(spelling, "/") || len(spelling) >= 2 && spelling[1] == ':' {
		return false
	}
	parts := strings.Split(spelling, "/")
	if runtime.GOOS == "windows" {
		for _, part := range parts {
			if part == "" || part == "." || part == ".." {
				continue
			}
			// Windows 设备名、数据流及带尾点或尾空格的名字不能可靠对应目录快照中的普通条目。
			// Windows reserved device names, ADS colons, and trailing dots/spaces cannot map reliably to snapshot entries.
			if !filepath.IsLocal(part) || strings.ContainsRune(part, ':') || strings.TrimRight(part, ". ") != part {
				return false
			}
		}
	}
	for _, part := range parts {
		if part == ".." {
			// 含父目录跳转时，只接受已确认存在的本地引号查找。此时本地文件优先于后续搜索根，
			// 无需推测工具链在系统根目录下还会尝试哪些位置。
			// Allow ".." only for quoted non-include_next lookups proven to resolve locally, preempting later search roots.
			if !quoted || next {
				return false
			}
			lookup := localTraversal{dir: filepath.Dir(including), spelling: spelling}
			ok, frozen := proveLocalTraversal(a, lookup)
			if ok && !frozen && record != nil {
				record(lookup)
			}
			return ok
		}
	}
	header := filepath.FromSlash(path.Clean(spelling))
	if quoted && !next && !trackedOrdinaryHeader(a, filepath.Dir(including), header) {
		return false
	}
	for _, root := range a.SearchRoots {
		if !trackedOrdinaryHeader(a, root, header) {
			return false
		}
	}
	return true
}

// headerDirectory 记录一个目录是否受快照覆盖，以及哪些首级子目录可能进入排除范围。
// headerDirectory caches whether dir is snapshot-tracked and which immediate child names lead into excluded subtrees.
type headerDirectory struct {
	tracked     bool     // 该目录本身是否落入可变快照或只读根覆盖范围内。 / True if dir itself lies inside a mutable or immutable root.
	restriction []string // 该目录下可能通往默认排除区（.git/.kaede/缓存）的首级子目录名（经 pathID 归一化）。 / pathID-normalized first-level children reaching excluded subtrees.
}

// trackedOrdinaryHeader 复用单个动作内已经计算的目录范围。普通子路径可直接通过，
// 遇到可能进入排除区的首级目录时再检查完整候选路径。
// trackedOrdinaryHeader checks coverage for a clean relative header using the per-action directory cache, falling back when hitting restricted children.
func trackedOrdinaryHeader(a Action, dir, header string) bool {
	var coverage headerDirectory
	var known bool
	if a.inputState != nil {
		coverage, known = a.inputState.dirs[dir]
	}
	if !known {
		coverage = ordinaryHeaderDirectory(a, dir)
		if a.inputState != nil {
			if a.inputState.dirs == nil {
				a.inputState.dirs = make(map[string]headerDirectory)
			}
			a.inputState.dirs[dir] = coverage
		}
	}
	if coverage.tracked {
		first, _, _ := strings.Cut(header, string(filepath.Separator))
		if !slices.Contains(coverage.restriction, pathID(first)) {
			return true
		}
	}
	return trackedCandidate(a, dir, header)
}

// ordinaryHeaderDirectory 为不含父目录跳转的普通头文件计算目录覆盖范围。
// 已跟踪的根通常覆盖全部子项，但遍历快照时跳过的工程保留目录需要单独处理。
// ordinaryHeaderDirectory computes snapshot coverage and excluded first-level child restrictions for dir.
func ordinaryHeaderDirectory(a Action, dir string) headerDirectory {
	if immutable(a, dir) {
		return headerDirectory{tracked: true}
	}
	if !mutable(a, dir) {
		return headerDirectory{}
	}
	coverage := headerDirectory{tracked: true}
	if reserved(a, dir) {
		return coverage
	}
	for _, excluded := range excludedPaths(a) {
		if !under(dir, excluded) {
			continue
		}
		relative, err := filepath.Rel(dir, excluded)
		if err != nil {
			return headerDirectory{}
		}
		first, _, _ := strings.Cut(relative, string(filepath.Separator))
		coverage.restriction = append(coverage.restriction, pathID(first))
	}
	return coverage
}

// trackedCandidate 将候选名称与搜索目录组合后判断是否位于可变快照或已验证的只读树中。
// trackedCandidate reports whether actionPath(dir, header) lies inside a mutable or verified immutable root.
func trackedCandidate(a Action, dir, header string) bool {
	path := actionPath(dir, header)
	return mutable(a, path) || immutable(a, path)
}

// localTraversal 保留包含文件所在目录和未经路径清理的查找拼写，复核时必须按原顺序处理父目录跳转。
// localTraversal preserves the including directory and uncleaned header spelling so ".." segments are re-walked in order.
type localTraversal struct {
	dir      string // 发出 #include 的源文件/头文件所在目录。 / Directory containing the including source or header file.
	spelling string // 含 ".." 且未经清理的原始头文件拼写（已统一为斜杠分隔）。 / Uncleaned slash-separated spelling containing "..".
}

// immutableTraversal 将相对查找绑定到具体只读根及其内容摘要，避免在根位置或内容变化后沿用旧结论。
// immutableTraversal binds a relative lookup to an immutable root path and digest so stale proofs cannot survive updates.
type immutableTraversal struct {
	root, digest string         // 起始目录所在的只读根路径与已验证树摘要。 / Immutable root path and verified tree digest.
	lookup       localTraversal // 对应的原始相对查找。 / Corresponding raw relative lookup.
}

// traversalRead 合并并发的路径检查，只允许完整留在同一不可变树内的成功结果继续共享。
// traversalRead coalesces concurrent traversal checks, retaining only results proven frozen inside one immutable root.
type traversalRead struct {
	done   chan struct{} // 检查完成后关闭以通知等待方。 / Closed when the check finishes to wake waiters.
	frozen bool          // 仅当文本路径与解析路径全程未离开同一只读根时置为 true。 / True only if lexical and resolved paths stayed inside the same immutable root.
}

// proveLocalTraversal 对从只读根开始的相对查找合并并发检查。
// 经过可变目录的结果只对本次有效，不能留在快照中作为其他动作的长期依据。
// proveLocalTraversal single-flights relative checks starting in immutable roots; non-frozen results are evicted after notifying waiters.
func proveLocalTraversal(a Action, lookup localTraversal) (ok, frozen bool) {
	var key immutableTraversal
	for _, root := range a.ImmutableRoots {
		if under(root.Path, lookup.dir) {
			key = immutableTraversal{root.Path, root.Digest, lookup}
			break
		}
	}
	// 仅对从只读根出发的查找做跨动作单飞缓存；结果未完全冻结在只读根内时删除缓存项。
	// Coalesce across actions only for immutable-root lookups; evict entries not wholly frozen inside that root.
	if a.Snapshot == nil || key.root == "" {
		return checkLocalTraversal(a, lookup, key.root)
	}
	value, loaded := a.Snapshot.traversals.Load(key)
	if !loaded {
		value, loaded = a.Snapshot.traversals.LoadOrStore(key, &traversalRead{done: make(chan struct{})})
	}
	pending := value.(*traversalRead)
	if loaded {
		<-pending.done
		if pending.frozen {
			return true, true
		}
		return checkLocalTraversal(a, lookup, key.root)
	}
	ok, frozen = checkLocalTraversal(a, lookup, key.root)
	pending.frozen = ok && frozen
	if !pending.frozen {
		a.Snapshot.traversals.CompareAndDelete(key, pending)
	}
	close(pending.done)
	return ok, frozen
}

// trackedLocalTraversal 对先前记录的可变相对查找重新逐段检查，不沿用只读树的快速结论。
// trackedLocalTraversal re-checks a previously recorded mutable relative lookup step by step without frozen caching.
func trackedLocalTraversal(a Action, lookup localTraversal) bool {
	ok, _ := checkLocalTraversal(a, lookup, "")
	return ok
}

// checkLocalTraversal 逐段比较按名称拼接的路径与实际解析链接后的路径。
// 遇到链接再经过父目录时，直接清理字符串可能指向另一文件，必须确认两种走法最终落在同一普通文件上。
// checkLocalTraversal walks lexical and link-resolved paths segment by segment, verifying both land on the same tracked regular file.
func checkLocalTraversal(a Action, lookup localTraversal, frozenRoot string) (ok, frozen bool) {
	// 先校验当前路径与实际解析路径都落在已跟踪范围内，并同步记录是否从一开始就在 frozenRoot 内。
	// Confirm both starting lexical and resolved paths are tracked and track whether execution stays inside frozenRoot.
	dir := lookup.dir
	resolved, err := resolvePath(dir)
	if err != nil || !trackedCandidate(a, resolved, ".") {
		return false, false
	}
	frozen = frozenRoot != "" && under(frozenRoot, resolved)
	for _, part := range strings.Split(lookup.spelling, "/") {
		if part == "" || part == "." {
			continue
		}
		var parent os.FileInfo
		parent, err = os.Stat(resolved)
		if err != nil || !parent.IsDir() {
			return false, false
		}
		dir = filepath.Join(dir, part)
		resolved, err = resolvePath(filepath.Join(resolved, part))
		if err != nil || !trackedCandidate(a, dir, ".") || !trackedCandidate(a, resolved, ".") {
			return false, false
		}
		// 只有每一步的文本位置和真实位置都留在同一只读根内，才能免除下一次复查。
		// Stay frozen only if both lexical and resolved paths remain inside frozenRoot at every step.
		frozen = frozen && under(frozenRoot, dir) && under(frozenRoot, resolved)
	}
	// 末尾确认文本拼接路径与逐段解析路径指向同一普通文件，拦截符号链接加 ".." 引发的路径分叉。
	// Confirm lexical and step-resolved targets match the same regular file, catching symlink+".." divergence.
	clean, err := resolvePath(dir)
	if err != nil || pathID(clean) != pathID(resolved) {
		return false, false
	}
	info, err := os.Stat(resolved)
	return err == nil && info.Mode().IsRegular(), frozen
}
