// 本文件实现 C ABI 合约规划、依赖闭包校验以及基于 Clang AST 的公开头/实现头函数签名验证。
// This file implements C ABI contract planning, dependency closure checks, and Clang AST-based signature verification across public and implementation headers.

package build

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// cABIPlan 保存 C ABI 合约的公开头路径、规范化摘要、预期导出符号和分配函数对应的释放函数。
// cABIPlan stores the public header path, canonical digest, expected exported symbols, and allocator-to-release pairings for a C ABI contract.
type cABIPlan struct {
	header, key string            // header 为包内公开头绝对路径；key 为导出列表排序后的合约 JSON 摘要 / Absolute header path and canonical contract JSON digest
	exports     []string          // 按字典序排列的预期导出函数名，用于确定性比对与缓存键 / Sorted expected exported function names for deterministic checks and cache keys
	release     map[string]string // 分配函数名到对应释放函数名的所有权约定映射 / Ownership pairing map from allocator function name to release function name
}

// cABIConflict 给合约错误统一附上冲突类别和目标键，使调用方能定位违反声明的库。
// cABIConflict wraps contract violations with the RUNTIME_ABI_CONFLICT category and owning unit key.
func cABIConflict(u *unit, format string, args ...any) error {
	return fmt.Errorf("RUNTIME_ABI_CONFLICT: %s: %s", u.key, fmt.Sprintf(format, args...))
}

// planCABI 核实公开头及实现依赖后，按排序后的导出列表计算合约身份，
// 不改变清单中原来的声明顺序。使用 os.OpenRoot 确保公开头是包目录内的普通文件。
// planCABI validates the public header and implementation closure, then computes the contract identity from sorted exports
// without mutating manifest order. os.OpenRoot ensures the header is a regular file inside the package directory.
func planCABI(u *unit, contract *model.CABIContract) (*cABIPlan, error) {
	root, err := os.OpenRoot(u.dir)
	if err != nil {
		return nil, cABIConflict(u, "open C ABI source: %v", err)
	}
	defer root.Close()
	info, err := root.Stat(filepath.FromSlash(contract.Header))
	if err != nil || !info.Mode().IsRegular() {
		return nil, cABIConflict(u, "public C ABI header %q is not a regular file in the package", contract.Header)
	}
	if err := checkCABIClosure(u, u, make(map[*unit]bool)); err != nil {
		return nil, err
	}
	canonical := *contract
	canonical.Exports = slices.Clone(contract.Exports)
	slices.Sort(canonical.Exports)
	value, _ := json.Marshal(canonical)
	return &cABIPlan{filepath.Join(u.dir, filepath.FromSlash(contract.Header)), digest(string(value)), canonical.Exports, canonical.Release}, nil
}

// checkCABIClosure 沿依赖图检查实现语言与共享库边界，
// 防止通过间接依赖或合成源文件混入非 C 实现。
// checkCABIClosure traverses the dependency graph to enforce C-only implementations and verified shared library boundaries.
func checkCABIClosure(owner, current *unit, seen map[*unit]bool) error {
	if seen[current] {
		return nil
	}
	seen[current] = true
	if current != owner && current.kind == "sharedlib" && current.cABI == nil {
		return cABIConflict(owner, "C ABI library depends on %s without a verified C ABI declaration", current.key)
	}
	for _, source := range current.sources {
		if sourceLanguage(source) != "c" {
			return cABIConflict(owner, "C ABI requires C implementations; %s uses %q", current.key, filepath.Base(source))
		}
	}
	for _, source := range current.synthesis {
		if source.Language != "c" {
			return cABIConflict(owner, "C ABI requires C implementations; %s synthesizes %q as %s", current.key, source.Name, source.Language)
		}
	}
	for _, dependency := range current.dependencies {
		if err := checkCABIClosure(owner, dependency.unit, seen); err != nil {
			return err
		}
	}
	return nil
}

