// completion.go 为 PowerShell、Bash、Zsh 与 Fish 生成静态的 kaede 命令行补全脚本。
// completion.go generates static kaede shell completion scripts for PowerShell, Bash, Zsh, and Fish.

package cli

import (
	"fmt"
	"io"
	"strings"
)

// completionCommand 按指定 Shell 生成补全脚本并写入输出流，由用户选择安装位置或加载方式。
// completionCommand generates a completion script for the specified shell and writes it to out, leaving installation or sourcing to the user.
func completionCommand(args []string, out io.Writer) error {
	if len(args) != 1 {
		return usageError("Usage: kaede generate-shell-completion <powershell|bash|zsh|fish>")
	}
	switch strings.ToLower(args[0]) {
	// 兼容 PowerShell 7 的常用命令名 pwsh。
	// Accept pwsh as an alias for PowerShell 7.
	case "powershell", "pwsh":
		return writePowerShellCompletion(out)
	case "bash":
		return writeBashCompletion(out)
	case "zsh":
		return writeZshCompletion(out)
	case "fish":
		return writeFishCompletion(out)
	default:
		return withHint(
			usageError("unsupported shell type %q", args[0]),
			"supported values: powershell, bash, zsh, fish",
		)
	}
}

// A bare --jit is valid. Never suggest a separated argument that the
// command would interpret as the source file.
const jitCompletions = "auto kcc builtin hybrid clang"

// commandOptionList 展开命令声明中的长短选项，并附上通用帮助、颜色与诊断格式选项。
// commandOptionList expands the long and short flags declared on cmd and appends the common help, color, and diagnostic-format options.
func commandOptionList(cmd command) []string {
	var opts []string
	for key := range strings.FieldsSeq(cmd.flags) {
		opts = append(opts, "--"+key)
		if key == "jit" {
			for mode := range strings.FieldsSeq(jitCompletions) {
				opts = append(opts, "--jit="+mode)
			}
		}
		if s := optionSpecs[key].short; s != 0 {
			opts = append(opts, "-"+string(s))
		}
	}
	opts = append(opts, "-h", "--help", "--color", "--diagnostic-format")
	return opts
}

