// scheduler.go 负责跨计划的原生构建任务去重、依赖图构造与并发调度执行，
// 共享相同配置的编译、预编译头、归档与链接动作，并在结束后校验输入并收集产物。
// scheduler.go deduplicates native build actions across plans, constructs the dependency DAG,
// runs tasks concurrently while sharing identical compile/PCH/archive/link actions, verifies
// PCH inputs, and collects staged build products.

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"kaede/internal/actioncache"
)

// nativeTask 表示调度图中的一个动作。pending 是还未成功完成的前置动作数，
// dependents 反向记录当前动作完成后需要唤醒的任务。
// nativeTask represents a single action in the scheduling graph. pending counts unfinished
// prerequisite tasks, and dependents holds reverse edges to tasks unblocked upon completion.
type nativeTask struct {
	kind, name string                              // 任务类别与进度显示名称 / Task kind and display name for progress reporting
	run        func(context.Context) (bool, error) // 实际执行闭包，返回是否命中缓存 / Execution closure returning whether cache hit occurred
	pending    int                                 // 尚未完成的前置任务数量 / Remaining unfinished prerequisite count
	dependents []*nativeTask                       // 依赖本任务完成的下游任务列表 / Downstream tasks waiting on this task
}

// after 在建图阶段登记依赖的两端。计数和反向引用必须同步增加，
// 否则任务会提前执行或永远等待。
// after records both ends of a dependency edge during graph construction; pending and dependents
// must be updated together to prevent premature execution or deadlocks.
func (task *nativeTask) after(prerequisite *nativeTask) {
	task.pending++
	prerequisite.dependents = append(prerequisite.dependents, task)
}

// compiledObject 代表能由多个根目标共用的编译结果。生产任务完成后才允许消费 input。
// compiledObject represents a compiled object file shareable across multiple root targets.
// Its input field is safe to read only after task completes successfully.
type compiledObject struct {
	key   string            // 本轮去重键 / Deduplication key for this build invocation
	task  *nativeTask       // 产出该对象的编译任务 / Compile task producing this object
	input actioncache.Input // 编译完成后的对象缓存输入描述 / Resulting object input descriptor once compiled
}

// nativeArtifact 保存归档或链接动作的共享结果，
// 实际执行位置与每个根目标最终需要的安装位置分开记录。
// nativeArtifact holds the shared result of an archive or link action, separating the physical
// execution output path from each root target's final installation destination.
type nativeArtifact struct {
	key, output, importLibrary string      // 产物去重键、主输出路径与导入库路径 / Artifact dedup key, primary output path, and import library path
	task                       *nativeTask // 产出该产物的归档或链接任务 / Archive or link task producing this artifact
}

