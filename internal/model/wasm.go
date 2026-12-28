// wasm.go 定义 WASI 目标所需的环境变量与目录槽位权限声明及其查重校验规则。
// wasm.go defines WASI environment-variable and directory-slot capability declarations and their validation rules.

package model

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// WASICapabilities 只声明模块可请求的变量名和目录槽位。
// 宿主上的实际路径和变量值在执行时绑定。
// WASICapabilities declares only environment-variable names and directory slot identifiers requested by a module.
// Actual host paths and variable values are bound at execution time.
type WASICapabilities struct {
	// Env 为允许读取的环境变量名称列表。
	// Env lists environment variable names the module may read.
	Env []string `json:"env,omitempty" toml:"env,omitempty"`
	// Read 为仅授予只读访问的目录槽位名列表。
	// Read lists directory slot names granted read-only access.
	Read []string `json:"read,omitempty" toml:"read,omitempty"`
	// Write 为授予读写访问的目录槽位名列表。
	// Write lists directory slot names granted read-write access.
	Write []string `json:"write,omitempty" toml:"write,omitempty"`
	// Manage 为授予目录管理权限的槽位名列表。
	// Manage lists directory slot names granted management access.
	Manage []string `json:"manage,omitempty" toml:"manage,omitempty"`
}

// WASIPermissions 区分运行必需的授权与可缺省的授权，二者共用同一套名称约束。
// WASIPermissions separates mandatory runtime grants from optional grants; both share the same naming constraints.
type WASIPermissions struct {
	// Required 列出模块启动时必须授予的权限集合。
	// Required lists capabilities that must be granted at module startup.
	Required WASICapabilities `json:"required" toml:"required,omitempty"`
	// Optional 列出宿主可按策略拒绝的可选权限集合。
	// Optional lists optional capabilities that the host may deny by policy.
	Optional WASICapabilities `json:"optional" toml:"optional,omitempty"`
}

// wasiVariable 只允许声明环境变量名称（1~128 字节 ASCII 标识符）。实际取值由宿主运行时按授权提供，
// 不随应用描述一起分发。
// wasiVariable matches allowed environment variable names (1-128 byte ASCII identifiers); values are supplied by the host runtime.
var wasiVariable = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
})

// wasiDirectory 描述应用可请求的目录槽位名，使用受限的短名称（1~63 字节，首字符为字母或数字），
// 实际宿主路径在启动时另行绑定。
// wasiDirectory matches allowed directory slot names (1-63 bytes starting with an alphanumeric character); host paths are bound at launch.
var wasiDirectory = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
})

// Validate 在必需与可选声明间统一查重。环境变量和目录分别计名，
// 同一目录槽位不能以不同大小写重复出现在读、写或管理权限中。
// Validate checks uniqueness across both required and optional declarations. Environment variables and directories
// occupy separate namespaces, and a directory slot cannot repeat case-insensitively across read, write, or manage.
func (p WASIPermissions) Validate() error {
	// 通过 "env:" / "dir:" 前缀隔离命名空间并统一转大写查重，总权限条目上限为 64。
	// Isolate namespaces with "env:" / "dir:" prefixes, uppercase for deduplication, and cap total entries at 64.
	names := map[string]bool{}
	for _, caps := range []WASICapabilities{p.Required, p.Optional} {
		for _, v := range caps.Env {
			k := "env:" + strings.ToUpper(v)
			if names[k] || !wasiVariable().MatchString(v) {
				return fmt.Errorf("invalid or repeated environment permission %q", v)
			}
			names[k] = true
		}
		for _, v := range slices.Concat(caps.Read, caps.Write, caps.Manage) {
			k := "dir:" + strings.ToUpper(v)
			if names[k] || !wasiDirectory().MatchString(v) {
				return fmt.Errorf("invalid or repeated directory permission %q", v)
			}
			names[k] = true
		}
	}
	if len(names) > 64 {
		return fmt.Errorf("too many permissions")
	}
	return nil
}
