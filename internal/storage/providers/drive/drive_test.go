// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// mockDrive is an in-memory Drive v3 backend for tests.
type mockFile struct {
	id       string
	name     string
	mime     string
	parent   string
	content  []byte
	trashed  bool
	modified string
}

// mockRevision is one saved pre-overwrite content of a file:
// overwriting a file pushes its old bytes here, so Versions /
// Restore have something real to return.
type mockRevision struct {
	id       string
	content  []byte
	modified string
}

type mockDrive struct {
	files  map[string]*mockFile
	seq    int
	revSeq int
	revs   map[string][]*mockRevision // file ID -> revisions, oldest first
	sess   map[string]*mockFile       // resumable session URL id -> pending file
	sessDB map[string][]byte
	// shared tracks which files already carry an anyone
	// permission; sharePOSTs counts permission-creation POSTs,
	// so the Share-twice test can pin that the second Share
	// reuses the link instead of POSTing again.
	shared     map[string]bool
	sharePOSTs int

	// Resume probes (v0.23.0): how many session PUTs the driver
	// sent, split into status queries (empty PUT, "bytes */total")
	// and data chunk PUTs. failDataPUTsAfter makes every data PUT
	// fail with 500 once sessionPUTCount exceeds it (the shared
	// client retries 5xx, so one failing chunk costs ~4 requests
	// and a few seconds of backoff — tests only fail one chunk).
	// status429 / data429 answer status queries / data PUTs with
	// 429 + Retry-After: 0 (#10: a 429 must be a transient
	// failure that keeps the session, never session-gone).
	status429         bool
	data429           bool
	statusQueryCount  int
	dataPUTCount      int
	failDataPUTsAfter int
	lastSessionID     string

	// Range fixtures (OpenReadRange tests): lastRange records the
	// Range header of the most recent alt=media download;
	// ignoreRange makes the mock answer 200 with the whole body,
	// like a server that does not honour Range.
	lastRange   string
	ignoreRange bool
	// v0.72.56 probes: the modifiedTime of every upload
	// metadata (multipart part or resumable-session create,
	// "" when absent) and of every files.update PATCH that
	// carried one, in order.
	uploadModified []string
	patchModified  []string
	// changes is the changes.list answer (v0.72.73 Delta
	// tests); nil keeps the empty feed.
	changes []any
	// listPageSize, when > 0, pages files.list answers at
	// that many entries (pageToken = next offset), so the
	// paged recursive listing's between-pages hook can be
	// exercised without seeding a thousand files.
	listPageSize int
	// lastPatchQuery records the raw query of the most
	// recent files.update PATCH (addParents/removeParents
	// assertions for Rename).
	lastPatchQuery string
}

func newMockDrive() *mockDrive {
	m := &mockDrive{files: map[string]*mockFile{}, revs: map[string][]*mockRevision{}, sess: map[string]*mockFile{}, sessDB: map[string][]byte{}, shared: map[string]bool{}}
	m.files["root"] = &mockFile{id: "root", name: "My Drive", mime: folderMime, modified: "2026-11-24T00:00:00Z"}
	return m
}

// pushRevision saves f's current bytes as a new revision before
// an overwrite replaces them (no-op for a file with no content
// yet — a first upload has nothing to roll back to).
func (m *mockDrive) pushRevision(f *mockFile) {
	if f.content == nil {
		return
	}
	m.revSeq++
	m.revs[f.id] = append(m.revs[f.id], &mockRevision{
		id: "rev-" + strconv.Itoa(m.revSeq), content: f.content, modified: f.modified,
	})
}

func (m *mockDrive) nextID() string {
	m.seq++
	return "id-" + strconv.Itoa(m.seq)
}

