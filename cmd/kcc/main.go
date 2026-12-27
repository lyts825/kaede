// Command kcc performs strict, compile-time memory checks on a set of C/C++
// files. It never launches a compiler, links a program or runs user code.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"kaede/internal/kcc"
	"kaede/internal/kcc/input"
	"kaede/internal/platform"
	"kaede/internal/version"
)

const help = `用法  kcc [--target 目标] [--json | --quiet] 文件.c [文件.cpp ...]
      kcc --version

联合检查所列 C/C++ 源文件中的内存访问。请同时提供被调用函数的定义。
默认启用严格检查，不生成目标文件，不执行程序。
目标可选 x86_64-w64-windows-gnu、x86_64-pc-windows-msvc、
x86_64-unknown-linux-gnu 或 wasm32-wasip1。
`

type report struct {
	Version  string   `json:"version"`
	Compiler string   `json:"compiler"`
	Backend  string   `json:"backend"`
	Target   string   `json:"target"`
	Sources  []string `json:"sources,omitempty"`
	Checked  bool     `json:"memory_checked"`
	Code     string   `json:"code,omitempty"`
	Error    string   `json:"error,omitempty"`
}

func main() {
	args := os.Args[1:]
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			fmt.Print(help)
			return
		case "--version", "version":
			fmt.Println("kcc", version.String())
			return
		}
	}
	var names []string
	var structured, quiet bool
	var target string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			names = append(names, args[i+1:]...)
			i = len(args)
		case arg == "--json":
			structured = true
		case arg == "--quiet" || arg == "-q":
			quiet = true
		case arg == "--check-only" || arg == "--memory-safe":
			// Both are always enabled.
		case arg == "--target" || strings.HasPrefix(arg, "--target="):
			if target != "" {
				usage("只能指定一个目标平台")
			}
			if arg == "--target" {
				i++
				if i < len(args) {
					target = args[i]
				}
			} else {
				target = strings.TrimPrefix(arg, "--target=")
			}
			if target == "" || strings.HasPrefix(target, "-") {
				usage("--target 需要目标平台")
			}
		case strings.HasPrefix(arg, "-"):
			usage("不支持选项 " + arg)
		default:
			names = append(names, arg)
		}
	}
	if len(names) == 0 {
		usage("请提供 C/C++ 源文件")
	}
	if structured && quiet {
		usage("--json 和 --quiet 不能同时使用")
	}
	if target == "" {
		target = platform.HostTarget()
		if target == "" {
			usage("请用 --target 指定目标平台")
		}
	}

	r := report{Version: version.String(), Compiler: "kcc", Backend: "analysis", Target: target}
	sources, err := input.Program(context.Background(), names, "")
	if err == nil {
		for _, src := range sources {
			r.Sources = append(r.Sources, src.Name)
		}
		err = kcc.CheckProgram(sources, target)
	}
	r.Checked = err == nil
	if err != nil {
		r.Error = err.Error()
		switch {
		case errors.Is(err, kcc.ErrMemorySafety):
			r.Code = kcc.ErrMemorySafety.Error()
		case errors.Is(err, kcc.ErrUnsupported):
			r.Code = kcc.ErrUnsupported.Error()
		default:
			r.Code = "INPUT_ERROR"
		}
	}
	if structured {
		if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	} else if err != nil {
		fmt.Fprintln(os.Stderr, err)
	} else if !quiet {
		fmt.Printf("KCC 内存检查通过  %s  %d 个源文件\n", r.Target, len(sources))
	}
	if err != nil {
		os.Exit(1)
	}
}

func usage(message string) {
	fmt.Fprintln(os.Stderr, message)
	fmt.Fprint(os.Stderr, help)
	os.Exit(2)
}
