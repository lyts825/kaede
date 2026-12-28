// project_package.go 实现 `kaede package` 与 `kaede publish` 的工程制包流程：
// 先在临时验证注册表中打包并运行隔离的独立消费验证与头文件探测，通过后再写入正式输出目录。
//
// project_package.go implements the project packaging flow for `kaede package` and `kaede publish`:
// it stages and packs into a temporary verification registry, runs isolated consumer and header probes,
// and writes to the final output directory only after verification succeeds.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/registry"
	"kaede/internal/sdk"
	"kaede/internal/toolchain"
	"github.com/pelletier/go-toml/v2"
)

// projectPublication 在仓库发布结果上增加已通过独立消费验证的目标名称，
// 并标记本次是否仅预演。
// projectPublication extends registry.PackPublication with verified target names and a dry-run flag.
type projectPublication struct {
	registry.PackPublication
	Verified []string `json:"verified-targets"` // 已通过独立消费验证的库目标与 consumer-test 目标名称。 / Library and consumer-test target names that passed isolated verification.
	DryRun   bool     `json:"dry-run"`          // 为 true 时仅完成临时验证，未写入正式输出目录。 / True when only temporary verification ran without writing the output registry.
}

// packageConsumer 为隔离的消费工程描述最小清单。
// 该工程只通过待验证包的公开依赖接口取得库和头文件。
// packageConsumer describes a minimal manifest for an isolated consumer project that obtains headers
// and libraries solely through the candidate package's public dependency interface.
type packageConsumer struct {
	Format       int                         `toml:"format"`       // 清单格式版本，固定为 1。 / Manifest schema version, always 1.
	Package      model.Package               `toml:"package"`      // 临时验证工程的包信息（避开与待验证包重名）。 / Synthetic package metadata chosen not to collide with the candidate package.
	Dependencies map[string]model.Dependency `toml:"dependencies"` // 仅包含精确锁定到待验证修订的单条依赖。 / Single dependency pinned to the exact candidate version and registry.
	Targets      []packageProbeTarget        `toml:"targets"`      // 单个可执行探测目标定义。 / Single executable probe target definition.
}

// packageProbeTarget 描述消费端探测程序使用的源文件、排除规则和语言标准，
// 以便同时支持自动探测和作者提供的测试。
// packageProbeTarget describes sources, exclusions, and language standards for the consumer probe executable,
// supporting both generated header probes and author-provided consumer tests.
type packageProbeTarget struct {
	Name         string   `toml:"name"`                   // 固定为 "probe"。 / Always "probe".
	Kind         string   `toml:"kind"`                   // 固定为 "bin"。 / Always "bin".
	Sources      []string `toml:"sources"`                // 探测入口或消费端测试源文件列表。 / Source files for the generated probe or consumer test.
	Exclude      []string `toml:"exclude,omitempty"`      // 沿用作者声明的消费端测试排除模式。 / Exclude patterns inherited from the author's consumer test.
	CStandard    string   `toml:"c-standard,omitempty"`   // 沿用待验证目标的 C 标准。 / C standard inherited from the target under verification.
	CXXStandard  string   `toml:"cxx-standard,omitempty"` // 沿用待验证目标的 C++ 标准。 / C++ standard inherited from the target under verification.
	Dependencies []string `toml:"dependencies"`           // 仅依赖待验证包名。 / Depends solely on the candidate package name.
}

// newPackageConsumer 创建只依赖待验证包的可执行工程。明确指定仓库和精确版本，
// 并避免消费工程与待验证包同名。
// newPackageConsumer builds an executable consumer manifest pinned to the candidate's registry and exact version,
// avoiding a package name collision with the candidate itself.
func newPackageConsumer(pub registry.PackPublication, target packageProbeTarget, dep model.Dependency) packageConsumer {
	name := "kaede-contract"
	if pub.Name == name {
		name = "kaede-contract-probe"
	}
	dep.Registry, dep.Version = pub.Registry, "="+pub.Version.Version
	target.Name, target.Kind = "probe", "bin"
	target.Dependencies = []string{pub.Name}
	return packageConsumer{Format: 1, Package: model.Package{Name: name, Version: "0.0.0"},
		Dependencies: map[string]model.Dependency{pub.Name: dep}, Targets: []packageProbeTarget{target}}
}

