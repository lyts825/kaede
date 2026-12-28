// condition.go 实现 CMake if/elseif/else/endif 分支栈与条件表达式求值器。
// condition.go implements the CMake if/elseif/else/endif nesting stack and boolean expression evaluator.

package cmakeproject

import (
	"fmt"
	"strconv"
	"strings"
)

// conditional 保存一层条件分支的状态：
//   - start 记录 if() 位置，用于报告缺少配对 endif()；
//   - parent 为进入该 if 时外层分支的活动状态；
//   - current 表示当前分支体是否执行；
//   - taken 记录本条 if/elseif/else 链是否已有分支命中；
//   - ended 标记是否已出现 else()，防止重复 else 或后续 elseif。
//
// conditional tracks the state of a single nested conditional block:
//   - start records the opening if() command for missing endif() diagnostics;
//   - parent holds whether the enclosing branch was active when entering this if();
//   - current reports whether the current branch body executes;
//   - taken records whether any branch in this if/elseif/else chain has already matched;
//   - ended marks that else() has been seen to reject duplicate else() or trailing elseif().
type conditional struct {
	start                         command // 对应的 if() 命令。Opening if() command.
	parent, current, taken, ended bool    // 分支活动与结束状态标志。Branch activation and termination flags.
}

// active 由最内层分支判断是否执行普通命令。进入条件时已合并父层状态，空栈表示无条件执行。
//
// active reports whether ordinary commands should execute according to the innermost frame.
// Parent state is already folded in on entry, so an empty stack executes unconditionally.
func active(stack []conditional) bool { return len(stack) == 0 || stack[len(stack)-1].current }

// condition 维护 if 到 endif 的嵌套。未选中的分支仍检查结构，
// 只有父层启用且尚未命中时才求值下一条件。
//
// condition maintains the if/endif nesting stack. Inactive branches are still validated
// structurally, while the next predicate is evaluated only when parent is active and no branch matched yet.
func (p *project) condition(c command, stack []conditional, scope map[string]string) ([]conditional, error) {
	// 即使父层未启用或前序分支已命中，仍继续压栈并校验参数数量与 else 顺序，确保死分支结构合法。
	// Continue pushing frames and validating arity/else ordering even inside dead branches so
	// structural errors are always caught.
	if c.name == "if" {
		frame := conditional{start: c, parent: active(stack)}
		if frame.parent {
			value, err := p.test(c, scope)
			if err != nil {
				return nil, err
			}
			frame.taken, frame.current = value, value
		}
		return append(stack, frame), nil
	}
	if len(stack) == 0 {
		return nil, c.invalid("missing matching if()")
	}
	frame := &stack[len(stack)-1]
	if c.name != "elseif" && len(c.args) != 0 {
		return nil, c.unsupported("omit the arguments to %s", c.name)
	}
	if c.name == "endif" {
		return stack[:len(stack)-1], nil
	}
	if frame.ended {
		return nil, c.invalid("else() has already appeared")
	}
	frame.ended = c.name == "else"
	frame.current = false
	if frame.parent && !frame.taken {
		value := true
		if !frame.ended {
			var err error
			value, err = p.test(c, scope)
			if err != nil {
				return nil, err
			}
		}
		frame.taken, frame.current = value, value
	}
	return stack, nil
}

// expression 在已展开的参数上解析条件，用位置游标记录已消费的词，
// 并从当前项目作用域查找变量。
//
// expression parses a boolean condition over expanded arguments using a cursor position and
// a variable lookup closure bound to the active project scope.
type expression struct {
	args   []argument                  // 已展开的条件参数序列。Expanded condition arguments.
	lookup func(string) (string, bool) // 作用域变量查询函数。Scope variable lookup callback.
	pos    int                         // 当前消费位置游标。Current token cursor index.
}

// test 限制条件展开后的长度，要求整个参数序列都能被解释，防止只计算前缀而忽略未知语法。
//
// test caps the expanded condition length and requires the entire argument slice to be consumed,
// preventing prefix-only parsing from silently ignoring trailing unknown syntax.
func (p *project) test(c command, scope map[string]string) (bool, error) {
	args, err := p.expand(c, scope)
	if err != nil {
		return false, err
	}
	if len(args) > 128 {
		return false, c.unsupported("condition is too long")
	}
	e := expression{args: args, lookup: func(key string) (string, bool) { return p.lookup(scope, key) }}
	// 要求整段参数全部被消费，避免只解析前缀而放过尾随的未知关键字。
	// Require all arguments to be consumed so trailing unknown keywords are rejected.
	value, err := e.logic()
	if err == nil && e.pos != len(e.args) {
		err = fmt.Errorf("unrecognized condition keyword %q", e.args[e.pos].text)
	}
	if err != nil {
		return false, c.unsupported("%s", err)
	}
	return value, nil
}

