// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// TestS3HasNoQuota pins the honest absence: plain S3 has no
// quota API, so QuotaDetail reports Unlimited ("不限量")
// instead of inventing a number. The driver implements the
// detailed interface only so an R2 mount with a Cloudflare
// token can report free-tier usage (v0.72.25, r2usage.go).
func TestS3HasNoQuota(t *testing.T) {
	p, err := New(storage.Config{Extra: map[string]string{"bucket": "test-bucket"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d, err := p.(*Provider).QuotaDetail(context.Background())
	if err != nil || !d.Unlimited || d.R2 != nil || d.R2Hint {
		t.Fatalf("plain S3 QuotaDetail = %+v, err %v; want Unlimited only", d, err)
	}
}

// TestS3DirectURL pins the presigned GET: minting is purely local
// signing (no network), the URL carries the bucket/key and a
// signature, and the provider advertises storage.DirectURLer.
func TestS3DirectURL(t *testing.T) {
	p, err := New(storage.Config{
		AccessKey: "test-access",
		SecretKey: "test-secret",
		Extra:     map[string]string{"bucket": "test-bucket"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	du, ok := any(p).(storage.DirectURLer)
	if !ok {
		t.Fatal("s3 provider must implement storage.DirectURLer")
	}
	u, err := du.DirectURL(context.Background(), "hello.txt")
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	if !strings.Contains(u, "hello.txt") {
		t.Fatalf("DirectURL %q does not contain the object key", u)
	}
	if !strings.Contains(u, "X-Amz-Signature=") {
		t.Fatalf("DirectURL %q is not a signed URL (no X-Amz-Signature)", u)
	}
	if !strings.Contains(u, "test-bucket") {
		t.Fatalf("DirectURL %q does not name the bucket", u)
	}
}

// --- fake S3 server for upload tests ---
//
// The transfer manager talks plain S3 REST: PutObject for small
// files, CreateMultipartUpload / UploadPart / CompleteMultipartUpload
// for large ones. The fake answers just enough for the SDK to
// complete both paths, and records what was stored so the test can
// verify the round-trip.
type fakeVersion struct {
	id           string
	data         []byte
	lastModified time.Time
}

type fakeS3 struct {
	mu            sync.Mutex
	objects       map[string][]byte
	mtimes        map[string]time.Time
	uploads       map[string]map[int][]byte
	nextUpload    int
	multipartUsed bool
	// Versioning: "Enabled" (default) or "Suspended" — the
	// driver returns an empty version list when it is not
	// Enabled, which TestS3VersionsDisabled pins.
	versioning  string
	versions    map[string][]fakeVersion
	nextVersion int
	// Resume-test hooks (v0.23.0): partPUTs counts every
	// UploadPart attempt; when failPartPUTsAfter > 0, the
	// (failPartPUTsAfter+1)-th and later part PUTs fail with a
	// non-retryable 400, simulating an interrupted upload.
	// failComplete makes CompleteMultipartUpload fail the same
	// way. listPartsETagOverride makes ListParts report a
	// different ETag for a part than UploadPart returned.
	// abortCalls counts AbortMultipartUpload calls — the resume
	// path must never abort, so resume tests assert it stays 0.
	// headSizeOverride, when > 0, is the Content-Length HeadObject
	// reports instead of the real object size (R7: Complete must
	// be verified against Stat, so a lying size must fail the
	// upload instead of reporting success).
	partPUTs              int
	failPartPUTsAfter     int
	failComplete          bool
	listPartsETagOverride map[int]string
	headSizeOverride      int64
	abortCalls            int
	createCalls           int
	listPartsCalls        int
	// Cleanup-test hooks (v0.68.0, P1-5): uploadKeys /
	// uploadInitiated record the key and start time of every
	// open multipart upload, so ListMultipartUploads can answer
	// and tests can age an upload; failAbort makes
	// AbortMultipartUpload fail for the listed upload ids, and
	// failDeleteKeys makes DeleteObjects report a per-key
	// failure for the listed keys.
	uploadKeys         map[string]string
	uploadInitiated    map[string]time.Time
	failAbort          map[string]bool
	failDeleteKeys     map[string]bool
	deleteObjectsCalls int
	headCalls          int // HeadObject requests (folder-ModTime cache test)
	// lastPutContentType / lastPutStorageClass record the
	// metadata of the most recent PutObject, so the Restore
	// test can pin that a restore re-uploads with the original
	// version's ContentType and StorageClass, not the bucket
	// defaults.
	lastPutContentType    string
	lastCreateContentType string
	lastPutStorageClass   string
	// Range fixtures (OpenReadRange tests): lastRange records the
	// Range header of the most recent GetObject; ignoreRange
	// makes it answer 200 with the whole body, like a server
	// that does not honour Range.
	lastRange   string
	ignoreRange bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: map[string][]byte{}, mtimes: map[string]time.Time{}, uploads: map[string]map[int][]byte{},
		versioning: "Enabled", versions: map[string][]fakeVersion{},
		uploadKeys: map[string]string{}, uploadInitiated: map[string]time.Time{}}
}

// putVersionLocked records a new version of key (and makes it the
// latest object). Caller holds f.mu.
func (f *fakeS3) putVersionLocked(key string, data []byte) {
	f.nextVersion++
	f.versions[key] = append(f.versions[key], fakeVersion{
		id: fmt.Sprintf("v%d", f.nextVersion), data: data, lastModified: time.Now().UTC(),
	})
	f.objects[key] = data
	f.mtimes[key] = time.Now().UTC()
}

func xmlEsc(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPut && q.Has("partNumber"):
		// UploadPart. A real S3 rejects parts for an unknown
		// upload id, so the fake does too (NoSuchUpload).
		part, _ := strconv.Atoi(q.Get("partNumber"))
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		parts, ok := f.uploads[q.Get("uploadId")]
		if !ok {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>The specified upload does not exist.</Message></Error>`)
			return
		}
		f.partPUTs++
		if f.failPartPUTsAfter > 0 && f.partPUTs > f.failPartPUTsAfter {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>SimulatedFailure</Code><Message>simulated part failure</Message></Error>`)
			return
		}
		parts[part] = body
		f.mu.Unlock()
		w.Header().Set("ETag", fmt.Sprintf(`"part-%d"`, part))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
		// CopyObject: "bucket/key" -> new version at the PUT key.
		src := strings.TrimPrefix(r.Header.Get("X-Amz-Copy-Source"), "/")
		if i := strings.Index(src, "/"); i >= 0 {
			src = src[i+1:]
		}
		f.mu.Lock()
		data, ok := f.objects[src]
		if ok {
			f.putVersionLocked(key, data)
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LastModified>%s</LastModified><ETag>"copy"</ETag></CopyObjectResult>`, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
	case r.Method == http.MethodPut:
		// PutObject (single-part)
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.lastPutContentType = r.Header.Get("Content-Type")
		f.lastPutStorageClass = r.Header.Get("x-amz-storage-class")
		f.putVersionLocked(key, body)
		f.mu.Unlock()
		w.Header().Set("ETag", `"single"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && q.Has("uploads"):
		// CreateMultipartUpload
		f.mu.Lock()
		f.nextUpload++
		f.createCalls++
		f.lastCreateContentType = r.Header.Get("Content-Type")
		id := fmt.Sprintf("up-%d", f.nextUpload)
		f.uploads[id] = map[int][]byte{}
		f.uploadKeys[id] = key
		f.uploadInitiated[id] = time.Now().UTC()
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Bucket>test-bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, key, id)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		// CompleteMultipartUpload: assemble parts in order.
		// Unknown upload id / failComplete fail like real S3
		// (NoSuchUpload / a non-retryable 400).
		id := q.Get("uploadId")
		f.mu.Lock()
		parts, ok := f.uploads[id]
		if !ok {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>The specified upload does not exist.</Message></Error>`)
			return
		}
		if f.failComplete {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>SimulatedFailure</Code><Message>simulated complete failure</Message></Error>`)
			return
		}
		var data []byte
		for i := 1; ; i++ {
			part, ok := parts[i]
			if !ok {
				break
			}
			data = append(data, part...)
		}
		f.putVersionLocked(key, data)
		delete(f.uploads, id)
		delete(f.uploadKeys, id)
		delete(f.uploadInitiated, id)
		f.multipartUsed = true
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Location>/test-bucket/%s</Location><Bucket>test-bucket</Bucket><Key>%s</Key><ETag>"complete"</ETag></CompleteMultipartUploadResult>`, key, key)
	case r.Method == http.MethodPost && q.Has("delete"):
		// DeleteObjects: the body lists the keys; the reply
		// names what was deleted and, for keys in
		// failDeleteKeys, a per-key error (the key stays).
		var req struct {
			XMLName xml.Name `xml:"Delete"`
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = xml.Unmarshal(body, &req)
		f.mu.Lock()
		f.deleteObjectsCalls++
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for _, obj := range req.Objects {
			if f.failDeleteKeys != nil && f.failDeleteKeys[obj.Key] {
				fmt.Fprintf(&sb, `<Error><Key>%s</Key><Code>InternalError</Code><Message>simulated delete failure</Message></Error>`, xmlEsc(obj.Key))
				continue
			}
			delete(f.objects, obj.Key)
			fmt.Fprintf(&sb, `<Deleted><Key>%s</Key></Deleted>`, xmlEsc(obj.Key))
		}
		sb.WriteString(`</DeleteResult>`)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(sb.String()))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		// AbortMultipartUpload (counted: the resume path must
		// never call it). failAbort makes the abort fail for
		// the listed upload ids, like a server-side error.
		f.mu.Lock()
		id := q.Get("uploadId")
		if f.failAbort != nil && f.failAbort[id] {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>simulated abort failure</Message></Error>`)
			return
		}
		f.abortCalls++
		delete(f.uploads, id)
		delete(f.uploadKeys, id)
		delete(f.uploadInitiated, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		// DeleteObject: S3 succeeds even for a missing key.
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodHead:
		f.mu.Lock()
		f.headCalls++
		data, ok := f.objects[key]
		if vid := q.Get("versionId"); vid != "" {
			// HeadObject of one version: the version must exist.
			ok = false
			for _, v := range f.versions[key] {
				if v.id == vid {
					data, ok = v.data, true
				}
			}
		}
		override := f.headSizeOverride
		mtime := f.mtimes[key]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		length := len(data)
		if override > 0 {
			length = int(override)
		}
		w.Header().Set("Content-Length", strconv.Itoa(length))
		w.Header().Set("ETag", `"fake-etag"`)
		w.Header().Set("Content-Type", "application/octet-stream")
		// v0.22.0: HeadObject reports the storage class, which
		// Stat maps into Node.StorageClass.
		w.Header().Set("x-amz-storage-class", "STANDARD")
		if mtime.IsZero() {
			mtime = time.Now().UTC()
		}
		w.Header().Set("Last-Modified", mtime.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && q.Has("uploads"):
		// ListMultipartUploads: every open upload under the
		// requested prefix, with the key and initiation time
		// the cleanup sweep filters on. Sorted by key so the
		// listing is deterministic for tests.
		prefix := q.Get("prefix")
		f.mu.Lock()
		var ids []string
		for id, k := range f.uploadKeys {
			if strings.HasPrefix(k, prefix) {
				ids = append(ids, id)
			}
		}
		sort.Slice(ids, func(i, j int) bool { return f.uploadKeys[ids[i]] < f.uploadKeys[ids[j]] })
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListMultipartUploadsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		fmt.Fprintf(&sb, `<Bucket>test-bucket</Bucket><KeyMarker></KeyMarker><UploadIdMarker></UploadIdMarker><MaxUploads>1000</MaxUploads><IsTruncated>false</IsTruncated>`)
		for _, id := range ids {
			fmt.Fprintf(&sb, `<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>`,
				xmlEsc(f.uploadKeys[id]), xmlEsc(id), f.uploadInitiated[id].Format("2006-01-02T15:04:05.000Z"))
		}
		sb.WriteString(`</ListMultipartUploadsResult>`)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(sb.String()))
	case r.Method == http.MethodGet && q.Has("versioning"):
		// GetBucketVersioning
		f.mu.Lock()
		status := f.versioning
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>%s</Status></VersioningConfiguration>`, status)
	case r.Method == http.MethodGet && q.Has("versions"):
		// ListObjectVersions, filtered by the requested prefix.
		prefix := q.Get("prefix")
		f.mu.Lock()
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListVersionsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>test-bucket</Name><IsTruncated>false</IsTruncated>`)
		for k, vs := range f.versions {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			for i, v := range vs {
				fmt.Fprintf(&sb, `<Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%v</IsLatest><LastModified>%s</LastModified><ETag>"etag-%s"</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Version>`,
					k, v.id, i == len(vs)-1, v.lastModified.Format("2006-01-02T15:04:05.000Z"), v.id, len(v.data))
			}
		}
		sb.WriteString(`</ListVersionsResult>`)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(sb.String()))
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		// ListObjectsV2: prefix + delimiter "/". Keys under the
		// prefix with a "/" in the remainder collapse into
		// CommonPrefixes; the rest are Contents.
		prefix := q.Get("prefix")
		delim := q.Get("delimiter")
		f.mu.Lock()
		keys := make([]string, 0, len(f.objects))
		for k := range f.objects {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		type content struct {
			key  string
			size int
			mod  time.Time
		}
		var contents []content
		prefixes := map[string]bool{}
		for _, k := range keys {
			if !strings.HasPrefix(k, prefix) {
				continue
			}
			rest := strings.TrimPrefix(k, prefix)
			if delim != "" {
				if i := strings.Index(rest, delim); i >= 0 {
					prefixes[prefix+rest[:i+1]] = true
					continue
				}
			}
			contents = append(contents, content{key: k, size: len(f.objects[k]), mod: f.mtimes[k]})
		}
		f.mu.Unlock()
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>test-bucket</Name>`)
		fmt.Fprintf(&sb, `<Prefix>%s</Prefix><Delimiter>%s</Delimiter><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>`, xmlEsc(prefix), xmlEsc(delim))
		for _, c := range contents {
			fmt.Fprintf(&sb, `<Contents><Key>%s</Key><LastModified>%s</LastModified><ETag>"fake-etag"</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Contents>`,
				xmlEsc(c.key), c.mod.Format("2006-01-02T15:04:05.000Z"), c.size)
		}
		var pfx []string
		for p := range prefixes {
			pfx = append(pfx, p)
		}
		sort.Strings(pfx)
		for _, p := range pfx {
			fmt.Fprintf(&sb, `<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>`, xmlEsc(p))
		}
		sb.WriteString(`</ListBucketResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(sb.String()))
	case r.Method == http.MethodGet && q.Has("uploadId"):
		// ListParts: the parts the server still holds for an
		// upload id, with the same ETags UploadPart returned
		// (unless listPartsETagOverride says otherwise).
		// Unknown upload id -> 404 NoSuchUpload, like real S3.
		id := q.Get("uploadId")
		f.mu.Lock()
		parts, ok := f.uploads[id]
		if !ok {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchUpload</Code><Message>The specified upload does not exist.</Message></Error>`)
			return
		}
		f.listPartsCalls++
		var nums []int
		for n := range parts {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListPartsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		fmt.Fprintf(&sb, `<Bucket>test-bucket</Bucket><Key>%s</Key><UploadId>%s</UploadId><PartNumberMarker>0</PartNumberMarker><MaxParts>1000</MaxParts><IsTruncated>false</IsTruncated>`, xmlEsc(key), xmlEsc(id))
		for _, n := range nums {
			etag := fmt.Sprintf(`"part-%d"`, n)
			if ov, ok := f.listPartsETagOverride[n]; ok {
				etag = ov
			}
			fmt.Fprintf(&sb, `<Part><PartNumber>%d</PartNumber><LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size></Part>`,
				n, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), etag, len(parts[n]))
		}
		sb.WriteString(`</ListPartsResult>`)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(sb.String()))
	case r.Method == http.MethodGet:
		// GetObject, optionally of one version (?versionId=).
		if vid := q.Get("versionId"); vid != "" {
			f.mu.Lock()
			var data []byte
			found := false
			for _, v := range f.versions[key] {
				if v.id == vid {
					data, found = v.data, true
				}
			}
			f.mu.Unlock()
			if !found {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		f.mu.Lock()
		data, ok := f.objects[key]
		ignoreRange := f.ignoreRange
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.mu.Lock()
		f.lastRange = serveRange(w, r, data, ignoreRange)
		f.mu.Unlock()
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// serveRange answers a GetObject with HTTP Range support and
// returns the Range header the client sent ("" when it sent
// none). With ignoreRange the whole body is answered with 200,
// like a server that does not honour Range. A start past the end
// is 416 with "bytes */<total>"; an end past the end is clamped
// to the last byte.
func serveRange(w http.ResponseWriter, r *http.Request, content []byte, ignoreRange bool) string {
	rangeHeader := r.Header.Get("Range")
	if ignoreRange || rangeHeader == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
		return rangeHeader
	}
	var start, end int64
	if _, err := fmt.Sscanf(rangeHeader, "bytes=%d-%d", &start, &end); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return rangeHeader
	}
	if start >= int64(len(content)) {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(content)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return rangeHeader
	}
	if end >= int64(len(content)) {
		end = int64(len(content)) - 1
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
	w.Header().Set("Content-Length", strconv.Itoa(int(end-start+1)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(content[start : end+1])
	return rangeHeader
}

func (f *fakeS3) partPUTCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.partPUTs
}

func (f *fakeS3) abortCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.abortCalls
}

func (f *fakeS3) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.createCalls
}

// setUploadInitiated backdates one open upload, so cleanup
// tests can make an upload "old" without waiting a week.
func (f *fakeS3) setUploadInitiated(id string, t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadInitiated[id] = t
}

// liveUploadIDs returns the ids of the uploads still open,
// sorted, so tests can assert exactly which ones survived a
// sweep.
func (f *fakeS3) liveUploadIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]string, 0, len(f.uploads))
	for id := range f.uploads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (f *fakeS3) deleteObjectsCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleteObjectsCalls
}

func newTestS3Provider(t *testing.T, endpoint string) *Provider {
	t.Helper()
	p, err := New(storage.Config{
		AccessKey: "test-access",
		SecretKey: "test-secret",
		Endpoint:  endpoint,
		Extra:     map[string]string{"bucket": "test-bucket", "pathStyle": "true"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider)
}

// newTestS3ProviderWithPrefix is newTestS3Provider scoped to one
// prefix inside the bucket, like a mount that only sees a
// subfolder of the bucket.
func newTestS3ProviderWithPrefix(t *testing.T, endpoint, prefix string) *Provider {
	t.Helper()
	p, err := New(storage.Config{
		AccessKey: "test-access",
		SecretKey: "test-secret",
		Endpoint:  endpoint,
		Extra:     map[string]string{"bucket": "test-bucket", "pathStyle": "true", "prefix": prefix},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider)
}

// TestS3UploadRoundTrip covers both upload paths against the fake
// server: a small file goes through a single PutObject, a file over
// minPartSize through multipart. It pins the transfermanager
// migration (SA1019): if the new uploader cannot complete either
// path against plain S3 REST, this fails.
// TestS3PresignedURL pins the user-facing presigned link: minting
// is purely local signing (no network), the URL carries the
// bucket/key and a signature, and the reported expiry is really
// one hour out — the UI shows that value, so it must be real.
// S3 must also NOT implement storage.Sharer: presigned URLs are
// not share links (SupportsShare is false).
func TestS3PresignedURL(t *testing.T) {
	p, err := New(storage.Config{
		AccessKey: "test-access",
		SecretKey: "test-secret",
		Extra:     map[string]string{"bucket": "test-bucket"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pr, ok := any(p).(storage.Presigner)
	if !ok {
		t.Fatal("s3 provider must implement storage.Presigner")
	}
	if _, ok := any(p).(storage.Sharer); ok {
		t.Fatal("s3 provider must NOT implement storage.Sharer (no per-object share links)")
	}
	before := time.Now()
	u, exp, err := pr.PresignedURL(context.Background(), "hello.txt")
	if err != nil {
		t.Fatalf("PresignedURL: %v", err)
	}
	if !strings.Contains(u, "hello.txt") {
		t.Fatalf("PresignedURL %q does not contain the object key", u)
	}
	if !strings.Contains(u, "X-Amz-Signature=") {
		t.Fatalf("PresignedURL %q is not a signed URL (no X-Amz-Signature)", u)
	}
	if !strings.Contains(u, "test-bucket") {
		t.Fatalf("PresignedURL %q does not name the bucket", u)
	}
	if !strings.Contains(u, "X-Amz-Expires=3600") {
		t.Fatalf("PresignedURL %q does not carry a 1-hour expiry (X-Amz-Expires=3600)", u)
	}
	if d := time.Until(exp); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("PresignedURL expiry %v is not ~1h out (now=%v)", exp, before)
	}
}

// TestS3StorageClass pins that List and Stat carry the object's
// storage class into the node (v0.22.0, display-only).
func TestS3StorageClass(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()
	if _, err := p.Upload(ctx, "hello.txt", strings.NewReader("hello s3\n"), 9); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 1 || nodes[0].StorageClass != "STANDARD" {
		t.Fatalf("List node StorageClass: got %+v, want STANDARD", nodes)
	}
	// S3 has no creation time: CreatedAt must stay empty, not
	// invented from LastModified.
	if nodes[0].CreatedAt != "" {
		t.Fatalf("List node CreatedAt: got %q, want empty (S3 has no creation time)", nodes[0].CreatedAt)
	}
	n, err := p.Stat(ctx, "hello.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if n.StorageClass != "STANDARD" {
		t.Fatalf("Stat node StorageClass: got %q, want STANDARD", n.StorageClass)
	}
}

func TestS3UploadRoundTrip(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)

	small := []byte("hello s3\n")
	node, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("Upload small: %v", err)
	}
	if node.Size != int64(len(small)) {
		t.Fatalf("small node.Size: got %d want %d", node.Size, len(small))
	}
	fake.mu.Lock()
	got := fake.objects["hello.txt"]
	fake.mu.Unlock()
	if !bytes.Equal(got, small) {
		t.Fatalf("small object mismatch: got %q", got)
	}

	large := bytes.Repeat([]byte("x"), minPartSize+1)
	node, err = p.Upload(t.Context(), "large.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload large: %v", err)
	}
	if node.Size != int64(len(large)) {
		t.Fatalf("large node.Size: got %d want %d", node.Size, len(large))
	}
	fake.mu.Lock()
	got = fake.objects["large.bin"]
	usedMultipart := fake.multipartUsed
	fake.mu.Unlock()
	if !bytes.Equal(got, large) {
		t.Fatalf("large object mismatch: got %d bytes, want %d", len(got), len(large))
	}
	if !usedMultipart {
		t.Fatalf("large upload did not use multipart (threshold = minPartSize)")
	}
}

// TestS3VersionsRestore: two uploads of one key leave two versions
// (ListObjectVersions returns every version, head included);
// restoring the older one makes its bytes the new head, and the
// restore itself adds a third version — so a restore is undoable.
func TestS3VersionsRestore(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()
	if _, ok := any(p).(storage.Versioner); !ok {
		t.Fatal("s3 provider must implement storage.Versioner")
	}
	if _, err := p.Upload(ctx, "doc.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload v1: %v", err)
	}
	if _, err := p.Upload(ctx, "doc.txt", strings.NewReader("v2"), 2); err != nil {
		t.Fatalf("Upload v2: %v", err)
	}
	vs, err := p.Versions(ctx, "doc.txt")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("Versions: got %d, want 2", len(vs))
	}
	for _, v := range vs {
		if v.Extra["versionId"] == "" {
			t.Fatalf("version node must carry Extra[versionId], got %+v", v)
		}
		if v.Size != 2 || v.Name != "doc.txt" {
			t.Fatalf("version node: %+v, want name doc.txt size 2", v)
		}
	}
	// The oldest version is the v1 bytes: restore the first-listed
	// (oldest) version and read the head back.
	oldID := vs[0].Extra["versionId"]
	if err := p.Restore(ctx, "doc.txt", oldID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	// The restore re-upload must carry the original version's
	// metadata: the fake HeadObject reports Content-Type
	// application/octet-stream and storage class STANDARD.
	if fake.lastPutContentType != "application/octet-stream" {
		t.Fatalf("Restore PutObject Content-Type: got %q, want application/octet-stream", fake.lastPutContentType)
	}
	if fake.lastPutStorageClass != "STANDARD" {
		t.Fatalf("Restore PutObject StorageClass: got %q, want STANDARD", fake.lastPutStorageClass)
	}
	rc, err := p.OpenRead(ctx, "doc.txt")
	if err != nil {
		t.Fatalf("OpenRead after restore: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "v1" {
		t.Fatalf("content after restore: %q, want %q", got, "v1")
	}
	vs, err = p.Versions(ctx, "doc.txt")
	if err != nil || len(vs) != 3 {
		t.Fatalf("Versions after restore: %v, %d versions, want 3", err, len(vs))
	}
	if err := p.Restore(ctx, "doc.txt", "v-nope"); err == nil {
		t.Fatal("Restore of an unknown version must fail")
	}
}

// TestS3VersionsDisabled pins the versioning-off contract: a
// bucket without versioning has no history, so Versions returns
// an empty list — not an error — and the UI says "no versions".
func TestS3VersionsDisabled(t *testing.T) {
	fake := newFakeS3()
	fake.versioning = "Suspended"
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	if _, err := p.Upload(t.Context(), "doc.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	vs, err := p.Versions(t.Context(), "doc.txt")
	if err != nil {
		t.Fatalf("Versions with versioning off must not error: %v", err)
	}
	if len(vs) != 0 {
		t.Fatalf("Versions with versioning off: got %d, want 0", len(vs))
	}
}

// TestS3ListFileRefReturnsEmpty pins the driver semantics the
// sync engine used to trip over: List appends "/" to a ref that is
// not already suffixed, so a file ref becomes a folder prefix that
// matches nothing — empty list, nil error. The engine must not
// depend on List to discover a file root (sync.Scan Stats the root
// first); this test pins the behaviour so a future change to List
// cannot silently change what the engine sees.
func TestS3ListFileRefReturnsEmpty(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()
	if _, err := p.Upload(ctx, "alpine.iso", strings.NewReader("iso-bytes"), 9); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	nodes, err := p.List(ctx, "alpine.iso")
	if err != nil {
		t.Fatalf("List of a file ref must not error: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("List of a file ref: got %d nodes %+v, want 0 (a file ref is treated as a folder prefix)", len(nodes), nodes)
	}
	// The same file is found by listing its parent.
	nodes, err = p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "alpine.iso" {
		t.Fatalf("List root: got %+v, want [alpine.iso]", nodes)
	}
	// And Stat still sees the file — this is what Scan uses now.
	st, err := p.Stat(ctx, "alpine.iso")
	if err != nil {
		t.Fatalf("Stat file: %v", err)
	}
	if st.IsDir || st.Size != 9 {
		t.Fatalf("Stat file: %+v, want a 9-byte file", st)
	}
}

// TestS3FolderModTimeFromPlaceholder: CommonPrefixes carry no
// LastModified, so a folder's ModTime comes from its placeholder
// object ("sub/") when one exists; a folder that only exists as
// a key prefix keeps the zero time (UI renders "—", never
// "1-01-01"). Stat of a folder reads the same placeholder.
func TestS3FolderModTimeFromPlaceholder(t *testing.T) {
	fake := newFakeS3()
	want := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	fake.objects["db/2026-12-17/"] = []byte{}
	fake.mtimes["db/2026-12-17/"] = want
	fake.objects["db/2026-12-17/a.txt"] = []byte("a")
	fake.objects["db/no-placeholder/b.txt"] = []byte("b")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()
	nodes, err := p.List(ctx, "db")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	byName := map[string]time.Time{}
	for _, n := range nodes {
		if !n.IsDir {
			t.Fatalf("List db: unexpected file node %+v", n)
		}
		byName[n.Name] = n.ModTime
	}
	if got := byName["2026-12-17"]; !got.Equal(want) {
		t.Fatalf("folder with placeholder ModTime = %v, want %v", got, want)
	}
	if got := byName["no-placeholder"]; !got.IsZero() {
		t.Fatalf("folder without placeholder ModTime = %v, want zero", got)
	}
	st, err := p.Stat(ctx, "db/2026-12-17")
	if err != nil {
		t.Fatalf("Stat folder: %v", err)
	}
	if !st.IsDir || !st.ModTime.Equal(want) {
		t.Fatalf("Stat folder = %+v, want dir with ModTime %v", st, want)
	}
	st, err = p.Stat(ctx, "db/no-placeholder")
	if err != nil {
		t.Fatalf("Stat prefix-only folder: %v", err)
	}
	if !st.IsDir || !st.ModTime.IsZero() {
		t.Fatalf("Stat prefix-only folder = %+v, want dir with zero ModTime", st)
	}
}

// TestS3CopyRoundTrip: CopyObject duplicates server-side — the
// source stays, the destination has the same bytes — and Rename
// (Copy + Delete) still removes the source afterwards.
func TestS3CopyRoundTrip(t *testing.T) {
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()
	cp, ok := any(p).(storage.Copier)
	if !ok {
		t.Fatal("s3 provider must implement storage.Copier")
	}
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if err := cp.Copy(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	for _, ref := range []string{"a.txt", "b.txt"} {
		rc, err := p.OpenRead(ctx, ref)
		if err != nil {
			t.Fatalf("OpenRead %s: %v", ref, err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "hello" {
			t.Fatalf("OpenRead %s: %q, want %q", ref, got, "hello")
		}
	}
	if err := p.Rename(ctx, "b.txt", "c.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := p.Stat(ctx, "b.txt"); err == nil {
		t.Fatal("Rename must delete the source")
	}
	if _, err := p.Stat(ctx, "c.txt"); err != nil {
		t.Fatalf("Stat renamed file: %v", err)
	}
	if err := cp.Copy(ctx, "missing.txt", "d.txt"); err == nil {
		t.Fatal("Copy of a missing source must fail")
	}
}

// TestS3FolderModTimeCached: repeat listings of the same
// folders must not re-HEAD every placeholder (browse refresh
// and sync scans re-list constantly; the date is display
// only). Positive and negative (no placeholder) results are
// both memoised, and our own Mkdir forgets the entry so a
// folder created in-app shows its real date immediately
// instead of waiting out the negative TTL.
func TestS3FolderModTimeCached(t *testing.T) {
	fake := newFakeS3()
	want := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	fake.objects["db/2026-12-17/"] = []byte{}
	fake.mtimes["db/2026-12-17/"] = want
	fake.objects["db/2026-12-17/a.txt"] = []byte("a")
	fake.objects["db/no-placeholder/b.txt"] = []byte("b")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	p := newTestS3Provider(t, srv.URL)
	ctx := t.Context()

	for i := 0; i < 3; i++ {
		nodes, err := p.List(ctx, "db")
		if err != nil {
			t.Fatalf("List %d: %v", i, err)
		}
		for _, n := range nodes {
			if n.Name == "2026-12-17" && !n.ModTime.Equal(want) {
				t.Fatalf("List %d: folder ModTime = %v, want %v", i, n.ModTime, want)
			}
			if n.Name == "no-placeholder" && !n.ModTime.IsZero() {
				t.Fatalf("List %d: prefix-only folder ModTime = %v, want zero", i, n.ModTime)
			}
		}
	}
	fake.mu.Lock()
	heads := fake.headCalls
	fake.mu.Unlock()
	if heads != 2 {
		t.Fatalf("HEAD calls after 3 listings = %d, want 2 (one per folder, then cached)", heads)
	}

	// Mkdir writes the placeholder and forgets the negative
	// entry: the next listing shows a real date, one new HEAD.
	if err := p.Mkdir(ctx, "db/no-placeholder"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	nodes, err := p.List(ctx, "db")
	if err != nil {
		t.Fatalf("List after Mkdir: %v", err)
	}
	for _, n := range nodes {
		if n.Name == "no-placeholder" && n.ModTime.IsZero() {
			t.Fatal("folder ModTime still zero after Mkdir created its placeholder")
		}
	}
	fake.mu.Lock()
	heads = fake.headCalls
	fake.mu.Unlock()
	if heads != 3 {
		t.Fatalf("HEAD calls after Mkdir+List = %d, want 3", heads)
	}
}