// write 将验证工程清单写入它自己的工作目录，后续命令可以从该目录独立解析依赖。
// write serializes the synthetic consumer manifest into dir so child kaede invocations resolve independently.
func (p packageConsumer) write(dir string) error {
	data, err := toml.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "kaede.toml"), data, 0o600)
}

// projectPackageCommand 先将工程整理为发布草稿，在临时仓库中打包并完成离线消费验证。
// 只有验证通过且未选择预演时才向正式输出目录写入。
// projectPackageCommand stages the project draft, packs it into a temporary verification registry, runs offline
// consumer checks, and writes to the final output directory only when checks pass and --dry-run is not set.
func projectPackageCommand(ctx context.Context, cmd command, o options, executable string, out, errOut io.Writer) (resultErr error) {
	if len(o.positional) != 0 {
		return usageError("Usage: kaede %s", cmd.usage)
	}
	if executable == "" {
		return usageError("package verification requires the path to the current Kaede executable")
	}
	root, dir, shared, err := publicationProject(o)
	if err != nil {
		return err
	}
	root, err = platform.CanonicalPath(root)
	if err != nil {
		return err
	}
	dir, err = platform.CanonicalPath(dir)
	if err != nil {
		return err
	}
	input := cmp.Or(o.values["registry-dir"], os.Getenv("KAEDE_REGISTRY_DIR"))
	if input != "" {
		input, err = filepath.Abs(input)
		if err != nil {
			return err
		}
	}
	output := input
	if cmd.name == "package" {
		output = cmp.Or(o.values["output"], filepath.Join(root, ".kaede", "package"))
	}
	if output == "" {
		return usageError("publish requires --registry-dir or KAEDE_REGISTRY_DIR")
	}
	output, err = registry.ProjectOutputPath(output)
	if err != nil {
		return err
	}
	// 输出不能覆盖工程或落入待打包的源码树。工程内只允许使用单独的 .kaede 工作目录存放输出。
	// Output must not overwrite the project or sit inside its source tree (except under .kaede).
	if inside(dir, output) && !inside(filepath.Join(dir, ".kaede"), output) || inside(output, dir) {
		return usageError("output directory must be outside the project or under the project's .kaede directory")
	}
	// 规范化私钥路径后确认它位于整个工作区之外，避免把签名材料一并收入源码包。
	// Canonicalize the signing key path and ensure it lives outside the workspace so key material is never packaged.
	key := o.values["sign-key"]
	if key != "" {
		key, err = platform.CanonicalPath(key)
		if err != nil {
			return err
		}
		if inside(dir, key) || inside(root, key) {
			return usageError("the signing private key must be outside the source workspace")
		}
	}
	stage, err := os.MkdirTemp("", "kaede-package-")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(stage)) }()
	draft, err := registry.StageProjectDraft(ctx, dir, stage, shared)
	if err != nil {
		return err
	}
	// 从输入仓库准备独立的验证站点，后续锁定、导出和链接均针对临时发布的候选修订进行。
	// Prepare an isolated verification registry from the input site so locking, exporting, and linking test the candidate revision.
	verifyDir := filepath.Join(stage, "verification-site")
	if err := registry.StageVerificationRegistry(ctx, input, verifyDir); err != nil {
		return err
	}
	options := registry.PackOptions{Directory: draft.Recipe, Source: draft.Source,
		RegistryDir: verifyDir, RegistryName: o.values["registry-name"], SignKey: key}
	publication, err := registry.PackPort(ctx, options)
	if err != nil {
		return err
	}
	verified, err := verifyProjectPackage(ctx, executable, stage, verifyDir, draft, publication, o, errOut)
	if err != nil {
		return err
	}
	report := projectPublication{PackPublication: publication, Verified: verified, DryRun: o.values["dry-run"] != ""}
	// 预演模式下清空返回路径；正式发布时复用同一草稿与已确认的注册表名称写入目标目录。
	// Clear Path on dry runs; otherwise repack the same draft using the resolved registry name into output.
	if report.DryRun {
		report.Path = ""
	} else {
		options.RegistryDir, options.RegistryName = output, publication.Registry
		report.PackPublication, err = registry.PackPort(ctx, options)
		if err != nil {
			return err
		}
	}
	if o.values["json"] != "" {
		return writeJSON(out, report)
	}
	_, err = fmt.Fprintf(out, "%s/%s@%s#%d\nVerified %s\n", publication.Registry, publication.Name,
		publication.Version.Version, publication.Revision, strings.Join(verified, ", "))
	if err == nil && report.Path != "" {
		_, err = fmt.Fprintln(out, report.Path)
	}
	return err
}

