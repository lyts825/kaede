// binary_abi.go 定义预编译 SDK 组件的二进制 ABI 兼容性记录与不匹配诊断类型。
// Defines binary ABI compatibility records and mismatch diagnostics for prebuilt SDK components.

package model

import "fmt"

// BinaryABI 记录编译后的 SDK 组件与消费方需要核对的兼容条件，
// 包括目标平台、运行库、编译开关和可能影响标准库对象布局的宏。
//
// BinaryABI records the compatibility conditions that a compiled SDK component and its
// consumer must match, including target triple, runtime, compiler flags, and macros
// that can affect standard library object layout.
type BinaryABI struct {
	// Target 为目标平台三元组。
	// Target is the target platform triple.
	Target string `json:"target"`
	// Toolchain 为工具链 ABI 标识。
	// Toolchain identifies the toolchain ABI.
	Toolchain string `json:"toolchain_abi"`
	// Runtime 为 C++ 运行库链接方式；C 接口边界或无 C++ 依赖时可为空。
	// Runtime is the C++ runtime linkage mode; may be empty across a C ABI boundary or without C++ dependencies.
	Runtime string `json:"cxx_runtime,omitempty"`
	// CABI 标记组件是否仅暴露稳定的 C ABI 边界。
	// CABI indicates whether the component exposes only a stable C ABI boundary.
	CABI bool `json:"c_abi_boundary"`
	// Linkage 为库目标的链接类型（如 static 或 shared）。
	// Linkage is the library target linkage kind (such as static or shared).
	Linkage string `json:"linkage"`
	// Exceptions 表示编译时是否启用了 C++ 异常。
	// Exceptions reports whether C++ exceptions were enabled during compilation.
	Exceptions bool `json:"exceptions"`
	// RTTI 表示编译时是否启用了运行时类型信息。
	// RTTI reports whether runtime type information (RTTI) was enabled during compilation.
	RTTI bool `json:"rtti"`
	// Sanitize 为启用的检测器列表（如 address、undefined）。
	// Sanitize lists enabled sanitizers (such as address or undefined).
	Sanitize []string `json:"sanitize,omitempty"`
	// CXXStandard 为编译时采用的 C++ 语言标准。
	// CXXStandard is the C++ language standard used during compilation.
	CXXStandard string `json:"cxx_standard,omitempty"`
	// STLMacros 记录影响标准库实现或对象布局的宏取值（如迭代器调试宏）。
	// STLMacros records macro values that affect standard library implementation or layout (such as iterator debug macros).
	STLMacros map[string]string `json:"stl_macros,omitempty"`
	// CRT 为 Windows MSVC 场景下的 C 运行库选项（如 MT、MD、MDd）。
	// CRT specifies the Windows MSVC C runtime option (such as MT, MD, or MDd).
	CRT string `json:"crt,omitempty"`
}

// PrebuiltMismatch 保留不兼容的组件、字段及两端的实际值，结构化诊断可直接展示差异。
//
// PrebuiltMismatch retains the incompatible component, field, and values from both sides
// so structured diagnostics can display the exact difference.
type PrebuiltMismatch struct {
	// Component 为发生 ABI 不兼容的组件名称。
	// Component is the name of the incompatible component.
	Component string `json:"component"`
	// Field 为不匹配的 ABI 字段名。
	// Field is the name of the mismatched ABI field.
	Field string `json:"field"`
	// Expected 为消费方或本次构建期望的取值。
	// Expected is the value expected by the consumer or current build.
	Expected any `json:"expected"`
	// Actual 为预编译 SDK 组件实际记录的取值。
	// Actual is the value recorded by the prebuilt SDK component.
	Actual any `json:"actual"`
}

// Error 使用固定错误码，便于命令行分类，同时保留可读的预期值与实际值。
//
// Error formats a fixed error code for CLI classification while preserving readable
// expected and actual values.
func (e *PrebuiltMismatch) Error() string {
	return fmt.Sprintf("PREBUILT_INCOMPATIBLE: %s %s: expected %v, got %v", e.Component, e.Field, e.Expected, e.Actual)
}