// bindCABIAction 把合约版本、公开头、验证源码和两种编译环境纳入归档或链接动作，
// 返回验证源码的暂存路径。
// bindCABIAction attaches the check version, public header, witness source, and both compile interfaces to an archive or link action,
// returning the staged witness source path.
func (b executor) bindCABIAction(a *actioncache.Action, u *unit) string {
	// c-abi.check 版本号随检查算法升级，避免复用旧规则产生的动作缓存。
	// Bump c-abi.check whenever verification rules change to invalidate stale action cache entries.
	a.Settings = append(a.Settings,
		actioncache.Setting{Name: "c-abi.check", Value: "v2"},
		actioncache.Setting{Name: "c-abi.contract-sha256", Value: u.cABI.key},
		actioncache.Setting{Name: "c-abi.exports", Value: strings.Join(u.cABI.exports, ", ")},
	)
	a.Inputs = append(a.Inputs, actioncache.Input{Path: u.cABI.header, Kind: "c-abi-header"})
	a.StagingRoot = b.stage
	roots := []string{u.dir}
	for _, inputs := range []compilationInterface{cABIPublicInterface(u), u.compilerInterface()} {
		roots = append(roots, inputs.local...)
		roots = append(roots, inputs.system...)
	}
	a.SearchRoots = unique(roots)
	contents := u.cABI.source()
	witnessRoot := filepath.Join(b.stage, "c-abi", digest(u.output)[:24])
	witness := filepath.Join(witnessRoot, "witness.c")
	checksum := digest(contents)
	// 验证源码完全由合约决定，所在暂存区为本次构建私有。用内容摘要标识该目录，
	// 缓存命中时无需为检查身份重写源码。
	// The witness source is fully determined by the contract inside a private stage; identify it by content digest so cache hits avoid rewriting it.
	a.ImmutableRoots = append(b.compileRoots(u), actioncache.ImmutableRoot{
		Path: witnessRoot, Digest: checksum, LogicalPath: actioncache.StagingPath + "/c-abi/" + checksum,
	})
	a.Args = append(a.Args, "kaede-c-abi-public")
	a.Args = append(a.Args, b.cABICompilerArgs(u, false)...)
	a.Args = append(a.Args, "kaede-c-abi-producer")
	a.Args = append(a.Args, b.cABICompilerArgs(u, true)...)
	a.Scan = func(ctx context.Context, depfile string) error {
		if err := b.readCABIHeader(ctx, u, witness, false, depfile, io.Discard); err != nil || !cABIProducerDiffers(u) {
			return err
		}
		return mergeCABIProducerReads(depfile, func(producer string) error {
			return b.readCABIHeader(ctx, u, witness, true, producer, io.Discard)
		})
	}
	return witness
}

// cABIPublicInterface 从库自身和公开依赖收集消费方能看到的头文件目录和宏，
// 排除私有实现配置。
// cABIPublicInterface collects include directories and defines visible to consumers from the unit and its public dependencies,
// excluding private implementation settings.
func cABIPublicInterface(u *unit) compilationInterface {
	var inputs compilationInterface
	seen := make(map[*unit]bool)
	var visit func(*unit)
	visit = func(current *unit) {
		if seen[current] {
			return
		}
		seen[current] = true
		dirs := current.publicHeaderDirs()
		// 生成头目录排在包内静态公开头之前，与编译时的头文件覆盖顺序保持一致。
		// Place generated public headers ahead of static package headers to match compile-time precedence.
		if dir := current.publicGeneratedDir(); dir != "" {
			dirs = append([]string{dir}, dirs...)
		}
		// 本单元自己的公开头归入 local (-I)，公开依赖的头文件归入 system (-isystem)。
		// Treat the unit's own headers as local (-I) and public dependency headers as system (-isystem).
		if current == u {
			inputs.local = append(inputs.local, dirs...)
		} else {
			inputs.system = append(inputs.system, dirs...)
		}
		inputs.defines = append(inputs.defines, current.publicDefines...)
		for _, dep := range current.dependencies {
			if dep.public {
				visit(dep.unit)
			}
		}
	}
	visit(u)
	return inputs.unique()
}

