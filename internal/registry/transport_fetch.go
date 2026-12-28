// transport_fetch.go 实现 HTTP 对象下载流程，包括并发名额控制、请求校验、有界退避重试、响应范围核验与限频进度回调。
// transport_fetch.go implements HTTP object fetching including concurrency slots, request validation, bounded retry/backoff, range verification, and throttled progress reporting.

package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 限制常规进度通知的频率和单次退避时间，完成通知无需等待下一个间隔。
// Bound regular progress notification frequency and single retry backoff duration; completion notifications fire immediately.
const (
	fetchProgressInterval = 500 * time.Millisecond // 常规进度回调最小时间间隔 / Minimum interval between non-final progress callbacks.
	maxFetchRetryDelay    = 5 * time.Second        // 单次重试退避或 Retry-After 等待上限 / Maximum single retry backoff or Retry-After wait duration.
)

// errDownloadIntegrity 标记长度、响应范围或摘要不一致。多个候选都失败时，
// 这类错误优先于普通的对象缺失。
// errDownloadIntegrity marks length, byte-range, or digest mismatches. When multiple candidates fail,
// integrity errors take precedence over plain object-not-found errors.
var errDownloadIntegrity = errors.New("ARTIFACT_UNTRUSTED: invalid downloaded object")

// fetchFailure 分开记录本次失败的原因、是否可重试、是否须放弃续传前缀以及服务端要求的等待时间。
// fetchFailure separately records the attempt error, retryability, whether to discard the resumable prefix, and server-requested wait time.
type fetchFailure struct {
	err   error         // 本次尝试的诊断错误；为 nil 表示请求成功 / Diagnostic error for this attempt; nil indicates success.
	retry bool          // 是否允许在当前候选地址上按退避策略重试 / Whether retrying this candidate with backoff is permitted.
	reset bool          // 是否须清理无效的断点续传前缀并从头重下一次 / Whether to remove an invalid partial prefix and restart from byte 0 once.
	delay time.Duration // 服务端通过 Retry-After 建议的最小等待时长 / Minimum wait duration requested via Retry-After.
}

// Fetch 在调用方尚未公开的暂存区中新建文件。一次请求的所有候选及重试共用一个并发名额，
// 验证后的复用和最终发布由缓存层负责。
// Fetch creates a new file inside the caller's unpublished staging area. All candidates and retries for one request share a single concurrency slot;
// verified reuse and final publication belong to the cache layer.
func (t *Transport) Fetch(ctx context.Context, req FetchRequest, destination string) (FetchResult, error) {
	if err := validateFetchRequest(req, destination); err != nil {
		return FetchResult{}, err
	}
	// 在遍历候选地址之前占用并发名额，保证单个对象的全部重试与回退只占 1 个槽位。
	// Acquire the concurrency slot before iterating candidates so all retries and fallbacks for one object consume only one slot.
	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		return FetchResult{}, ctx.Err()
	}
	var best error
	for _, candidate := range req.URLs {
		result, err := t.fetchCandidate(ctx, req, candidate, destination)
		if err == nil {
			return result, nil
		}
		if ctx.Err() != nil {
			return FetchResult{}, ctx.Err()
		}
		// 优先保留完整性问题。后续站点的普通缺失不能覆盖前面已确定的校验失败。
		// Preserve integrity errors over plain not-found responses from subsequent mirrors.
		if best == nil || errors.Is(best, ErrDownloadNotFound) || errors.Is(err, errDownloadIntegrity) {
			best = err
		}
	}
	return FetchResult{}, best
}

