// ide_generator.go 记录生成器动作的元数据与输入输出摘要，并为 IDE 导出可追溯描述文件与重放命令。
// ide_generator.go records generator action metadata and input/output digests, and exports
// traceable descriptor files and replay commands for IDE integration.

package build

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/platform"
)

// ideGeneratorAction 描述 IDE 中可追溯的一次生成操作，
// 记录声明、命中依据或不能复用的原因以及实际输入输出。
// ideGeneratorAction describes a single traceable code-generation action for IDEs, capturing
// its declaration, cache-hit key or uncached reason, and actual inputs and outputs.
type ideGeneratorAction struct {
	Format      int                `json:"format"`                    // 固定为 1 / Fixed format version 1
	Kind        string             `json:"kind"`                      // 动作类别 / Action kind
	Name        string             `json:"name"`                      // 生成器动作名称 / Generator action name
	Target      string             `json:"target"`                    // 构建目标 / Build target
	Profile     string             `json:"profile"`                   // 构建配置 / Build profile
	ToolID      string             `json:"tool_id"`                   // 执行工具标识 / Tool identifier
	ActionKey   string             `json:"action_key,omitempty"`      // 缓存动作键 / Action cache key
	Uncached    string             `json:"uncached_reason,omitempty"` // 不能缓存或复用的原因 / Reason the action could not be cached
	Declaration model.Generator    `json:"declaration"`               // 原始生成器声明 / Original generator declaration
	Settings    map[string]string  `json:"settings,omitempty"`        // 去除重复声明后的动作设置 / Action settings excluding duplicated declaration
	Inputs      []ideGeneratorFile `json:"inputs,omitempty"`          // 输入文件及内容摘要列表 / Input files and content digests
	Outputs     []ideGeneratorFile `json:"outputs"`                   // 固定到生成目录的输出文件列表 / Output files pinned to the generated directory
}

// ideGeneratorFile 同时保存文件内容身份和可用路径，
// 临时工具在本次构建结束后仅凭逻辑身份追溯。
// ideGeneratorFile records both a file's content identity and usable paths. Ephemeral tools
// drop their physical path after the build and remain traceable via logical path and digest.
type ideGeneratorFile struct {
	Kind        string `json:"kind"`                   // 文件角色（如 generator-tool / generator-output）/ File role
	Path        string `json:"path,omitempty"`         // 本机物理路径（临时工具为空）/ Local physical path (empty for ephemeral tools)
	LogicalPath string `json:"logical_path,omitempty"` // 可重现逻辑路径 / Reproducible logical path
	SHA256      string `json:"sha256"`                 // 文件内容 SHA-256 摘要 / File content SHA-256 digest
}

// recordIDEGenerator 从执行过的动作提取生成器记录，
// 按声明顺序列出已固定到生成目录的输出及其摘要。
// recordIDEGenerator extracts an IDE generator record from an executed action, listing outputs
// pinned to the generated directory and their digests in declaration order.
func recordIDEGenerator(a actioncache.Action, result actioncache.Result, declaration model.Generator,
	root actioncache.ImmutableRoot, outputs map[string][]byte) (*ideGeneratorAction, error) {
	record := &ideGeneratorAction{Format: 1, Kind: a.Kind, Name: a.Name, Target: a.Target, Profile: a.Profile,
		ToolID: a.ToolID, ActionKey: result.Key, Uncached: a.UncachedReason, Declaration: declaration,
		Settings: make(map[string]string, len(a.Settings))}
	for _, setting := range a.Settings {
		// generate.declaration 的完整结构已写入 Declaration 字段，避免在 Settings 中重复序列化。
		// The full generate.declaration payload is stored in Declaration; skip duplicating it in Settings.
		if setting.Name != "generate.declaration" {
			record.Settings[setting.Name] = setting.Value
		}
	}
	for _, input := range a.Inputs {
		file := ideGeneratorFile{Kind: input.Kind, Path: input.Path, LogicalPath: input.LogicalPath, SHA256: input.ExpectedSHA256}
		if input.Kind == "generator-tool" {
			// 宿主程序仅在本次构建的暂存区中有效。保留其内容摘要并去掉随后会失效的物理路径。
			// Host generator executables live only in this build's staging area; keep their content
			// digest and clear the physical path that will become invalid after cleanup.
			checksum, _, err := readProduct(input.Path)
			if err != nil {
				return nil, fmt.Errorf("record generator tool input: %w", err)
			}
			file.Path, file.SHA256 = "", checksum
		}
		record.Inputs = append(record.Inputs, file)
	}
	for _, name := range declaration.Outputs {
		record.Outputs = append(record.Outputs, ideGeneratorFile{Kind: "generator-output",
			Path: filepath.Join(root.Path, filepath.FromSlash(name)), LogicalPath: path.Join(root.LogicalPath, name), SHA256: digest(string(outputs[name]))})
	}
	return record, nil
}

// ideGeneratorCommands 按记录内容去重并写出生成器描述文件，
// 为每个输出关联一条可重新同步的 IDE 命令。
// ideGeneratorCommands deduplicates and writes generator descriptor JSON files by content digest,
// associating each generated output with a replayable IDE sync command.
func ideGeneratorCommands(ctx context.Context, opt Options, work string, plans []*plan) ([]compileCommand, error) {
	var commands []compileCommand
	seen := make(map[string]bool)
	for _, p := range plans {
		for _, u := range p.units {
			for _, group := range u.generatedGroups {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if group.ide == nil {
					continue
				}
				data, err := json.MarshalIndent(group.ide, "", "  ")
				if err != nil {
					return nil, err
				}
				file := filepath.Join(work, "ide-generators", digest(string(data))+".json")
				if seen[file] {
					continue
				}
				seen[file] = true
				if err := platform.WriteFile(file, append(data, '\n'), 0o644); err != nil {
					return nil, err
				}
				args := generatorIDEReplay(opt, p)
				for _, output := range group.ide.Outputs {
					commands = append(commands, compileCommand{Directory: opt.Root, File: file, Output: output.Path, Arguments: args})
				}
			}
		}
	}
	return commands, nil
}

// generatorIDEReplay 优先沿用调用方提供的同步命令。缺省时从根目标和配置重建，
// 并保留原生工具授权选择。
// generatorIDEReplay prefers a caller-supplied replay command. Otherwise it reconstructs a
// `kaede sync --ide-only` command from the root target and options, preserving native-tool opt-in.
func generatorIDEReplay(opt Options, p *plan) []string {
	if len(opt.IDEReplay) != 0 {
		return opt.IDEReplay
	}
	args := []string{"kaede", "sync", p.root.pkg + "/" + p.root.name, "--ide-only",
		"--project", opt.Root, "--target", opt.Target, "--profile", opt.Profile, "--cache-dir", opt.CacheDir}
	if opt.AllowNativeTools {
		args = append(args, "--allow-native-tools")
	}
	return args
}
