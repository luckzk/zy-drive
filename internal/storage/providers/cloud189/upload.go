// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// upload.go — chunked upload (plan §2.7): initMultiUpload →
// per-part getMultiUploadUrls → part PUTs → commitMultiUploadFile.
// The whole-file MD5 + per-part MD5s are computed in one
// sequential hash pass before any part is sent (the commit needs
// them); parts are then re-read from a ReaderAt — a seekable
// reader directly, a stream via a spool file (Drime's pattern).
//
// Concurrency 3, per-part retry 3 with 1s backoff (plan §2.7,
// matching the reference's errgroup settings). A part URL is
// fetched per part (the API caps the body size of one call).
//
// Rapid-hit deviation (plan §2.7 vs the reference): the
// reference's StreamUpload IGNORES init's fileDataExists and
// always uploads every part; ZyDrive checks it and, on 1,
// skips the parts and commits with {uploadFileId, isLog:0,
// opertype:3} — the reference's FastUpload commit form. The
// bytes are already on the server; re-uploading them would only
// burn the free account's 2 GB/day quota.

const (
	// uploadConcurrency is the part-upload worker count.
	uploadConcurrency = 3
	// uploadPartRetries is the per-part attempt count (1 + 2
	// retries) on transport failures.
	uploadPartRetries = 3
	// uploadPartRetryWait is the backoff between part attempts.
	uploadPartRetryWait = time.Second
	// uploadSpoolMemory is how much of a stream is buffered in
	// memory before spilling to a temp file (Drime's number).
	uploadSpoolMemory = 32 << 20
)

// emptyFileMD5 is the MD5 of zero bytes, uppercase hex — the
// fileMd5/sliceMd5 a 0-byte upload reports (plan §2.7).
const emptyFileMD5 = "D41D8CD98F00B204E9800998ECF8427E"

// casSliceSize returns the part size for a file of size bytes
// (plan §2.7, the reference's CASSliceSize rule): 10 MiB up to
// ~9.75 GiB, 20 MiB up to ~19.5 GiB, then larger so the part
// count stays under 2000 (never below 5×10 MiB).
func casSliceSize(size int64) int64 {
	const tenMiB = 10 << 20
	switch {
	case size > 2*999*tenMiB:
		n := (size + 1999*tenMiB - 1) / (1999 * tenMiB) // ceil(size/1999/10MiB)
		if n < 5 {
			n = 5
		}
		return n * tenMiB
	case size > 999*tenMiB:
		return 2 * tenMiB
	default:
		return tenMiB
	}
}

// casPartCount returns the number of parts a file of size bytes
// splits into at sliceSize: 1 when it fits in one part (and for
// a 0-byte file, one 0-byte part), else ceil(size/sliceSize).
func casPartCount(size, sliceSize int64) int {
	if size <= sliceSize {
		return 1
	}
	return int((size + sliceSize - 1) / sliceSize)
}

