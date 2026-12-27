package cli

import (
	"cmp"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"kaede/internal/build"
	"kaede/internal/model"
)

var objectDefine = regexp.MustCompile("^[a-zA-Z_][a-zA-Z_0-9]*$")

// Do not consume another switch as the value of -I, /Fo, etc. A Unix
// absolute path can start with an uppercase letter (for example /Data/src).
func objectSwitch(v string) bool {
	if v == "" || strings.HasPrefix(v, "-") {
		return true
	}
	switch v {
	case "/c", "/nologo", "/TC", "/TP", "/Od", "/O1", "/O2", "/W3", "/W4", "/WX", "/Z7":
		return true
	}
	return strings.HasPrefix(v, "/std:") || strings.HasPrefix(v, "/Fo") ||
		(strings.HasPrefix(v, "/I") || strings.HasPrefix(v, "/D")) && !strings.Contains(v[2:], "/")
}

// normalizeObjectFlags accepts only options with a known mapping. In particular,
// a linker script, plugin, response file or arbitrary -Xclang payload is never
// passed through to a compiler. Kaede still parses its own options as usual.
func normalizeObjectFlags(cmd command, args []string) (options, build.ObjectOptions, error) {
	var req build.ObjectOptions
	var common []string
	var literal []string
	macroNames := make(map[string]bool)
	set := func(key string, field *string, value string) error {
		if *field != "" && *field != value {
			return usageError("冲突的%s选项 %s 和 %s", key, *field, value)
		}
		*field = value
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			literal = args[i+1:]
			break
		}
		var err error
		switch {
		case filepath.IsAbs(a) && isScriptPath(a):
			common = append(common, a)
		case a == "-c", a == "/c", a == "/nologo":
			// compile always stops before linking.
		case a == "-o", a == "-t", a == "--output", a == "--backend", a == "--compiler", a == "--edition", a == "--cache-dir", a == "--target":
			common = append(common, a)
			if i+1 == len(args) || objectSwitch(args[i+1]) {
				return options{}, req, usageError("%s 需要参数", a)
			}
			i++
			common = append(common, args[i])
		case strings.HasPrefix(a, "-std="), strings.HasPrefix(a, "/std:"):
			common = append(common, "--edition="+a[5:])
		case strings.HasPrefix(a, "/Fo"):
			v := strings.TrimPrefix(a[3:], ":")
			if v == "" {
				if i+1 == len(args) || objectSwitch(args[i+1]) {
					return options{}, req, usageError("/Fo 需要路径")
				}
				i++
				v = args[i]
			}
			common = append(common, "--output="+v)
		case a == "-x", a == "/TC", a == "/TP":
			language := "c"
			if a == "-x" {
				if i+1 == len(args) || args[i+1] != "c" && args[i+1] != "c++" {
					return options{}, req, usageError("-x 需要 c 或 c++")
				}
				i++
				language = args[i]
			} else if a == "/TP" {
				language = "c++"
			}
			err = set("语言", &req.Language, language)
		case a == "-O0", a == "-O1", a == "-O2", a == "-O3", a == "-Os", a == "-Og", a == "-Oz", a == "/O1", a == "/O2", a == "/Od":
			err = set("优化", &req.Optimization, strings.Replace(a[2:], "d", "0", 1))
		case a == "-g", a == "/Z7":
			req.DebugInfo = "full"
		case a == "-Wall", a == "/W3":
			if req.Warnings == "" {
				req.Warnings = "all"
			}
		case a == "-Wextra", a == "/W4":
			req.Warnings = "extra"
		case a == "-Werror", a == "/WX":
			req.WarningsAsErrors = true
		case strings.HasPrefix(a, "-D"), strings.HasPrefix(a, "/D"), strings.HasPrefix(a, "-I"), strings.HasPrefix(a, "/I"):
			v := a[2:]
			if v == "" && i+1 < len(args) && !objectSwitch(args[i+1]) {
				i++
				v = args[i]
			}
			if v == "" || strings.ContainsFunc(v, unicode.IsControl) {
				return options{}, req, usageError("%s 需要有效参数", a[:2])
			}
			if a[1] == 'D' {
				name, _, _ := strings.Cut(v, "=")
				if !objectDefine.MatchString(name) {
					return options{}, req, usageError("无效的宏定义 %q", v)
				}
				if macroNames[name] {
					return options{}, req, usageError("宏 %s 重复定义", name)
				}
				macroNames[name] = true
				req.Defines = append(req.Defines, v)
			} else {
				dir, e := filepath.Abs(v)
				if e != nil {
					return options{}, req, e
				}
				req.Includes = append(req.Includes, dir)
			}
		default:
			common = append(common, a)
		}
		if err != nil {
			return options{}, req, err
		}
	}
	o, err := parse(cmd, common)
	if err != nil || o.help {
		return o, req, err
	}
	o.positional = append(o.positional, literal...)
	if o.values["check-only"] != "" {
		o.values["memory-safe"] = "true"
		if o.values["output"] != "" {
			return o, req, usageError("--check-only 不生成目标文件，不能指定 -o 或 /Fo")
		}
		if len(o.positional) > 1 && (req.Language != "" || o.values["edition"] != "") {
			return o, req, usageError("联合检查根据每个文件的扩展名选择语言，不支持统一指定 -x 或语言标准")
		}
		for _, path := range o.positional {
			if !isScriptPath(path) {
				return o, req, usageError("无法检查源文件 %q，请提供 C/C++ 源文件", path)
			}
		}
	} else if len(o.positional) > 1 {
		return o, req, usageError("生成目标文件时每次只接收一个源文件，联合检查请使用 --check-only")
	}
	if len(o.positional) == 0 || !isScriptPath(o.positional[0]) {
		return o, req, usageError("compile 每次只接收一个 .c、.C、.cc、.cpp、.cxx 或 .c++ 源文件")
	}
	if strings.HasSuffix(o.values["output"], "/") || strings.HasSuffix(o.values["output"], "\\") {
		return o, req, usageError("请指定目标文件名，不能只指定目录")
	}
	req.Source, err = filepath.Abs(o.positional[0])
	if err != nil {
		return o, req, err
	}
	if req.Language == "" {
		req.Language = "c++"
		if filepath.Ext(req.Source) == ".c" {
			req.Language = "c"
		}
	}
	if req.Language == "c++" {
		req.Standard = cmp.Or(o.values["edition"], "c++20")
		if model.CXXLevel(req.Standard) < 2011 {
			return o, req, usageError("不支持的 C++ 标准 %q", req.Standard)
		}
	} else {
		req.Standard = cmp.Or(o.values["edition"], "c17")
		switch req.Standard {
		case "c99", "c11", "c17", "c23":
		default:
			return o, req, usageError("不支持的 C 标准 %q", req.Standard)
		}
	}
	switch o.values["backend"] {
	case "", "auto", "builtin", "native":
	default:
		return o, req, usageError("--backend 需要 auto、builtin 或 native")
	}
	if o.values["memory-safe"] != "" {
		if o.values["backend"] == "native" || o.values["compiler"] != "" {
			return o, req, usageError("单文件 --memory-safe 不能与 --backend native 或 --compiler 同用")
		}
		if reason := objectNativeReason(req); reason != "" {
			return o, req, usageError("--memory-safe 不支持这些选项（%s）", reason)
		}
	}
	if o.values["backend"] == "builtin" && o.values["compiler"] != "" {
		return o, req, usageError("--backend builtin 与 --compiler 不能同时使用")
	}
	return o, req, nil
}

func objectNativeReason(req build.ObjectOptions) string {
	switch {
	case len(req.Includes)+len(req.Defines) > 0:
		return "指定了预处理选项"
	case req.Warnings != "" || req.WarningsAsErrors:
		return "指定了外部编译器诊断选项"
	case req.DebugInfo != "":
		return "需要调试信息"
	case req.Optimization != "" && req.Optimization != "0":
		return fmt.Sprintf("指定了外部优化级别 -O%s", req.Optimization)
	}
	return ""
}