// validateFetchRequest 检查下载上限、目标路径及摘要，确保能多读一个字节探测越界。
// 条件请求和按摘要续传不能混用。
// validateFetchRequest checks limits, staging path, and digest so reading one extra probe byte cannot overflow.
// Conditional requests and digest-pinned resumable downloads are mutually exclusive.
func validateFetchRequest(req FetchRequest, destination string) error {
	// 拒绝 MaxInt64，避免后续构造 MaxBytes+1 探测超长响应时发生整数溢出。
	// Reject MaxInt64 so computing MaxBytes+1 to detect oversized responses cannot overflow.
	if len(req.URLs) == 0 || req.MaxBytes <= 0 || req.MaxBytes == math.MaxInt64 || destination == "" ||
		(req.SHA256 != "" && !validDigest(req.SHA256)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: invalid download candidates, limit, SHA-256 or destination")
	}
	if req.PartialPath != "" && (req.SHA256 == "" || filepath.Clean(req.PartialPath) == filepath.Clean(destination)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: resumable downloads need a digest and separate partial file")
	}
	if req.IfNoneMatch != "" && (req.SHA256 != "" || len(req.URLs) != 1 || !validFetchETag(req.IfNoneMatch)) {
		return fmt.Errorf("DOWNLOAD_CONFIGURATION: conditional metadata requires one URL and a valid ETag")
	}
	if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("DOWNLOAD_FAILED: staging destination is unavailable")
	}
	return nil
}

// fetchCandidate 对一个候选地址执行有界重试。无效续传记录只允许清除并从头重试一次，
// 其他可重试失败按退避规则等待。
// fetchCandidate performs bounded retries for one candidate URL. Invalid partial state may be cleared and restarted at most once;
// other retryable failures wait with exponential backoff.
func (t *Transport) fetchCandidate(ctx context.Context, req FetchRequest, candidate, destination string) (FetchResult, error) {
	reset := false
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return FetchResult{}, err
		}
		part := loadFetchPartial(req.PartialPath, candidate, req.MaxBytes)
		result, failure := t.fetchAttempt(ctx, req, candidate, destination, part)
		if failure.err == nil {
			return result, nil
		}
		// 无效续传记录最多自动清除并从头重试一次，避免反复重置陷入循环。
		// Clear invalid partial state and restart from zero at most once to avoid infinite reset loops.
		if failure.reset && !reset {
			if err := removeFetchPartial(req.PartialPath); err != nil {
				return FetchResult{}, fmt.Errorf("DOWNLOAD_FAILED: cannot remove invalid partial download")
			}
			reset = true
			continue
		}
		if !failure.retry || retries >= t.options.Retries {
			return FetchResult{}, failure.err
		}
		// 等待时长取服务端 Retry-After 与指数退避（100ms 起翻倍、封顶 5s）的较大值。
		// Wait for the larger of Retry-After and exponential backoff (doubling from 100ms, capped at 5s).
		delay := max(failure.delay, min(maxFetchRetryDelay, 100*time.Millisecond<<retries))
		retries++
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return FetchResult{}, ctx.Err()
		}
	}
}