// cABICompilerArgs 以严格的 C17 规则强制包含公开头，
// 根据 producer 选择实现方或消费方的编译接口。
// cABICompilerArgs builds strict C17 flags force-including the public header using either the producer or consumer interface.
func (b executor) cABICompilerArgs(u *unit, producer bool) []string {
	args := append(slices.Clone(b.opt.Tools.CCArgs), "-x", "c", "-std=c17", "-pedantic-errors",
		"-Werror=strict-prototypes", "-include", u.cABI.header)
	// Zig 工具链默认可能启用插桩参数，检查纯头文件签名时关闭以免影响预处理/解析。
	// Disable default Zig sanitizers when checking pure header signatures so preprocessing and parsing stay unaffected.
	if zigToolchain(b.opt.Tools) {
		args = append(args, "-fno-sanitize=all")
	}
	inputs := cABIPublicInterface(u)
	if producer {
		inputs = u.compilerInterface()
	}
	args = inputs.includeFlags(args)
	for _, define := range inputs.defines {
		args = append(args, "-D"+define)
	}
	return args
}

// readCABIHeader 按需创建验证源码。仅扫描依赖时执行预处理，
// 核对签名时让 Clang 输出按前缀筛选的语法树。
// readCABIHeader lazily writes the witness source; it preprocesses only for dependency scanning and dumps a prefix-filtered Clang AST when checking signatures.
func (b executor) readCABIHeader(ctx context.Context, u *unit, witness string, producer bool, depfile string, output io.Writer) error {
	contract := u.cABI
	if _, err := os.Stat(witness); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(witness), 0o700); err != nil {
			return err
		}
		if err := platform.AtomicWrite(witness, 0o600, func(out io.Writer) error {
			_, err := io.WriteString(out, contract.source())
			return err
		}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	args := b.cABICompilerArgs(u, producer)
	if depfile != "" {
		args = append(args, "-MD", "-MF", depfile, "-MT", "kaede-c-abi")
	}
	ast := []string{"-fsyntax-only", "-Xclang", "-ast-dump=json", "-Xclang", "-ast-dump-filter", "-Xclang", contract.prefix()}
	// 仅扫描依赖时跳过 AST 输出，并禁止依赖系统头里的隐藏问题和 __DATE__/__TIME__ 时间宏。
	// Dependency-scan mode skips AST output and rejects hidden system-header issues and __DATE__/__TIME__ macros.
	if output == io.Discard {
		args = append(args, "-E", "-Wsystem-headers", "-Werror=date-time")
	} else if zigToolchain(b.opt.Tools) {
		// Zig 负责选择目标系统根目录并生成依赖文件。它的 C 驱动期望得到编译产物，
		// 因此先预处理，再用前端直接读取预处理结果并输出语法树。
		// Zig selects the target sysroot and emits the depfile; preprocess first because its driver expects a compiled output, then dump the AST with clang frontend directly.
		preprocessed := filepath.Join(b.stage, "c-abi", filepath.Base(filepath.Dir(witness))+".i")
		if err := b.command(ctx, u.dir, b.opt.Tools.CC, append(args, "-E", "-o", preprocessed, witness)); err != nil {
			return cABIHeaderError(ctx, u, err)
		}
		args = append([]string{"clang", "--target=" + b.opt.Tools.Target, "-x", "cpp-output", "-std=c17",
			"-pedantic-errors", "-Wno-gnu-line-marker", "-Werror=strict-prototypes"}, ast...)
		witness = preprocessed
	} else {
		args = append(args, ast...)
	}
	if err := b.commandOutput(ctx, u.dir, b.opt.Tools.CC, append(args, witness), output); err != nil {
		return cABIHeaderError(ctx, u, err)
	}
	return nil
}

// cABIHeaderError 优先保留上下文取消原因，只有实际的头文件检查失败才归类为合约冲突。
// cABIHeaderError preserves context cancellation errors and classifies actual header verification failures as ABI conflicts.
func cABIHeaderError(ctx context.Context, u *unit, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return cABIConflict(u, "C header %q: %v", u.cABI.header, err)
}

// prefix 从合约摘要派生验证声明的专用前缀，供生成源码和筛选语法树共同使用。
// prefix derives a unique identifier prefix from the contract digest shared by witness generation and AST filtering.
func (p *cABIPlan) prefix() string { return "kaede_cabi_witness_" + p.key[:12] + "_" }