// writePowerShellCompletion 生成 PowerShell 原生参数补全器，
// 按命令名或“命令 子命令”组合查找当前可用的选项。
// writePowerShellCompletion generates a native PowerShell argument completer that looks up available flags by command name or "command subcommand" key.
func writePowerShellCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("# kaede PowerShell completion\n")
	b.WriteString("Register-ArgumentCompleter -Native -CommandName kaede -ScriptBlock {\n")
	b.WriteString("    param($wordToComplete, $commandAst, $cursorPosition)\n")
	b.WriteString("    $tokens = $commandAst.CommandElements | ForEach-Object { $_.Extent.Text }\n")
	// 嵌入顶层命令名及描述供补全菜单展示。
	// Embed top-level command names and descriptions for the completion menu.
	b.WriteString("    $topCommands = @(\n")
	for _, cmd := range commands {
		fmt.Fprintf(&b, "        @{ Name = %q; Desc = %q }\n", cmd.name, cmd.description)
	}
	b.WriteString("    )\n")
	// 嵌入有子命令的命令及其直接子命令列表。
	// Embed each parent command's direct subcommand list.
	b.WriteString("    $subcommands = @{\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) == 0 {
			continue
		}
		var names []string
		for _, sub := range cmd.subcommands {
			names = append(names, fmt.Sprintf("%q", sub.name))
		}
		fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name, strings.Join(names, ", "))
	}
	b.WriteString("    }\n")
	// 以“命令”或“命令 子命令”为键预先展开各层级可用选项。
	// Precompute available flags keyed by "command" or "command subcommand".
	b.WriteString("    $flags = @{\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			for _, sub := range cmd.subcommands {
				opts := commandOptionList(sub)
				quoted := make([]string, len(opts))
				for i, o := range opts {
					quoted[i] = fmt.Sprintf("%q", o)
				}
				fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name+" "+sub.name, strings.Join(quoted, ", "))
			}
			continue
		}
		opts := commandOptionList(cmd)
		quoted := make([]string, len(opts))
		for i, o := range opts {
			quoted[i] = fmt.Sprintf("%q", o)
		}
		fmt.Fprintf(&b, "        %q = @(%s)\n", cmd.name, strings.Join(quoted, ", "))
	}
	b.WriteString("    }\n")
	// 命令表和选项表已嵌入脚本。补全时直接读取 PowerShell 解析出的命令元素，
	// 无需另起 kaede 进程。
	// Command and flag tables are embedded directly in the script; completion inspects PowerShell's parsed command elements without spawning kaede.
	b.WriteString(`    if ($tokens.Count -le 1 -or ($tokens.Count -eq 2 -and $wordToComplete -ne '')) {
        $topCommands | Where-Object { $_.Name -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_.Name, $_.Name, 'ParameterValue', $_.Desc)
        }
        return
    }
    $cmd = $tokens[1]
    if ($subcommands.ContainsKey($cmd) -and ($tokens.Count -eq 2 -or ($tokens.Count -eq 3 -and $wordToComplete -ne '' -and -not $wordToComplete.StartsWith('-')))) {
        $subcommands[$cmd] | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterValue', $_)
        }
        return
    }
    $key = $cmd
    if ($subcommands.ContainsKey($cmd) -and $tokens.Count -ge 3) {
        $key = "$cmd $($tokens[2])"
    }
    if ($flags.ContainsKey($key) -and $wordToComplete.StartsWith('-')) {
        $flags[$key] | Where-Object { $_ -like "$wordToComplete*" } | ForEach-Object {
            [System.Management.Automation.CompletionResult]::new($_, $_, 'ParameterName', $_)
        }
    }
}
`)
	_, err := io.WriteString(w, b.String())
	return err
}

