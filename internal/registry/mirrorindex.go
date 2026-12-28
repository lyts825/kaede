// 文件 mirrorindex.go 在调用标准 archive/zip 前预检离线镜像 ZIP 的 EOCD/ZIP64 索引边界与规模。
// File mirrorindex.go pre-validates offline mirror ZIP EOCD/ZIP64 central directory bounds and
// entry limits before invoking archive/zip.

package registry

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// 按 ZIP 与 ZIP64 规范的固定尾部尺寸定位中央目录，同时为可变长度的归档注释预留空间。
// Fixed ZIP and ZIP64 trailer record sizes used to locate the central directory while bounding variable comments.
const (
	// zipEndSize 为标准 EOCD 固定记录长度（不含变长注释）。
	// zipEndSize is the fixed size of a standard End of Central Directory record without comment.
	zipEndSize = 22
	// zip64EndSize 为 ZIP64 EOCD 最小固定记录长度。
	// zip64EndSize is the minimum fixed size of a ZIP64 End of Central Directory record.
	zip64EndSize = 56
	// zip64Locator 为 ZIP64 EOCD 定位记录固定长度。
	// zip64Locator is the fixed size of a ZIP64 End of Central Directory locator record.
	zip64Locator = 20
	// zipMaxComment 为 uint16 注释长度上限。
	// zipMaxComment is the maximum length of a uint16 ZIP archive comment.
	zipMaxComment = 65535
)

// openMirrorIndex 在调用标准 ZIP 读取器之前先核对索引规模和位置，
// 避免按尚未验证的归档声明分配内存。
// openMirrorIndex verifies central directory bounds and entry counts before invoking zip.NewReader
// to avoid allocating based on untrusted archive headers.
func openMirrorIndex(input io.ReaderAt, size int64) (*zip.Reader, error) {
	if err := checkMirrorIndex(input, size); err != nil {
		return nil, err
	}
	return zip.NewReader(input, size)
}

// checkMirrorIndex archive/zip 可能在读取首个中央目录成员之前按 ZIP64 条目数预分配内存。
// 先检查数量和目录大小，底层 ReaderAt 的实际读取预算仍独立生效。
// checkMirrorIndex validates entry count and central directory size because archive/zip may preallocate
// from ZIP64 counts before reading the first member; the underlying ReaderAt read budget still applies independently.
func checkMirrorIndex(input io.ReaderAt, size int64) error {
	tailStart := max(int64(0), size-zipEndSize-zipMaxComment)
	tail := make([]byte, size-tailStart)
	if _, err := input.ReadAt(tail, tailStart); err != nil {
		return err
	}
	var end []byte
	var endOffset int64
	// 从末尾反向查找结束记录，并要求声明的注释长度恰好覆盖剩余字节，
	// 避免误用注释中的相同字节序列。
	// Scan backward for the EOCD signature and require the declared comment length to match the
	// trailing bytes exactly so embedded signatures inside comments are ignored.
	for i := len(tail) - zipEndSize; i >= 0; i-- {
		if string(tail[i:i+4]) == "PK\x05\x06" &&
			int(binary.LittleEndian.Uint16(tail[i+20:])) == len(tail)-i-zipEndSize {
			end, endOffset = tail[i:], tailStart+int64(i)
			break
		}
	}
	if end == nil {
		return zip.ErrFormat
	}
	if binary.LittleEndian.Uint32(end[4:8]) != 0 {
		return fmt.Errorf("multiple-disk registry ZIPs are unsupported")
	}
	localRecords := uint64(binary.LittleEndian.Uint16(end[8:]))
	records := uint64(binary.LittleEndian.Uint16(end[10:]))
	directorySize := uint64(binary.LittleEndian.Uint32(end[12:]))
	directoryOffset := uint64(binary.LittleEndian.Uint32(end[16:]))
	endOfDirectory := uint64(endOffset)
	// 普通字段达到哨兵值时检查 ZIP64 定位记录，确认偏移有界且属于单卷后才读取宽字段。
	// When standard fields hit sentinel values, inspect the ZIP64 locator and read the wide EOCD
	// only after confirming single-disk layout and bounded offsets.
	if (records == 0xffff || directorySize == 0xffffffff || directoryOffset == 0xffffffff) && endOffset >= zip64Locator {
		var locator [zip64Locator]byte
		if _, err := input.ReadAt(locator[:], endOffset-zip64Locator); err != nil {
			return err
		}
		if bytes.HasPrefix(locator[:], []byte("PK\x06\x07")) {
			offset := binary.LittleEndian.Uint64(locator[8:])
			// locator[4:8] 为 ZIP64 EOCD 所在盘号（须为 0），locator[16:20] 为总盘数（须为 1）。
			// locator[4:8] is the disk containing the ZIP64 EOCD (must be 0); locator[16:20] is total disks (must be 1).
			if binary.LittleEndian.Uint32(locator[4:]) != 0 || binary.LittleEndian.Uint32(locator[16:]) != 1 ||
				endOffset < zip64Locator+zip64EndSize || offset > uint64(endOffset-zip64Locator-zip64EndSize) {
				return zip.ErrFormat
			}
			var wide [zip64EndSize]byte
			if _, err := input.ReadAt(wide[:], int64(offset)); err != nil {
				return err
			}
			// wide[4:12] 为不包含前 12 字节（签名+大小字段本身）的记录体长度；wide[16:24] 合并校验当前盘号与中央目录起始盘号均为 0。
			// wide[4:12] is the record body size excluding the first 12 bytes (signature + size field);
			// wide[16:24] checks both the current disk and central-directory start disk are 0 in one read.
			if !bytes.HasPrefix(wide[:], []byte("PK\x06\x06")) || binary.LittleEndian.Uint64(wide[4:]) < zip64EndSize-12 || binary.LittleEndian.Uint64(wide[16:24]) != 0 {
				return zip.ErrFormat
			}
			localRecords = binary.LittleEndian.Uint64(wide[24:])
			records = binary.LittleEndian.Uint64(wide[32:])
			directorySize = binary.LittleEndian.Uint64(wide[40:])
			directoryOffset = binary.LittleEndian.Uint64(wide[48:])
			endOfDirectory = offset
		}
	}
	if records != localRecords {
		return fmt.Errorf("multiple-disk registry ZIPs are unsupported")
	}
	if records > mirrorZIPMaxEntries || directorySize > mirrorZIPMaxIndex {
		return fmt.Errorf("registry ZIP central directory exceeds its entry or byte limit")
	}
	// 先检查起点再用减法比较剩余空间，避免不可信的偏移和长度相加溢出。
	// Check the start offset first and subtract remaining space to prevent integer overflow on untrusted lengths.
	if directoryOffset > endOfDirectory || directorySize > endOfDirectory-directoryOffset {
		return io.ErrUnexpectedEOF
	}
	return nil
}