// executePlans 先跨计划合并相同配置的编译、预编译头和链接任务，再并发执行。
// 一个动作可服务多个根目标，但每个目的路径必须只对应一种配置。
// executePlans merges identically configured compile, PCH, archive, and link tasks across plans
// before executing them concurrently. One action may serve multiple roots, but each destination
// path must map to exactly one configuration.
func (b executor) executePlans(ctx context.Context, plans []*plan, products string) ([]stagedProduct, bool, error) {
	if slices.ContainsFunc(plans, b.checksMemory) {
		if err := b.checkPlans(ctx, plans); err != nil {
			return nil, false, err
		}
	}
	// placement 记录某单元在本计划中最终对应的主输出和导入库安装位置。
	// placement records each unit's final output and import-library installation paths for its plan.
	type placement struct {
		unit                  *unit
		output, importLibrary string
	}
	var tasks []*nativeTask
	var configure map[*unit]*nativeTask
	// 若模块准备阶段已执行过配置任务，此处不再重复调度 configureTasks。
	// Skip scheduling configureTasks when the module preparation phase already ran them.
	if !b.modulesPrepared {
		tasks, configure = b.configureTasks(plans)
	}
	compiled := make(map[string]*compiledObject)
	pchByConfig := make(map[string]*nativePCH)
	var pchChecks []*nativePCH
	artifacts := make(map[string]*nativeArtifact)
	assigned := make(map[*unit]*nativeArtifact)
	destinations := make(map[string]string)
	var files []pendingProduct
	var placements []placement

	for _, p := range plans {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		// 每个根目标有独立的运行目录。相同运行库可复用，名称相同但来源不同则必须报冲突。
		// Each root target gets its own runtime directory; identical runtimes may be shared, while conflicting sources for the same destination fail.
		domain := filepath.Join(products, storageStem(p.root))
		if p.runtimeLibrary != "" {
			p.runtimeFile = filepath.Join(domain, "lib", filepath.Base(p.runtimeLibrary))
			key := "runtime:" + p.runtimeLibrary
			if previous := destinations[p.runtimeFile]; previous != "" && previous != key {
				return nil, false, fmt.Errorf("conflicting runtime configurations for %s", p.runtimeFile)
			} else if previous == "" {
				destinations[p.runtimeFile] = key
				files = append(files, pendingProduct{source: p.runtimeLibrary, destination: p.runtimeFile, mode: 0o755})
			}
		}
		for _, u := range p.units {
			main, importLib := outputNames(b.opt.Target, u)
			if u.prebuilt != nil {
				if b.mustCheckMemory(p, u) {
					return nil, false, uncheckedSource(u.key, "prebuilt workspace target")
				}
				prebuiltFiles, output, implib, err := placePrebuiltUnit(p, u, domain, main, importLib, b.opt.Target, destinations)
				if err != nil {
					return nil, false, err
				}
				files = append(files, prebuiltFiles...)
				placements = append(placements, placement{u, output, implib})
				continue
			}
			if main == "" {
				continue
			}
			if u.kind == "staticlib" && u != p.root {
				main = filepath.Join("archive", storageStem(u), filepath.Base(main))
			}
			output, implib := filepath.Join(domain, main), ""
			if importLib != "" {
				implib = filepath.Join(domain, importLib)
			}

			objects := make([]*compiledObject, 0, len(u.sources))
			for _, source := range u.sources {
				tool, flags := b.nativeCompileFlags(p, u, source)
				module := p.moduleSource(u, source)
				refs := p.moduleReferences(module)
				var pch *nativePCH
				if !b.opt.Tools.HostGNU() && !b.opt.Tools.CL() && canUsePCH(u, source, module) {
					var created bool
					pch, created = b.pchTask(p, u, source, tool, flags, configure, pchByConfig)
					if created {
						tasks = append(tasks, pch.task)
						pchChecks = append(pchChecks, pch)
					}
				}
				// 这里只做本轮任务去重。模块引用、预编译头和组件选择都可能改变编译结果，
				// 因此不能只用源文件路径合并任务。持久缓存还要核验实际文件内容。
				// Perform in-invocation deduplication only; module references, PCH, and component selection all affect output, so never merge by source path alone. Persistent caching still hashes actual contents.
				signatureFlags := flags
				if pch == nil {
					signatureFlags = pchTextualFlags(u, source, flags)
				}
				command := append([]string{u.dir, u.key, source, tool}, signatureFlags...)
				command = append(command, refs.actual...)
				if pch != nil {
					command = append(command, pch.input.LogicalPath)
				}
				if module != nil && module.provides != "" {
					command = append(command, p.moduleProducts[module.provides].input.Path)
				}
				signature := fmt.Sprintf("%q\n%q", command, u.compileFeatures)
				// 严格检查的编译动作还要核验联合检查所见的源码摘要。
				if b.mustCheckMemory(p, u) {
					signature += "\nkcc-memory-safe"
				}
				if u.platformLinkage != "" {
					signature += fmt.Sprintf("\nlinkage %q", u.platformLinkage)
				}
				if len(u.componentSelection) != 0 {
					signature += fmt.Sprintf("\n%q", u.componentSelection)
				}
				key := digest(signature)
				object := compiled[key]
				if object == nil {
					object = &compiledObject{key: key}
					directory := filepath.Join(b.stage, "o", strconv.Itoa(len(compiled)))
					name := progressSource(u.dir, source)
					if generated, ok := u.syntheticSources[source]; ok {
						name = "synthesize/" + generated.file
					}
					task := &nativeTask{kind: "compile", name: u.pkg + "/" + name}
					// 提供模块的源码已先生成 BMI，此处从 PCM 直接产出对象；其余源码（含纯模块消费方）走常规编译。
					// Sources providing modules already produced a BMI and now compile directly from the PCM; all other sources (including consumers) use regular compilation.
					if module != nil && module.provides != "" {
						if b.mustCheckMemory(p, u) {
							return nil, false, uncheckedSource(source, "C++ modules")
						}
						task.kind = "module-object"
						task.run = func(ctx context.Context) (bool, error) {
							input, hit, err := b.compileModuleObject(ctx, p, u, source, directory, tool, signatureFlags, module)
							object.input = input
							return hit, err
						}
					} else {
						task.run = func(ctx context.Context) (bool, error) {
							input, hit, err := b.compileWithModules(ctx, p, u, source, directory, tool, flags, refs, pch)
							object.input = input
							return hit, err
						}
					}
					object.task = task
					afterConfigure(task, u, configure)
					if pch != nil {
						task.after(pch.task)
					}
					compiled[key] = object
					tasks = append(tasks, task)
				}
				objects = append(objects, object)
			}

			key, prerequisites := b.artifactConfig(p, u, main, importLib, objects, assigned)
			artifact := artifacts[key]
			if artifact == nil {
				task := &nativeTask{kind: "link", name: u.pkg + "/" + u.name}
				if u.kind == "staticlib" {
					task.kind = "archive"
				}
				// 在任务执行时读取各对象的输出。创建闭包时生产动作尚未开始，此时不能提前取值。
				// Read each object's output at execution time; producer tasks have not run yet when the closure is created.
				task.run = func(ctx context.Context) (bool, error) {
					inputs := make([]actioncache.Input, len(objects))
					for i, object := range objects {
						inputs[i] = object.input
					}
					if u.kind == "staticlib" {
						return b.archive(ctx, p, u, inputs)
					}
					return b.link(ctx, p, u, inputs)
				}
				for _, object := range objects {
					task.after(object.task)
				}
				for _, prerequisite := range prerequisites {
					task.after(prerequisite)
				}
				artifact = &nativeArtifact{key: key, output: output, importLibrary: implib, task: task}
				artifacts[key] = artifact
				tasks = append(tasks, task)
			}
			assigned[u] = artifact
			// 链接阶段引用共享动作的真实输出。等全部任务结束后，再把各单元改回本计划的安装路径。
			// During linking, point units at the shared action's physical output; restore each unit's plan-specific installation path after all tasks complete.
			u.output, u.importLibrary = artifact.output, artifact.importLibrary
			for _, file := range []pendingProduct{{source: u.output, destination: output}, {source: u.importLibrary, destination: implib}} {
				if file.destination == "" {
					continue
				}
				if previous := destinations[file.destination]; previous != "" {
					if previous != key {
						return nil, false, fmt.Errorf("conflicting build configurations for %s", file.destination)
					}
					continue
				}
				destinations[file.destination] = key
				files = append(files, file)
			}
			placements = append(placements, placement{u, output, implib})
		}
	}
	allHits := true
	if err := runNativeTasks(ctx, tasks, b.opt.Jobs, func(event Event) {
		allHits = allHits && event.Hit
		if b.opt.Progress != nil {
			b.opt.Progress(event)
		}
	}); err != nil {
		return nil, false, err
	}
	// 先复核预编译头的输入，再整理产物，避免把编译期间已失效的头文件结果交给发布阶段。
	// Re-verify PCH inputs before collecting products so outputs built against headers modified mid-build are never published.
	for _, pch := range pchChecks {
		if err := pch.verify(); err != nil {
			return nil, false, fmt.Errorf("PCH_CHANGED: %s: %w", pch.task.name, err)
		}
	}
	if err := b.verifyCheckedSources(ctx); err != nil {
		return nil, false, err
	}
	for _, placement := range placements {
		placement.unit.output, placement.unit.importLibrary = placement.output, placement.importLibrary
	}
	outputs, err := b.collectProducts(ctx, products, files)
	return outputs, allHits, err
}

