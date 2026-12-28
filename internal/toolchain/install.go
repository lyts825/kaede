// install.go 在独占安装租约下验证工具链归档、流式解包至暂存目录并原子发布到正式路径。
// install.go verifies toolchain archives, streams extraction into a staging directory, and atomically publishes them under an exclusive install lease.

package toolchain

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"kaede/internal/platform"
)

// install 在独占安装租约下获取并验证归档及目录树。所有成员都在独立暂存目录内写入，
// 完成标记和租约标记就绪后才切换到正式目录。
// install fetches and verifies the archive and tree manifest under an exclusive install lease.
// All members are materialized in a staging directory and switched into place only after both markers are written.
func install(ctx context.Context, metadata *index, destination string, hasDest bool, progress func(InstallEvent)) error {
	started := time.Now()
	// 阶段 1：获取归档字节，并在解压前对照链接期可信摘要校验归档及完整目录树索引。
	// Phase 1: Retrieve archive bytes and verify both the archive and full tree index against link-time trusted digests before extraction.
	data, err := metadata.payload(ctx)
	if err != nil {
		return err
	}
	if err := authenticate(ctx, data, metadata.release.digest, "archive", maxBundleSize); err != nil {
		return untrusted(ctx, err)
	}
	tree, err := readTree(ctx, metadata)
	if err != nil {
		return untrusted(ctx, err)
	}
	if progress != nil {
		// 非内嵌归档或用户显式覆盖来源位置时，向进度回调标记 External=true。
		// Mark External=true on progress events when the archive is not embedded or the source location was overridden.
		if metadata.release.archive == "" || metadata.source.Location != "" {
			emit := progress
			progress = func(e InstallEvent) { e.External = true; emit(e) }
		}
		progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Total: len(tree.entries)})
	}
	// 阶段 2：在目标同级的 .pending 暂存目录内解包，并用 defer 确保失败路径不留半成品。
	// Phase 2: Extract into a sibling .pending staging directory, relying on defer to clean up partial state on error.
	work := destination + ".pending"
	if err := platform.RemoveAll(work); err != nil {
		return err
	}
	if err := platform.CreateReleaseDirectory(work); err != nil {
		return err
	}
	defer platform.RemoveAll(work)
	// 通过 os.OpenRoot 将所有解包操作限制在暂存目录边界内。
	// Confine all extraction filesystem operations within the staging directory via os.OpenRoot.
	root, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	// 合并 extract 与 Close 的错误，确保目录句柄关闭失败同样中止发布。
	// Join extract and Close errors so a failure to close the root handle also aborts publishing.
	if err := errors.Join(extract(ctx, root, tree, metadata, data, progress), root.Close()); err != nil {
		return untrusted(ctx, err)
	}
	// 阶段 3：两个标记都绑定归档摘要，分别供资源归属判断和安装就绪检查使用。
	// Phase 3: Write both markers bound to the archive digest for ownership tracking and install readiness checks.
	if err := platform.WriteFile(filepath.Join(work, leaseName), []byte(metadata.release.digest+"\n"), 0o600); err != nil {
		return err
	}
	if err := platform.WriteFile(filepath.Join(work, readyName), []byte(metadata.release.digest+"\n"), 0o600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 阶段 4：原子切换暂存目录到正式路径；若存在旧目录（hasDest），则先移至 .previous 以便崩溃恢复。
	// Phase 4: Atomically publish the staging directory to destination, moving any existing directory (hasDest) to .previous for crash recovery.
	if err := platform.PublishDirectory(work, destination, destination+".previous", hasDest); err != nil {
		return err
	}
	if progress != nil {
		progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Done: true, Files: len(tree.entries), Total: len(tree.entries), Duration: time.Since(started)})
	}
	return nil
}

// untrusted 优先保留调用方取消的原因，避免将被中断的校验误报为归档损坏。
// untrusted preserves caller cancellation causes so interrupted verification is not misreported as archive corruption.
func untrusted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %v", ErrUntrusted, err)
}