// sliceMD5Hex derives the commit's sliceMd5 from the per-part
// MD5s (plan §2.7): one part → the part's own MD5 (== the file
// MD5); several parts → MD5 of the "\n"-joined per-part MD5 hex
// strings, uppercase.
func sliceMD5Hex(partMD5s [][]byte) string {
	if len(partMD5s) == 1 {
		return strings.ToUpper(hex.EncodeToString(partMD5s[0]))
	}
	hexs := make([]string, len(partMD5s))
	for i, raw := range partMD5s {
		hexs[i] = strings.ToUpper(hex.EncodeToString(raw))
	}
	sum := md5.Sum([]byte(strings.Join(hexs, "\n")))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// offsetReaderAt shifts a ReaderAt by a base offset (a source
// file opened at a non-zero position).
type offsetReaderAt struct {
	ra  io.ReaderAt
	off int64
}

func (o offsetReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return o.ra.ReadAt(p, o.off+off)
}

// spoolForUpload returns a ReaderAt for the source and its true
// size, plus a cleanup (no-op when the source is used as-is).
// A ReaderAt source is read in place (an *os.File opened
// mid-file is shifted by its current offset; an unknown size is
// taken from Stat/Len when the type offers it). Anything else is
// spooled: small streams stay in memory, larger ones spill to a
// temp file (Drime's pattern). A declared size that disagrees
// with the spooled bytes is an error, never silently truncated.
func spoolForUpload(r io.Reader, size int64) (io.ReaderAt, int64, func(), error) {
	noop := func() {}
	if ra, ok := r.(io.ReaderAt); ok {
		if size < 0 {
			if f, ok := r.(*os.File); ok {
				if fi, err := f.Stat(); err == nil {
					size = fi.Size()
				}
			}
			if size < 0 {
				// bytes.Reader / strings.Reader / bytes.Buffer
				// all know their length.
				if lener, ok := r.(interface{ Len() int }); ok {
					size = int64(lener.Len())
				}
			}
			if size < 0 {
				return nil, 0, nil, fmt.Errorf("cloud189: ReaderAt 源未提供大小，无法上传")
			}
		}
		if f, ok := r.(*os.File); ok {
			if off, err := f.Seek(0, io.SeekCurrent); err == nil && off > 0 {
				// The file is positioned mid-stream: shift all
				// reads by the current offset and shrink the
				// size to the remaining bytes.
				if size -= off; size < 0 {
					size = 0
				}
				return offsetReaderAt{ra: ra, off: off}, size, noop, nil
			}
		}
		return ra, size, noop, nil
	}
	// Stream: spool it. Read the head first; if the whole stream
	// fits in memory, no temp file is ever created.
	head, err := io.ReadAll(io.LimitReader(r, uploadSpoolMemory+1))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("cloud189: 读上传流失败：%w", err)
	}
	if int64(len(head)) <= uploadSpoolMemory {
		if size >= 0 && int64(len(head)) != size {
			return nil, 0, nil, fmt.Errorf("cloud189: 上传流实际大小 %d 与声明 %d 不符", len(head), size)
		}
		return bytes.NewReader(head), int64(len(head)), noop, nil
	}
	f, err := os.CreateTemp("", "zydrive-189-upload-*")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("cloud189: 建上传临时文件失败：%w", err)
	}
	cleanup := func() { _ = f.Close(); _ = os.Remove(f.Name()) }
	if _, err := f.Write(head); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: 写上传临时文件失败：%w", err)
	}
	n, err := io.Copy(f, r)
	if err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: 读上传流失败：%w", err)
	}
	total := int64(len(head)) + n
	if size >= 0 && total != size {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: 上传流实际大小 %d 与声明 %d 不符", total, size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, nil, fmt.Errorf("cloud189: 上传临时文件定位失败：%w", err)
	}
	return f, total, cleanup, nil
}

// hashParts reads ra sequentially once and returns the whole-file
// MD5 (uppercase hex) plus one raw per-part MD5 per part — the
// commit needs the hex forms, the part URLs need the base64 of
// the raw part MD5 (partInfo "N-base64(md5)").
func hashParts(ctx context.Context, ra io.ReaderAt, size, sliceSize int64) (string, [][]byte, error) {
	count := casPartCount(size, sliceSize)
	partMD5s := make([][]byte, count)
	fileH := md5.New()
	buf := make([]byte, 1<<20)
	for i := 0; i < count; i++ {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		off := int64(i) * sliceSize
		n := sliceSize
		if rem := size - off; rem < n {
			n = rem
		}
		h := md5.New()
		sr := io.NewSectionReader(ra, off, n)
		if _, err := io.CopyBuffer(io.MultiWriter(fileH, h), sr, buf); err != nil {
			return "", nil, fmt.Errorf("cloud189: 计算文件摘要失败：%w", err)
		}
		partMD5s[i] = h.Sum(nil)
	}
	return strings.ToUpper(hex.EncodeToString(fileH.Sum(nil))), partMD5s, nil
}

// uploadPrefix is the multipart-upload path prefix (plan
// §2.7): /person for the personal cloud, /family for the family
// cloud (initMultiUpload / getMultiUploadUrls /
// commitMultiUploadFile / checkTransSecond all live under it).
func (p *Provider) uploadPrefix() string {
	if p.family {
		return "/family"
	}
	return "/person"
}