// writeBashCompletion 为 Bash 生成按当前单词位置分派的补全函数，
// 用 compgen 过滤命令、子命令和选项候选。
// writeBashCompletion generates a Bash completion function that dispatches on word position and filters command, subcommand, and flag candidates with compgen.
func writeBashCompletion(w io.Writer) error {
	var b strings.Builder
	var topNames []string
	for _, cmd := range commands {
		topNames = append(topNames, cmd.name)
	}
	b.WriteString("# kaede Bash completion\n")
	b.WriteString("_kaede_completions() {\n")
	b.WriteString("    local cur prev cmd sub\n")
	b.WriteString("    cur=\"${COMP_WORDS[COMP_CWORD]}\"\n")
	b.WriteString("    cmd=\"${COMP_WORDS[1]}\"\n")
	b.WriteString("    sub=\"${COMP_WORDS[2]}\"\n")
	b.WriteString("    if [[ $COMP_CWORD -eq 1 ]]; then\n")
	// 仅在第一个词补全顶层命令与全局选项；末尾 -o default 让位置参数回退到文件名补全。
	// Complete top-level commands and global flags only at word 1; -o default falls back to filename completion for positional arguments.
	fmt.Fprintf(&b, "        COMPREPLY=($(compgen -W \"%s -h --help -V --version --licenses --color --diagnostic-format\" -- \"$cur\"))\n", strings.Join(topNames, " "))
	b.WriteString("        return 0\n    fi\n")
	b.WriteString("    case \"$cmd\" in\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			var subs []string
			for _, sub := range cmd.subcommands {
				subs = append(subs, sub.name)
			}
			fmt.Fprintf(&b, "        %s)\n", cmd.name)
			b.WriteString("            if [[ $COMP_CWORD -eq 2 ]]; then\n")
			fmt.Fprintf(&b, "                COMPREPLY=($(compgen -W \"%s -h --help\" -- \"$cur\"))\n", strings.Join(subs, " "))
			b.WriteString("                return 0\n            fi\n")
			b.WriteString("            case \"$sub\" in\n")
			for _, sub := range cmd.subcommands {
				fmt.Fprintf(&b, "                %s) COMPREPLY=($(compgen -W \"%s\" -- \"$cur\")) ;;\n", sub.name, strings.Join(commandOptionList(sub), " "))
			}
			b.WriteString("            esac ;;\n")
			continue
		}
		fmt.Fprintf(&b, "        %s) COMPREPLY=($(compgen -W \"%s\" -- \"$cur\")) ;;\n", cmd.name, strings.Join(commandOptionList(cmd), " "))
	}
	b.WriteString("    esac\n}\ncomplete -F _kaede_completions -o default kaede\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// writeZshCompletion 生成 Zsh 的分层补全状态机，命令和子命令都带有来自帮助表的描述。
// writeZshCompletion generates a hierarchical Zsh completion state machine with command and subcommand descriptions taken from the help table.
func writeZshCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("#compdef kaede\n\n_kaede() {\n")
	b.WriteString("    local -a commands\n    commands=(\n")
	for _, cmd := range commands {
		// Zsh 单引号项内以双写单引号转义，避免描述文本破坏补全脚本语法。
		// Escape single quotes by doubling them inside Zsh single-quoted items so descriptions cannot break script syntax.
		fmt.Fprintf(&b, "        '%s:%s'\n", cmd.name, strings.ReplaceAll(cmd.description, "'", "''"))
	}
	b.WriteString("    )\n")
	b.WriteString("    local state\n")
	// -C 让 _arguments 在命中状态分支时更新 $state 和 $words，实现命令/子命令/选项三级分派。
	// -C instructs _arguments to update $state and $words for three-level dispatch across commands, subcommands, and flags.
	b.WriteString("    _arguments -C '-h' '--help' '-V' '--version' '--licenses' '--color:mode:(auto always never)' '--diagnostic-format:format:(json)' '1:command:->cmd' '*::arg:->args'\n")
	b.WriteString("    case $state in\n")
	b.WriteString("        cmd) _describe 'command' commands ;;\n")
	b.WriteString("        args)\n            case $words[1] in\n")
	for _, cmd := range commands {
		if len(cmd.subcommands) != 0 {
			var subs []string
			for _, sub := range cmd.subcommands {
				subs = append(subs, fmt.Sprintf("'%s:%s'", sub.name, strings.ReplaceAll(sub.description, "'", "''")))
			}
			fmt.Fprintf(&b, "                %s)\n", cmd.name)
			fmt.Fprintf(&b, "                    local -a sub; sub=(%s)\n", strings.Join(subs, " "))
			b.WriteString("                    _arguments -C '1:subcommand:->subcmd' '*::arg:->subargs'\n")
			b.WriteString("                    case $state in\n")
			b.WriteString("                        subcmd) _describe 'subcommand' sub ;;\n")
			b.WriteString("                        subargs) case $words[1] in\n")
			for _, sub := range cmd.subcommands {
				fmt.Fprintf(&b, "                            %s) %s ;;\n", sub.name, zshArguments(sub))
			}
			b.WriteString("                        esac ;;\n                    esac ;;\n")
			continue
		}
		fmt.Fprintf(&b, "                %s) %s ;;\n", cmd.name, zshArguments(cmd))
	}
	b.WriteString("            esac ;;\n    esac\n}\n_kaede \"$@\"\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// zshArguments 将命令选项转换成 Zsh 的 _arguments 规格，标出必须取值的选项，
// 并允许其他位置使用文件补全。
// zshArguments converts command flags into a Zsh _arguments specification, marking value-taking flags and enabling file completion for remaining arguments.
func zshArguments(cmd command) string {
	var options strings.Builder
	options.WriteString("_arguments '-h' '--help'")
	for key := range strings.FieldsSeq(cmd.flags) {
		spec := optionSpecs[key]
		value := ""
		if optionTakesValue(cmd, key) {
			// Zsh _arguments 用 ":描述:" 标记需要参数值的选项，避免紧随的值被误当成位置参数。
			// Mark value-taking options with ":description:" so Zsh _arguments does not treat the following value as positional.
			value = ":value:"
		} else if key == "jit" {
			value = "=-::backend:(" + jitCompletions + ")"
		}
		fmt.Fprintf(&options, " '--%s%s'", key, value)
		if spec.short != 0 {
			fmt.Fprintf(&options, " '-%c%s'", spec.short, value)
		}
	}
	// 其余位置参数统一回退到文件补全。
	// Fall back to file completion for all remaining positional arguments.
	options.WriteString(" '*:file:_files'")
	return options.String()
}

// writeFishCompletion 为 Fish 逐项生成带条件的补全声明，
// 仅在相应命令和子命令已经出现时提供其专属选项。
// writeFishCompletion emits conditional Fish completion declarations that expose command- and subcommand-specific flags only after those tokens appear.
func writeFishCompletion(w io.Writer) error {
	var b strings.Builder
	b.WriteString("# kaede Fish completion\n")
	b.WriteString("complete -c kaede -s h -l help\n")
	b.WriteString("complete -c kaede -n '__fish_use_subcommand' -s V -l version\n")
	b.WriteString("complete -c kaede -n '__fish_use_subcommand' -l licenses\n")
	b.WriteString("complete -c kaede -l color -r -a 'auto always never'\n")
	b.WriteString("complete -c kaede -l diagnostic-format -r -a json\n")
	for _, cmd := range commands {
		fmt.Fprintf(&b, "complete -c kaede -n '__fish_use_subcommand' -a %s -d %q\n", cmd.name, cmd.description)
		if len(cmd.subcommands) != 0 {
			for _, sub := range cmd.subcommands {
				// 仅在已输入父命令且尚未出现任何子命令时提示子命令候选。
				// Offer subcommands only after the parent command is present and before any subcommand has been entered.
				fmt.Fprintf(&b, "complete -c kaede -n '__fish_seen_subcommand_from %s; and not __fish_seen_subcommand_from %s' -a %s -d %q\n",
					cmd.name, strings.Join(subcommandNames(cmd), " "), sub.name, sub.description)
				for key := range strings.FieldsSeq(sub.flags) {
					spec := optionSpecs[key]
					short := ""
					if spec.short != 0 {
						short = fmt.Sprintf(" -s %c", spec.short)
					}
					if optionTakesValue(sub, key) {
						// Fish 中 -r 表示该选项必须携带参数值。
						// In Fish, -r marks an option as requiring an argument value.
						short += " -r"
					}
					fmt.Fprintf(&b, "complete -c kaede -n '__fish_seen_subcommand_from %s; and __fish_seen_subcommand_from %s'%s -l %s -d %q\n",
						cmd.name, sub.name, short, key, spec.description)
				}
			}
			continue
		}
		for key := range strings.FieldsSeq(cmd.flags) {
			spec := optionSpecs[key]
			short := ""
			if spec.short != 0 {
				short = fmt.Sprintf(" -s %c", spec.short)
			}
			if optionTakesValue(cmd, key) {
				short += " -r"
			} else if key == "jit" {
				short += " -f -a '" + jitCompletions + "'"
			}
			fmt.Fprintf(&b, "complete -c kaede -n '__fish_seen_subcommand_from %s'%s -l %s -d %q\n",
				cmd.name, short, key, spec.description)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// subcommandNames 按声明顺序提取直接子命令名，供补全和用法提示共用。
// subcommandNames extracts direct subcommand names in declaration order for both completion scripts and usage hints.
func subcommandNames(cmd command) []string {
	names := make([]string, len(cmd.subcommands))
	for i, sub := range cmd.subcommands {
		names[i] = sub.name
	}
	return names
}