// fetchAttempt 处理一次 HTTP 交换，先验证状态、范围和内容编码，
// 再限量写入并核对实际长度与摘要。只有可恢复的中断才保留下载前缀。
// fetchAttempt executes one HTTP exchange, validating status, byte range, and content encoding before bounded streaming and digest checks.
// Only recoverable interruptions retain the downloaded prefix.
func (t *Transport) fetchAttempt(ctx context.Context, req FetchRequest, candidate, destination string, part fetchPartial) (FetchResult, fetchFailure) {
	resp, err := t.request(ctx, candidate, req.IfNoneMatch, part)
	if err != nil {
		if errors.Is(err, errDownloadPolicy) {
			return FetchResult{}, fetchFailure{err: errDownloadPolicy}
		}
		// net/http 的原始错误可能包含完整 URL 或代理凭据，对外只报告请求失败。
		// Raw net/http errors can leak full URLs or proxy credentials; return a sanitized failure message.
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: HTTP request failed"), retry: true}
	}
	defer resp.Body.Close()
	etag := responseFetchETag(resp)
	if resp.StatusCode == http.StatusNotModified {
		validator := resp.Request.Header.Get("If-None-Match")
		if validator != "" && (len(resp.Header.Values("ETag")) == 0 ||
			strings.TrimPrefix(etag, "W/") == strings.TrimPrefix(validator, "W/")) {
			return FetchResult{NotModified: true, ETag: etag}, fetchFailure{}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: unexpected HTTP 304 or ETag", errDownloadIntegrity)}
	}
	failure := checkDownloadStatus(resp)
	if failure.err != nil {
		return FetchResult{}, failure
	}

	size, total, err := fetchResponseRange(resp, etag, part)
	if err != nil {
		return FetchResult{}, fetchFailure{err: err, reset: resp.Request.Header.Get("Range") != ""}
	}
	if total > req.MaxBytes || (total == 0 && !req.AllowEmpty) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: declared length is outside the download limit", errDownloadIntegrity)}
	}
	// 内容长度、续传偏移和摘要针对同一份原始字节，不能接受自动解压或其他编码后的响应。
	// Length, resume offset, and digest apply to the same raw wire bytes, so reject transparent decompression or non-identity Content-Encoding.
	if enc := resp.Header.Values("Content-Encoding"); resp.Uncompressed || (len(enc) != 0 &&
		(len(enc) != 1 || !strings.EqualFold(strings.TrimSpace(enc[0]), "identity"))) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: unsupported Content-Encoding", errDownloadIntegrity)}
	}

	record := fetchPartial{
		Candidate: digestBytes([]byte(candidate)),
		Resource:  fetchResourceDigest(resp.Request.URL),
		ETag:      etag,
		Size:      size,
		Total:     total,
	}
	file, err := openFetchFile(ctx, destination, req.PartialPath, record)
	if err != nil {
		if ctx.Err() != nil {
			return FetchResult{}, fetchFailure{err: ctx.Err()}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot open the download staging file"), reset: size > 0}
	}
	defer file.close()
	writeProgress := t.fetchProgress(req, size, total)
	limit := req.MaxBytes
	if total >= 0 {
		limit = total
	}
	// 额外读取一个字节来检测超长响应，断点续传时先从预算中扣除已有前缀。
	// Read one extra byte to detect oversized responses, deducting any resumed prefix from the remaining budget.
	body := io.LimitReader(resp.Body, limit-size+1)
	written, copyErr := io.Copy(file.writer(writeProgress), body)
	size += written
	// 本地磁盘写入故障直接终止且不保留前缀，以免下次基于已损坏状态续传。
	// Abort immediately without retaining the prefix on local write errors so retries do not build on corrupted state.
	if file.writeErr != nil {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot write the download staging file")}
	}
	if size > req.MaxBytes || (total >= 0 && size > total) || (copyErr == nil && size == 0 && !req.AllowEmpty) {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: streamed length is outside the download limit", errDownloadIntegrity)}
	}
	// 网络中断或提前结束时先提交检查点，供下一次重试继续追加。
	// On network interruption or premature EOF, commit a checkpoint so the next retry can append from there.
	if copyErr != nil || (total >= 0 && size != total) {
		if err := file.keepPartial(); err != nil {
			return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot save partial download")}
		}
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: HTTP response body was interrupted"), retry: true}
	}
	digest := file.digest()
	if req.SHA256 != "" && req.SHA256 != digest {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("%w: SHA-256 mismatch, expected %s, got %s", errDownloadIntegrity, req.SHA256, digest)}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, fetchFailure{err: err}
	}
	if err := file.finish(destination); err != nil {
		return FetchResult{}, fetchFailure{err: fmt.Errorf("DOWNLOAD_FAILED: cannot finish the download staging file")}
	}
	writeProgress(size, true)
	// 重定向后的验证器属于最终地址，不能用于下次请求原配置地址。只保留此次取得的正文。
	// A validator from a redirected response belongs to the final URL and must not be sent to the original configured URL next time.
	if resp.Request.Response != nil {
		etag = ""
	}
	return FetchResult{SHA256: digest, Size: size, ETag: etag}, fetchFailure{}
}

// checkDownloadStatus 将 HTTP 状态区分为成功、对象缺失、续传范围失效和暂时故障。
// 只有超时、限流及服务端错误进入普通重试。
// checkDownloadStatus classifies HTTP status codes into success, missing object, invalid resume range, and transient failures.
// Only timeouts, rate limits, and 5xx server errors enter normal retry.
func checkDownloadStatus(resp *http.Response) fetchFailure {
	switch status := resp.StatusCode; {
	case status == http.StatusOK || status == http.StatusPartialContent:
		return fetchFailure{}
	case status == http.StatusNotFound || status == http.StatusGone:
		return fetchFailure{err: ErrDownloadNotFound}
	case status == http.StatusRequestedRangeNotSatisfiable && resp.Request.Header.Get("Range") != "":
		return fetchFailure{err: fmt.Errorf("%w: origin rejected the saved byte range", errDownloadIntegrity), reset: true}
	default:
		retry := status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status <= 599
		return fetchFailure{
			err:   fmt.Errorf("DOWNLOAD_FAILED: HTTP %d", status),
			retry: retry,
			delay: fetchRetryDelay(resp.Header.Get("Retry-After")),
		}
	}
}