// publicationProject 结合显式包名、当前成员和工程路径选择制包目录，
// 另行返回工作区共享依赖，以便将成员转为可单独分发的包。
// publicationProject selects the package directory using --package, active member, or --project,
// also returning workspace shared dependencies so members can be packaged standalone.
func publicationProject(o options) (root, dir string, shared map[string]model.Dependency, err error) {
	root, active, err := projectContext(o.values["project"])
	if err != nil {
		return "", "", nil, err
	}
	parent, err := model.LoadManifest(root)
	if err != nil {
		return "", "", nil, phase("MANIFEST_INVALID", err)
	}
	// 成员选择优先级：--package、当前子目录成员、--project 指向清单中的包名、根包、唯一成员。
	// Selection precedence: --package, active subdirectory member, package name in --project, root package, sole member.
	selected := cmp.Or(o.values["package"], active)
	if selected == "" && o.values["project"] != "" {
		entry := o.values["project"]
		if filepath.Base(entry) != "kaede.toml" {
			entry = filepath.Join(entry, "kaede.toml")
		}
		selected = readPackageName(entry)
	}
	if selected == "" && parent.Package.Name != "" || selected != "" && selected == parent.Package.Name {
		return root, root, parent.Workspace.Dependencies, nil
	}
	for _, member := range parent.Workspace.Members {
		dir := filepath.Join(root, filepath.FromSlash(member))
		m, err := model.LoadManifest(dir)
		if err != nil {
			return "", "", nil, phase("MANIFEST_INVALID", err)
		}
		if selected == m.Package.Name || selected == "" && len(parent.Workspace.Members) == 1 {
			return root, dir, parent.Workspace.Dependencies, nil
		}
	}
	return "", "", nil, usageError("use --package to select a library package")
}

