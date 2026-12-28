// 本文件实现基于 LLVM 中间表示的静态配置探测源码生成、结果解析与数值校验。
// This file implements source generation, LLVM IR result parsing, and value validation
// for static configuration probes.

package build

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/model"
)

// staticProbe 判断能否从目标数据布局或编译期常量得到结果，无需链接或运行程序。
// staticProbe reports whether a probe kind can be answered from the target data layout
// or a compile-time constant without linking or running target code.
func staticProbe(kind string) bool {
	return kind == "sizeof" || kind == "endian" || kind == "define"
}

// staticProbeSource 将类型大小或宏存在性编码为保留的全局常量，
// 字节序探测只需要目标数据布局。
// staticProbeSource encodes a type size or macro presence check into a retained global constant;
// endian probes need only the emitted LLVM target datalayout.
func staticProbeSource(probe model.Probe, marker string) string {
	var source strings.Builder
	if probe.Header != "" {
		fmt.Fprintf(&source, "#include <%s>\n", probe.Header)
	}
	if probe.Kind == "endian" {
		return source.String()
	}
	if probe.Kind == "sizeof" {
		fmt.Fprintf(&source, "typedef %s %s_type;\n", strings.TrimSpace(probe.Type), marker)
	}
	if probe.Language == "c++" {
		source.WriteString("extern \"C\" {\nextern ")
	}
	fmt.Fprintf(&source, "const unsigned long long %s __attribute__((used)) =\n", staticProbeSymbol(marker))
	if probe.Kind == "sizeof" {
		fmt.Fprintf(&source, "sizeof(%s_type)\n", marker)
	} else {
		fmt.Fprintf(&source, "#ifdef %s\n1\n#else\n0\n#endif\n", probe.Symbol)
	}
	source.WriteString(";\n")
	if probe.Language == "c++" {
		source.WriteString("}\n")
	}
	return source.String()
}

// staticProbeSymbol 给每个探测的常量加专用后缀，便于在中间表示里精确定位。
// staticProbeSymbol appends a dedicated suffix to a probe marker so its constant symbol
// can be located unambiguously in LLVM IR.
func staticProbeSymbol(marker string) string { return marker + "_value" }

// readStaticProbeResult 解析 LLVM 数据布局的大小端标志或具名 i64 常量。
// 缺少记录或格式错误时不推测默认值。
// readStaticProbeResult extracts the endianness marker from the LLVM datalayout or the named i64 constant.
// It fails instead of guessing a default when the record is missing or malformed.
func readStaticProbeResult(probe model.Probe, marker, ir string) (string, error) {
	key := "@" + staticProbeSymbol(marker) + " = "
	if probe.Kind == "endian" {
		key = "target datalayout = "
	}
	for line := range strings.SplitSeq(ir, "\n") {
		value, ok := strings.CutPrefix(line, key)
		if !ok {
			continue
		}
		if probe.Kind == "endian" {
			// LLVM datalayout 首段为 "e"（小端）或 "E"（大端），其后以 "-" 分隔其余布局规格。
			// The first segment of LLVM datalayout is "e" (little-endian) or "E" (big-endian), followed by "-".
			layout, err := strconv.Unquote(strings.TrimSpace(value))
			order, _, _ := strings.Cut(layout, "-")
			if err != nil || (order != "e" && order != "E") {
				return "", fmt.Errorf("invalid LLVM data layout %q", value)
			}
			if (order == "e") == (probe.ByteOrder == "little") {
				return "1", nil
			}
			return "0", nil
		}
		// 在全局定义行中定位 "constant i64 <value>"，去掉尾随逗号后校验数值格式。
		// Locate "constant i64 <value>" on the global definition line, trim any trailing comma, and validate it.
		fields := strings.Fields(value)
		at := slices.Index(fields, "constant")
		if at >= 0 && at+2 < len(fields) && fields[at+1] == "i64" {
			result := strings.TrimSuffix(fields[at+2], ",")
			if validProbeResult(probe.Kind, result) {
				return result, nil
			}
		}
		return "", fmt.Errorf("invalid LLVM probe constant %q", value)
	}
	return "", fmt.Errorf("LLVM probe output is missing %s", strings.TrimSpace(key))
}

// validProbeResult 要求布尔结果严格为零或一，sizeof 结果须为无前导零的正十进制整数。
// validProbeResult requires boolean results to be strictly "0" or "1",
// and sizeof results to be canonical positive base-10 integers without leading zeros.
func validProbeResult(kind, value string) bool {
	if kind != "sizeof" {
		return value == "0" || value == "1"
	}
	n, err := strconv.ParseUint(value, 10, 64)
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == value
}