// extract 按可信清单顺序读取 TAR 并核实每个条目，在受限目录中创建文件。
// 待内容和归档结尾验证完成后才建立链接并收紧目录权限。
// extract reads TAR entries in trusted manifest order, validates each entry, and creates files inside the confined root.
// Links are created and directory permissions tightened only after content and archive trailer validation succeed.
func extract(ctx context.Context, root *os.Root, tree *treeIndex, metadata *index, data string, progress func(InstallEvent)) error {
	// 限制单帧 Zstd 解码并发度为 2，并用 boundedStream 卡住解压总字节上限。
	// Cap single-frame Zstd decoding concurrency at 2 and enforce the total decompressed byte limit with boundedStream.
	decoder, err := openZstd(data, maxExpandedSize, 2)
	if err != nil {
		return err
	}
	defer decoder.Close()
	stream := &boundedStream{ctx: ctx, source: decoder, limit: maxExpandedSize}
	archive := tar.NewReader(stream)
	// 按最终目标路径索引关键文件，解包写入时同步完成多块 SHA-256 核对。
	// Index critical files by final target path so multi-chunk SHA-256 verification runs inline during extraction.
	critical := make(map[string]criticalFile, len(metadata.CriticalFiles))
	for name, file := range metadata.CriticalFiles {
		critical[file.target(name)] = file
	}
	installer := materializer{root: root, buffer: make([]byte, 128<<10)}
	defer installer.closeParent()
	// Windows 上大量小头文件的开关操作占时较多。单个读取器保持归档顺序，
	// 有限队列让多个协程并行落盘小文件（<=512 KiB）。大文件仍以流式方式在主协程写入以控制内存峰值。
	// On Windows, opening/closing many small headers is costly. A single reader preserves archive order while a bounded
	// worker queue writes small files (<=512 KiB) in parallel; large files stay streamed on the main goroutine to cap peak memory.
	var queue chan installFile
	var workers sync.WaitGroup
	if runtime.GOOS == "windows" && len(tree.entries) >= 128 {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		n := min(8, runtime.GOMAXPROCS(0))
		queue = make(chan installFile, 2*n)
		for range n {
			workers.Go(func() {
				writer := materializer{root: root, buffer: make([]byte, 128<<10)}
				defer writer.closeParent()
				for item := range queue {
					if ctx.Err() != nil {
						return
					}
					if err := writer.writeFile(bytes.NewReader(item.data), item.entry, critical[item.entry.Path]); err != nil {
						cancel(fmt.Errorf("extract %q: %w", item.entry.Path, err))
						return
					}
				}
			})
		}
		// 异常提前返回时仍关闭队列并等待工作协程退出，防止泄漏。
		// Ensure the queue is closed and workers drain on early error returns to prevent goroutine leaks.
		defer func() {
			if queue != nil {
				close(queue)
				workers.Wait()
			}
		}()
	}
	lastReport := time.Now()
	// 阶段 1：严格按索引顺序读取 TAR 成员，先建目录和常规文件。
	// Phase 1: Read TAR members strictly in index order, creating directories and regular files first.
	for i, entry := range tree.entries {
		header, err := archive.Next()
		if err != nil {
			return fmt.Errorf("read archive member %q: %w", entry.Path, err)
		}
		if !matchMember(header, entry) {
			return fmt.Errorf("tar member %q does not match the toolchain index entry %q", header.Name, entry.Path)
		}
		native := filepath.FromSlash(entry.Path)
		switch entry.Type {
		case treeDir:
			// 建目录时先赋予 0o755 可写权限，防止只读目录阻塞后续子项落盘；真实权限在结尾逆序收紧。
			// Create directories with writable 0o755 initially so read-only dirs do not block children; apply final modes in reverse order at the end.
			if err := root.Mkdir(native, 0o755); err != nil {
				return err
			}
		case treeFile:
			if queue != nil && entry.Size <= 512<<10 {
				// tar.Reader 非并发安全，先在主协程完整读出字节切片再交给写入协程。
				// tar.Reader is not concurrency-safe; read the full byte slice on the main goroutine before enqueueing it.
				data := make([]byte, entry.Size)
				if _, err := io.ReadFull(archive, data); err != nil {
					return fmt.Errorf("read %q: %w", entry.Path, err)
				}
				select {
				case queue <- installFile{entry, data}:
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			} else if err := installer.writeFile(archive, entry, critical[entry.Path]); err != nil {
				return fmt.Errorf("extract %q: %w", entry.Path, err)
			}
		}
		// 按每 200 个成员且距上次至少 150ms 节流报告进度，避免高频回调拖慢解包。
		// Throttle progress updates to every 200 entries and at least 150ms apart to avoid slowing extraction.
		if progress != nil && (i+1)%200 == 0 && time.Since(lastReport) >= 150*time.Millisecond {
			lastReport = time.Now()
			progress(InstallEvent{Target: metadata.Target, Flavor: metadata.Flavor, Files: i + 1, Total: len(tree.entries)})
		}
	}
	// 阶段 2：等待队列中所有小文件写完，并取回工作协程记录的首个失败。
	// 清空 queue 可避免延迟清理重复关闭通道。
	// Phase 2: Wait for all queued small files to finish writing and surface the first worker failure.
	// Clearing queue prevents the deferred cleanup from closing the channel twice.
	if queue != nil {
		close(queue)
		workers.Wait()
		queue = nil
		if err := context.Cause(ctx); err != nil {
			return err
		}
	}
	// 阶段 3：readTree 已保证 entries 非空，此处用最后一项的文件长度校验 TAR 结束块与零填充。
	// Phase 3: readTree guarantees non-empty entries; validate TAR end blocks and zero padding using the last entry's size.
	final := tree.entries[len(tree.entries)-1]
	if err := checkTarEnd(archive, stream, final.Size); err != nil {
		return err
	}
	// 阶段 4：只有常规文件及其路径都验证通过后才创建链接，避免先创建的链接影响后续文件写入。
	// Phase 4: Create symlinks and hardlinks only after all regular files are verified, preventing links from redirecting writes.
	for _, entry := range tree.entries {
		native := filepath.FromSlash(entry.Path)
		switch entry.Type {
		case treeSymlink:
			if err := root.Symlink(filepath.FromSlash(entry.Link), native); err != nil {
				return err
			}
			info, err := root.Lstat(native)
			if err != nil {
				return err
			}
			if err := verifyMember(root, entry, info); err != nil {
				return err
			}
		case treeHardlink:
			if err := root.Link(filepath.FromSlash(entry.Link), native); err != nil {
				return err
			}
		}
	}
	// 阶段 5：逆序设置目录权限，确保子项写入和权限设置完成之前父目录仍可操作。
	// Windows 仅通过清除所有者写位表达只读属性，跳过可写目录以减少无效元数据调用。
	// Phase 5: Apply directory modes in reverse order so parent dirs stay writable until children finish.
	// Windows only represents read-only via clearing the owner-write bit, so skip writable dirs to avoid redundant metadata calls.
	for i := len(tree.entries) - 1; i >= 0; i-- {
		entry := tree.entries[i]
		if entry.Type != treeDir || runtime.GOOS == "windows" && entry.Mode&0o200 != 0 {
			continue
		}
		if err := root.Chmod(filepath.FromSlash(entry.Path), os.FileMode(entry.Mode)); err != nil {
			return err
		}
	}
	return nil
}

// matchMember 对照清单检查 TAR 的路径、类型、权限、大小和链接目标，
// 并限定归档格式、所有者及时间戳。PAX 只允许补充路径信息。
// matchMember verifies a TAR header's path, type, mode, size, and link target against the manifest,
// restricting format, ownership, and timestamps. PAX records may only carry path or linkpath.
func matchMember(header *tar.Header, entry member) bool {
	// 拒绝 path/linkpath 以外的 PAX 扩展头（如 xattr、时间戳覆盖等），防止隐藏元数据绕过校验。
	// Reject PAX headers other than path/linkpath (such as xattrs or timestamp overrides) to prevent hidden metadata bypasses.
	for key := range header.PAXRecords {
		if key != "path" && key != "linkpath" {
			return false
		}
	}
	// 归档必须满足确定性发布格式：USTAR 或 PAX，Uid/Gid 全为 0，修改时间固定为 Unix 纪元。
	// Enforce deterministic release format: USTAR or PAX, Uid/Gid of 0, and ModTime fixed at the Unix epoch.
	if header.Format != tar.FormatUSTAR && header.Format != tar.FormatPAX ||
		header.Uid != 0 || header.Gid != 0 || !header.ModTime.Equal(time.Unix(0, 0)) ||
		header.Mode != int64(entry.Mode) || header.Size != entry.Size || header.Linkname != entry.Link {
		return false
	}
	name := header.Name
	var kind byte
	switch entry.Type {
	case treeDir:
		name = strings.TrimSuffix(name, "/")
		kind = tar.TypeDir
	case treeFile:
		kind = tar.TypeReg
	case treeSymlink:
		kind = tar.TypeSymlink
	case treeHardlink:
		kind = tar.TypeLink
	}
	return name == entry.Path && header.Typeflag == kind
}

// checkTarEnd 确认索引之外没有多余成员，
// 同时要求最后一个成员的对齐填充和两个完整结束块都实际存在。
// checkTarEnd confirms no extra members follow the indexed entries and requires both the final member's
// alignment padding and the two complete zero end blocks to be present.
func checkTarEnd(archive *tar.Reader, stream *boundedStream, lastSize int64) error {
	before := stream.size
	if entry, err := archive.Next(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected tar member %q after the indexed entries", entry.Name)
		}
		return err
	}
	const blockSize = 512
	// TAR 要求成员内容补齐至 512 字节边界，并紧跟两个全零 512 字节结束块。
	// TAR aligns member payloads to 512-byte boundaries followed by two all-zero 512-byte end blocks.
	pad := (blockSize - lastSize%blockSize) % blockSize
	if stream.size-before != pad+2*blockSize {
		return fmt.Errorf("toolchain tar is missing its complete end marker")
	}
	// tarfile 可能补零到标准的 10 KiB（20 个块）记录边界。继续读到 Zstd 校验和结束，
	// 多探测 1 字节以拒绝超出边界的填充，并要求终止符后的填充全部为零。
	// tarfile may zero-pad to the standard 10 KiB (20-block) record boundary; drain to the Zstd checksum end,
	// probing 1 extra byte to reject excessive padding and requiring all trailing bytes to be zero.
	var tail [20*blockSize + 1]byte
	n, err := io.ReadFull(stream, tail[:])
	if err != io.EOF && err != io.ErrUnexpectedEOF {
		if err == nil {
			return fmt.Errorf("excessive padding after toolchain tar")
		}
		return err
	}
	if stream.err != io.EOF {
		return fmt.Errorf("incomplete toolchain compression stream: %w", stream.err)
	}
	for _, b := range tail[:n] {
		if b != 0 {
			return fmt.Errorf("nonzero padding after toolchain tar")
		}
	}
	return nil
}