// source 为每个导出项生成静态断言和编号类型别名，拒绝宏或非函数，
// 并保留可供解析的类型声明。
// 三元表达式 (1 ? x : x) 会把函数退化为函数指针而保持对象类型为值，再与 &x 比对即可判定导出项必须是函数。
// source emits static assertions and numbered typedefs for each export, rejecting macros and non-functions while preserving parseable types.
// Comparing &(x) against the ternary (1 ? (x) : (x)) proves the export is a function because ternary decays functions to pointers whereas objects stay values.
func (p *cABIPlan) source() string {
	var source strings.Builder
	prefix := p.prefix()
	for i, name := range p.exports {
		fmt.Fprintf(&source, "#ifdef %s\n#error C ABI export %s is a macro\n#endif\n", name, name)
		fmt.Fprintf(&source, "_Static_assert(__builtin_types_compatible_p(__typeof__(&(%s)), __typeof__(1 ? (%s) : (%s))), \"export %s must be a function\");\n", name, name, name, name)
		fmt.Fprintf(&source, "typedef __typeof__(%s) %s%d;\n", name, prefix, i)
	}
	return source.String()
}

// checkCABIHeader 检查公开声明的类型。若编译接口不同，
// 再验证实现方看到的每个签名与消费方一致。
// checkCABIHeader validates public export signatures and, when interfaces differ, confirms the implementation view matches every signature.
func (b executor) checkCABIHeader(ctx context.Context, u *unit, witness, depfile string) error {
	var output bytes.Buffer
	if err := b.readCABIHeader(ctx, u, witness, false, depfile, &output); err != nil {
		return err
	}
	public, err := u.cABI.signatures(&output)
	if err != nil {
		return cABIConflict(u, "%v", err)
	}
	if cABIProducerDiffers(u) {
		output.Reset()
		if err := mergeCABIProducerReads(depfile, func(producer string) error {
			return b.readCABIHeader(ctx, u, witness, true, producer, &output)
		}); err != nil {
			return err
		}
		producer, err := u.cABI.signatures(&output)
		if err != nil {
			return cABIConflict(u, "%v", err)
		}
		for _, name := range u.cABI.exports {
			if !slices.Equal(producer[name], public[name]) {
				return cABIConflict(u, "public and implementation headers give %q different C signatures", name)
			}
		}
	}
	return nil
}

// cABIProducerDiffers 比较两侧有序的查找目录和宏定义，
// 任何一项不同都可能改变头文件的条件声明。
// cABIProducerDiffers compares ordered include directories and defines between public and producer interfaces because any difference may alter conditional declarations.
func cABIProducerDiffers(u *unit) bool {
	public, producer := cABIPublicInterface(u), u.compilerInterface()
	return !slices.Equal(public.local, producer.local) || !slices.Equal(public.system, producer.system) ||
		!slices.Equal(public.defines, producer.defines)
}

// mergeCABIProducerReads 单独收集实现方读到的头文件，与公开接口的依赖合并，
// 防止任一侧变化时误用缓存。
// mergeCABIProducerReads collects headers read by the implementation interface separately and merges them into the public depfile so changes on either side invalidate the cache.
func mergeCABIProducerReads(depfile string, read func(string) error) error {
	if depfile == "" {
		return read("")
	}
	producer := depfile + ".producer"
	defer os.Remove(producer)
	if err := read(producer); err != nil {
		return err
	}
	publicReads, err := os.ReadFile(depfile)
	if err != nil {
		return err
	}
	producerReads, err := os.ReadFile(producer)
	if err != nil {
		return err
	}
	reads, found := bytes.CutPrefix(producerReads, []byte("kaede-c-abi:"))
	if !found {
		return fmt.Errorf("invalid C ABI implementation depfile")
	}
	// 两次读取共用一条依赖规则，只移除第二个目标前缀，保留编译器对路径的转义。
	// Merge both reads into one dependency rule, stripping only the second target prefix while keeping compiler path escaping intact.
	combined := append(bytes.TrimRight(publicReads, "\r\n"), ' ')
	combined = append(combined, reads...)
	return os.WriteFile(depfile, combined, 0o600)
}

