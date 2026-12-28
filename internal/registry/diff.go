// diff.go 实现严格确定性的统一差异（含受限 Git 扩展头）解析与逐字节精确应用。
// diff.go implements strict, deterministic parsing and byte-exact application of unified diffs (with restricted Git extended headers).

package registry

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// 限制单文件结果大小与整份补丁的数据行数。末行没有换行符时由专门的标记行说明。
// Bounds on single-file patched output and total hunk data rows; missing trailing newlines are signaled by a dedicated marker line.
const (
	maxPatchedFileBytes = 64 << 20                       // 单个补丁结果文件上限（64 MiB） / Maximum size of a single patched output file (64 MiB)
	maxHunkRows         = 1_000_000                      // 单个补丁累计差异数据行上限 / Maximum cumulative diff data rows across a patch
	noNewlineMarker     = "\\ No newline at end of file" // 统一差异格式中表示紧邻上一行无结尾换行的标记 / Unified diff marker indicating the preceding line lacks a trailing newline
)

// fileDiff 归纳一个文件的增删状态、可执行位、Git 模式和有序差异块，仅支持常规文本文件。
// fileDiff summarizes creation/deletion flags, executable bit, Git mode, and ordered hunks for a regular text file.
type fileDiff struct {
	name       string     // 已规范化并剥离 a/、b/ 前缀的相对路径 / Normalized relative path with a/ and b/ prefixes stripped
	add        bool       // --- 侧为 /dev/null 时为 true / True when the --- header is /dev/null
	remove     bool       // +++ 侧为 /dev/null 时为 true / True when the +++ header is /dev/null
	executable bool       // Git new/deleted file mode 为 100755 时为 true / True when Git new/deleted file mode is 100755
	gitMode    string     // Git index/mode 声明的常规文件模式（"100644" 或 "100755"） / Regular Git file mode ("100644" or "100755") declared in index/mode headers
	hunks      []diffHunk // 按原文行号有序排列的差异块 / Diff hunks ordered by original file line number
}

// diffHunk 保存差异块在修改前后的起始位置，以及实际参与匹配和写入的行。
// diffHunk records a hunk's starting positions before and after the edit along with the rows used for matching and output.
type diffHunk struct {
	// oldLine 与 newLine 为经 diffRange 转换后的 0 基起始偏移（空范围 0,0 保留 0）。 / Zero-based start offsets converted by diffRange (empty 0,0 ranges keep 0).
	oldLine, newLine int
	rows             []diffRow // 有序的上下文、删除和新增行 / Ordered context, deletion, and addition rows
}

// diffRow 以首字节区分上下文、删除和新增，text 保留原始换行语义，应用时按字节精确匹配。
// diffRow distinguishes context, deletion, and addition by leading byte; text preserves exact newline semantics for byte-level matching.
type diffRow struct {
	kind byte   // ' ' 上下文、'-' 删除、'+' 新增 / ' ' context, '-' deletion, '+' addition
	text []byte // 行正文；仅当紧跟 noNewlineMarker 时不含末尾 '\n' / Row bytes; omits trailing '\n' only when followed by noNewlineMarker
}

// patchParser 在补丁字节切片上逐行推进，分别跟踪诊断行号和受配额约束的差异数据行数。
// patchParser advances line-by-line over patch bytes, separately tracking diagnostic line numbers and budgeted hunk data rows.
type patchParser struct {
	rest []byte // 尚未消费的补丁字节切片 / Remaining unconsumed patch bytes
	line int    // 已消费的物理行数（用于 1 基错误诊断） / Consumed physical lines for 1-based error reporting
	rows int    // 整份补丁已累计的差异数据行数（不含头与无换行标记） / Cumulative diff data rows excluding headers and no-newline markers
}

// peek 查看下一行并保留换行符，不推进解析位置。结尾不完整时返回剩下的字节供 take 判断。
// peek returns the next line including its newline without advancing; an incomplete tail is returned for take to reject.
func (p *patchParser) peek() []byte {
	if end := bytes.IndexByte(p.rest, '\n'); end >= 0 {
		return p.rest[:end+1]
	}
	return p.rest
}