// fetchResponseRange 返回本次写入的起始偏移和对象总长度。完整响应从零开始，
// 部分响应必须与前缀的 ETag、起点、总长度和末尾位置完全一致。
// fetchResponseRange returns the write start offset and total object length. Full responses start at 0;
// partial responses must exactly match the saved prefix ETag, start offset, total length, and final byte position.
func fetchResponseRange(resp *http.Response, etag string, part fetchPartial) (int64, int64, error) {
	values := resp.Header.Values("Content-Range")
	if resp.StatusCode == http.StatusOK && len(values) == 0 {
		return 0, resp.ContentLength, nil
	}
	// 206 部分响应须匹配本次请求的 Range、相同的强 ETag、连续到达总长末尾的区间，
	// 且声明的 Content-Length（若有）与区间字节数一致。
	// A 206 response must match the requested Range, the identical strong ETag, a contiguous span ending at total-1,
	// and a declared Content-Length (if present) equal to the span length.
	if resp.StatusCode == http.StatusPartialContent && len(values) == 1 &&
		resp.Request.Header.Get("Range") != "" && etag == part.ETag {
		span, length, found := strings.Cut(strings.TrimPrefix(values[0], "bytes "), "/")
		start, end, separated := strings.Cut(span, "-")
		from, okFrom := parseRangeNumber(start)
		to, okTo := parseRangeNumber(end)
		total, okTotal := parseRangeNumber(length)
		if strings.HasPrefix(values[0], "bytes ") && found && separated && okFrom && okTo && okTotal &&
			from == part.Size && total == part.Total && to == total-1 &&
			(resp.ContentLength < 0 || resp.ContentLength == total-from) {
			return from, total, nil
		}
	}
	return 0, 0, fmt.Errorf("%w: invalid HTTP byte range", errDownloadIntegrity)
}

// parseRangeNumber 只解析能放入 int64 的非负十进制数，拒绝符号、空白和溢出值。
// parseRangeNumber parses only non-negative decimal integers fitting in int64, rejecting signs, whitespace, and overflow.
func parseRangeNumber(value string) (int64, bool) {
	if value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	n, err := strconv.ParseInt(value, 10, 64)
	return n, err == nil
}

// fetchRetryDelay 接受 Retry-After 的秒数和 HTTP 日期两种形式，
// 并限制服务端可指定的最大等待时间。
// fetchRetryDelay parses both delta-seconds and HTTP-date forms of Retry-After, capped at maxFetchRetryDelay.
func fetchRetryDelay(header string) time.Duration {
	if seconds, ok := parseRangeNumber(header); ok {
		return time.Duration(min(seconds, int64(maxFetchRetryDelay/time.Second))) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil {
		return min(maxFetchRetryDelay, time.Until(date))
	}
	return 0
}

// readFetchLimit 最多读取上限加一字节。若超限则报告错误，
// 避免把恰好等于上限的前缀当作完整输入。
// readFetchLimit reads up to maxBytes+1 bytes and errors if exceeded so a truncated prefix is never mistaken for complete input.
func readFetchLimit(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("input exceeds size limit")
	}
	return data, err
}

// fetchProgress 为单个请求生成限频进度回调，立即报告起点，完成时强制通知。
// 传输实例内各请求共用回调锁。
// fetchProgress creates a rate-limited progress reporter that emits the starting offset immediately and always emits completion,
// serialized across requests via the transport mutex.
func (t *Transport) fetchProgress(req FetchRequest, downloaded, total int64) func(int64, bool) {
	if t.options.Progress == nil {
		return func(int64, bool) {}
	}
	label := req.Label
	if label == "" {
		label = req.SHA256
	}
	var last time.Time
	report := func(size int64, done bool) {
		if done || time.Since(last) >= fetchProgressInterval {
			t.progress.Lock()
			defer t.progress.Unlock()
			t.options.Progress(FetchProgress{Label: label, Downloaded: size, Total: total, Done: done})
			last = time.Now()
		}
	}
	report(downloaded, false)
	return report
}