// publicationVerificationEnv 为验证子进程指定独立缓存和临时镜像，
// 清除当前激活环境的入口变量，避免沿用开发环境中的依赖。
// publicationVerificationEnv builds an isolated environment for verification subprocesses with a temporary cache
// and mirror, clearing active virtual-env variables so development state cannot leak in.
func publicationVerificationEnv(stage, mirror string, p registry.PackPublication) ([]string, error) {
	override := map[string]string{"KAEDE_CACHE_DIR": filepath.Join(stage, "cache"), "KAEDE_REGISTRY_DIR": mirror}
	if p.SigningKey != "" {
		// 以本地签名器按指定私钥给出的指纹为准，只把对应的公钥写入临时信任配置，
		// 不直接采纳镜像声明的全部密钥。
		// Trust only the public key matching the local signer's key fingerprint rather than adopting all keys in the mirror config.
		data, err := os.ReadFile(filepath.Join(mirror, "config.json"))
		if err != nil {
			return nil, err
		}
		var envelope struct {
			Payload []byte `json:"payload"`
		}
		var config struct {
			TrustedKeys map[string]string `json:"trusted-keys"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(envelope.Payload, &config); err != nil {
			return nil, err
		}
		key := config.TrustedKeys[p.SigningKey]
		if key == "" {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: verification registry is missing the local signer's public key")
		}
		file := filepath.Join(stage, "registries.toml")
		body := fmt.Sprintf("offline = true\n[registries.%q]\nrequire-signature = true\n[registries.%q.trusted-keys]\n%q = %q\n",
			p.Registry, p.Registry, p.SigningKey, key)
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			return nil, err
		}
		override["KAEDE_REGISTRY_CONFIG"] = file
	}
	// 隔离验证子进程，防止当前激活环境的入口变量污染依赖解析或编译工具选择。
	// Clear active-environment entry variables so the subprocess resolves and compiles cleanly.
	return envshim.UpdateEnvironment(os.Environ(), override, []string{"KAEDE_ENV", "KAEDE_SHIM_ENV", "KAEDE_SHIM_TOOL"}), nil
}

// verifyProjectPackage 逐个验证当前宿主可用的库组件，再运行作者声明的消费端测试。
// 没有任何可验证库时不能报告发布验证成功。
// verifyProjectPackage verifies each host-eligible library component and then runs declared consumer tests;
// it fails if no library target can be verified on the current host.
func verifyProjectPackage(ctx context.Context, executable, stage, mirror string, draft registry.ProjectDraft,
	pub registry.PackPublication, o options, errOut io.Writer) ([]string, error) {
	env, err := publicationVerificationEnv(stage, mirror, pub)
	if err != nil {
		return nil, err
	}
	var checked []string
	manifest := draft.Manifest
	for _, target := range manifest.Targets {
		if !model.LibraryTarget(target.Kind) || !publicationTargetOnHost(target) {
			continue
		}
		if o.showProgress() {
			fmt.Fprintf(errOut, "Verifying an independent consumer project for %s/%s\n", pub.Name, target.Name)
		}
		if err := verifyPublishedComponent(ctx, executable, env, stage, pub, target, manifest.Package.ABI); err != nil {
			return nil, fmt.Errorf("package component %s/%s: %w", pub.Name, target.Name, err)
		}
		checked = append(checked, target.Name)
	}
	if len(checked) == 0 {
		return nil, fmt.Errorf("MANIFEST_INVALID: no library target is available on %s", toolchain.HostTarget())
	}
	for _, target := range manifest.Targets {
		if !target.ConsumerTest || !publicationTargetOnHost(target) {
			continue
		}
		if err := verifyConsumerTest(ctx, executable, env, stage, draft.Source, pub, target); err != nil {
			return nil, fmt.Errorf("consumer test %s: %w", target.Name, err)
		}
		checked = append(checked, target.Name)
	}
	return checked, nil
}

// verifyConsumerTest 在独立工程中暂存指定的消费端测试，离线锁定并核对实际修订后运行，
// 避免直接链接开发目录中的产物。
// verifyConsumerTest stages an author-provided consumer test in a standalone project, locks it offline,
// verifies it pins the exact candidate revision, and runs it without touching the development tree.
func verifyConsumerTest(ctx context.Context, executable string, env []string, stage, source string,
	pub registry.PackPublication, target model.Target) error {
	dir := filepath.Join(stage, "consumer-test-"+target.Name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := registry.StageConsumerTest(ctx, source, dir, target); err != nil {
		return err
	}
	consumer := newPackageConsumer(pub, packageProbeTarget{Sources: target.Sources, Exclude: target.Exclude,
		CStandard: target.CStandard, CXXStandard: target.CXXStandard}, model.Dependency{})
	if err := consumer.write(dir); err != nil {
		return err
	}
	if _, err := runPackageCheck(ctx, executable, env, dir, "lock", "--offline"); err != nil {
		return err
	}
	if err := checkPublicationPin(dir, pub); err != nil {
		return err
	}
	_, err := runPackageCheck(ctx, executable, env, dir, "run", "probe", "--locked", "--offline")
	return err
}

// publicationTargetOnHost 只按当前宿主能判断的平台字段筛选待验证目标，
// 比较宿主、编译目标、操作系统和架构。
// publicationTargetOnHost filters verification targets using host-evaluatable condition keys (host, target, os, arch).
func publicationTargetOnHost(target model.Target) bool {
	host := toolchain.HostTarget()
	goOS, arch := model.OSForTarget(host), model.ArchForTarget(host)
	for key, want := range target.When {
		switch key {
		case "host", "target":
			if host != want {
				return false
			}
		case "os":
			if goOS != want {
				return false
			}
		case "arch":
			if arch != want {
				return false
			}
		}
	}
	return true
}

// verifyPublishedComponent 创建只选择一个组件的最小消费工程。先核对锁和导出的 SDK 收据，
// 再用导出头文件生成独立翻译单元并实际编译链接。
// verifyPublishedComponent builds a minimal consumer selecting a single component, verifies its lock pin
// and exported SDK receipt, generates standalone translation units for every exported header, and compiles/links them.
func verifyPublishedComponent(ctx context.Context, executable string, env []string, stage string, pub registry.PackPublication,
	target model.Target, abi string) error {
	dir := filepath.Join(stage, "consumer-"+target.Name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	extension, mainSource := ".cpp", "int main() { return 0; }\n"
	if abi == "c" || target.CStandard != "" && target.CXXStandard == "" {
		extension, mainSource = ".c", "int main(void) { return 0; }\n"
	}
	mainName := "main" + extension
	if err := os.WriteFile(filepath.Join(dir, mainName), []byte(mainSource), 0o600); err != nil {
		return err
	}
	// 静态库即使没有被空入口引用也要参加链接，便于在验证阶段发现库对象中遗漏的链接依赖。
	// Link static libraries with whole-archive so missing transitive link dependencies surface even with an empty main().
	consumer := newPackageConsumer(pub, packageProbeTarget{Sources: []string{mainName},
		CStandard: target.CStandard, CXXStandard: target.CXXStandard}, model.Dependency{
		Components: []string{target.Name}, WholeArchive: target.Kind == "staticlib" || target.Kind == "lib",
	})
	if err := consumer.write(dir); err != nil {
		return err
	}
	call := func(args ...string) (string, error) { return runPackageCheck(ctx, executable, env, dir, args...) }
	if _, err := call("lock", "--offline"); err != nil {
		return err
	}
	if err := checkPublicationPin(dir, pub); err != nil {
		return err
	}
	prefix, err := call("export", "probe", "--locked", "--offline", "--cmake", "-o", filepath.Join(dir, "sdk"))
	if err != nil {
		return err
	}
	// 以安装收据列出的文件和组件为准，检查 CMake 入口是否实际交付，并据此确定公开头文件集合。
	// Validate the exported SDK receipt, confirm kaedeConfig.cmake is shipped, and collect public headers from it.
	installed, err := sdk.LoadWithReceipt(ctx, prefix, "", nil)
	if err != nil {
		return err
	}
	if _, ok := installed.Files["lib/cmake/kaede/kaedeConfig.cmake"]; !ok {
		return fmt.Errorf("SDK is missing kaedeConfig.cmake")
	}
	component, ok := installed.Components[pub.Name+"/"+target.Name]
	if !ok {
		return fmt.Errorf("SDK is missing component %s", target.Name)
	}
	headers, err := writeHeaderProbes(dir, extension, installed, component)
	if err != nil {
		return err
	}
	consumer.Targets[0].Sources = append(consumer.Targets[0].Sources, headers...)
	if err := consumer.write(dir); err != nil {
		return err
	}
	_, err = call("build", "probe", "--locked", "--offline")
	return err
}

// checkPublicationPin 同时比较仓库、版本、修订及归档、源码树和配方树摘要，
// 防止验证时误选同版本的其他修订。
// checkPublicationPin verifies registry, version, revision, and archive/source-tree/port-tree digests in kaede.lock
// so verification cannot accidentally resolve another revision of the same version.
func checkPublicationPin(dir string, p registry.PackPublication) error {
	data, err := os.ReadFile(filepath.Join(dir, "kaede.lock"))
	if err != nil {
		return err
	}
	var lock struct {
		Packages []struct {
			ID         string `toml:"id"`
			Archive    string `toml:"archive-sha256"`
			SourceTree string `toml:"source-tree-sha256"`
			PortTree   string `toml:"port-tree-sha256"`
		} `toml:"package"`
	}
	if err := toml.Unmarshal(data, &lock); err != nil {
		return err
	}
	// 依次校验目标 ID（含修订号）以及归档、源码树和配方树三个摘要，确保锁定的是候选修订本身。
	// Match the exact ID (including revision) and all three content digests to prove the candidate revision was locked.
	id := fmt.Sprintf("%s/%s@%s#%d", p.Registry, p.Name, p.Version.Version, p.Revision)
	for _, pin := range lock.Packages {
		if pin.ID == id && pin.Archive == p.ArchiveSHA256 && pin.SourceTree == p.SourceTreeSHA256 && pin.PortTree == p.PortTreeSHA256 {
			return nil
		}
	}
	return fmt.Errorf("LOCK_INVALID: package checks did not pin the exact prepared revision %s", id)
}

// writeHeaderProbes 按公开包含目录生成每个头文件各自的编译单元，
// 使缺失的前置声明无法被另一个头文件的包含顺序掩盖。
// writeHeaderProbes creates one standalone translation unit per public header so missing includes
// cannot be masked by include order from another header.
func writeHeaderProbes(dir, extension string, installed *model.PrebuiltPackage, component model.PrebuiltComponent) ([]string, error) {
	var sources []string
	seen := make(map[string]bool)
	for _, file := range slices.Sorted(maps.Keys(installed.Files)) {
		if !slices.Contains([]string{".h", ".hh", ".hpp", ".hxx", ".h++", ".ipp", ".inl"}, strings.ToLower(path.Ext(file))) {
			continue
		}
		for _, include := range component.Includes {
			// 按公开包含目录剥离前缀，并跨多个 include 目录去重同名头文件。
			// Strip the public include prefix and deduplicate header names across multiple include directories.
			name, found := strings.CutPrefix(file, strings.TrimSuffix(include, "/")+"/")
			if !found || seen[name] {
				continue
			}
			// 拒绝可能破坏 #include <...> 指令边界的字符。
			// Reject characters that could break out of the #include <...> directive syntax.
			if strings.ContainsAny(name, "<>\\\r\n") {
				return nil, fmt.Errorf("invalid exported header name %q", name)
			}
			seen[name] = true
			source := fmt.Sprintf("header-%d%s", len(sources), extension)
			if err := os.WriteFile(filepath.Join(dir, source), []byte("#include <"+name+">\n"), 0o600); err != nil {
				return nil, err
			}
			sources = append(sources, source)
		}
	}
	return sources, nil
}

// runPackageCheck 在指定的消费工程中调用当前发行文件。保留成功输出供下一步定位 SDK，
// 失败时将命令和标准错误一起交给上层。
// runPackageCheck invokes the current kaede executable inside dir, returning trimmed stdout on success
// and wrapping stderr into a BUILD_FAILED error on failure.
func runPackageCheck(ctx context.Context, executable string, env []string, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env = dir, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := platform.RunCommand(ctx, cmd); err != nil {
		return "", phase("BUILD_FAILED", fmt.Errorf("kaede %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String())))
	}
	return strings.TrimSpace(stdout.String()), nil
}
