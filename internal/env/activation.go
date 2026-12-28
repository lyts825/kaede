// activation.go 生成子进程环境变量映射以及多种 Shell 的交互式激活与退出脚本。
// activation.go builds child-process environment maps and interactive activation/deactivation scripts for supported shells.

package env

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/platform"
)

// BuildChildEnv 为子进程生成环境副本。将当前工具入口放到搜索路径前端，
// 严格隔离时移除宿主编译和包查找覆盖项。
// BuildChildEnv produces an environment copy for a child process, prepending the active environment's
// tool shims to search paths and removing host compiler/package overrides under strict isolation.
//
// 参数 root 为环境根目录，m 为已校验的环境元数据，current 为父进程环境快照，
// runtimePath 指示是否按目标平台补充动态库搜索路径。
// Parameter root is the environment root directory, m is the verified environment metadata,
// current is the parent environment snapshot, and runtimePath controls whether platform runtime
// library search paths are added.
func BuildChildEnv(root string, m envshim.Metadata, current []string, runtimePath bool) []string {
	value := func(name string) string { return envshim.Value(current, name) }
	// 强制将当前环境的编译器、工具链文件与前缀路径置于最前，避免落回宿主默认工具。
	// Force the environment's compilers, toolchain file, and prefix path to the front to avoid falling back to host defaults.
	values := map[string]string{
		"KAEDE_ENV": root,
		"PATH":    envshim.Prepend(filepath.Join(root, "bin"), value("PATH")),
		"CC":      envshim.Program(root, "cc"), "CXX": envshim.Program(root, "c++"), "AR": envshim.Program(root, "ar"),
		"CMAKE_TOOLCHAIN_FILE": filepath.Join(root, "lib", "cmake", "kaede-toolchain.cmake"),
		"CMAKE_PREFIX_PATH":    envshim.Prepend(root, value("CMAKE_PREFIX_PATH")),
	}
	pc := filepath.Join(root, "lib", "pkgconfig")
	var remove []string
	// strict 模式下用 PKG_CONFIG_LIBDIR 替代默认系统路径，并清空 PKG_CONFIG_PATH 与宿主编译变量；
	// inherit 模式仅把环境目录前置到 PKG_CONFIG_PATH，保留宿主搜索能力。
	// In strict mode, replace default system search paths with PKG_CONFIG_LIBDIR and clear PKG_CONFIG_PATH and host compiler variables;
	// in inherit mode, only prepend the environment directory to PKG_CONFIG_PATH while keeping host lookup intact.
	if m.Isolation == "strict" {
		values["PKG_CONFIG_LIBDIR"] = pc
		remove = append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...)
	} else {
		values["PKG_CONFIG_PATH"] = envshim.Prepend(pc, value("PKG_CONFIG_PATH"))
	}
	// 仅当调用方需要运行时路径且环境中确有 Linux 共享库（*.so 或 *.so.*）时才修改动态库搜索顺序。
	// lib 目录不存在或不可读时静默跳过，避免为纯静态/纯头文件环境污染 LD_LIBRARY_PATH。
	// Adjust LD_LIBRARY_PATH only when requested and the environment actually contains Linux shared libraries (*.so or *.so.*).
	// Silently skip missing or unreadable lib directories to avoid polluting LD_LIBRARY_PATH for static or header-only environments.
	if runtimePath && strings.Contains(m.Target, "linux") {
		lib := filepath.Join(root, "lib")
		entries, _ := os.ReadDir(lib)
		for _, entry := range entries {
			if !entry.IsDir() && (strings.HasSuffix(entry.Name(), ".so") || strings.Contains(entry.Name(), ".so.")) {
				values["LD_LIBRARY_PATH"] = envshim.Prepend(lib, value("LD_LIBRARY_PATH"))
				break
			}
		}
	}
	return envshim.UpdateEnvironment(current, values, remove)
}

// activationVars 列出激活时会写入或清除的变量，退出时需一并还原，
// 包括严格模式临时屏蔽的宿主设置。
// 提示符（PS1/PROMPT）在各 Shell 中处理方式不同，不在此列表中统一维护。
// activationVars lists the variables written or cleared during activation so deactivation can restore them,
// including host settings temporarily masked in strict mode.
// Prompt variables (PS1/PROMPT) are handled per shell and are intentionally excluded from this list.
func activationVars(isolation string) []string {
	vars := []string{"KAEDE_ENV", "PATH", "CC", "CXX", "AR", "CMAKE_TOOLCHAIN_FILE", "CMAKE_PREFIX_PATH", "PKG_CONFIG_PATH"}
	if isolation == "strict" {
		vars = append(vars, "PKG_CONFIG_LIBDIR")
		vars = append(vars, envshim.HostVariables...)
	}
	return vars
}