// uploadParams adds the family id to an upload call's encrypted
// params when this mount serves the family cloud (initMultiUpload
// carries it; getMultiUploadUrls / commitMultiUploadFile /
// checkTransSecond do not — the reference only sets familyId on
// init). The caller passes its own params map; it is modified
// in place and returned for chaining.
func (p *Provider) uploadParams(params Params) Params {
	if p.family {
		params["familyId"] = p.familyID
	}
	return params
}

// initMultiUpload is GET {UPLOAD}/person|family/initMultiUpload with the
// encrypted params (plan §2.7): parentFolderId, fileName
// (URL-escaped), fileSize, sliceSize, lazyCheck=1. fileMD5 /
// sliceMD5 are sent only when non-empty: the StreamUpload init
// carries none (the reference sends them at commit), the
// FastUpload init (0-byte route) carries them.
func (p *Provider) initMultiUpload(ctx context.Context, parentID, name string, size, sliceSize int64, fileMD5, sliceMD5 string) (*InitMultiUploadResp, error) {
	params := Params{
		"parentFolderId": parentID,
		"fileName":       url.QueryEscape(name),
		"fileSize":       strconv.FormatInt(size, 10),
		"sliceSize":      strconv.FormatInt(sliceSize, 10),
		"lazyCheck":      "1",
	}
	if fileMD5 != "" {
		params["fileMd5"] = fileMD5
		params["sliceMd5"] = sliceMD5
	}
	var resp InitMultiUploadResp
	if _, err := p.api.uploadGet(ctx, p.uploadPrefix()+"/initMultiUpload", p.uploadParams(params), &resp); err != nil {
		return nil, p.wrap("Upload", err)
	}
	return &resp, nil
}

// getPartUploadURL is GET {UPLOAD}/person|family/getMultiUploadUrls for
// one part (plan §2.7): partInfo is "N-base64(raw part MD5)".
// The answer's uploadUrls map is keyed "partNumber_N".
func (p *Provider) getPartUploadURL(ctx context.Context, uploadFileID string, partNo int, partMD5Raw []byte) (UploadUrlsData, error) {
	params := Params{
		"uploadFileId": uploadFileID,
		"partInfo":     fmt.Sprintf("%d-%s", partNo, base64.StdEncoding.EncodeToString(partMD5Raw)),
	}
	var resp UploadUrlsResp
	if _, err := p.api.uploadGet(ctx, p.uploadPrefix()+"/getMultiUploadUrls", params, &resp); err != nil {
		return UploadUrlsData{}, p.wrap("Upload", err)
	}
	if !strings.EqualFold(resp.Code, "SUCCESS") {
		return UploadUrlsData{}, p.wrap("Upload", fmt.Errorf("cloud189: 获取第 %d 分片上传地址失败（code=%s）", partNo, resp.Code))
	}
	data, ok := resp.Data["partNumber_"+strconv.Itoa(partNo)]
	if !ok || data.RequestURL == "" {
		return UploadUrlsData{}, p.wrap("Upload", fmt.Errorf("cloud189: 未返回第 %d 分片的上传地址", partNo))
	}
	return data, nil
}