// installFile 封装一个已完整读出的小文件，工作协程无需再访问共享的 TAR 读取器。
// installFile wraps a fully buffered small file so worker goroutines never touch the shared TAR reader.
type installFile struct {
	// entry 为目录树清单中的成员元数据。
	// entry holds the member metadata from the tree manifest.
	entry member
	// data 为已从 TAR 读取完毕的原始文件字节。
	// data holds the raw file bytes read from the TAR archive.
	data []byte
}

// materializer 每个写入协程独占一份复制缓冲区和最近使用的父目录句柄，
// 避免处理相邻头文件时反复打开同一目录。
// materializer gives each writer goroutine its own copy buffer and cached parent directory handle,
// avoiding repeated directory opens for adjacent header files.
type materializer struct {
	// root 为受限的暂存根目录句柄。
	// root is the confined staging root handle.
	root *os.Root
	// parent 为最近打开的父目录句柄，parentName 记录其相对路径。
	// parent caches the most recently opened parent directory handle, keyed by parentName.
	parent     *os.Root
	parentName string
	// buffer 为流式复制与摘要计算复用的缓冲切片。
	// buffer is the reusable scratch slice for streaming copies and hashing.
	buffer []byte
}

// closeParent 释放缓存的子目录句柄，根目录仍归安装流程管理。
// closeParent releases the cached subdirectory handle while leaving root ownership with the installer.
func (m *materializer) closeParent() {
	if m.parent != nil {
		_ = m.parent.Close()
		m.parent = nil
	}
}