// shellQuote 将值作为 Bash 或 Zsh 的单引号字面量写出，遇到内嵌单引号时切换引用方式。
// shellQuote formats a value as a single-quoted Bash/Zsh literal, escaping embedded single quotes via quote toggling.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

// psQuote 按 PowerShell 的单引号字面量规则把内部单引号写成两个。
// psQuote formats a value as a PowerShell single-quoted literal by doubling embedded single quotes.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// fishQuote 在 fish 的单引号字符串中同时转义反斜杠与单引号，避免路径和提示符被错误解析。
// fishQuote escapes both backslashes and single quotes for fish single-quoted strings so paths and prompts parse safely.
func fishQuote(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

// Activation 按目标 Shell 生成激活脚本。支持的 shell 为 bash、zsh、powershell、fish、cmd，
// 不支持时返回带 USAGE: 前缀的错误。指定 root 时可直接在当前会话求值，
// 留空时由脚本自身位置推导根目录。
// Activation generates an activation script for the target shell (bash, zsh, powershell, fish, or cmd),
// returning a USAGE:-prefixed error for unsupported shells. When root is provided the script targets that
// path directly; when empty it derives the root directory from the script's own location.
func Activation(shell, root string, m envshim.Metadata) (string, error) {
	vars := activationVars(m.Isolation)
	var b strings.Builder
	switch shell {
	case "bash", "zsh":
		// 已激活时先无损还原旧环境变量（保留 deactivate 函数），再重新保存宿主基线，
		// 避免连续激活两个环境时把前一个环境的值误存为原始值。
		// If already active, restore previous variables nondestructively (keeping deactivate) before snapshotting host state,
		// preventing back-to-back activations from recording the prior environment as the baseline.
		b.WriteString("if [ \"${_KAEDE_ACTIVE-}\" = 1 ] && command -v deactivate >/dev/null 2>&1; then deactivate nondestructive; fi\n")
		b.WriteString("deactivate() {\n")
		// 分别记录变量是否存在及原值，退出时才能区分原本未定义和已定义为空串的变量。
		// Track both presence and original value separately so deactivation distinguishes unset variables from empty strings.
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "  if [ \"${_KAEDE_OLD_HAS_%[1]s-}\" = 1 ]; then %[1]s=\"$_KAEDE_OLD_%[1]s\"; export %[1]s; else unset %[1]s; fi\n  unset _KAEDE_OLD_HAS_%[1]s _KAEDE_OLD_%[1]s\n", v)
		}
		b.WriteString("  unset _KAEDE_ACTIVE\n  if [ \"${1-}\" != nondestructive ]; then unset -f deactivate; fi\n}\n")
		for _, v := range append(vars, "PS1") {
			fmt.Fprintf(&b, "if [ \"${%[1]s+x}\" = x ]; then _KAEDE_OLD_HAS_%[1]s=1; _KAEDE_OLD_%[1]s=\"$%[1]s\"; fi\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "KAEDE_ENV=%s\n", shellQuote(root))
		} else {
			// Bash 通过 BASH_SOURCE、Zsh 通过 ${(%):-%N} 取得被 source 的脚本路径；
			// 清空 CDPATH 防止 cd 跳转或回显非预期目录，pwd -P 规范化为物理路径。
			// Bash reads the sourced path via BASH_SOURCE and Zsh via ${(%):-%N};
			// clear CDPATH to avoid unexpected redirects or output from cd, and resolve physical path with pwd -P.
			b.WriteString("if [ -n \"${BASH_VERSION-}\" ]; then _kaede_src=\"${BASH_SOURCE[0]}\"; else _kaede_src=\"${(%):-%N}\"; fi\n")
			b.WriteString("KAEDE_ENV=$(CDPATH= cd -- \"$(dirname -- \"$_kaede_src\")\" && pwd -P)\nunset _kaede_src\n")
		}
		b.WriteString("export KAEDE_ENV\nexport PATH=\"$KAEDE_ENV/bin${PATH:+:$PATH}\"\nexport CC=\"$KAEDE_ENV/bin/cc\" CXX=\"$KAEDE_ENV/bin/c++\" AR=\"$KAEDE_ENV/bin/ar\"\n")
		b.WriteString("export CMAKE_TOOLCHAIN_FILE=\"$KAEDE_ENV/lib/cmake/kaede-toolchain.cmake\"\nexport CMAKE_PREFIX_PATH=\"$KAEDE_ENV${CMAKE_PREFIX_PATH:+:$CMAKE_PREFIX_PATH}\"\n")
		if m.Isolation == "strict" {
			fmt.Fprintf(&b, "export PKG_CONFIG_LIBDIR=\"$KAEDE_ENV/lib/pkgconfig\"\nunset PKG_CONFIG_PATH %s\n", strings.Join(envshim.HostVariables, " "))
		} else {
			b.WriteString("export PKG_CONFIG_PATH=\"$KAEDE_ENV/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}\"\n")
		}
		fmt.Fprintf(&b, "if [ -z \"${KAEDE_ENV_DISABLE_PROMPT-}\" ]; then PS1=%s\"${PS1-}\"; fi\n_KAEDE_ACTIVE=1\n", shellQuote("(kaede:"+m.Prompt+") "))
	case "powershell":
		// PowerShell 跨脚本作用域通过 global:deactivate 与 global:prompt 管理退出和提示符包装；
		// 通过 DirectorySeparatorChar 兼容跨平台 PowerShell Core 的可执行后缀。
		// PowerShell manages exit and prompt wrapping across script scopes via global:deactivate and global:prompt,
		// and inspects DirectorySeparatorChar to handle executable suffixes across PowerShell Core platforms.
		b.WriteString("if ($env:_KAEDE_ACTIVE -eq '1' -and (Get-Command deactivate -CommandType Function -ErrorAction SilentlyContinue)) { deactivate nondestructive }\n")
		b.WriteString("function global:deactivate([string] $mode) {\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "  if ($env:_KAEDE_OLD_HAS_%[1]s -eq '1') { $env:%[1]s = $env:_KAEDE_OLD_%[1]s } else { Remove-Item Env:%[1]s -ErrorAction SilentlyContinue }; Remove-Item Env:_KAEDE_OLD_HAS_%[1]s,Env:_KAEDE_OLD_%[1]s -ErrorAction SilentlyContinue\n", v)
		}
		b.WriteString("  if ($global:_KAEDE_OLD_PROMPT) { Set-Item Function:global:prompt $global:_KAEDE_OLD_PROMPT; Remove-Variable -Name _KAEDE_OLD_PROMPT,_KAEDE_PROMPT -Scope Global -ErrorAction SilentlyContinue }\n  Remove-Item Env:_KAEDE_ACTIVE -ErrorAction SilentlyContinue\n  if ($mode -ne 'nondestructive') { Remove-Item Function:global:deactivate -ErrorAction SilentlyContinue }\n}\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "if (Test-Path Env:%[1]s) { $env:_KAEDE_OLD_HAS_%[1]s = '1'; $env:_KAEDE_OLD_%[1]s = $env:%[1]s }\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "$env:KAEDE_ENV = %s\n", psQuote(root))
		} else {
			b.WriteString("$env:KAEDE_ENV = $PSScriptRoot\n")
		}
		b.WriteString("$sep = [IO.Path]::PathSeparator\n$bin = Join-Path $env:KAEDE_ENV bin\n$ext = if ([IO.Path]::DirectorySeparatorChar -eq '\\') { '.exe' } else { '' }\n")
		b.WriteString("$env:PATH = $bin + $(if ($env:PATH) { $sep + $env:PATH })\n$env:CC = Join-Path $bin ('cc' + $ext)\n$env:CXX = Join-Path $bin ('c++' + $ext)\n$env:AR = Join-Path $bin ('ar' + $ext)\n")
		b.WriteString("$env:CMAKE_TOOLCHAIN_FILE = Join-Path $env:KAEDE_ENV 'lib/cmake/kaede-toolchain.cmake'\n$env:CMAKE_PREFIX_PATH = $env:KAEDE_ENV + $(if ($env:CMAKE_PREFIX_PATH) { $sep + $env:CMAKE_PREFIX_PATH })\n")
		if m.Isolation == "strict" {
			b.WriteString("$env:PKG_CONFIG_LIBDIR = Join-Path $env:KAEDE_ENV 'lib/pkgconfig'\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "Remove-Item Env:%s -ErrorAction SilentlyContinue\n", v)
			}
		} else {
			b.WriteString("$env:PKG_CONFIG_PATH = (Join-Path $env:KAEDE_ENV 'lib/pkgconfig') + $(if ($env:PKG_CONFIG_PATH) { $sep + $env:PKG_CONFIG_PATH })\n")
		}
		fmt.Fprintf(&b, "if (-not $env:KAEDE_ENV_DISABLE_PROMPT) { $global:_KAEDE_OLD_PROMPT = (Get-Item Function:prompt).ScriptBlock; $global:_KAEDE_PROMPT = %s; function global:prompt { $global:_KAEDE_PROMPT + (& $global:_KAEDE_OLD_PROMPT) } }\n$env:_KAEDE_ACTIVE = '1'\n", psQuote("(kaede:"+m.Prompt+") "))
	case "fish":
		// fish 区分导出全局变量（set -gx）与仅当前会话可见的备份/状态变量（set -g），
		// 避免把备份变量泄漏到子进程；提示符函数通过 functions -c 复制为 _kaede_old_prompt 后再覆写。
		// fish separates exported globals (set -gx) from session-only backup/state variables (set -g) to prevent leaking
		// backups to child processes, and copies fish_prompt to _kaede_old_prompt with functions -c before overriding it.
		b.WriteString("if set -q _KAEDE_ACTIVE; and functions -q deactivate\n  deactivate nondestructive\nend\nfunction deactivate\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "  if set -q _KAEDE_OLD_HAS_%[1]s\n    set -gx %[1]s $_KAEDE_OLD_%[1]s\n  else\n    set -e %[1]s\n  end\n  set -e _KAEDE_OLD_HAS_%[1]s _KAEDE_OLD_%[1]s\n", v)
		}
		b.WriteString("  if functions -q _kaede_old_prompt\n    functions -e fish_prompt\n    functions -c _kaede_old_prompt fish_prompt\n    functions -e _kaede_old_prompt\n  end\n  set -e _KAEDE_ACTIVE\n  if test \"$argv[1]\" != nondestructive\n    functions -e deactivate\n  end\nend\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "if set -q %[1]s\n  set -g _KAEDE_OLD_HAS_%[1]s 1\n  set -g _KAEDE_OLD_%[1]s $%[1]s\nend\n", v)
		}
		if root != "" {
			fmt.Fprintf(&b, "set -gx KAEDE_ENV %s\n", fishQuote(root))
		} else {
			b.WriteString("set -gx KAEDE_ENV (realpath (dirname (status filename)))\n")
		}
		b.WriteString("set -gx PATH \"$KAEDE_ENV/bin\" $PATH\nset -gx CC \"$KAEDE_ENV/bin/cc\"\nset -gx CXX \"$KAEDE_ENV/bin/c++\"\nset -gx AR \"$KAEDE_ENV/bin/ar\"\nset -gx CMAKE_TOOLCHAIN_FILE \"$KAEDE_ENV/lib/cmake/kaede-toolchain.cmake\"\nset -gx CMAKE_PREFIX_PATH \"$KAEDE_ENV\" $CMAKE_PREFIX_PATH\n")
		if m.Isolation == "strict" {
			b.WriteString("set -gx PKG_CONFIG_LIBDIR \"$KAEDE_ENV/lib/pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "set -e %s\n", v)
			}
		} else {
			b.WriteString("set -gx PKG_CONFIG_PATH \"$KAEDE_ENV/lib/pkgconfig\" $PKG_CONFIG_PATH\n")
		}
		fmt.Fprintf(&b, "if not set -q KAEDE_ENV_DISABLE_PROMPT; and functions -q fish_prompt\n  functions -c fish_prompt _kaede_old_prompt\n  function fish_prompt\n    printf '%%s' %s\n    _kaede_old_prompt\n  end\nend\nset -g _KAEDE_ACTIVE 1\n", fishQuote("(kaede:"+m.Prompt+") "))
	case "cmd":
		// 批处理依赖脚本自身位置。直接激活时转为调用已安装的脚本，路径中的百分号必须转义。
		// Batch scripts rely on their own location. Direct activation delegates to the installed script with percent signs escaped.
		if root != "" {
			return fmt.Sprintf("@call \"%s\"\r\n", strings.ReplaceAll(filepath.Join(root, "activate.bat"), "%", "%%")), nil
		}
		b.WriteString("@if defined _KAEDE_ACTIVE call \"%KAEDE_ENV%\\bin\\deactivate.bat\" nondestructive\n")
		for _, v := range append(vars, "PROMPT") {
			fmt.Fprintf(&b, "@if defined %[1]s set \"_KAEDE_OLD_HAS_%[1]s=1\"\n@set \"_KAEDE_OLD_%[1]s=%%%[1]s%%\"\n", v)
		}
		// %~dp0 末尾带反斜杠，用 :~0,-1 截取以与其他 Shell 的根目录格式保持一致。
		// %~dp0 ends with a trailing backslash; trim it with :~0,-1 to match the root format used by other shells.
		b.WriteString("@set \"KAEDE_ENV=%~dp0\"\n@set \"KAEDE_ENV=%KAEDE_ENV:~0,-1%\"\n@set \"PATH=%KAEDE_ENV%\\bin;%PATH%\"\n@set \"CC=%KAEDE_ENV%\\bin\\cc.exe\"\n@set \"CXX=%KAEDE_ENV%\\bin\\c++.exe\"\n@set \"AR=%KAEDE_ENV%\\bin\\ar.exe\"\n@set \"CMAKE_TOOLCHAIN_FILE=%KAEDE_ENV%\\lib\\cmake\\kaede-toolchain.cmake\"\n@set \"CMAKE_PREFIX_PATH=%KAEDE_ENV%;%CMAKE_PREFIX_PATH%\"\n")
		if m.Isolation == "strict" {
			b.WriteString("@set \"PKG_CONFIG_LIBDIR=%KAEDE_ENV%\\lib\\pkgconfig\"\n")
			for _, v := range append([]string{"PKG_CONFIG_PATH"}, envshim.HostVariables...) {
				fmt.Fprintf(&b, "@set \"%s=\"\n", v)
			}
		} else {
			b.WriteString("@set \"PKG_CONFIG_PATH=%KAEDE_ENV%\\lib\\pkgconfig;%PKG_CONFIG_PATH%\"\n")
		}
		prompt := strings.ReplaceAll(m.Prompt, "%", "%%")
		fmt.Fprintf(&b, "@if not defined KAEDE_ENV_DISABLE_PROMPT set \"PROMPT=(kaede:%s) %%PROMPT%%\"\n@set \"_KAEDE_ACTIVE=1\"\n", prompt)
		// cmd.exe 要求批处理文件使用 CRLF 换行，否则偏移跳转与标签解析可能出错。
		// cmd.exe requires CRLF line endings in batch files; LF-only files can break label parsing and offsets.
		return strings.ReplaceAll(b.String(), "\n", "\r\n"), nil
	default:
		return "", fmt.Errorf("USAGE: unsupported shell %q", shell)
	}
	return b.String(), nil
}

// writeBatchDeactivate 为 cmd 单独生成退出脚本，逐项恢复或清除激活前的变量与提示符，
// 最后移除活动标记。全部使用 CRLF 换行以兼容 cmd.exe。
// writeBatchDeactivate writes a standalone deactivation script for cmd.exe that restores or clears
// pre-activation variables and PROMPT before unsetting the active marker, using CRLF line endings.
func writeBatchDeactivate(root string, m envshim.Metadata) error {
	var b strings.Builder
	for _, v := range append(activationVars(m.Isolation), "PROMPT") {
		fmt.Fprintf(&b, "@if defined _KAEDE_OLD_HAS_%[1]s (set \"%[1]s=%%_KAEDE_OLD_%[1]s%%\") else set \"%[1]s=\"\r\n@set \"_KAEDE_OLD_HAS_%[1]s=\"\r\n@set \"_KAEDE_OLD_%[1]s=\"\r\n", v)
	}
	b.WriteString("@set \"_KAEDE_ACTIVE=\"\r\n")
	return platform.WriteFile(filepath.Join(root, "bin", "deactivate.bat"), []byte(b.String()), 0o644)
}