func (m *mockDrive) fileJSON(f *mockFile) map[string]any {
	out := map[string]any{
		"id": f.id, "name": f.name, "mimeType": f.mime,
		"size": strconv.Itoa(len(f.content)), "modifiedTime": f.modified,
		"createdTime": "2026-11-23T00:00:00Z", "shared": true,
		"md5Checksum": "md5-" + f.id, "trashed": f.trashed,
		"webViewLink":   "https://drive.google.com/file/d/" + f.id + "/view",
		"thumbnailLink": "https://drive.google.com/thumbnail?id=" + f.id,
	}
	if f.parent != "" {
		out["parents"] = []string{f.parent}
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// serveRange answers a file download with HTTP Range support and
// returns the Range header the client sent ("" when it sent
// none). With ignoreRange the whole body is answered with 200,
// like a server that does not honour Range. A start past the end
// is 416 with "bytes */<total>", like the real API; an end past
// the end is clamped to the last byte.
func serveRange(w http.ResponseWriter, r *http.Request, content []byte, ignoreRange bool) string {
	rangeHeader := r.Header.Get("Range")
	if ignoreRange || rangeHeader == "" {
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

// matchQuery handles the query shapes the driver sends:
// "name = 'x' and 'parent' in parents and trashed = false"
// "'parent' in parents and trashed = false"
// "name contains 'x' and trashed = false"
// "trashed = true" (ListTrash: only trashed files match)
func (m *mockDrive) matchQuery(q string) []*mockFile {
	var out []*mockFile
	trashedOnly := strings.Contains(q, "trashed = true")
	nameEq := ""
	if i := strings.Index(q, "name = '"); i >= 0 {
		rest := q[i+len("name = '"):]
		if j := strings.Index(rest, "'"); j >= 0 {
			nameEq = rest[:j]
		}
	}
	nameContains := ""
	if i := strings.Index(q, "name contains '"); i >= 0 {
		rest := q[i+len("name contains '"):]
		if j := strings.Index(rest, "'"); j >= 0 {
			nameContains = rest[:j]
		}
	}
	parent := ""
	if i := strings.Index(q, "' in parents"); i >= 0 {
		s := q[:i]
		if j := strings.LastIndex(s, "'"); j >= 0 {
			parent = s[j+1:]
		}
	}
	for _, f := range m.files {
		if f.id == "root" {
			continue
		}
		if trashedOnly {
			if !f.trashed {
				continue
			}
		} else if f.trashed {
			continue
		}
		if nameEq != "" && f.name != nameEq {
			continue
		}
		if nameContains != "" && !strings.Contains(f.name, nameContains) {
			continue
		}
		if parent != "" && f.parent != parent {
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockDrive) handler(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/drive/v3/changes/startPageToken":
		writeJSON(w, map[string]any{"startPageToken": "tok-1"})
	case p == "/drive/v3/about":
		writeJSON(w, map[string]any{"storageQuota": map[string]any{"limit": "1099511627776", "usage": "999999999999", "usageInDrive": "123456789"}, "user": map[string]any{"emailAddress": "hub@example.com"}})
	case p == "/drive/v3/changes":
		changes := m.changes
		if changes == nil {
			changes = []any{}
		}
		writeJSON(w, map[string]any{"newStartPageToken": "tok-2", "changes": changes})
	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		matched := m.matchQuery(r.URL.Query().Get("q"))
		nextPageToken := ""
		if m.listPageSize > 0 {
			offset, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
			if offset > len(matched) {
				offset = len(matched)
			}
			end := offset + m.listPageSize
			if end < len(matched) {
				nextPageToken = strconv.Itoa(end)
			} else {
				end = len(matched)
			}
			matched = matched[offset:end]
		}
		var arr []map[string]any
		for _, f := range matched {
			arr = append(arr, m.fileJSON(f))
		}
		if arr == nil {
			arr = []map[string]any{}
		}
		resp := map[string]any{"files": arr}
		if nextPageToken != "" {
			resp["nextPageToken"] = nextPageToken
		}
		writeJSON(w, resp)
	case p == "/drive/v3/files" && r.Method == http.MethodPost:
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		f := &mockFile{id: m.nextID(), name: meta["name"].(string), mime: folderMime, modified: "2026-11-24T00:00:00Z"}
		if parents, ok := meta["parents"].([]any); ok && len(parents) > 0 {
			f.parent, _ = parents[0].(string)
		}
		m.files[f.id] = f
		writeJSON(w, m.fileJSON(f))
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/permissions"):
		// Share (POST) creates the anyone permission; RevokeShare
		// (GET) lists it. The mock keeps one anyone permission
		// per file that was ever shared.
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/permissions")
		if r.Method == http.MethodGet {
			perms := []any{
				map[string]any{"id": "perm-user", "type": "user", "role": "reader"},
			}
			if m.shared[id] {
				perms = append([]any{
					map[string]any{"id": "perm-anyone", "type": "anyone", "role": "reader"},
				}, perms...)
			}
			writeJSON(w, map[string]any{"permissions": perms})
			return
		}
		m.shared[id] = true
		m.sharePOSTs++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.Contains(p, "/permissions/") && r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.HasSuffix(p, "/export"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/drive/v3/files/"), "/export")
		f := m.files[id]
		if f == nil || f.trashed {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("exported:" + f.name))
	case strings.HasPrefix(p, "/drive/v3/files/") && strings.Contains(p, "/revisions"):
		// /drive/v3/files/{id}/revisions[/{revId}]
		rest := strings.TrimPrefix(p, "/drive/v3/files/")
		parts := strings.Split(rest, "/")
		id, revID := parts[0], ""
		if len(parts) > 2 {
			revID = parts[2]
		}
		f := m.files[id]
		if f == nil || f.trashed {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
			return
		}
		if revID == "" {
			// revisions.list
			var arr []map[string]any
			for _, r := range m.revs[id] {
				arr = append(arr, map[string]any{
					"id": r.id, "modifiedTime": r.modified,
					"size": strconv.Itoa(len(r.content)), "md5Checksum": "md5-" + r.id,
				})
			}
			if arr == nil {
				arr = []map[string]any{}
			}
			writeJSON(w, map[string]any{"revisions": arr})
			return
		}
		// revisions.get alt=media: the revision's bytes.
		if r.URL.Query().Get("alt") != "media" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, r := range m.revs[id] {
			if r.id == revID {
				_, _ = w.Write(r.content)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"revision not found"}}`))
	case strings.HasPrefix(p, "/drive/v3/files/"):
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		id = strings.SplitN(id, "/", 2)[0]
		f := m.files[id]
		if f == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
			return
		}
		switch r.Method {
		case http.MethodGet:
			// Media (export/download) of a trashed file is a
			// 404, like the real API. Metadata GETs answer even
			// for trashed files: the driver's getFileRaw (trash
			// operations) reads them, and getFile rejects
			// trashed files itself.
			if r.URL.Query().Get("alt") == "media" {
				if f.trashed {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				m.lastRange = serveRange(w, r, f.content, m.ignoreRange)
				return
			}
			writeJSON(w, m.fileJSON(f))
		case http.MethodPatch:
			var meta map[string]any
			_ = json.NewDecoder(r.Body).Decode(&meta)
			if n, ok := meta["name"].(string); ok {
				f.name = n
			}
			if mt, ok := meta["modifiedTime"].(string); ok {
				f.modified = mt
				m.patchModified = append(m.patchModified, mt)
			}
			if t, ok := meta["trashed"].(bool); ok {
				f.trashed = t
			}
			m.lastPatchQuery = r.URL.RawQuery
			// Restore-to-root passes addParents/removeParents
			// as query params (files.update semantics).
			if add := r.URL.Query().Get("addParents"); add != "" {
				f.parent = add
			}
			writeJSON(w, m.fileJSON(f))
		case http.MethodDelete:
			// Permanent delete (DeleteTrashForever).
			delete(m.files, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	case p == "/upload/drive/v3/files":
		m.handleUpload(w, r, "")
	case strings.HasPrefix(p, "/upload/drive/v3/files/"):
		id := strings.TrimPrefix(p, "/upload/drive/v3/files/")
		m.handleUpload(w, r, id)
	case strings.HasPrefix(p, "/upload/session/"):
		m.handleSession(w, r, strings.TrimPrefix(p, "/upload/session/"))
	case p == "/oauth2/token":
		writeJSON(w, map[string]any{"access_token": "new-access-token", "token_type": "bearer", "expires_in": 3600})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockDrive) handleUpload(w http.ResponseWriter, r *http.Request, existingID string) {
	uploadType := r.URL.Query().Get("uploadType")
	if uploadType == "resumable" {
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		sid := m.nextID()
		name, _ := meta["name"].(string)
		f := &mockFile{id: existingID, name: name, mime: "application/octet-stream", modified: "2026-11-24T00:00:00Z"}
		mt, _ := meta["modifiedTime"].(string)
		m.uploadModified = append(m.uploadModified, mt)
		if mt != "" {
			f.modified = mt
		}
		if f.id == "" {
			f.id = m.nextID()
		}
		if parents, ok := meta["parents"].([]any); ok && len(parents) > 0 {
			f.parent, _ = parents[0].(string)
		}
		m.sess[sid] = f
		m.sessDB[sid] = []byte{}
		m.lastSessionID = sid
		w.Header().Set("Location", "/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)
		return
	}
	// multipart
	ct := r.Header.Get("Content-Type")
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.HasPrefix(mt, "multipart/") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	var meta map[string]any
	var data []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		b, _ := io.ReadAll(part)
		if strings.Contains(part.Header.Get("Content-Type"), "application/json") {
			_ = json.Unmarshal(b, &meta)
		} else {
			data = b
		}
	}
	name, _ := meta["name"].(string)
	modifiedTime, _ := meta["modifiedTime"].(string)
	m.uploadModified = append(m.uploadModified, modifiedTime)
	var f *mockFile
	if existingID != "" {
		f = m.files[existingID]
		m.pushRevision(f)
		f.content = data
		f.name = name
	} else {
		f = &mockFile{id: m.nextID(), name: name, mime: "application/octet-stream", content: data, modified: "2026-11-24T00:00:00Z"}
		if parents, ok := meta["parents"].([]any); ok && len(parents) > 0 {
			f.parent, _ = parents[0].(string)
		}
		m.files[f.id] = f
	}
	if modifiedTime != "" {
		f.modified = modifiedTime
	}
	writeJSON(w, m.fileJSON(f))
}

func (m *mockDrive) handleSession(w http.ResponseWriter, r *http.Request, sid string) {
	f, ok := m.sess[sid]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, _ := io.ReadAll(r.Body)
	cr := r.Header.Get("Content-Range")
	// Status query: empty PUT with "bytes */total". Answers 308
	// with the Range the server holds (absent when nothing
	// received yet), exactly like Google's resumable protocol.
	if strings.HasPrefix(cr, "bytes */") {
		m.statusQueryCount++
		if m.status429 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if n := len(m.sessDB[sid]); n > 0 {
			w.Header().Set("Range", "bytes=0-"+strconv.Itoa(n-1))
		}
		w.WriteHeader(308)
		return
	}
	m.dataPUTCount++
	if m.data429 {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	if m.failDataPUTsAfter > 0 && m.dataPUTCount > m.failDataPUTsAfter {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	// "bytes start-end/total": write the chunk at its offset, so
	// a retried or re-uploaded chunk overwrites instead of
	// appending twice (Google commits chunks by range).
	start := int64(0)
	rest := strings.TrimPrefix(cr, "bytes ")
	if i := strings.Index(rest, "-"); i >= 0 {
		if v, err := strconv.ParseInt(rest[:i], 10, 64); err == nil {
			start = v
		}
	}
	total := int64(-1)
	if i := strings.LastIndex(cr, "/"); i >= 0 {
		if v, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
			total = v
		}
	}
	buf := m.sessDB[sid]
	if end := start + int64(len(data)); end > int64(len(buf)) {
		nb := make([]byte, end)
		copy(nb, buf)
		buf = nb
	}
	copy(buf[start:], data)
	m.sessDB[sid] = buf
	if total >= 0 && int64(len(buf)) >= total {
		if old, ok := m.files[f.id]; ok {
			m.pushRevision(old)
		}
		f.content = buf[:total]
		m.files[f.id] = f
		writeJSON(w, m.fileJSON(f))
		return
	}
	if len(buf) > 0 {
		w.Header().Set("Range", "bytes=0-"+strconv.Itoa(len(buf)-1))
	}
	w.WriteHeader(308)
}

// expireSession deletes a resumable session server-side, as if
// Google had forgotten it (404 on the next session request).
func (m *mockDrive) expireSession(sid string) {
	delete(m.sess, sid)
	delete(m.sessDB, sid)
}

func newTestProvider(t *testing.T) (*Provider, *httptest.Server) {
	t.Helper()
	md := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, srv
}

// TestDriveUploadChunkAndTransport (v0.72.72): 32 MiB chunks
// (256 KiB multiple, as Drive resumable requires) and an
// HTTP/1.1 multi-connection upload client, so concurrent uploads
// do not multiplex over one HTTP/2 connection.
func TestDriveUploadChunkAndTransport(t *testing.T) {
	if chunkSize != 32<<20 {
		t.Fatalf("chunkSize = %d, want 32 MiB", chunkSize)
	}
	if chunkSize%(256<<10) != 0 {
		t.Fatalf("chunkSize %d is not a multiple of 256 KiB", chunkSize)
	}
	p, srv := newTestProvider(t)
	defer srv.Close()
	if p.Caps().MinPartSize != chunkSize {
		t.Fatalf("Caps MinPartSize = %d, want chunkSize %d", p.Caps().MinPartSize, chunkSize)
	}
	if p.uploadClient == nil || p.uploadClient.HTTP.Timeout != 0 {
		t.Fatalf("uploadClient must exist with no total timeout: %+v", p.uploadClient)
	}
	at, ok := p.uploadClient.HTTP.Transport.(authTransport)
	if !ok {
		t.Fatalf("upload transport = %T, want authTransport", p.uploadClient.HTTP.Transport)
	}
	ht, ok := at.base.(*http.Transport)
	if !ok {
		t.Fatalf("upload base transport = %T, want *http.Transport clone", at.base)
	}
	if ht.ForceAttemptHTTP2 {
		t.Fatal("upload transport must not force HTTP/2")
	}
	if ht.TLSNextProto == nil || len(ht.TLSNextProto) != 0 {
		t.Fatal("upload transport TLSNextProto must be empty (h2 disabled)")
	}
	if ht.MaxConnsPerHost != 16 || ht.MaxIdleConnsPerHost != 16 {
		t.Fatalf("per-host limits = %d/%d, want 16/16", ht.MaxConnsPerHost, ht.MaxIdleConnsPerHost)
	}
	if ht.Proxy == nil || ht.DialContext == nil {
		t.Fatal("cloned upload transport must keep proxy func and dialer")
	}
}

func TestDriveContractAgainstMock(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

// TestDriveTrash (v0.32.0): ListTrash lists trashed files with
// their original path, RestoreTrash brings one back (to the root
// when its parent is trashed), DeleteTrashForever removes one
// for good. Seeded through the driver itself (Mkdir / Upload /
// Delete), so the trash round-trip runs end to end against the
// mock.
func TestDriveTrash(t *testing.T) {
	md := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()
	if !p.Caps().SupportsTrashList {
		t.Fatalf("Caps must claim SupportsTrashList")
	}
	if err := p.Mkdir(ctx, "photos"); err != nil {
		t.Fatalf("Mkdir photos: %v", err)
	}
	if _, err := p.Upload(ctx, "photos/a.jpg", strings.NewReader("A"), 1); err != nil {
		t.Fatalf("Upload a.jpg: %v", err)
	}
	if _, err := p.Upload(ctx, "b.txt", strings.NewReader("B"), 1); err != nil {
		t.Fatalf("Upload b.txt: %v", err)
	}
	if err := p.Mkdir(ctx, "gone"); err != nil {
		t.Fatalf("Mkdir gone: %v", err)
	}
	if _, err := p.Upload(ctx, "gone/x.txt", strings.NewReader("X"), 1); err != nil {
		t.Fatalf("Upload x.txt: %v", err)
	}

	// Trash a.jpg and x.txt; the list shows both, with the
	// original path rebuilt from the parent chain.
	if err := p.Delete(ctx, "photos/a.jpg"); err != nil {
		t.Fatalf("Delete a.jpg: %v", err)
	}
	if err := p.Delete(ctx, "gone/x.txt"); err != nil {
		t.Fatalf("Delete x.txt: %v", err)
	}
	items, err := p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListTrash: got %d items, want 2", len(items))
	}
	byName := map[string]storage.TrashItem{}
	for _, it := range items {
		byName[it.Name] = it
	}
	a := byName["a.jpg"]
	if a.OriginalPath != "/photos/a.jpg" || a.IsDir || a.Size != 1 {
		t.Fatalf("a.jpg trash item: got %+v, want OriginalPath /photos/a.jpg, file, size 1", a)
	}
	if a.DeletedAt.IsZero() {
		t.Fatalf("a.jpg trash item: DeletedAt must be set (last-modified time)")
	}

	// Restore a.jpg to its original location.
	toRoot, err := p.RestoreTrash(ctx, a.Ref)
	if err != nil {
		t.Fatalf("RestoreTrash a.jpg: %v", err)
	}
	if toRoot {
		t.Fatalf("RestoreTrash a.jpg: restoredToRoot must be false (parent is fine)")
	}
	if _, err := p.Stat(ctx, "photos/a.jpg"); err != nil {
		t.Fatalf("Stat after restore: %v", err)
	}
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash after restore: %v", err)
	}
	if len(items) != 1 || items[0].Name != "x.txt" {
		t.Fatalf("ListTrash after restore: got %+v, want only x.txt", items)
	}

	// Parent gone: trash the "gone" folder, then restoring x.txt
	// must land it in the root instead of failing.
	if err := p.Delete(ctx, "gone"); err != nil {
		t.Fatalf("Delete gone folder: %v", err)
	}
	x := byName["x.txt"]
	toRoot, err = p.RestoreTrash(ctx, x.Ref)
	if err != nil {
		t.Fatalf("RestoreTrash x.txt: %v", err)
	}
	if !toRoot {
		t.Fatalf("RestoreTrash x.txt: restoredToRoot must be true (parent is trashed)")
	}
	if _, err := p.Stat(ctx, "x.txt"); err != nil {
		t.Fatalf("Stat x.txt at root after restore: %v", err)
	}
	if _, err := p.Stat(ctx, "gone/x.txt"); err == nil {
		t.Fatalf("Stat gone/x.txt after root restore: want an error")
	}

	// Permanent delete: the "gone" folder is empty now (x.txt
	// moved out) — delete it forever too — then trash b.txt,
	// delete it forever, and it is gone from the trash and from
	// the drive.
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash before permanent delete: %v", err)
	}
	for _, it := range items {
		if it.Name == "gone" {
			if err := p.DeleteTrashForever(ctx, it.Ref); err != nil {
				t.Fatalf("DeleteTrashForever gone folder: %v", err)
			}
		}
	}
	if err := p.Delete(ctx, "b.txt"); err != nil {
		t.Fatalf("Delete b.txt: %v", err)
	}
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash before permanent delete: %v", err)
	}
	if len(items) != 1 || items[0].Name != "b.txt" {
		t.Fatalf("ListTrash before permanent delete: got %+v, want only b.txt", items)
	}
	if err := p.DeleteTrashForever(ctx, items[0].Ref); err != nil {
		t.Fatalf("DeleteTrashForever b.txt: %v", err)
	}
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash after permanent delete: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("ListTrash after permanent delete: got %+v, want empty", items)
	}
	if _, err := p.Stat(ctx, "b.txt"); err == nil {
		t.Fatalf("Stat b.txt after permanent delete: want an error")
	}
}

// TestDriveStatByID (v0.32.0): looking a file up by its Drive
// file ID returns the CURRENT path after a rename, and a
// trashed ID is storage.ErrNotFound — the lookup favorites /
// recents use to stay rename-proof on ID-based mounts.
func TestDriveStatByID(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "docs/a.txt", strings.NewReader("A"), 1); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	nodes, err := p.List(ctx, "docs")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("List docs: %v, %d nodes", err, len(nodes))
	}
	id := nodes[0].Ref
	if id == "" || id == "docs/a.txt" {
		t.Fatalf("List node Ref: got %q, want a Drive file ID", id)
	}
	if err := p.Rename(ctx, "docs/a.txt", "docs/b.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	got, err := p.StatByID(ctx, id)
	if err != nil {
		t.Fatalf("StatByID after rename: %v", err)
	}
	if got.Path != "/docs/b.txt" || got.Name != "b.txt" {
		t.Fatalf("StatByID after rename: got Path=%q Name=%q, want /docs/b.txt b.txt", got.Path, got.Name)
	}
	if _, err := p.StatByID(ctx, "no-such-id"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("StatByID missing: err=%v, want storage.ErrNotFound", err)
	}
	if err := p.Delete(ctx, "docs/b.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.StatByID(ctx, id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("StatByID trashed: err=%v, want storage.ErrNotFound", err)
	}
}

func TestDriveSearchShareDelta(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Upload(ctx, "report.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	found, err := p.Search(ctx, "report")
	if err != nil || len(found) != 1 {
		t.Fatalf("Search: %v, %d results", err, len(found))
	}
	// v0.22.0: List/Search carry the real creation time and the
	// shared flag the API reports.
	if found[0].CreatedAt != "2026-11-23T00:00:00Z" {
		t.Fatalf("Search node CreatedAt: got %q, want 2026-11-23T00:00:00Z", found[0].CreatedAt)
	}
	if !found[0].Shared {
		t.Fatalf("Search node Shared: got false, want true")
	}
	// v0.72.10: webViewLink lands in Node.WebURL.
	if !strings.HasPrefix(found[0].WebURL, "https://drive.google.com/file/d/") {
		t.Fatalf("Search node WebURL: got %q, want the webViewLink", found[0].WebURL)
	}
	if info, err := p.Share(ctx, "report.txt"); err != nil {
		t.Fatalf("Share: %v", err)
	} else if info.URL == "" || !info.ExpiresAt.IsZero() {
		t.Fatalf("Share: URL=%q ExpiresAt=%v (Drive links have no expiry)", info.URL, info.ExpiresAt)
	}
	// RevokeShare deletes the anyone permission (the user grant
	// in the mock list must survive: the mock answers 204 for
	// any permission id, so this pins the request shape, not
	// the server-side filtering).
	if err := p.RevokeShare(ctx, "report.txt"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	if _, _, err := p.Delta(ctx, ""); err != nil {
		t.Fatalf("Delta: %v", err)
	}
	if _, _, err := p.Delta(ctx, "tok-1"); err != nil {
		t.Fatalf("Delta continue: %v", err)
	}
}

// TestDriveShareTwiceReusesLink: sharing the same file twice
// must not POST a second anyone permission — the second Share
// lists permissions, sees the anyone grant, and returns the same
// webViewLink.
func TestDriveShareTwiceReusesLink(t *testing.T) {
	md := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()
	if _, err := p.Upload(ctx, "report.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	first, err := p.Share(ctx, "report.txt")
	if err != nil {
		t.Fatalf("first Share: %v", err)
	}
	if first.URL == "" {
		t.Fatal("first Share returned an empty URL")
	}
	if md.sharePOSTs != 1 {
		t.Fatalf("first Share: %d permission POSTs, want 1", md.sharePOSTs)
	}
	second, err := p.Share(ctx, "report.txt")
	if err != nil {
		t.Fatalf("second Share: %v", err)
	}
	if second.URL != first.URL {
		t.Fatalf("second Share: got %q, want the existing link %q", second.URL, first.URL)
	}
	if md.sharePOSTs != 1 {
		t.Fatalf("second Share: %d permission POSTs, want still 1 (must reuse, not re-create)", md.sharePOSTs)
	}
}

func TestDriveResumableUpload(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	// size -1 forces the resumable path.
	data := bytes.Repeat([]byte("y"), 100)
	node, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(data), -1)
	if err != nil {
		t.Fatalf("resumable Upload: %v", err)
	}
	if node.Size != int64(len(data)) {
		t.Fatalf("resumable upload size: got %d want %d", node.Size, len(data))
	}
	rc, err := p.OpenRead(t.Context(), "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("resumable round-trip mismatch")
	}
}

func TestDriveGoogleDocExport(t *testing.T) {
	md := newMockDrive()
	doc := &mockFile{id: "doc-1", name: "企划书", mime: "application/vnd.google-apps.document", parent: "root", modified: "2026-11-24T00:00:00Z"}
	md.files["doc-1"] = doc
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	rc, err := p.OpenRead(t.Context(), "企划书")
	if err != nil {
		t.Fatalf("OpenRead doc: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "exported:企划书" {
		t.Fatalf("export content: %q", string(got))
	}
}

// TestDriveRestoreNativeDocRefused: a Google-native document has
// no downloadable revision bytes, so Restore must refuse up front
// with a recognisable error instead of failing mid-download.
func TestDriveRestoreNativeDocRefused(t *testing.T) {
	md := newMockDrive()
	doc := &mockFile{id: "doc-1", name: "企划书", mime: "application/vnd.google-apps.document", parent: "root", modified: "2026-11-24T00:00:00Z"}
	md.files["doc-1"] = doc
	md.revs["doc-1"] = []*mockRevision{{id: "rev-1", content: []byte("old"), modified: "2026-11-24T00:00:00Z"}}
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	err = p.Restore(t.Context(), "企划书", "rev-1")
	if err == nil {
		t.Fatal("Restore of a Google-native document must fail")
	}
	if !strings.Contains(err.Error(), "Google-native") {
		t.Fatalf("Restore error %q must name the Google-native cause", err.Error())
	}
}

func TestDriveQuota(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	qs, ok := any(p).(storage.QuotaSource)
	if !ok {
		t.Fatal("drive provider must implement storage.QuotaSource")
	}
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 123456789 || total != 1099511627776 {
		t.Fatalf("Quota: got used=%d total=%d, want 123456789 / 1099511627776", used, total)
	}
	d, err := any(p).(storage.DetailedQuotaSource).QuotaDetail(t.Context())
	if err != nil {
		t.Fatalf("QuotaDetail: %v", err)
	}
	if d.Used != 123456789 || d.OrgUsed != 999999999999 || d.Total != 1099511627776 {
		t.Fatalf("QuotaDetail: got %+v, want used=123456789 orgUsed=999999999999 total=1099511627776", d)
	}
}

// TestDriveVersionsRestore: two uploads of the same file leave one
// revision behind; restoring it brings the old bytes back as the
// new head (Drive v3 has no server-side restore — the driver
// downloads the revision and re-uploads it, see Restore).
func TestDriveVersionsRestore(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, ok := any(p).(storage.Versioner); !ok {
		t.Fatal("drive provider must implement storage.Versioner")
	}
	if _, err := p.Upload(ctx, "report.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload v1: %v", err)
	}
	if vs, err := p.Versions(ctx, "report.txt"); err != nil || len(vs) != 0 {
		t.Fatalf("Versions after first upload: %v, %d versions, want 0", err, len(vs))
	}
	if _, err := p.Upload(ctx, "report.txt", strings.NewReader("v2"), 2); err != nil {
		t.Fatalf("Upload v2: %v", err)
	}
	vs, err := p.Versions(ctx, "report.txt")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(vs) != 1 {
		t.Fatalf("Versions: got %d, want 1", len(vs))
	}
	if vs[0].Extra["versionId"] == "" {
		t.Fatalf("version node must carry Extra[versionId], got %+v", vs[0])
	}
	if vs[0].Name != "report.txt" || vs[0].Size != 2 {
		t.Fatalf("version node: %+v, want name report.txt size 2", vs[0])
	}
	if err := p.Restore(ctx, "report.txt", vs[0].Extra["versionId"]); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rc, err := p.OpenRead(ctx, "report.txt")
	if err != nil {
		t.Fatalf("OpenRead after restore: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "v1" {
		t.Fatalf("content after restore: %q, want %q", got, "v1")
	}
	// Restoring is itself undoable: the v2 head became a revision.
	vs, err = p.Versions(ctx, "report.txt")
	if err != nil {
		t.Fatalf("Versions after restore: %v", err)
	}
	if len(vs) != 2 {
		t.Fatalf("Versions after restore: got %d, want 2", len(vs))
	}
	if err := p.Restore(ctx, "report.txt", "rev-nope"); err == nil {
		t.Fatal("Restore of an unknown revision must fail")
	}
}

// --- resumable upload (v0.23.0) ---

// newResumableTestProvider builds a Drive provider whose resume
// sessions persist in a real SQLite database (a temp file), the
// same wiring the desktop app uses: MountID + ResumeStore.
func newResumableTestProvider(t *testing.T, mock *mockDrive) (*Provider, *httptest.Server, *cache.DB) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(mock.handler))
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := newWithBases(storage.Config{
		Token: "test-token", MountID: "mnt-test", ResumeStore: db,
	}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, srv, db
}

// bigDriveContent builds a deterministic file of the given size:
// every byte depends on its offset, so a mixed old/new part fails
// the byte comparison.
func bigDriveContent(size int64) []byte {
	c := make([]byte, size)
	for i := range c {
		c[i] = byte((i * 7) % 251)
	}
	return c
}

func readBackDrive(t *testing.T, p *Provider, ref string) []byte {
	t.Helper()
	rc, err := p.OpenRead(t.Context(), ref)
	if err != nil {
		t.Fatalf("OpenRead %s: %v", ref, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll %s: %v", ref, err)
	}
	return got
}

// TestDriveResumeAfterInterrupt: part 1 lands, part 2 fails, the
// session row survives in SQLite, and the next attempt asks the
// server (empty PUT, 308 Range) and sends only the missing parts.
func TestDriveResumeAfterInterrupt(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100) // 3 parts
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error (interrupted), got success")
	}
	// The session survived in SQLite: 1 part done, 8 MiB. The
	// failure never aborts anything server-side.
	s, err := db.LoadSession("mnt-test", "/big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: no session persisted after the interrupt")
	}
	if s.RemoteID == "" || !strings.HasPrefix(s.RemoteID, srv.URL+"/upload/session/") {
		t.Fatalf("LoadSession: session URI not persisted (%q)", s.RemoteID)
	}
	if s.Provider != "drive" {
		t.Fatalf("LoadSession: Provider=%q, want drive", s.Provider)
	}
	if s.Status != upload.SessionActive || !s.IsResumable() {
		t.Fatalf("LoadSession: Status=%q IsResumable=%v, want active/true", s.Status, s.IsResumable())
	}
	if s.ExpiresAt == nil || time.Until(*s.ExpiresAt) < 6*24*time.Hour || time.Until(*s.ExpiresAt) > 8*24*time.Hour {
		t.Fatalf("LoadSession: ExpiresAt=%v, want ~7 days from now", s.ExpiresAt)
	}
	if s.Fingerprint == "" {
		t.Fatalf("LoadSession: no fingerprint recorded")
	}
	if got := s.DoneBytes(); got != chunkSize {
		t.Fatalf("DoneBytes: got %d, want %d (1 part)", got, chunkSize)
	}
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != chunkSize {
		t.Fatalf("ResumeState: got (%d, %v), want (%d, nil)", got, err, chunkSize)
	}

	// Attempt 2: no more failures. Only parts 2 and 3 may be PUT,
	// after exactly one status query.
	mock.failDataPUTsAfter = 0
	dataBefore, queryBefore := mock.dataPUTCount, mock.statusQueryCount
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.dataPUTCount - dataBefore; got != 2 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 2 (only the missing parts)", got)
	}
	if got := mock.statusQueryCount - queryBefore; got != 1 {
		t.Fatalf("attempt 2 sent %d status queries, want 1 (empty PUT asking the 308 Range)", got)
	}
	if s, err := db.LoadSession("mnt-test", "/big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession after success: session row still present")
	}
	if got := readBackDrive(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestDriveResumeAfterRestart: a brand-new provider instance on
// the SAME store resumes — the session URI lives in SQLite, not
// in memory.
func TestDriveResumeAfterRestart(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	mock.failDataPUTsAfter = 0
	p2, err := newWithBases(storage.Config{
		Token: "test-token", MountID: "mnt-test", ResumeStore: db,
	}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases (restart): %v", err)
	}
	dataBefore := mock.dataPUTCount
	node, err := p2.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (after restart): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.dataPUTCount - dataBefore; got != 2 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 2 (parts 2 and 3)", got)
	}
	if got := readBackDrive(t, p2, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestDriveResumeSession404: the server forgot the session — the
// next attempt must notice the 404, delete the row, and rebuild
// a fresh session re-uploading ALL parts.
func TestDriveResumeSession404(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-test", "/big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	oldSID := strings.TrimPrefix(s.RemoteID, srv.URL+"/upload/session/")
	mock.expireSession(oldSID)

	mock.failDataPUTsAfter = 0
	dataBefore := mock.dataPUTCount
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (session 404): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if mock.lastSessionID == oldSID {
		t.Fatalf("attempt 2 reused the expired session id %q, want a fresh session", oldSID)
	}
	if got := mock.dataPUTCount - dataBefore; got != 3 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 3 (fresh session, all parts)", got)
	}
	if got := readBackDrive(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestDriveResumeExpiredSession: a locally-expired session
// (ExpiresAt in the past) is discarded without even asking the
// server, and a fresh session re-uploads all parts.
func TestDriveResumeExpiredSession(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-test", "/big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	past := time.Now().Add(-time.Hour)
	s.ExpiresAt = &past
	if err := db.SaveSession("mnt-test", s); err != nil {
		t.Fatalf("SaveSession (expire): %v", err)
	}

	mock.failDataPUTsAfter = 0
	dataBefore, queryBefore := mock.dataPUTCount, mock.statusQueryCount
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (locally expired): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.statusQueryCount - queryBefore; got != 0 {
		t.Fatalf("attempt 2 sent %d status queries, want 0 (expired row is dropped without asking)", got)
	}
	if got := mock.dataPUTCount - dataBefore; got != 3 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 3 (fresh session, all parts)", got)
	}
	if got := readBackDrive(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestDriveResumeChangedFile: the file is edited in place between
// attempts, past the fingerprinted head (first 1 MiB) but inside
// part 1. The fingerprint still matches, so the server is asked —
// and the per-part MD5 check must catch part 1 and re-upload it,
// so the result is exactly the CHANGED file.
func TestDriveResumeChangedFile(t *testing.T) {
	mock := newMockDrive()
	p, srv, _ := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	changed := bigDriveContent(size)
	for i := int64(2 << 20); i < 2<<20+1024; i++ {
		changed[i] = ^changed[i]
	}

	mock.failDataPUTsAfter = 0
	dataBefore, queryBefore := mock.dataPUTCount, mock.statusQueryCount
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(changed), size)
	if err != nil {
		t.Fatalf("attempt 2 (changed file): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.statusQueryCount - queryBefore; got != 1 {
		t.Fatalf("attempt 2 sent %d status queries, want 1", got)
	}
	if got := mock.dataPUTCount - dataBefore; got != 3 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 3 (changed part 1 re-uploaded + parts 2, 3)", got)
	}
	if got := readBackDrive(t, p, "big.bin"); !bytes.Equal(got, changed) {
		t.Fatalf("round-trip content mismatch: got the old part 1 mixed in (%d bytes)", len(got))
	}
}

// TestDriveResumeChangedHead: an edit inside the fingerprinted
// head (first 1 MiB) changes the fingerprint, so the stale row is
// dropped without asking the server and a fresh session uploads
// everything.
func TestDriveResumeChangedHead(t *testing.T) {
	mock := newMockDrive()
	p, srv, _ := newResumableTestProvider(t, mock)
	defer srv.Close()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	changed := bigDriveContent(size)
	changed[0] = ^changed[0]

	mock.failDataPUTsAfter = 0
	dataBefore, queryBefore := mock.dataPUTCount, mock.statusQueryCount
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(changed), size)
	if err != nil {
		t.Fatalf("attempt 2 (changed head): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.statusQueryCount - queryBefore; got != 0 {
		t.Fatalf("attempt 2 sent %d status queries, want 0 (fingerprint mismatch drops the row first)", got)
	}
	if got := mock.dataPUTCount - dataBefore; got != 3 {
		t.Fatalf("attempt 2 sent %d data PUTs, want 3 (fresh session, all parts)", got)
	}
	if got := readBackDrive(t, p, "big.bin"); !bytes.Equal(got, changed) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestDriveResumeState(t *testing.T) {
	mock := newMockDrive()
	p, srv, _ := newResumableTestProvider(t, mock)
	defer srv.Close()
	if got, err := p.ResumeState(t.Context(), "nope.bin", 12345); err != nil || got != 0 {
		t.Fatalf("ResumeState (unknown): got (%d, %v), want (0, nil)", got, err)
	}
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)
	mock.failDataPUTsAfter = 1
	_, _ = p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != chunkSize {
		t.Fatalf("ResumeState (1 part): got (%d, %v), want (%d, nil)", got, err, chunkSize)
	}
}

func TestDriveUploadResumableSmallFile(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	content := []byte("small file, no session")
	node, err := p.UploadResumable(t.Context(), "small.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("UploadResumable (small): %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("node.Size: got %d, want %d", node.Size, len(content))
	}
	// No session was persisted: small files never enter the
	// resumable path.
	if s, err := db.LoadSession("mnt-test", "/small.txt", int64(len(content))); err != nil {
		t.Fatalf("LoadSession: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession: a session row exists for a small file")
	}
	if got := readBackDrive(t, p, "small.txt"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch")
	}
}

func TestDriveUploadResumableNoStore(t *testing.T) {
	mock := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(mock.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	// Without a store the resumable path falls back to plain
	// Upload: the same file, interrupted, fails with no session
	// kept anywhere.
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)
	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("UploadResumable (no store): expected an error, got success")
	}
	// And with no failure it still completes through plain Upload.
	mock.failDataPUTsAfter = 0
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable (no store, clean): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
}

// TestDriveStatusQuery429KeepsSession (#10): a 429 from the
// session status query (empty PUT) is a transient failure, not a
// dead session. The persisted row must survive the attempt, and
// the next attempt (no longer throttled) must resume from the
// confirmed bytes instead of rebuilding from zero.
func TestDriveStatusQuery429KeepsSession(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	size := int64(2*chunkSize + 100) // 3 parts: 8 MiB, 8 MiB, 100 B
	content := bigDriveContent(size)

	// Attempt 1: part 1 lands, part 2 fails with 500.
	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	if s, err := db.LoadSession("mnt-test", "/big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after attempt 1: session=%v err=%v, want a persisted session", s, err)
	}

	// Attempt 2: the status query is rate-limited. The attempt
	// fails, but the session row must survive — a 429 must never
	// be read as "session gone".
	mock.failDataPUTsAfter = 0
	mock.status429 = true
	_, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatal("attempt 2: expected a rate-limit error, got success")
	}
	if errors.Is(err, errUploadSessionGone) {
		t.Fatalf("attempt 2: a 429 was reported as session-gone: %v", err)
	}
	if s, err := db.LoadSession("mnt-test", "/big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after the 429 attempt: session=%v err=%v, want the row kept", s, err)
	}

	// Attempt 3: no longer throttled — resumes and completes
	// with the exact bytes.
	mock.status429 = false
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 3: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after 429 resume")
	}
}

// TestDriveDataPUT429KeepsSession (#10): a 429 from a chunk PUT
// is likewise transient — the session row survives and the next
// attempt resumes instead of rebuilding.
func TestDriveDataPUT429KeepsSession(t *testing.T) {
	mock := newMockDrive()
	p, srv, db := newResumableTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	if s, err := db.LoadSession("mnt-test", "/big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after attempt 1: session=%v err=%v, want a persisted session", s, err)
	}

	mock.failDataPUTsAfter = 0
	mock.data429 = true
	_, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatal("attempt 2: expected a rate-limit error, got success")
	}
	if errors.Is(err, errUploadSessionGone) {
		t.Fatalf("attempt 2: a 429 was reported as session-gone: %v", err)
	}
	if s, err := db.LoadSession("mnt-test", "/big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after the 429 attempt: session=%v err=%v, want the row kept", s, err)
	}

	mock.data429 = false
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 3: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after 429 resume")
	}
}

// TestOpenReadDownloadHasNoTotalTimeout (v0.47.0): the OpenRead body
// stream must not run under any total timeout — http.Client.Timeout
// covers the whole body read, and a file that legitimately streams
// longer than the budget died mid-body. Cancellation comes from ctx.
func TestOpenReadDownloadHasNoTotalTimeout(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	if p.downloadClient == nil {
		t.Fatal("downloadClient is nil")
	}
	if got := p.downloadClient.HTTP.Timeout; got != 0 {
		t.Fatalf("downloadClient.HTTP.Timeout: got %v want 0 (no total timeout)", got)
	}
}

// TestOpenReadDownloadFlowsThroughDownloadClient: shrinking the
// download client's timeout must break a slow body read. That pins
// the wiring — under the old code the byte stream ran on the API
// client's 120s timeout, so a 400ms stall would have succeeded and
// this test would fail.
func TestOpenReadDownloadFlowsThroughDownloadClient(t *testing.T) {
	md := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") == "media" {
			time.Sleep(400 * time.Millisecond)
		}
		md.handler(w, r)
	}))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()
	if _, err := p.Upload(ctx, "slow.txt", strings.NewReader("slow-bytes"), 10); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// Shrink only the download client's budget (and turn off
	// retries so the timeout surfaces at once): the body read must
	// now fail with a client timeout.
	p.downloadClient.Policy.MaxRetries = 0
	p.downloadClient.HTTP.Timeout = 50 * time.Millisecond
	_, err = p.OpenRead(ctx, "slow.txt")
	if err == nil || !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("slow body read with a 50ms download timeout: got err %v, want a Client.Timeout error", err)
	}
}

// --- 2026-12-04 401 / replay regression tests ---
//
// The user's log showed Drive Quota and List both failing with
// "http: request body is not replayable, cannot retry". Both are
// GETs built with a nil body: the shared client tried to replay
// the request after the 401 refresh and replay() errored whenever
// GetBody was nil — even when there was no body at all. The
// dedicated handler below only accepts the refreshed token, so a
// retry that replays the stale Bearer fails exactly like live.

// authEnforcingDrive is a minimal Drive-shaped server for the
// 401 tests: /drive/v3/about (Quota) and /drive/v3/files (List)
// answer 401 unless the call carries the refreshed token;
// /oauth2/token mints it (or rejects the refresh when tokenErr
// is set). auth records every Authorization header seen, in
// order, per endpoint.
type authEnforcingDrive struct {
	tokenErr  string
	aboutAuth []string
	filesAuth []string
}

func (m *authEnforcingDrive) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/oauth2/token":
		if m.tokenErr != "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": m.tokenErr, "error_description": "refresh token is dead"})
			return
		}
		writeJSON(w, map[string]any{"access_token": "new-access-token", "token_type": "bearer", "expires_in": 3600})
	case "/drive/v3/about":
		m.aboutAuth = append(m.aboutAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer new-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid credentials","code":401}}`))
			return
		}
		writeJSON(w, map[string]any{"storageQuota": map[string]any{"limit": "1099511627776", "usage": "123456789"}})
	case "/drive/v3/files":
		m.filesAuth = append(m.filesAuth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer new-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid credentials","code":401}}`))
			return
		}
		writeJSON(w, map[string]any{"files": []any{}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newAuthEnforcingDriveProvider(t *testing.T, mock *authEnforcingDrive) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(mock.handler))
	p, err := newWithBases(storage.Config{Token: "stale-token", Extra: map[string]string{
		"refresh_token": "test-refresh", "token_url": srv.URL + "/oauth2/token", "client_id": "x",
	}}, srv.URL, srv.URL)
	if err != nil {
		srv.Close()
		t.Fatalf("newWithBases: %v", err)
	}
	return p, srv
}

// TestDriveQuotaRetriesBodylessGetAfter401: Quota is a GET with a
// nil body — the exact call the user saw fail. It must refresh
// once and retry with the new token, not die in replay().
func TestDriveQuotaRetriesBodylessGetAfter401(t *testing.T) {
	mock := &authEnforcingDrive{}
	p, srv := newAuthEnforcingDriveProvider(t, mock)
	defer srv.Close()
	qs := any(p).(storage.QuotaSource)
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota after refresh: %v (want the bodyless GET retried with the new token)", err)
	}
	if used != 123456789 || total != 1099511627776 {
		t.Fatalf("Quota: got used=%d total=%d, want 123456789 / 1099511627776", used, total)
	}
	if len(mock.aboutAuth) != 2 || mock.aboutAuth[0] != "Bearer stale-token" || mock.aboutAuth[1] != "Bearer new-access-token" {
		t.Fatalf("Quota attempts: got %v, want [stale-token, new-access-token]", mock.aboutAuth)
	}
}

// TestDriveListRetriesBodylessGetAfter401: List is the other
// bodyless GET the user saw fail ("drive.List: http: request
// body is not replayable"). Same chain as Quota, through
// resolve (root, no API call) + listChildren.
func TestDriveListRetriesBodylessGetAfter401(t *testing.T) {
	mock := &authEnforcingDrive{}
	p, srv := newAuthEnforcingDriveProvider(t, mock)
	defer srv.Close()
	nodes, err := p.List(t.Context(), "")
	if err != nil {
		t.Fatalf("List after refresh: %v (want the bodyless GET retried with the new token)", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("List: got %d nodes, want 0 (empty root)", len(nodes))
	}
	if len(mock.filesAuth) != 2 || mock.filesAuth[0] != "Bearer stale-token" || mock.filesAuth[1] != "Bearer new-access-token" {
		t.Fatalf("List attempts: got %v, want [stale-token, new-access-token]", mock.filesAuth)
	}
}

// TestDriveRefreshFailureIsSessionExpired: a dead refresh token
// (invalid_grant) must surface as storage.ErrSessionExpired so
// the app layer can flip the mount to "needs re-authorisation".
func TestDriveRefreshFailureIsSessionExpired(t *testing.T) {
	mock := &authEnforcingDrive{tokenErr: "invalid_grant"}
	p, srv := newAuthEnforcingDriveProvider(t, mock)
	defer srv.Close()
	qs := any(p).(storage.QuotaSource)
	_, _, err := qs.Quota(t.Context())
	if err == nil {
		t.Fatal("Quota with a dead refresh token must fail")
	}
	if !errors.Is(err, storage.ErrSessionExpired) {
		t.Fatalf("Quota error: %v — want it to wrap storage.ErrSessionExpired (dead refresh token = re-authorise)", err)
	}
}

// TestDeltaPathsAndRemoved (v0.72.73): Delta rebuilds the full
// display path from the parents chain (the incremental
// planner keys changes by path), marks removed/trashed with
// Extra["removed"] and no path, and keeps the file ID on a
// removed change whose file body is gone.
func TestDeltaPathsAndRemoved(t *testing.T) {
	m := newMockDrive()
	m.files["folder1"] = &mockFile{id: "folder1", name: "photos", mime: folderMime, parent: "root", modified: "2026-12-17T00:00:00Z"}
	m.files["file1"] = &mockFile{id: "file1", name: "a.txt", mime: "text/plain", parent: "folder1", content: []byte("abc"), modified: "2026-12-17T00:00:00Z"}
	m.changes = []any{
		map[string]any{"fileId": "file1", "file": m.fileJSON(m.files["file1"])},
		map[string]any{"fileId": "gone1", "removed": true},
		map[string]any{"fileId": "trash1", "file": map[string]any{
			"id": "trash1", "name": "t.txt", "mimeType": "text/plain",
			"size": "1", "modifiedTime": "2026-12-17T00:00:00Z",
			"trashed": true, "parents": []string{"root"},
		}},
	}
	srv2 := httptest.NewServer(http.HandlerFunc(m.handler))
	defer srv2.Close()
	prov, err := newWithBases(storage.Config{Token: "test"}, srv2.URL, srv2.URL)
	if err != nil {
		t.Fatal(err)
	}
	changes, cursor, err := prov.Delta(t.Context(), "tok-1")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "tok-2" || len(changes) != 3 {
		t.Fatalf("cursor=%q changes=%d, want tok-2/3", cursor, len(changes))
	}
	if changes[0].Path != "/photos/a.txt" || changes[0].StableID != "file1" {
		t.Fatalf("live change = %+v, want path /photos/a.txt", changes[0])
	}
	if changes[1].Extra["removed"] != "true" || changes[1].StableID != "gone1" || changes[1].Path != "" {
		t.Fatalf("removed change = %+v, want removed marker + ID, no path", changes[1])
	}
	if changes[2].Extra["removed"] != "true" || changes[2].StableID != "trash1" {
		t.Fatalf("trashed change = %+v, want removed marker", changes[2])
	}
}

// TestDriveListRecursivePagedHook: the page hook runs
// between files.list pages (so the sync scan can hold the
// listing at the pause gate mid-pagination), a hook error
// aborts the listing unwrapped, and plain ListRecursive
// (nil hook) returns the same subtree.
func TestDriveListRecursivePagedHook(t *testing.T) {
	md := newMockDrive()
	md.listPageSize = 2
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("file-%d", i)
		md.files[id] = &mockFile{id: id, name: fmt.Sprintf("f%d.txt", i), mime: "text/plain",
			parent: "root", content: []byte("x"), modified: "2026-11-24T00:00:00Z"}
	}
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()

	hookCalls := 0
	nodes, err := p.ListRecursivePaged(ctx, "", func(ctx context.Context) error {
		hookCalls++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 5 {
		t.Fatalf("nodes = %d, want 5", len(nodes))
	}
	if hookCalls != 2 {
		t.Fatalf("page hook calls = %d, want 2 (between pages of 2,2,1)", hookCalls)
	}

	errStop := errors.New("stop paging")
	nodes, err = p.ListRecursivePaged(ctx, "", func(ctx context.Context) error { return errStop })
	if !errors.Is(err, errStop) {
		t.Fatalf("err = %v, want the hook error unwrapped", err)
	}
	if nodes != nil {
		t.Fatalf("nodes = %v, want nil on hook abort", nodes)
	}

	nodes, err = p.ListRecursive(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 5 {
		t.Fatalf("ListRecursive nodes = %d, want 5", len(nodes))
	}
}