// writeFile 在已验证的父目录中独占创建新文件，写入时同步核对内容。
// 非 Windows 平台通过打开的句柄设置权限，Windows 在关闭后设置只读属性。
// writeFile exclusively creates a new file inside the verified parent directory and verifies content while writing.
// Non-Windows platforms set mode via the open handle; Windows applies read-only attributes after closing.
func (m *materializer) writeFile(reader io.Reader, entry member, critical criticalFile) error {
	name := filepath.FromSlash(entry.Path)
	dir, base := filepath.Dir(name), filepath.Base(name)
	parent := m.root
	// 复用最近一次打开的父目录句柄，降低连续写入同目录小文件时的目录打开开销。
	// Reuse the last opened parent handle to reduce directory open overhead across consecutive files in the same directory.
	if dir != "." {
		if m.parent == nil || m.parentName != dir {
			m.closeParent()
			if opened, err := m.root.OpenRoot(dir); err != nil {
				return err
			} else {
				m.parent, m.parentName = opened, dir
			}
		}
		parent = m.parent
	}
	// O_CREATE|O_EXCL 确保只创建新文件，拒绝覆盖已存在条目或跟随既有符号链接。
	// O_CREATE|O_EXCL guarantees creation of a fresh file, refusing to overwrite existing entries or follow symlinks.
	file, err := parent.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = copyVerified(reader, file, entry, critical, m.buffer)
	if err == nil && runtime.GOOS != "windows" {
		err = file.Chmod(os.FileMode(entry.Mode))
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	// Windows 在句柄关闭后仅针对只读文件（清除 0o200 位）调用 Chmod。
	// On Windows, call Chmod after closing only for read-only files (owner-write bit 0o200 cleared).
	if runtime.GOOS == "windows" && entry.Mode&0o200 == 0 {
		return parent.Chmod(base, os.FileMode(entry.Mode))
	}
	return nil
}

// copyVerified 一次读取同时计算整文件摘要、必要的分块摘要并按需写入目标。
// out 为 nil 时同一流程可用于检查现有安装。
// copyVerified computes the full-file digest and any required chunk digests in a single pass while optionally writing to out.
// Passing a nil out reuses the same logic to verify an existing installation.
func copyVerified(in io.Reader, out io.Writer, entry member, critical criticalFile, buffer []byte) error {
	digest := sha256.New()
	var sink io.Writer = digest
	if out != nil {
		sink = io.MultiWriter(out, digest)
	}
	if len(critical.Chunks) > 1 {
		// 单块摘要与整文件摘要相同，已在索引校验时核对。多块文件还要逐块检查实际长度和独立摘要。
		// Single-chunk digests match the full-file digest already checked by the index; multi-chunk files also verify each chunk's length and digest.
		chunkHash := sha256.New()
		for i, want := range critical.Chunks {
			size := min(chunkSize, entry.Size-int64(i)*chunkSize)
			n, err := io.CopyBuffer(io.MultiWriter(sink, chunkHash), io.LimitReader(in, size), buffer)
			if err != nil {
				return err
			}
			if n != size || hex.EncodeToString(chunkHash.Sum(nil)) != want {
				return fmt.Errorf("critical file SHA-256 mismatch at offset %d", int64(i)*chunkSize)
			}
			chunkHash.Reset()
		}
		// 再探测 1 字节，确保最后一块之后没有多余尾随数据。
		// Probe 1 extra byte to ensure no trailing data remains after the final chunk.
		var extra [1]byte
		if _, err := io.ReadFull(in, extra[:]); err != io.EOF {
			return fmt.Errorf("unexpected bytes after critical file data: %v", err)
		}
	} else {
		// 多读 1 字节上限以区分恰好等长与输入超长，避免额外分配缓冲。
		// Limit to size+1 to distinguish exact length from oversized input without extra buffering.
		n, err := io.CopyBuffer(sink, io.LimitReader(in, entry.Size+1), buffer)
		if err != nil {
			return err
		}
		if n != entry.Size {
			return fmt.Errorf("size mismatch")
		}
	}
	if hex.EncodeToString(digest.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("SHA-256 mismatch")
	}
	return nil
}
