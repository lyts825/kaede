// archive_stream.go 提供源码对象大小检查、流式摘要、压缩 TAR 解码分派及带配额与尾零检测的 TAR 读取器。
// archive_stream.go provides source object size checks, streaming digests, compressed TAR decoder dispatch, and a bounded TAR reader with trailing-zero validation.

package registry

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// 分开限制归档输入、单个成员、展开文件总量、解码流、条目数与解码窗口。
// 解码预算（9 GiB）高于文件输出预算（8 GiB），以容纳 TAR 头部、PAX 元数据和块填充。
// Separate caps bound archive input, single members, extracted file output, decoded stream bytes, entry counts, and decoder windows.
// The decoded budget (9 GiB) exceeds the file output budget (8 GiB) to accommodate TAR headers, PAX metadata, and block padding.
const (
	maxSourceArchiveInput   = 2 << 30  // 原始压缩归档最大输入（2 GiB） / Maximum compressed raw archive input (2 GiB)
	maxSourceArchiveFile    = 1 << 30  // 单个成员或逐文件来源最大长度（1 GiB） / Maximum size of a single archive member or raw source file (1 GiB)
	maxSourceArchiveOutput  = 8 << 30  // 展开后的文件字节总量上限（8 GiB） / Maximum total extracted file bytes (8 GiB)
	maxSourceArchiveDecoded = 9 << 30  // 解压后的完整 TAR 字节流上限（9 GiB） / Maximum decoded TAR byte stream length (9 GiB)
	maxSourceArchiveEntries = 250000   // 逻辑树允许的最大条目总数 / Maximum number of entries allowed in the logical tree
	maxDecoderWindow        = 64 << 20 // LZMA2/Zstd 解码字典与窗口上限（64 MiB） / Maximum LZMA2/Zstd dictionary and window size (64 MiB)
	// XZ 解码器还会保留流内各块的索引记录。额外收紧压缩输入大小（128 MiB），独立限制这部分存储，
	// 不能只依赖 LZMA2 字典和解码字节上限。
	// The XZ decoder also retains per-block index records in memory; cap compressed input separately at 128 MiB
	// instead of relying solely on the LZMA2 dictionary and decoded-byte limits.
	maxSourceXZInput = 128 << 20
)

// sourceArchiveSize 检查源码归档的常规文件类型和允许的非空长度。
// sourceArchiveSize validates that a source archive is a regular file with a permitted non-empty size.
func sourceArchiveSize(file *os.File) (int64, error) {
	return sourceObjectSize(file, false)
}

// sourceObjectSize 归档必须非空，逐文件来源允许空文件并使用单个源码文件的大小上限。
// sourceObjectSize checks regular-file size bounds: archives must be non-empty, whereas raw per-file sources may be empty and use the single-file cap.
func sourceObjectSize(file *os.File, raw bool) (int64, error) {
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if raw {
		if !info.Mode().IsRegular() || info.Size() > maxSourceArchiveFile {
			return 0, fmt.Errorf("expected a regular source file of at most %d bytes", int64(maxSourceArchiveFile))
		}
	} else if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSourceArchiveInput {
		return 0, fmt.Errorf("expected a regular source archive of 1 to %d bytes", int64(maxSourceArchiveInput))
	}
	return info.Size(), nil
}

// hashSourceArchive 在归档大小限制内计算原始传输字节的摘要，
// 同时返回后续解码应使用的文件长度。
// hashSourceArchive computes the SHA-256 digest of raw archive bytes within size limits and returns the file length to use for decoding.
func hashSourceArchive(file *os.File) (string, int64, error) {
	return hashSourceObject(file, false)
}

// hashSourceObject 使用独立区段从文件开头计算摘要，保留原文件游标。额外探测一个字节，
// 以发现统计大小后内容增长或截短。
// hashSourceObject hashes the file from offset 0 using an independent section reader so the caller's cursor is preserved.
// It probes one extra byte to detect growth or truncation after Stat.
func hashSourceObject(file *os.File, raw bool) (string, int64, error) {
	size, err := sourceObjectSize(file, raw)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.NewSectionReader(file, 0, size+1))
	if err != nil {
		return "", 0, err
	}
	if n != size {
		return "", 0, fmt.Errorf("source object size changed while reading")
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), size, nil
}

// readCompressedTar 根据文件头选择支持的压缩格式，未显式允许时不尝试直接解析裸 TAR。
// readCompressedTar selects a supported compressed format from header magic bytes and refuses plain uncompressed TAR unless explicitly enabled.
func (x *extractor) readCompressedTar(source *io.SectionReader, magic [6]byte) error {
	return x.readArchiveTar(source, magic, false)
}