// at 只将未引用的参数识别为运算符或括号，带引号的同名文本保留字面含义。
//
// at recognizes operators and parentheses only when unquoted, preserving quoted tokens as literals.
func (e *expression) at(key string) bool {
	return e.pos < len(e.args) && e.args[e.pos].kind == 0 && e.args[e.pos].text == key
}

// logic 在这一层将 AND 和 OR 按同优先级从左到右合并（不同于标准 CMake 中 AND 高于 OR）。
// 右侧子表达式始终会被解析而不短路，以推进游标并暴露语法错误。
//
// logic folds AND and OR left-to-right at equal precedence (unlike standard CMake where AND binds
// tighter than OR). The right-hand operand is always parsed without short-circuiting so the cursor
// advances and syntax errors are surfaced.
func (e *expression) logic() (bool, error) {
	value, err := e.term()
	for err == nil && (e.at("AND") || e.at("OR")) {
		and := e.at("AND")
		e.pos++
		var next bool
		next, err = e.term()
		value = and && value && next || !and && (value || next)
	}
	return value, err
}

// term 处理取反、分组、变量存在性、字符串比较和单项真值判断，
// 括号内部重新进入逻辑表达式解析。
//
// term handles negation, parenthesized grouping, variable existence (DEFINED), string equality
// (STREQUAL), and single-operand truthiness checks.
func (e *expression) term() (bool, error) {
	if e.at("NOT") {
		e.pos++
		value, err := e.term()
		return !value, err
	}
	if e.at("(") {
		e.pos++
		value, err := e.logic()
		if err != nil {
			return false, err
		}
		if !e.at(")") {
			return false, fmt.Errorf("missing closing parenthesis in condition")
		}
		e.pos++
		return value, nil
	}
	// DEFINED 直接检查变量名是否已定义，不对其执行变量解引用。
	// DEFINED checks whether the variable name is defined without dereferencing its value.
	if e.at("DEFINED") {
		e.pos++
		if e.pos == len(e.args) || !variableName(e.args[e.pos].text) {
			return false, fmt.Errorf("DEFINED requires a variable name")
		}
		_, value := e.lookup(e.args[e.pos].text)
		e.pos++
		return value, nil
	}
	left, isVariable, err := e.operand()
	if err != nil {
		return false, err
	}
	if e.at("STREQUAL") {
		e.pos++
		right, _, err := e.operand()
		return left == right, err
	}
	// 单项为已定义变量时沿用通用 truth 规则；否则仅将非零浮点数及 ON/YES/TRUE/Y 视为真。
	// Defined variables use the general truth() rules; otherwise only nonzero numbers and ON/YES/TRUE/Y are true.
	if isVariable {
		return truth(left), nil
	}
	if n, err := strconv.ParseFloat(left, 64); err == nil {
		return n != 0, nil
	}
	switch strings.ToUpper(left) {
	case "ON", "YES", "TRUE", "Y":
		return true, nil
	}
	return false, nil
}

// operand 读取操作数并标明是否来自变量。无引号名称优先查找变量，
// 未知的 CMake 内置变量不能按普通文本处理。
//
// operand reads the next operand and reports whether it resolved from a variable. Unquoted names
// are looked up first, and unknown CMAKE_* built-ins fail instead of acting as plain text.
func (e *expression) operand() (string, bool, error) {
	if e.pos == len(e.args) || e.at(")") {
		return "", false, fmt.Errorf("missing condition argument")
	}
	a := e.args[e.pos]
	e.pos++
	// 仅无引号参数（kind == 0）会作为变量名查找；未知的 CMAKE_ 前缀报错，避免静默当作字面字符串。
	// Only unquoted arguments (kind == 0) are resolved as variable names; unknown CMAKE_* names error out.
	if a.kind == 0 {
		if value, exists := e.lookup(a.text); exists {
			return value, true, nil
		}
		if strings.HasPrefix(a.text, "CMAKE_") {
			return "", false, fmt.Errorf("built-in variable %s", a.text)
		}
	}
	return a.text, false, nil
}