// putPart PUTs one part's bytes to the server-issued URL with the
// server-issued headers (plan §2.7): unsigned — the signature
// travels inside the URL — plus the clientSuffix query params the
// reference adds. The header string is `k=v&k=v`.
func (p *Provider) putPart(ctx context.Context, data UploadUrlsData, body io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, data.RequestURL, body)
	if err != nil {
		return p.wrap("Upload", fmt.Errorf("cloud189: 建分片请求失败：%w", err))
	}
	req.ContentLength = size
	for _, kv := range strings.Split(data.RequestHeader, "&") {
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	q := req.URL.Query()
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	req.URL.RawQuery = q.Encode()
	resp, err := p.put.Do(req)
	if err != nil {
		return p.wrap("Upload", fmt.Errorf("cloud189: 上传分片失败：%w", err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return p.wrap("Upload", fmt.Errorf("cloud189: 读分片响应失败：%w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return p.wrap("Upload", fmt.Errorf("cloud189: 上传分片被拒（HTTP %d）", resp.StatusCode))
	}
	if e := parseRespErr(raw); e.HasError() {
		return p.wrap("Upload", mapAPIError("cloud189.request", e))
	}
	return nil
}

// uploadPartWithRetry uploads one part: fetch its URL, then PUT,
// with up to uploadPartRetries attempts (1s backoff) over the
// whole attempt — the reference retries the URL fetch too. The
// URL is fetched fresh on every attempt: a presigned URL may
// expire between attempts.
func (p *Provider) uploadPartWithRetry(ctx context.Context, uploadFileID string, partNo int, partMD5Raw []byte, ra io.ReaderAt, off, n int64) error {
	var err error
	for attempt := 1; attempt <= uploadPartRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return p.wrap("Upload", err)
		}
		var data UploadUrlsData
		data, err = p.getPartUploadURL(ctx, uploadFileID, partNo, partMD5Raw)
		if err == nil {
			err = p.putPart(ctx, data, io.NewSectionReader(ra, off, n), n)
		}
		if err == nil {
			return nil
		}
		if attempt < uploadPartRetries {
			select {
			case <-ctx.Done():
				return p.wrap("Upload", ctx.Err())
			case <-time.After(uploadPartRetryWait):
			}
		}
	}
	return err
}

// commitMultiUpload is GET {UPLOAD}/person|family/commitMultiUploadFile
// (plan §2.7). The normal commit carries fileMd5 + sliceMd5 +
// lazyCheck=1 + isLog=0 + opertype=3 (overwrite); the rapid-hit
// commit (fileDataExists==1) carries no md5s — the reference's
// FastUpload commit form.
func (p *Provider) commitMultiUpload(ctx context.Context, uploadFileID, fileMD5, sliceMD5 string) (domain.Node, error) {
	params := Params{
		"uploadFileId": uploadFileID,
		"isLog":        "0",
		"opertype":     "3",
	}
	if fileMD5 != "" {
		params["fileMd5"] = fileMD5
		params["sliceMd5"] = sliceMD5
		params["lazyCheck"] = "1"
	}
	var resp CommitMultiUploadFileResp
	if _, err := p.api.uploadGet(ctx, p.uploadPrefix()+"/commitMultiUploadFile", params, &resp); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	return domain.Node{
		Ref:      "", // filled by the caller, which knows the path
		Path:     "",
		Name:     resp.File.FileName,
		IsDir:    false,
		Size:     resp.File.FileSize,
		Hash:     resp.File.FileMd5,
		HashKind: "md5",
		StableID: string(resp.File.UserFileID),
	}, nil
}

// Upload uploads a file at logical ref (plan §2.7). size < 0 (an
// unknown-length stream) spools to a temp file first so the hash
// pass and the per-part reads both work; size == 0 takes the
// FastUpload route (init with the empty-file MD5s + commit, no
// parts — the reference routes a 0-byte stream to FastUpload).
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	parentRef, name := splitParentRef(ref)
	if name == "" || name == "/" || name == "." {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("cloud189: 文件名无效：%q", ref))
	}
	// Pre-flight refusal (Phase 6 small fix 1): a file over the
	// 2 GiB cap fails HERE, before any network call — never
	// halfway through an upload at the server. A declared size
	// is checked first; an unknown size (-1) is checked again
	// after spooling, against the real byte count.
	if size > maxFileSize {
		return domain.Node{}, p.wrap("Upload", errFileTooLarge)
	}
	parentID, err := p.resolve(ctx, "Upload", parentRef)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if size == 0 {
		return p.uploadEmpty(ctx, parentID, parentRef, name)
	}
	ra, realSize, cleanup, err := spoolForUpload(r, size)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	defer cleanup()
	if realSize > maxFileSize {
		return domain.Node{}, p.wrap("Upload", errFileTooLarge)
	}
	sliceSize := casSliceSize(realSize)
	fileMD5, partMD5s, err := hashParts(ctx, ra, realSize, sliceSize)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	node, err := p.uploadWithRapid(ctx, parentID, name, ra, realSize, sliceSize, fileMD5, partMD5s)
	if err != nil {
		return domain.Node{}, err
	}
	node.Ref = cleanRef(ref)
	node.Path = cleanRef(ref)
	p.cacheID(cleanRef(ref), node.StableID)
	return node, nil
}