// artifactConfig 同时计算本轮产物的去重键和必须先完成的任务。
// 静态归档只收录本单元对象，最终链接还需考虑有序依赖、系统库、运行库及 SDK 身份。
// artifactConfig computes both the deduplication key and prerequisite tasks for an artifact.
// Static archives depend only on their own objects, whereas final links also include ordered
// dependencies, system libraries, runtime library, and SDK identity.
func (b executor) artifactConfig(p *plan, u *unit, output, implib string, objects []*compiledObject, assigned map[*unit]*nativeArtifact) (string, []*nativeTask) {
	var key strings.Builder
	fmt.Fprintf(&key, "%q\n", []string{u.key, u.kind, u.dir, filepath.Base(output)})
	if u.platformLinkage != "" {
		fmt.Fprintf(&key, "linkage %q\n", u.platformLinkage)
	}
	for _, object := range objects {
		fmt.Fprintln(&key, object.key)
	}
	if u.cABI != nil {
		fmt.Fprintf(&key, "c-abi %s\n%q\n%q\n", u.cABI.key, b.cABICompilerArgs(u, false), b.cABICompilerArgs(u, true))
	}
	if len(u.componentSelection) != 0 {
		fmt.Fprintf(&key, "components %q\n", u.componentSelection)
	}
	// 静态归档只包含本单元对象文件和 ABI 约束，无需把下游链接依赖纳入去重键。
	// Static archives contain only this unit's objects and ABI constraints, so downstream link dependencies are excluded from the key.
	if u.kind == "staticlib" {
		return digest(key.String()), nil
	}

	// 可执行文件与共享库还需纳入链接器、运行库、全部有序依赖（含整库标志与 SDK 摘要）和系统库。
	// Executables and shared libraries also hash the linker, runtime library, ordered dependencies (with whole-archive flags and SDK digests), and system libraries.
	tool, flags := linkFlags(b.opt, p, u, output, implib)
	fmt.Fprintf(&key, "%q\n%q\n%q\n", []string{tool, p.runtimeLibrary}, flags, u.linkFeatures)
	libraries := slices.Clone(u.systemLibraries)
	var prerequisites []*nativeTask
	for _, dependency := range u.linkDependencies() {
		provider := dependency.unit
		if provider.kind != "sharedlib" {
			libraries = append(libraries, provider.systemLibraries...)
		}
		if artifact := assigned[provider]; artifact != nil {
			prerequisites = append(prerequisites, artifact.task)
			fmt.Fprintln(&key, artifact.key, dependency.wholeArchive)
		} else if provider.prebuilt != nil {
			fmt.Fprintln(&key, provider.key, provider.prebuilt.sdk.SHA256, dependency.wholeArchive)
		}
	}
	for _, library := range libraries {
		fmt.Fprintf(&key, "%q\n", strings.TrimPrefix(library, "sys:"))
	}
	return digest(key.String()), prerequisites
}

