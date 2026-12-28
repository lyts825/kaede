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
			return usageError("conflicting %s options %s and %s", key, *field, value)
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
				return options{}, req, usageError("%s requires an argument", a)
			}
			i++
			common = append(common, args[i])
		case strings.HasPrefix(a, "-std="), strings.HasPrefix(a, "/std:"):
			common = append(common, "--edition="+a[5:])
		case strings.HasPrefix(a, "/Fo"):
			v := strings.TrimPrefix(a[3:], ":")
			if v == "" {
				if i+1 == len(args) || objectSwitch(args[i+1]) {
					return options{}, req, usageError("/Fo requires a path")
				}
				i++
				v = args[i]
			}
			common = append(common, "--output="+v)
		case a == "-x", a == "/TC", a == "/TP":
			language := "c"
			if a == "-x" {
				if i+1 == len(args) || args[i+1] != "c" && args[i+1] != "c++" {
					return options{}, req, usageError("-x requires c or c++")
				}
				i++
				language = args[i]
			} else if a == "/TP" {
				language = "c++"
			}
			err = set("language", &req.Language, language)
		case a == "-O0", a == "-O1", a == "-O2", a == "-O3", a == "-Os", a == "-Og", a == "-Oz", a == "/O1", a == "/O2", a == "/Od":
			err = set("optimization", &req.Optimization, strings.Replace(a[2:], "d", "0", 1))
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
				return options{}, req, usageError("%s requires a valid argument", a[:2])
			}
			if a[1] == 'D' {
				name, _, _ := strings.Cut(v, "=")
				if !objectDefine.MatchString(name) {
					return options{}, req, usageError("invalid macro definition %q", v)
				}
				if macroNames[name] {
					return options{}, req, usageError("macro %s is defined more than once", name)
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
			return o, req, usageError("--check-only produces no object file and cannot be used with -o or /Fo")
		}
		if len(o.positional) > 1 && (req.Language != "" || o.values["edition"] != "") {
			return o, req, usageError("combined checking selects the language by file extension. A shared -x option or language standard is unsupported")
		}
		for _, path := range o.positional {
			if !isScriptPath(path) {
				return o, req, usageError("cannot check %q: provide C/C++ source files", path)
			}
		}
	} else if len(o.positional) > 1 {
		return o, req, usageError("object compilation accepts one source file at a time. Use --check-only to check multiple files together")
	}
	if len(o.positional) == 0 || !isScriptPath(o.positional[0]) {
		return o, req, usageError("compile accepts one .c, .C, .cc, .cpp, .cxx, or .c++ source file at a time")
	}
	if strings.HasSuffix(o.values["output"], "/") || strings.HasSuffix(o.values["output"], "\\") {
		return o, req, usageError("specify an object filename, including the filename component")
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
			return o, req, usageError("unsupported C++ standard %q", req.Standard)
		}
	} else {
		req.Standard = cmp.Or(o.values["edition"], "c17")
		switch req.Standard {
		case "c99", "c11", "c17", "c23":
		default:
			return o, req, usageError("unsupported C standard %q", req.Standard)
		}
	}
	switch o.values["backend"] {
	case "", "auto", "builtin", "native":
	default:
		return o, req, usageError("--backend requires auto, builtin, or native")
	}
	if o.values["memory-safe"] != "" {
		if o.values["backend"] == "native" || o.values["compiler"] != "" {
			return o, req, usageError("single-file --memory-safe cannot be used with --backend native or --compiler")
		}
		if reason := objectNativeReason(req); reason != "" {
			return o, req, usageError("--memory-safe does not support these options (%s)", reason)
		}
	}
	if o.values["backend"] == "builtin" && o.values["compiler"] != "" {
		return o, req, usageError("--backend builtin and --compiler cannot be used together")
	}
	return o, req, nil
}

func objectNativeReason(req build.ObjectOptions) string {
	switch {
	case len(req.Includes)+len(req.Defines) > 0:
		return "preprocessor options specified"
	case req.Warnings != "" || req.WarningsAsErrors:
		return "external compiler diagnostic options specified"
	case req.DebugInfo != "":
		return "debug information requested"
	case req.Optimization != "" && req.Optimization != "0":
		return fmt.Sprintf("external optimization level -O%s specified", req.Optimization)
	}
	return ""
}
