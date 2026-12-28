// Package notices 提供随可执行文件分发的第三方声明，离线查看时无需访问源码目录。
// Package notices exposes third-party license notices embedded in the executable so they can be
// inspected offline without access to the source tree.
package notices

import (
	_ "embed"
	"io"
)

// thirdParty 保存编译期嵌入的第三方声明全文（THIRD_PARTY.txt）。
// thirdParty holds the verbatim third-party notices embedded at compile time from THIRD_PARTY.txt.
//
//go:embed THIRD_PARTY.txt
var thirdParty string

// Write 按原文输出嵌入的声明。写入失败时把错误交给命令入口处理。
// Write copies the embedded notices verbatim to w, returning any write error to the command caller.
func Write(w io.Writer) error {
	_, err := io.WriteString(w, thirdParty)
	return err
}