// progressSource 进度信息优先显示包内相对路径，无法相对化时仍保留原路径并统一分隔符。
// progressSource formats progress paths relative to the package directory when possible, falling
// back to the original path with forward slashes.
func progressSource(dir, file string) string {
	if relative, err := filepath.Rel(dir, file); err == nil {
		file = relative
	}
	return filepath.ToSlash(file)
}

// copyBuildProduct 将普通文件复制到新的独占目的路径，未显式给定权限时沿用源文件权限，
// 并报告关闭错误。
// copyBuildProduct copies a regular file to a new exclusive destination path, inheriting source
// permissions when mode is zero and returning any close error.
func copyBuildProduct(source, destination string, mode os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("build product %q is not a regular file", source)
	}
	if mode == 0 {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// runNativeTasks 仅派发前置任务全部成功的动作。调度协程独占就绪队列、计数器和进度回调，
// 工作协程只运行任务并回送结果，因而无需并发修改依赖图。
// runNativeTasks dispatches tasks only after all prerequisites succeed. The coordinator goroutine
// exclusively owns the ready queue, counters, and progress callback while workers only execute
// tasks and send completions back, avoiding concurrent graph mutation.
func runNativeTasks(ctx context.Context, tasks []*nativeTask, jobs int, progress func(Event)) error {
	if jobs == 0 {
		jobs = runtime.NumCPU()
	}
	jobs = min(jobs, len(tasks))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// completion 封装单个工作协程回送的任务执行结果。
	// completion wraps the outcome returned by a worker goroutine for one task.
	type completion struct {
		task *nativeTask
		hit  bool
		err  error
	}
	results := make(chan completion, jobs)
	ready := make([]*nativeTask, 0, len(tasks))
	for _, task := range tasks {
		if task.pending == 0 {
			ready = append(ready, task)
		}
	}
	// 就绪列表从尾部取出，先反转可让首批独立任务按建图顺序启动。
	// Tasks are popped from the tail of ready; reversing starts the initial independent batch in insertion order.
	slices.Reverse(ready)
	running, completed := 0, 0
	var firstErr error
	for {
		for firstErr == nil && ctx.Err() == nil && running < jobs && len(ready) > 0 {
			last := len(ready) - 1
			task := ready[last]
			ready = ready[:last]
			running++
			go func() {
				hit, err := task.run(ctx)
				results <- completion{task: task, hit: hit, err: err}
			}()
		}
		if running == 0 {
			break
		}
		result := <-results
		running--
		// 首次失败后停止派发并取消同批任务，仍要收完已启动任务的结果，
		// 防止调用方清理暂存目录时仍有工具在写入。
		// After the first failure, stop dispatching and cancel siblings, yet drain all running tasks
		// so no tool is still writing when the caller cleans up staging directories.
		if result.err != nil {
			if firstErr == nil {
				firstErr = result.err
				cancel()
			}
			continue
		}
		completed++
		if progress != nil {
			progress(Event{Completed: completed, Total: len(tasks), Kind: result.task.kind, Name: result.task.name, Hit: result.hit})
		}
		for _, dependent := range result.task.dependents {
			dependent.pending--
			if dependent.pending == 0 {
				ready = append(ready, dependent)
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 没有失败或取消，却仍有未完成的任务，说明剩余节点在互相等待。
	// Unfinished tasks without any error or cancellation indicate a dependency cycle.
	if completed != len(tasks) {
		return fmt.Errorf("build task dependency cycle")
	}
	return nil
}