// abiAST 只接收判定 C 函数原型、调用约定及参数类型所需的 Clang 语法树字段。
// abiAST decodes only the Clang JSON AST fields required to verify C function prototypes, calling conventions, and parameter types.
type abiAST struct {
	Kind, Name, CC, Qualifiers string
	Variadic                   bool
	Type                       struct{ QualType string }
	Inner                      []abiAST
}

// signatures 按合约顺序找回类型别名，要求非变参的 cdecl 原型。每个签名的首项是返回类型，
// 后面依次为参数。
// signatures recovers witness typedefs in contract order and requires nonvariadic cdecl prototypes. Each slice starts with the return type followed by parameters.
func (p *cABIPlan) signatures(source io.Reader) (map[string][]string, error) {
	declarations := make(map[string]abiAST, len(p.exports))
	decoder := json.NewDecoder(source)
	for decoder.More() {
		var node abiAST
		if err := decoder.Decode(&node); err != nil {
			return nil, fmt.Errorf("read C header witness: %w", err)
		}
		declarations[node.Name] = node
	}
	result := make(map[string][]string, len(p.exports))
	for i, name := range p.exports {
		node := declarations[fmt.Sprintf("%s%d", p.prefix(), i)].unwrap()
		if node.Kind != "FunctionProtoType" || node.CC != "cdecl" || node.Variadic || len(node.Inner) == 0 {
			return nil, fmt.Errorf("export %q needs a nonvariadic C function prototype with the default calling convention", name)
		}
		for _, argument := range node.Inner {
			typ, ok := argument.valueType(false)
			if !ok {
				return nil, fmt.Errorf("export %q uses unsupported C ABI type %q; use C scalars, buffers or opaque handles", name, argument.Type.QualType)
			}
			result[name] = append(result[name], typ)
		}
	}
	// 对有所有权约定的接口，释放函数必须只接收分配函数返回的同型指针，并且没有返回值。
	// For paired allocator/release exports, the release function must take only the exact pointer type returned by the allocator and return void.
	for _, allocate := range p.exports {
		release, found := p.release[allocate]
		if !found {
			continue
		}
		produces, consumes := result[allocate][0], result[release]
		if !strings.HasPrefix(produces, "*") || len(consumes) != 2 || consumes[0] != "void" || consumes[1] != produces {
			return nil, fmt.Errorf("release %q must take the pointer returned by %q as its only argument and return void", release, allocate)
		}
	}
	return result, nil
}

// unwrap 穿过类型别名、括号和编译器调整节点，保留影响 ABI 的实际类型层级。
// unwrap peels typedef, paren, and compiler-adjustment AST nodes to expose ABI-relevant type layers.
func (n abiAST) unwrap() abiAST {
	for len(n.Inner) != 0 {
		switch n.Kind {
		case "TypedefDecl", "TypedefType", "TypeOfExprType", "ElaboratedType", "ParenType", "DecayedType", "AdjustedType":
			n = n.Inner[len(n.Inner)-1]
		default:
			return n
		}
	}
	return n
}

// valueType 递归编码标量、枚举、指针和限定符。
// indirect 为真表示当前处于指针目标内部，记录类型（struct/union）仅在间接访问时允许跨 ABI 边界传递。
// valueType recursively encodes scalars, enums, pointers, and qualifiers.
// When indirect is true (behind a pointer), record types (struct/union) are allowed across the ABI boundary.
func (n abiAST) valueType(indirect bool) (string, bool) {
	n = n.unwrap()
	switch n.Kind {
	case "BuiltinType", "EnumType":
		return n.Type.QualType, true
	case "RecordType":
		return n.Type.QualType, indirect
	case "PointerType":
		if len(n.Inner) == 1 {
			child, ok := n.Inner[0].valueType(true)
			return "*" + child, ok
		}
	case "QualType":
		if len(n.Inner) == 1 {
			child, ok := n.Inner[0].valueType(indirect)
			return n.Qualifiers + " " + child, ok
		}
	}
	return "", false
}