// take 只消费以换行符结束的完整补丁行，便于区分补丁自身截断与目标文件末行没有换行符。
// take consumes only complete newline-terminated patch lines, distinguishing truncated patch input from a target file lacking a trailing newline.
func (p *patchParser) take() ([]byte, error) {
	line := p.peek()
	if len(line) == 0 || line[len(line)-1] != '\n' {
		return nil, fmt.Errorf("unterminated patch line %d", p.line+1)
	}
	p.rest = p.rest[len(line):]
	p.line++
	return line, nil
}

// patchMetadata 移除元数据行的 LF 或 CRLF，补丁正文保持原字节供后续匹配。
// patchMetadata strips trailing LF or CRLF from header/metadata lines while leaving hunk body bytes untouched for exact matching.
func patchMetadata(line []byte) string {
	return string(bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'}))
}

// header 按指定前缀解析文件头，拒绝 NUL 字节，
// 只取制表符之前的路径部分以兼容附带时间戳的格式。
// header parses a file header line with the expected prefix, rejects NUL bytes, and returns the path before any timestamp tab separator.
func (p *patchParser) header(prefix string) (string, error) {
	line, err := p.take()
	if err != nil {
		return "", err
	}
	value, ok := strings.CutPrefix(patchMetadata(line), prefix)
	if !ok || value == "" || strings.IndexByte(value, 0) >= 0 {
		return "", fmt.Errorf("expected %q header at patch line %d", prefix, p.line)
	}
	name, _, _ := strings.Cut(value, "\t")
	return name, nil
}

// nextFile 读取一个统一差异文件段，接受受限的 Git 扩展头。
// 路径、增删状态和模式必须互相吻合，且至少包含一个差异块。
// nextFile parses one unified diff file section with optional restricted Git extended headers.
// Paths, creation/deletion flags, and modes must agree, and at least one hunk must be present.
func (p *patchParser) nextFile() (fileDiff, error) {
	var result fileDiff
	var gitHeader, gitChange string
	// 可选的 Git 扩展头段：只接受 index 及单次 new/deleted file mode，其余元数据（重命名、二进制、模式变更等）一律拒绝。
	// Optional Git extended headers: accept only index and a single new/deleted file mode; reject renames, binary diffs, mode changes, etc.
	if strings.HasPrefix(patchMetadata(p.peek()), "diff --git ") {
		line, err := p.take()
		if err != nil {
			return result, err
		}
		gitHeader = strings.TrimPrefix(patchMetadata(line), "diff --git ")
		if gitHeader == "" {
			return result, fmt.Errorf("empty Git member header")
		}
		for !bytes.HasPrefix(p.peek(), []byte("--- ")) && len(p.rest) != 0 {
			line, err = p.take()
			if err != nil {
				return result, err
			}
			text := patchMetadata(line)
			switch {
			case strings.HasPrefix(text, "index ") && result.gitMode == "":
				parts := strings.Fields(text)
				if len(parts) < 2 || len(parts) > 3 || !validGitIndex(parts[1]) {
					return result, fmt.Errorf("invalid Git index at patch line %d", p.line)
				}
				if len(parts) == 3 {
					result.gitMode = parts[2]
				} else {
					result.gitMode = "index"
				}
			case strings.HasPrefix(text, "new file mode ") && gitChange == "":
				gitChange = "new"
				mode := strings.TrimPrefix(text, "new file mode ")
				if !regularGitMode(mode) {
					return result, fmt.Errorf("unsupported Git file type %q", mode)
				}
				result.executable = mode == "100755"
			case strings.HasPrefix(text, "deleted file mode ") && gitChange == "":
				gitChange = "deleted"
				mode := strings.TrimPrefix(text, "deleted file mode ")
				if !regularGitMode(mode) {
					return result, fmt.Errorf("unsupported Git file type %q", mode)
				}
				result.executable = mode == "100755"
			default:
				return result, fmt.Errorf("unsupported Git patch metadata at line %d", p.line)
			}
		}
	}
	oldPath, err := p.header("--- ")
	if err != nil {
		return result, err
	}
	newPath, err := p.header("+++ ")
	if err != nil {
		return result, err
	}
	// 只有一侧为 /dev/null 时才表示新增或删除。
	// 只有前后缀成对出现或另一侧为空设备时才剥离 a/ 和 b/。
	// Only a single /dev/null side denotes creation or deletion;
	// strip a/ and b/ prefixes only when paired or when the opposite side is /dev/null.
	result.add, result.remove = oldPath == "/dev/null", newPath == "/dev/null"
	if result.add && result.remove {
		return result, fmt.Errorf("both patch paths are /dev/null")
	}
	if old, oldPrefix := strings.CutPrefix(oldPath, "a/"); oldPrefix || result.add {
		if next, newPrefix := strings.CutPrefix(newPath, "b/"); newPrefix || result.remove {
			if oldPrefix {
				oldPath = old
			}
			if newPrefix {
				newPath = next
			}
		}
	}
	result.name = newPath
	if result.remove {
		result.name = oldPath
	}
	if !result.add && !result.remove && oldPath != newPath {
		return result, fmt.Errorf("patch changes file path from %q to %q", oldPath, newPath)
	}
	if !portablePatchPath(result.name) {
		return result, fmt.Errorf("unsafe patch path %q", result.name)
	}
	if gitHeader != "" && gitHeader != "a/"+result.name+" b/"+result.name {
		return result, fmt.Errorf("Git patch path does not match %q", result.name)
	}
	if gitChange == "new" && !result.add || gitChange == "deleted" && !result.remove {
		return result, fmt.Errorf("Git patch mode contradicts file headers for %q", result.name)
	}
	// index 仅作为已见过该行但未声明文件模式的内部标记，不应参与后续权限检查。
	// "index" is only an internal sentinel recording that an index header appeared without a mode; clear it before mode checks.
	if result.gitMode == "index" {
		result.gitMode = ""
	}
	if result.gitMode != "" && !regularGitMode(result.gitMode) {
		return result, fmt.Errorf("unsupported Git file type %q", result.gitMode)
	}
	for bytes.HasPrefix(p.peek(), []byte("@@ ")) {
		hunk, err := p.hunk(result.add || result.remove)
		if err != nil {
			return result, err
		}
		result.hunks = append(result.hunks, hunk)
	}
	if len(result.hunks) == 0 {
		return result, fmt.Errorf("missing unified diff hunk for %q", result.name)
	}
	if gitChange == "deleted" {
		mode := "100644"
		if result.executable {
			mode = "100755"
		}
		if result.gitMode != "" && result.gitMode != mode {
			return result, fmt.Errorf("contradictory Git modes for %q", result.name)
		}
		// 删除文件时把模式回填到 gitMode，供应用层核对源文件的原有执行位。
		// Record the deleted file mode in gitMode so the applier can verify the original executable bit before removing the file.
		result.gitMode = mode
	}
	if gitChange == "new" && result.gitMode != "" && result.executable != (result.gitMode == "100755") {
		return result, fmt.Errorf("contradictory Git modes for %q", result.name)
	}
	return result, nil
}

// portablePatchPath 对补丁文件名与被修改的目标路径使用相同的长度、深度和跨平台安全检查。
// portablePatchPath applies the same length, depth, and cross-platform safety checks to patch file paths and modified targets.
func portablePatchPath(name string) bool {
	return len(name) <= 1024 && strings.Count(name, "/") < 64 && portablePath(name)
}

// regularGitMode 只识别普通文件和可执行常规文件两种模式，
// 拒绝把链接或其他对象当作文本更新。
// regularGitMode accepts only regular and executable regular file modes, refusing symlinks or special entries as text patches.
func regularGitMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

// validGitIndex 核对 Git index 行中用双点分隔的两段十六进制标识。这里检查格式，
// 实际内容依靠源码摘要与差异上下文验证。
// validGitIndex checks the syntax of the two dot-separated hex object IDs in a Git index header; content integrity is enforced by source digests and context matching.
func validGitIndex(value string) bool {
	old, next, ok := strings.Cut(value, "..")
	return ok && len(old) >= 4 && len(old) <= 64 && len(next) >= 4 && len(next) <= 64 &&
		strings.Trim(old+next, "0123456789abcdef") == ""
}

// hunk 解析一个差异块，分别统计旧文件和新文件消耗的行数。
// 拒绝二进制内容、超出声明范围的行和无实际改动的普通差异块。
// hunk parses a single diff hunk while counting consumed old and new lines.
// Binary data, out-of-range lines, and no-op non-empty hunks are rejected.
func (p *patchParser) hunk(creatingOrDeleting bool) (diffHunk, error) {
	var hunk diffHunk
	line, err := p.take()
	if err != nil {
		return hunk, err
	}
	header := strings.TrimPrefix(patchMetadata(line), "@@ -")
	oldText, more, ok := strings.Cut(header, " +")
	newText, tail, closed := strings.Cut(more, " @@")
	oldLine, oldCount, oldOK := diffRange(oldText)
	newLine, newCount, newOK := diffRange(newText)
	// 差异块头末尾允许空串或以空格分隔的上下文函数名，拒绝控制字符 NUL。
	// Allow either an empty hunk header tail or a space-prefixed context label, rejecting NUL bytes.
	if !bytes.HasPrefix(line, []byte("@@ -")) || !ok || !closed || !oldOK || !newOK ||
		tail != "" && !strings.HasPrefix(tail, " ") || strings.IndexByte(tail, 0) >= 0 {
		return hunk, fmt.Errorf("invalid unified diff hunk header at line %d", p.line)
	}
	hunk.oldLine, hunk.newLine = oldLine, newLine
	var oldUsed, newUsed int
	changed := false
	for oldUsed < oldCount || newUsed < newCount {
		if p.rows >= maxHunkRows {
			return hunk, fmt.Errorf("too many unified diff lines")
		}
		p.rows++
		line, err := p.take()
		if err != nil {
			return hunk, err
		}
		kind := line[0]
		switch kind {
		case ' ':
			oldUsed++
			newUsed++
		case '+':
			newUsed++
			changed = true
		case '-':
			oldUsed++
			changed = true
		default:
			return hunk, fmt.Errorf("invalid unified diff row at line %d", p.line)
		}
		if oldUsed > oldCount || newUsed > newCount || bytes.IndexByte(line[1:], 0) >= 0 {
			return hunk, fmt.Errorf("invalid unified diff counts or binary text at line %d", p.line)
		}
		body := line[1:]
		// 标记行只修饰紧邻的上一行，不占用差异块的行数。移除补丁格式附加的 LF，
		// 恢复原本没有换行符的内容。
		// The no-newline marker applies only to the immediately preceding row and does not consume hunk counts; strip the synthetic LF.
		if len(p.rest) > 0 && p.rest[0] == '\\' && patchMetadata(p.peek()) == noNewlineMarker {
			if _, err := p.take(); err != nil {
				return hunk, err
			}
			body = body[:len(body)-1]
			if len(body) == 0 {
				return hunk, fmt.Errorf("empty line lacks a newline at patch line %d", p.line)
			}
		}
		hunk.rows = append(hunk.rows, diffRow{kind: kind, text: body})
	}
	// 仅创建或删除空文件时允许 0,0 空差异块；修改现有文件必须至少包含一行新增或删除。
	// Empty 0,0 hunks are allowed only when creating or deleting an empty file; edits to existing files require at least one add or remove row.
	if !changed && !(creatingOrDeleting && oldCount == 0 && newCount == 0) {
		return hunk, fmt.Errorf("unified diff hunk has no edits at line %d", p.line)
	}
	return hunk, nil
}

// diffRange 将起始行和可选行数转换成内部偏移。非空范围从第 1 行开始计数，空范围表示插入位置，
// 保留给出的数字。
// diffRange converts a hunk start line and optional line count to internal offsets.
// Non-empty ranges are 1-based; empty ranges (count 0) denote insertion anchors and keep the literal line number.
func diffRange(text string) (line, count int, ok bool) {
	start, quantity, hasCount := strings.Cut(text, ",")
	count = 1
	if start == "" || strings.Trim(start, "0123456789") != "" {
		return 0, 0, false
	}
	line, err := strconv.Atoi(start)
	if err != nil || line > maxPatchedFileBytes {
		return 0, 0, false
	}
	if hasCount {
		if quantity == "" || strings.Trim(quantity, "0123456789") != "" {
			return 0, 0, false
		}
		count, err = strconv.Atoi(quantity)
		if err != nil || count > maxHunkRows {
			return 0, 0, false
		}
	}
	// 统一差异格式中非空范围使用 1 基行号，转换为 0 基偏移；count == 0 时行号表示插入锚点并原样保留。
	// Non-empty unified diff ranges are 1-based and converted to 0-based offsets; count == 0 anchors are kept verbatim.
	if count > 0 {
		if line == 0 {
			return 0, 0, false
		}
		line--
	}
	return line, count, true
}

// applyDiff 按声明的行号顺序重建文件，既检查原文位置也检查输出位置。
// 上下文与删除行必须逐字节相等，不做模糊匹配或偏移搜索。
// applyDiff reconstructs a file strictly in declared hunk order, checking both old and new line positions.
// Context and deletion rows must match byte-for-byte with no fuzz or offset searching.
func applyDiff(current []byte, diff fileDiff) ([]byte, error) {
	if bytes.IndexByte(current, 0) >= 0 {
		return nil, fmt.Errorf("patch input %q is binary", diff.name)
	}
	before, cursor, oldLine, newLine := 0, 0, 0, 0
	after := make([]byte, 0, len(current))
	appendOutput := func(text []byte) error {
		if len(text) == 0 {
			return nil
		}
		// 没有换行符的行只能出现在文件尾，后面不能再拼接新的正文。
		// A line without a trailing newline may appear only at EOF; no further content may be appended after it.
		if len(after) > 0 && after[len(after)-1] != '\n' {
			return fmt.Errorf("unified diff writes after a line without a newline in %q", diff.name)
		}
		if len(text) > maxPatchedFileBytes-len(after) {
			return fmt.Errorf("patched file %q exceeds %d bytes", diff.name, maxPatchedFileBytes)
		}
		after = append(after, text...)
		return nil
	}
	// next 将游标推进到下一行末尾（包含 '\n' 或到达 EOF），并递增已消费的原文行号。
	// next advances the cursor to the end of the next line (including '\n' or EOF) and increments the consumed original line count.
	next := func() bool {
		if cursor == len(current) {
			return false
		}
		length := bytes.IndexByte(current[cursor:], '\n') + 1
		if length == 0 {
			cursor = len(current)
		} else {
			cursor += length
		}
		oldLine++
		return true
	}
	for _, hunk := range diff.hunks {
		if hunk.oldLine < oldLine {
			return nil, fmt.Errorf("overlapping or unordered hunks in %q", diff.name)
		}
		before = cursor
		for oldLine < hunk.oldLine && next() {
			newLine++
		}
		// 同时核对两侧坐标，防止前一个差异块的增删数量与下一块声明的位置不一致。
		// Check both old and new line coordinates so mismatched net line deltas from earlier hunks are caught.
		if oldLine != hunk.oldLine || newLine != hunk.newLine {
			return nil, fmt.Errorf("unified diff line number mismatch for %q", diff.name)
		}
		if err := appendOutput(current[before:cursor]); err != nil {
			return nil, err
		}
		for _, row := range hunk.rows {
			if row.kind != '+' {
				before = cursor
				if !next() || !bytes.Equal(current[before:cursor], row.text) {
					return nil, fmt.Errorf("unified diff context mismatch for %q at line %d", diff.name, oldLine)
				}
			}
			if row.kind != '-' {
				if err := appendOutput(row.text); err != nil {
					return nil, err
				}
				newLine++
			}
		}
	}
	if err := appendOutput(current[cursor:]); err != nil {
		return nil, err
	}
	if diff.remove && len(after) != 0 {
		return nil, fmt.Errorf("deleting patch leaves content in %q", diff.name)
	}
	return after, nil
}