// readArchiveTar 识别 gzip、XZ 和 Zstandard，并限制解码器的内存使用。
// 只有调用方显式允许时才把未识别的输入作为未压缩 TAR 读取。
// readArchiveTar detects gzip, XZ, and Zstandard streams while bounding decoder memory usage.
// Unrecognized inputs are parsed as plain TAR only when explicitly allowed by the caller.
func (x *extractor) readArchiveTar(source *io.SectionReader, magic [6]byte, plainTar bool) error {
	input := bufio.NewReaderSize(source, 64<<10)
	switch {
	case string(magic[:2]) == "\x1f\x8b": // gzip 魔数 / gzip magic bytes
		reader, err := gzip.NewReader(input)
		if err != nil {
			return err
		}
		defer reader.Close()
		return x.readTar(reader)
	case string(magic[:]) == "\xfd7zXZ\x00": // XZ 流头魔数 / XZ stream header magic bytes
		if source.Size() > maxSourceXZInput {
			return fmt.Errorf("XZ source archive input exceeds %d bytes", maxSourceXZInput)
		}
		reader, err := (xz.ReaderConfig{DictCap: maxDecoderWindow}).NewReader(input)
		if err != nil {
			return err
		}
		return x.readTar(reader)
	// 匹配 Zstandard 标准帧魔数（FD 2F B5 28 小端）或可跳过帧魔数（50..5F 2A 4D 18 小端）。
	// 禁用并发和缓冲池复用来将内存严格限制在解码窗口上限以内。
	// Match Zstandard frame magic (little-endian FD 2F B5 28) or skippable frame magic (little-endian 50..5F 2A 4D 18).
	// Disable concurrency and buffer pooling to keep memory strictly within the decoder window limit.
	case string(magic[:4]) == "\x28\xb5\x2f\xfd", magic[0]&0xf0 == 0x50 && string(magic[1:4]) == "\x2a\x4d\x18":
		reader, err := zstd.NewReader(input, zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxDecoderWindow), zstd.WithDecoderMaxWindow(maxDecoderWindow),
			zstd.WithDecodeBuffersBelow(0))
		if err != nil {
			return err
		}
		defer reader.Close()
		return x.readTar(reader)
	default:
		if plainTar {
			return x.readTar(input)
		}
		return fmt.Errorf("unsupported source archive format; expected ZIP, tar.gz, tar.xz or tar.zst")
	}
}

// tarStream 统计已解码的 TAR 字节总数及结尾连续零字节数，并保留底层的终止错误供后续检查。
// tarStream tracks total decoded TAR bytes and trailing consecutive zero bytes while caching any terminal error for subsequent reads.
type tarStream struct {
	source    io.Reader // 底层解压流或裸 TAR 输入 / Underlying decompressed stream or plain TAR reader
	limit     int64     // 允许解码的最大字节总数 / Maximum total bytes permitted to be decoded
	read      int64     // 已从 source 累计读取的字节数 / Cumulative bytes read from source
	tailZeros int64     // 截至当前流尾的连续零字节长度，可跨多次 Read 累计 / Length of consecutive trailing zero bytes across Read calls
	terminal  error     // 缓存首次遇到的 EOF、超限或解压错误，后续读取直接重放 / Cached terminal EOF, overflow, or decoder error replayed on later reads
}

// Read 将单次读取限制在剩余额度内，额度耗尽后探测真实结尾。跨读取累计尾部零字节，
// 使跨块的结束标记仍能被识别。
// Read caps each read at the remaining byte quota and probes for true EOF once exhausted.
// Trailing zero bytes are accumulated across reads so end-of-archive markers spanning read boundaries remain detectable.
func (r *tarStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	remaining := r.limit - r.read
	if remaining == 0 {
		// 达到配额后额外探测 1 字节，区分恰好落在上限处的合法 EOF 与超限输入。
		// Probe one extra byte once the quota is reached to distinguish a legal EOF at the exact limit from an oversized stream.
		var extra [1]byte
		n, err := r.source.Read(extra[:])
		if n != 0 {
			err = fmt.Errorf("decoded tar stream exceeds %d bytes", r.limit)
		}
		r.terminal = err
		return 0, err
	}
	p = p[:min(int64(len(p)), remaining)]
	n, err := r.source.Read(p)
	r.terminal = err
	r.read += int64(n)
	// 从本次读取切片末尾反向扫描连续零字节；一旦出现非零字节就重置此前的连续计数。
	// Scan backward from the end of this chunk for consecutive zero bytes; reset the prior run if any nonzero byte appears.
	end := n
	for end > 0 && p[end-1] == 0 {
		end--
	}
	if end != 0 {
		r.tailZeros = 0
	}
	r.tailZeros += int64(n - end)
	return n, err
}

// checkPadding 继续消费 TAR 终止符后的补零与压缩流尾部，拒绝额外非零载荷，
// 并把解压器的校验和错误传回调用方。
// checkPadding drains zero padding and compressed stream trailers after the TAR end marker, rejecting nonzero trailing data
// and surfacing any decompressor checksum error to the caller.
func (r *tarStream) checkPadding() error {
	var block [32 << 10]byte
	for {
		n, err := r.Read(block[:])
		// Read 在遇到任何非零字节时都会截断 tailZeros，因此只有在整个 block 全为零时 tailZeros 才会 >= n。
		// Read resets tailZeros upon any nonzero byte, so tailZeros >= n holds only when the entire block is zero.
		if int64(n) > r.tailZeros {
			return fmt.Errorf("nonzero data after tar end marker")
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
