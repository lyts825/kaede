// cabi.go 定义 C ABI 契约模型及构建前的声明校验规则。
// Defines the C ABI contract model and pre-build declaration validation rules.

package model

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// CABIContract 描述对外的 C 头文件、导出函数和句柄归属。
// Release 按分配函数名查找配套释放函数。
//
// CABIContract describes the public C header, exported functions, and handle ownership.
// Release maps each allocation function name to its paired release function name.
type CABIContract struct {
	// Header 为对外公开的单个便携式 .h 相对路径，必须出现在 public-headers 或 public-header-map 中。
	// Header is the single portable relative .h path exposed via public-headers or public-header-map.
	Header string `toml:"header"`
	// Exports 列出该目标对外导出的 C 函数符号名，不可为空且不得重复。
	// Exports lists the C function symbol names exported by this target; must be nonempty and unique.
	Exports []string `toml:"exports"`
	// Ownership 指定句柄所有权约定："borrowed"（调用方不负责释放）或 "paired"（需成对调用释放函数）。
	// Ownership specifies handle ownership: "borrowed" (caller does not free) or "paired" (caller calls paired release).
	Ownership string `toml:"ownership"`
	// Release 仅在 Ownership 为 "paired" 时使用，键为分配函数名，值为对应的释放函数名，两者均须在 Exports 中。
	// Release is used only when Ownership is "paired", mapping allocation functions to release functions; both must appear in Exports.
	Release map[string]string `toml:"release"`
}

// cSymbol 限制 C 接口的符号名只能使用可直接写入声明的标识符（ASCII 字母或下划线开头，后接字母、数字或下划线）。
// cSymbol restricts C interface symbol names to valid identifiers usable directly in declarations.
var cSymbol = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateCABI 在选取运行库前校验 C 接口声明，确认头文件公开、导出名唯一且所有权约定完整。
// 此处只检查声明，实际导出符号由构建阶段核对。
//
// ValidateCABI validates the C interface declaration before runtime selection, ensuring
// the header is public, exports are unique, and ownership rules are complete. Only the
// declaration is checked here; actual exported symbols are verified during the build.
func ValidateCABI(abi string, target Target) error {
	contract := target.CABI
	if contract == nil {
		return nil
	}
	fail := func(format string, args ...any) error {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: targets.%s.c-abi: %s", target.Name, fmt.Sprintf(format, args...))
	}
	// 仅当包/配方声明为纯 C ABI 且目标是可导出动态符号的 sharedlib 或通用 lib 时才允许声明 c-abi 契约。
	// Allow c-abi contracts only when the package/port declares a C ABI and the target is a sharedlib or generic lib.
	if abi != "c" || target.Kind != "sharedlib" && target.Kind != "lib" {
		return fail("requires package.abi or port.abi = %q and a sharedlib or lib target", "c")
	}
	// 头文件必须为单个规范化相对 .h 文件，并拒绝换行符防止破坏生成的代码或诊断文本。
	// Require a single clean relative .h header without newlines that could corrupt generated code or diagnostics.
	header := contract.Header
	if err := validatePaths("header", []string{header}, false); err != nil {
		return fail("%v", err)
	}
	if path.Clean(header) != header || path.Ext(header) != ".h" || strings.ContainsAny(header, "\r\n") {
		return fail("header %q must name one portable .h file", header)
	}
	// 确认该头文件确实对外公开：位于 public-headers 某个目录（含 "."）下，或出现在 public-header-map 的源文件值中。
	// Confirm the header is actually public: under a public-headers directory (including ".") or listed as a public-header-map source.
	public := false
	for _, dir := range target.PublicHeaders {
		dir = path.Clean(dir)
		public = public || dir == "." || strings.HasPrefix(header, dir+"/")
	}
	for _, mapped := range target.PublicHeaderMap {
		public = public || mapped == header
	}
	if !public {
		return fail("header %q must be in public-headers", header)
	}
	// 校验导出列表非空、标识符语法合法且无重复符号。
	// Ensure exports are nonempty, syntactically valid C identifiers, and free of duplicates.
	if len(contract.Exports) == 0 {
		return fail("exports must list the public C function names")
	}
	exports := make(map[string]bool, len(contract.Exports))
	for _, name := range contract.Exports {
		if !cSymbol.MatchString(name) || exports[name] {
			return fail("invalid or repeated export %q", name)
		}
		exports[name] = true
	}
	// 借用的句柄不交给消费方释放。成对管理时，分配和释放必须指向两个不同的公开函数；
	// 按排序后的键遍历以保持报错顺序稳定。
	// Borrowed handles are not freed by consumers. Paired ownership requires distinct exported
	// allocate/release functions, iterating sorted keys for deterministic error ordering.
	switch contract.Ownership {
	case "borrowed":
		if len(contract.Release) != 0 {
			return fail("borrowed ownership cannot declare release functions")
		}
	case "paired":
		if len(contract.Release) == 0 {
			return fail("paired ownership requires at least one allocation/release pair")
		}
		for _, allocate := range sortedKeys(contract.Release) {
			release := contract.Release[allocate]
			if allocate == release || !exports[allocate] || !exports[release] {
				return fail("allocation %q and release %q must be distinct exported functions", allocate, release)
			}
		}
	default:
		return fail("ownership must be borrowed or paired")
	}
	return nil
}
