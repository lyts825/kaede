// generator_builtin.go 实现内置的声明式代码生成器：将二进制输入嵌入为 C 字节数组头文件，
// 以及对模板文件执行单次变量替换。
// generator_builtin.go implements built-in declarative code generators that embed binary inputs
// as C byte-array headers and perform single-pass variable substitution on template files.

package build

import (
	"fmt"
	"strings"

	"kaede/internal/model"
)

// renderEmbedded 将输入逐字节展开成 C 数组，按输出名与符号生成防重宏。
// 空输入仍提供有效数组，长度为零。
// renderEmbedded expands input bytes into a C array with an include guard derived from the
// output path and symbol name. Empty inputs still emit a valid array with size zero.
func renderEmbedded(generator model.Generator, input []byte) ([]byte, error) {
	// 每字节格式化为 "0xNN, " 占 6 字节，提前按 maxGeneratorFile/6 限制原始输入大小。
	// Each byte formats as "0xNN, " (6 bytes), so cap the raw input at maxGeneratorFile/6 upfront.
	if len(input) > maxGeneratorFile/6 {
		return nil, fmt.Errorf("embed input exceeds %d bytes", maxGeneratorFile/6)
	}
	guard := "KAEDE_EMBED_" + strings.ToUpper(digest(generator.Outputs[0] + "\x00" + generator.Symbol)[:24])
	var result strings.Builder
	fmt.Fprintf(&result, "#ifndef %s\n#define %s\n\n#include <stddef.h>\n\nstatic const unsigned char %s[] = {\n", guard, guard, generator.Symbol)
	// 标准 C 不允许零长数组，空输入写入占位字节 0x00，但 <symbol>_size 仍为 0。
	// Standard C forbids zero-length arrays; emit a placeholder 0x00 byte while keeping
	// <symbol>_size equal to 0.
	if len(input) == 0 {
		result.WriteString("    0x00,\n")
	}
	for i, value := range input {
		if i%12 == 0 {
			result.WriteString("    ")
		}
		fmt.Fprintf(&result, "0x%02x,", value)
		if i%12 == 11 || i == len(input)-1 {
			result.WriteByte('\n')
		} else {
			result.WriteByte(' ')
		}
	}
	fmt.Fprintf(&result, "};\nstatic const size_t %s_size = %d;\n\n#endif\n", generator.Symbol, len(input))
	return []byte(result.String()), nil
}

// renderGeneratorTemplate 将 CRLF 规范为 LF，单次替换模板变量。未知变量立即报错，
// 写入替换值和尾部前分别检查大小。
// renderGeneratorTemplate normalizes CRLF to LF and substitutes template variables in a single
// pass. Unknown variables fail immediately, and output size is checked before appending each
// replacement and the trailing slice.
func renderGeneratorTemplate(input []byte, variables map[string]string) ([]byte, error) {
	if strings.ContainsRune(string(input), 0) {
		return nil, fmt.Errorf("template contains a NUL byte")
	}
	var result strings.Builder
	contents := strings.ReplaceAll(string(input), "\r\n", "\n")
	start := 0
	// 基于原文单次扫描拼接结果，避免替换值中的 @VAR@ 标记被二次展开。
	// Scan the original text once when assembling the output so @VAR@ markers inside replacement
	// values are not expanded a second time.
	for _, token := range templateVariable.FindAllStringIndex(contents, -1) {
		name := contents[token[0]+1 : token[1]-1]
		value, exists := variables[name]
		if !exists {
			return nil, fmt.Errorf("unknown template variable %q", name)
		}
		if result.Len()+token[0]-start+len(value) > maxGeneratorFile {
			return nil, fmt.Errorf("generated template exceeds %d bytes", maxGeneratorFile)
		}
		result.WriteString(contents[start:token[0]])
		result.WriteString(value)
		start = token[1]
	}
	if result.Len()+len(contents)-start > maxGeneratorFile {
		return nil, fmt.Errorf("generated template exceeds %d bytes", maxGeneratorFile)
	}
	result.WriteString(contents[start:])
	return []byte(result.String()), nil
}