// uploadWithRapid is the init → rapid-check → parts → commit
// chain for a file of known size with its hashes already
// computed (plan §2.7/§5 Phase 4). On fileDataExists==1 the
// parts are skipped and the rapid-hit commit runs instead (plan
// §2.7; the reference's StreamUpload ignores the flag — see the
// file header). Otherwise the CAS check runs (rapid.go): a hit
// commits without sending any part, a miss uploads the parts
// against the SAME uploadFileId — the session is not rebuilt.
// A stream whose size was unknown is spooled first (Upload), so
// by the time hashing happens the size is known and rapid
// applies; the plan's "size==-1 不触发" covers sources that
// cannot be materialised, which do not exist here.
func (p *Provider) uploadWithRapid(ctx context.Context, parentID, name string, ra io.ReaderAt, size, sliceSize int64, fileMD5 string, partMD5s [][]byte) (domain.Node, error) {
	init, err := p.initMultiUpload(ctx, parentID, name, size, sliceSize, "", "")
	if err != nil {
		return domain.Node{}, err
	}
	if init.Data.FileDataExists == 1 {
		// Rapid hit: the bytes are already on the server.
		return p.commitMultiUpload(ctx, init.Data.UploadFileID, "", "")
	}
	if node, hit, err := p.tryRapidCommit(ctx, init.Data.UploadFileID, fileMD5, sliceMD5Hex(partMD5s)); err != nil {
		return domain.Node{}, err
	} else if hit {
		return node, nil
	}
	if err := p.uploadParts(ctx, init.Data.UploadFileID, ra, size, sliceSize, partMD5s); err != nil {
		return domain.Node{}, err
	}
	return p.commitMultiUpload(ctx, init.Data.UploadFileID, fileMD5, sliceMD5Hex(partMD5s))
}

// uploadParts uploads every part of a file through a worker pool
// of uploadConcurrency. Each part is fetched a fresh URL and
// PUT with retries (uploadPartWithRetry).
func (p *Provider) uploadParts(ctx context.Context, uploadFileID string, ra io.ReaderAt, size, sliceSize int64, partMD5s [][]byte) error {
	count := casPartCount(size, sliceSize)
	jobs := make(chan int, count)
	for i := 0; i < count; i++ {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	errCh := make(chan error, count)
	for w := 0; w < uploadConcurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if err := ctx.Err(); err != nil {
					errCh <- p.wrap("Upload", err)
					return
				}
				off := int64(i) * sliceSize
				n := sliceSize
				if rem := size - off; rem < n {
					n = rem
				}
				if err := p.uploadPartWithRetry(ctx, uploadFileID, i+1, partMD5s[i], ra, off, n); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}

// uploadEmpty is the 0-byte route (plan §2.7/Phase 3): the
// reference routes a 0-byte stream to FastUpload, so init
// carries the empty-file MD5s and the commit carries none, with
// no parts in between. The server's answer is the probe: accept
// → the file exists with size 0; reject (a business error) →
// the friendly "不支持上传空文件" error. A transport failure or
// a quota error passes through unchanged — only a business
// rejection maps to the friendly message.
func (p *Provider) uploadEmpty(ctx context.Context, parentID, parentRef, name string) (domain.Node, error) {
	init, err := p.initMultiUpload(ctx, parentID, name, 0, casSliceSize(0), emptyFileMD5, emptyFileMD5)
	if err != nil {
		return domain.Node{}, p.mapEmptyUploadErr(err)
	}
	node, err := p.commitMultiUpload(ctx, init.Data.UploadFileID, "", "")
	if err != nil {
		return domain.Node{}, p.mapEmptyUploadErr(err)
	}
	node.Ref = joinLogicalPath(parentRef, name)
	node.Path = node.Ref
	p.cacheID(node.Ref, node.StableID)
	return node, nil
}

// mapEmptyUploadErr maps a business rejection of a 0-byte upload
// to the friendly error; anything else (transport, quota,
// session) passes through unchanged.
func (p *Provider) mapEmptyUploadErr(err error) error {
	if err == nil {
		return nil
	}
	if !isBusinessError(err) {
		return err
	}
	if errors.Is(err, errDailyQuota) {
		return err
	}
	return p.wrap("Upload", errEmptyFileUnsupported)
}
