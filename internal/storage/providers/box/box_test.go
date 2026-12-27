// SPDX-License-Identifier: MPL-2.0
package box

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

// mockBox is an in-memory Box API v2 for tests. API calls live
// under /2.0, uploads under /upload/2.0, the token endpoint at
// /oauth2/token — the same split as production (api.box.com,
// upload.box.com), so the driver cannot cheat on hosts.
type mockEntry struct {
	id         string
	name       string
	typ        string // "file" or "folder"
	parentID   string
	size       int64
	content    []byte
	modifiedAt string
	// contentModifiedAt is the client-declared mtime from the
	// upload attributes (v0.72.56); "" = never declared.
	contentModifiedAt string
	sha1              string
	// trashed models Box's recycle bin: Delete marks the entry
	// (and, for a folder, its descendants) instead of removing
	// it, so ListTrash / RestoreTrash / DeleteTrashForever can
	// be tested end to end. trashedAt is the fixed deletion
	// time the trash listing reports.
	trashed   bool
	trashedAt string
}

type mockSession struct {
	id        string
	folderID  string
	fileName  string
	fileSize  int64
	partSize  int64
	parts     map[int][]byte // by part number (1-based)
	expiresAt time.Time
}

type mockBox struct {
	mu       sync.Mutex
	entries  map[string]*mockEntry
	nextID   int
	sessions map[string]*mockSession
	validTok string
	used     int64
	total    int64
	// Resume-test controls (v0.23.0): partPUTs counts successful
	// + failed part PUTs; failPartPUTsAfter fails every part PUT
	// after the first N (0 = never fail); commit202Remaining
	// answers that many commits with 202 + Retry-After: 0 before
	// a real commit; nextSessionExpiresAt overrides the expiry
	// of the next created session (zero = +7d); abortCount counts
	// DELETE session calls; lastSessionID is the most recently
	// created session id. failPartPUT404Once answers the next
	// part PUT with 404 (R10: the driver must treat it as
	// session-gone and rebuild inline); nextSessionExpiresRaw,
	// when set, is the session_expires_at of the next created
	// session verbatim (R10: an unparsable value must get the
	// conservative 7-day default, never a nil expiry).
	partPUTs              int
	failPartPUTsAfter     int
	failPartPUT404Once    bool
	abortCount            int
	commit202Remaining    int
	commitAttempts        int
	nextSessionExpiresAt  time.Time
	nextSessionExpiresRaw string
	lastSessionID         string
	// sharePUTOmitsLink makes the Share PUT answer without
	// shared_link even when fields=shared_link was asked for, so
	// the fallback GET path is exercised (real Box only returns
	// shared_link when the fields query asks for it).
	sharePUTOmitsLink bool
	// seenRange records the last Range header /content received
	// (Phase 3); ignoreRange makes /content answer 200 with the
	// whole file even when a Range was sent, so the driver must
	// reject the response instead of streaming byte 0.
	seenRange   string
	ignoreRange bool
	// thumbMode scripts the thumbnail endpoint: "" = 200 JPEG
	// bytes, "202" = generating forever, "302" = placeholder
	// redirect, "404" = preview_cannot_be_generated. thumb202Left
	// counts 202 answers before a 200 when thumbMode is "202then200".
	thumbMode    string
	thumb202Left int
	thumbCalls   int
	thumbQuery   string
}

func newMockBox() *mockBox {
	return &mockBox{
		entries:  map[string]*mockEntry{},
		sessions: map[string]*mockSession{},
		validTok: "test-token",
		used:     1_234_567_890,
		total:    10_737_418_240,
	}
}

func (m *mockBox) addEntry(name, typ, parentID string, content []byte) *mockEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	e := &mockEntry{
		id: fmt.Sprintf("%d", m.nextID), name: name, typ: typ, parentID: parentID,
		size: int64(len(content)), content: content,
		modifiedAt: "2026-11-25T00:00:00Z",
	}
	if typ == "file" {
		sum := sha1.Sum(content)
		e.sha1 = fmt.Sprintf("%x", sum)
	}
	m.entries[e.id] = e
	return e
}

func (m *mockBox) itemJSON(e *mockEntry) map[string]any {
	var contentModifiedAt any
	if e.contentModifiedAt != "" {
		contentModifiedAt = e.contentModifiedAt
	}
	return map[string]any{
		"content_modified_at": contentModifiedAt,
		"id":                  e.id, "type": e.typ, "name": e.name, "size": e.size,
		"modified_at": e.modifiedAt, "created_at": "2026-11-20T00:00:00Z", "sha1": e.sha1,
		// v0.22.0: a shared link on every mock entry, so List
		// carries Shared.
		"shared_link": map[string]any{"url": "https://box.test/s/" + e.id},
	}
}

// trashItemJSON is itemJSON plus the trash-only fields the
// driver reads: the real trashed_at, item_status, the original
// parent, and path_collection (the original ancestors, root
// first — empty when an ancestor is itself trashed or gone).
// Caller holds m.mu.
func (m *mockBox) trashItemJSON(e *mockEntry) map[string]any {
	v := m.itemJSON(e)
	v["trashed_at"] = e.trashedAt
	v["item_status"] = "trashed"
	parentName := "All Files"
	if e.parentID != "0" {
		if parent := m.entries[e.parentID]; parent != nil {
			parentName = parent.name
		}
	}
	v["parent"] = map[string]any{"id": e.parentID, "type": "folder", "name": parentName}
	var names []map[string]any
	cur := e
	for cur.parentID != "0" {
		parent, ok := m.entries[cur.parentID]
		if !ok || parent.trashed {
			names = nil
			break
		}
		names = append([]map[string]any{{"name": parent.name}}, names...)
		cur = parent
	}
	if names == nil {
		names = []map[string]any{}
	}
	v["path_collection"] = map[string]any{"total_count": len(names), "entries": names}
	return v
}

// trashTopLevel is what GET /folders/trash/items returns: trashed
// entries whose parent is live (or the root). An entry inside a
// trashed folder is not top-level — it comes back with its
// folder when the folder is restored. Caller holds m.mu.
func (m *mockBox) trashTopLevel() []*mockEntry {
	var out []*mockEntry
	for _, e := range m.entries {
		if !e.trashed {
			continue
		}
		if e.parentID != "0" {
			if parent, ok := m.entries[e.parentID]; ok && parent.trashed {
				continue
			}
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// setTrashed marks an entry (and, for a folder, all its
// descendants) trashed or live again, like Box's Delete /
// restore do. The parentID is left alone: a restored folder
// brings its contents back with it.
func (m *mockBox) setTrashed(id string, trashed bool) {
	e, ok := m.entries[id]
	if !ok {
		return
	}
	e.trashed = trashed
	if trashed {
		e.trashedAt = "2026-11-26T00:00:00Z"
	} else {
		e.trashedAt = ""
	}
	if e.typ == "folder" {
		for _, c := range m.entries {
			if c.parentID == id {
				m.setTrashed(c.id, trashed)
			}
		}
	}
}

func (m *mockBox) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockBox) writeErr(w http.ResponseWriter, status int, code, msg string) {
	m.writeJSON(w, status, map[string]any{
		"type": "error", "status": status, "code": code, "message": msg,
	})
}

func (m *mockBox) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+m.validTok {
		m.writeErr(w, http.StatusUnauthorized, "unauthorized", "Unauthorized")
		return false
	}
	return true
}

func (m *mockBox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Token endpoint: no Bearer check, it mints one.
	if r.URL.Path == "/oauth2/token" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "rt1" {
			m.writeJSON(w, http.StatusOK, map[string]any{
				"access_token": "new-token", "refresh_token": "rt2",
				"expires_in": 3600, "token_type": "bearer",
			})
			return
		}
		m.writeErr(w, http.StatusBadRequest, "invalid_request", "unsupported grant")
		return
	}
	if !m.checkAuth(w, r) {
		return
	}
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/upload/2.0/files/content") && r.Method == http.MethodPost:
		m.handleDirectUpload(w, r)
	case strings.HasPrefix(p, "/upload/2.0/files/upload_sessions") && r.Method == http.MethodGet:
		if strings.HasSuffix(p, "/parts") {
			m.handleListParts(w, r)
		} else {
			m.handleGetSession(w, r)
		}
	case strings.HasPrefix(p, "/upload/2.0/files/upload_sessions") && r.Method == http.MethodPost && strings.HasSuffix(p, "/commit"):
		m.handleCommit(w, r)
	case strings.HasPrefix(p, "/upload/2.0/files/upload_sessions") && r.Method == http.MethodPost:
		m.handleCreateSession(w, r)
	case strings.HasPrefix(p, "/upload/2.0/files/upload_sessions") && r.Method == http.MethodPut:
		m.handlePutPart(w, r)
	case strings.HasPrefix(p, "/upload/2.0/files/upload_sessions") && r.Method == http.MethodDelete:
		m.handleAbortSession(w, r)
	case p == "/2.0/folders/trash/items" && r.Method == http.MethodGet:
		m.handleTrashList(w, r)
	case strings.HasPrefix(p, "/2.0/files/") && strings.HasSuffix(p, "/trash") && r.Method == http.MethodGet:
		m.handleGetTrash(w, r, false)
	case strings.HasPrefix(p, "/2.0/folders/") && strings.HasSuffix(p, "/trash") && r.Method == http.MethodGet:
		m.handleGetTrash(w, r, true)
	case strings.HasPrefix(p, "/2.0/files/") && strings.HasSuffix(p, "/trash") && r.Method == http.MethodDelete:
		m.handleDeleteTrash(w, r, false)
	case strings.HasPrefix(p, "/2.0/folders/") && strings.HasSuffix(p, "/trash") && r.Method == http.MethodDelete:
		m.handleDeleteTrash(w, r, true)
	case strings.HasPrefix(p, "/2.0/files/") && r.Method == http.MethodPost:
		m.handleRestoreFile(w, r)
	case strings.HasPrefix(p, "/2.0/folders/") && r.Method == http.MethodPost:
		m.handleRestoreFolder(w, r)
	case strings.HasPrefix(p, "/2.0/folders/") && strings.HasSuffix(p, "/items") && r.Method == http.MethodGet:
		m.handleList(w, r)
	case p == "/2.0/folders" && r.Method == http.MethodPost:
		m.handleMkdir(w, r)
	case strings.HasPrefix(p, "/2.0/files/") && strings.Contains(p, "/thumbnail.") && r.Method == http.MethodGet:
		m.handleThumbnail(w, r)
	case strings.HasPrefix(p, "/2.0/files/") && strings.HasSuffix(p, "/content") && r.Method == http.MethodGet:
		m.handleDownload(w, r)
	case strings.HasPrefix(p, "/2.0/files/") && r.Method == http.MethodGet:
		m.handleGetFile(w, r)
	case strings.HasPrefix(p, "/2.0/files/") && r.Method == http.MethodPut:
		// PUT /2.0/files/{id} serves two real endpoints: a body
		// carrying "shared_link" is Share/RevokeShare, anything
		// else is a rename/move. Peek at the body (restoring it
		// for the handler) to dispatch.
		data, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(data))
		if strings.Contains(string(data), `"shared_link"`) {
			m.handleShare(w, r)
		} else {
			m.handleRenameFile(w, r)
		}
	case strings.HasPrefix(p, "/2.0/files/") && r.Method == http.MethodDelete:
		m.handleDeleteFile(w, r)
	case strings.HasPrefix(p, "/2.0/folders/") && r.Method == http.MethodGet:
		m.handleGetFolder(w, r)
	case strings.HasPrefix(p, "/2.0/folders/") && r.Method == http.MethodPut:
		m.handleRenameFolder(w, r)
	case strings.HasPrefix(p, "/2.0/folders/") && r.Method == http.MethodDelete:
		m.handleDeleteFolder(w, r)
	case p == "/2.0/search" && r.Method == http.MethodGet:
		m.handleSearch(w, r)
	case p == "/2.0/users/me" && r.Method == http.MethodGet:
		m.writeJSON(w, http.StatusOK, map[string]any{
			"id": "1", "type": "user", "login": "test@box.test",
			"space_used": m.used, "space_amount": m.total,
		})
	default:
		m.writeErr(w, http.StatusNotFound, "not_found", "mock: no such route "+p)
	}
}

func (m *mockBox) children(parentID string) []*mockEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*mockEntry
	for _, e := range m.entries {
		if e.parentID == parentID && !e.trashed {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockBox) entryByID(id string) *mockEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[id]
}

func (m *mockBox) handleList(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/items"), "/2.0/folders/")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 1000
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	all := m.children(id)
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	if offset > len(all) {
		offset = len(all)
	}
	var entries []map[string]any
	for _, e := range all[offset:end] {
		entries = append(entries, m.itemJSON(e))
	}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(all), "entries": entries,
	})
}

func (m *mockBox) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		Parent struct {
			ID string `json:"id"`
		} `json:"parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad body")
		return
	}
	for _, e := range m.children(body.Parent.ID) {
		if e.name == body.Name && e.typ == "folder" {
			m.writeErr(w, http.StatusConflict, "item_name_in_use", "folder already exists")
			return
		}
	}
	e := m.addEntry(body.Name, "folder", body.Parent.ID, nil)
	m.writeJSON(w, http.StatusCreated, m.itemJSON(e))
}

func (m *mockBox) handleGetFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/files/")
	if e := m.entryByID(id); e != nil && e.typ == "file" && !e.trashed {
		m.writeJSON(w, http.StatusOK, m.itemJSON(e))
		return
	}
	m.writeErr(w, http.StatusNotFound, "not_found", "no such file")
}

func (m *mockBox) handleGetFolder(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/folders/")
	if id == "0" {
		m.writeJSON(w, http.StatusOK, map[string]any{
			"id": "0", "type": "folder", "name": "All Files", "size": 0,
		})
		return
	}
	if e := m.entryByID(id); e != nil && e.typ == "folder" && !e.trashed {
		m.writeJSON(w, http.StatusOK, m.itemJSON(e))
		return
	}
	m.writeErr(w, http.StatusNotFound, "not_found", "no such folder")
}

func (m *mockBox) handleDownload(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.0/files/"), "/content")
	if e := m.entryByID(id); e != nil && e.typ == "file" {
		if rg := r.Header.Get("Range"); rg != "" {
			m.mu.Lock()
			m.seenRange = rg
			ignore := m.ignoreRange
			m.mu.Unlock()
			if !ignore {
				var start, end int
				if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= len(e.content) {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(e.content)))
				w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(e.content[start : end+1])
				return
			}
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(e.content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(e.content)
		return
	}
	m.writeErr(w, http.StatusNotFound, "not_found", "no such file")
}

func (m *mockBox) handleDirectUpload(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "not multipart")
		return
	}
	var attrs struct {
		Name              string `json:"name"`
		ContentModifiedAt string `json:"content_modified_at"`
		Parent            struct {
			ID string `json:"id"`
		} `json:"parent"`
	}
	var name string
	var content []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			m.writeErr(w, http.StatusBadRequest, "bad_request", "bad part")
			return
		}
		switch part.FormName() {
		case "attributes":
			data, _ := io.ReadAll(part)
			_ = json.Unmarshal(data, &attrs)
		case "file":
			name = part.FileName()
			content, _ = io.ReadAll(part)
		}
	}
	if attrs.Name == "" {
		attrs.Name = name
	}
	e := m.addEntry(attrs.Name, "file", attrs.Parent.ID, content)
	e.contentModifiedAt = attrs.ContentModifiedAt
	m.writeJSON(w, http.StatusCreated, map[string]any{
		"total_count": 1, "entries": []map[string]any{m.itemJSON(e)},
	})
}

func (m *mockBox) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FolderID string `json:"folder_id"`
		FileSize int64  `json:"file_size"`
		FileName string `json:"file_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	id := fmt.Sprintf("sess-%d", m.nextID)
	expiresAt := m.nextSessionExpiresAt
	m.nextSessionExpiresAt = time.Time{}
	if expiresAt.IsZero() {
		expiresAt = time.Now().Add(7 * 24 * time.Hour)
	}
	expiresRaw := m.nextSessionExpiresRaw
	m.nextSessionExpiresRaw = ""
	m.lastSessionID = id
	// Fixed 8 MiB part size, like production.
	m.sessions[id] = &mockSession{
		id: id, folderID: body.FolderID, fileName: body.FileName,
		fileSize: body.FileSize, partSize: 8 << 20, parts: map[int][]byte{},
		expiresAt: expiresAt,
	}
	totalParts := int((body.FileSize + (8 << 20) - 1) / (8 << 20))
	expiryStr := expiresAt.Format(time.RFC3339)
	if expiresRaw != "" {
		expiryStr = expiresRaw
	}
	m.writeJSON(w, http.StatusCreated, map[string]any{
		"id": id, "part_size": 8 << 20, "total_parts": totalParts,
		"session_expires_at": expiryStr,
	})
}

func (m *mockBox) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/upload/2.0/files/upload_sessions/")
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, http.StatusNotFound, "not_found", "unknown session")
		return
	}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "part_size": s.partSize,
		"total_parts":         int((s.fileSize + s.partSize - 1) / s.partSize),
		"num_parts_processed": len(s.parts),
		"session_expires_at":  s.expiresAt.Format(time.RFC3339),
	})
}

func (m *mockBox) handleListParts(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/upload/2.0/files/upload_sessions/"), "/parts")
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, http.StatusNotFound, "not_found", "unknown session")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 1000
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	m.mu.Lock()
	var nums []int
	for n := range s.parts {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var entries []map[string]any
	for _, n := range nums {
		data := s.parts[n]
		start := int64(n-1) * s.partSize
		entries = append(entries, map[string]any{
			"part_id": fmt.Sprintf("part-%d", n),
			"offset":  start, "size": len(data),
			"sha1": fmt.Sprintf("%x", sha1.Sum(data)),
		})
	}
	m.mu.Unlock()
	end := offset + limit
	if end > len(entries) {
		end = len(entries)
	}
	if offset > len(entries) {
		offset = len(entries)
	}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(entries), "entries": entries[offset:end],
	})
}

func (m *mockBox) handlePutPart(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/upload/2.0/files/upload_sessions/")
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, http.StatusNotFound, "not_found", "unknown session")
		return
	}
	// Resume-test fault injection: fail every part PUT after the
	// first failPartPUTsAfter (0 = never fail).
	m.mu.Lock()
	m.partPUTs++
	nth := m.partPUTs
	failAfter := m.failPartPUTsAfter
	fail404Once := m.failPartPUT404Once
	m.failPartPUT404Once = false
	m.mu.Unlock()
	if fail404Once {
		m.writeErr(w, http.StatusNotFound, "not_found", "mock: session gone mid-upload")
		return
	}
	if failAfter > 0 && nth > failAfter {
		m.writeErr(w, http.StatusInternalServerError, "mock_failure", "mock: part PUT failed")
		return
	}
	data, _ := io.ReadAll(r.Body)
	// The Digest header must be the SHA-1 of exactly these bytes:
	// this is what proves the driver computes digests correctly.
	want := "sha=" + base64.StdEncoding.EncodeToString(func() []byte {
		sum := sha1.Sum(data)
		return sum[:]
	}())
	if got := r.Header.Get("Digest"); got != want {
		m.writeErr(w, http.StatusBadRequest, "bad_digest",
			fmt.Sprintf("Digest mismatch: got %q want %q", got, want))
		return
	}
	// Content-Range: bytes start-end/total.
	var start, end, total int64
	if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad Content-Range")
		return
	}
	if total != s.fileSize || end-start+1 != int64(len(data)) {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "range/size mismatch")
		return
	}
	partNum := int(start/s.partSize) + 1
	m.mu.Lock()
	s.parts[partNum] = data
	m.mu.Unlock()
	m.writeJSON(w, http.StatusOK, map[string]any{"part": map[string]any{
		"part_id": fmt.Sprintf("part-%d", partNum),
		"offset":  start, "size": len(data),
		"sha1": fmt.Sprintf("%x", sha1.Sum(data)),
	}})
}

func (m *mockBox) handleCommit(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/upload/2.0/files/upload_sessions/"), "/commit")
	m.mu.Lock()
	m.commitAttempts++
	if m.commit202Remaining > 0 {
		m.commit202Remaining--
		m.mu.Unlock()
		// 202 Accepted: parts not ready yet. Retry-After: 0 so
		// tests retry immediately; the session and its parts
		// stay put.
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	m.mu.Unlock()
	var body struct {
		Attributes *struct {
			ContentModifiedAt string `json:"content_modified_at"`
		} `json:"attributes"`
		Parts []struct {
			PartID string `json:"part_id"`
			Offset int64  `json:"offset"`
			Size   int64  `json:"size"`
			SHA1   string `json:"sha1"`
		} `json:"parts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad body")
		return
	}
	m.mu.Lock()
	s, ok := m.sessions[id]
	if !ok {
		m.mu.Unlock()
		m.writeErr(w, http.StatusNotFound, "not_found", "unknown session")
		return
	}
	var buf bytes.Buffer
	for _, p := range body.Parts {
		partNum := int(p.Offset/s.partSize) + 1
		chunk, ok := s.parts[partNum]
		if !ok {
			m.mu.Unlock()
			m.writeErr(w, http.StatusBadRequest, "bad_request", "missing part")
			return
		}
		buf.Write(chunk)
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	if int64(buf.Len()) != s.fileSize {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "size mismatch")
		return
	}
	e := m.addEntry(s.fileName, "file", s.folderID, buf.Bytes())
	if body.Attributes != nil {
		e.contentModifiedAt = body.Attributes.ContentModifiedAt
	}
	m.writeJSON(w, http.StatusCreated, m.itemJSON(e))
}

func (m *mockBox) handleAbortSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/upload/2.0/files/upload_sessions/")
	m.mu.Lock()
	m.abortCount++
	delete(m.sessions, id)
	m.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockBox) handleRenameFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/files/")
	var body struct {
		Name   string `json:"name"`
		Parent *struct {
			ID string `json:"id"`
		} `json:"parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.typ != "file" {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such file")
		return
	}
	if body.Name != "" {
		e.name = body.Name
	}
	if body.Parent != nil {
		e.parentID = body.Parent.ID
	}
	m.writeJSON(w, http.StatusOK, m.itemJSON(e))
}

func (m *mockBox) handleRenameFolder(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/folders/")
	var body struct {
		Name   string `json:"name"`
		Parent *struct {
			ID string `json:"id"`
		} `json:"parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad_request", "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.typ != "folder" {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such folder")
		return
	}
	if body.Name != "" {
		e.name = body.Name
	}
	if body.Parent != nil {
		e.parentID = body.Parent.ID
	}
	m.writeJSON(w, http.StatusOK, m.itemJSON(e))
}

func (m *mockBox) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/files/")
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.entries[id]; !ok {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such file")
		return
	}
	// Box DELETE moves to trash; it does not permanently delete.
	m.setTrashed(id, true)
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockBox) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/2.0/folders/")
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.entries[id]; !ok {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such folder")
		return
	}
	// Recursive delete (Box's recursive=true): the folder and
	// everything inside it go to the trash together.
	m.setTrashed(id, true)
	w.WriteHeader(http.StatusNoContent)
}

// handleTrashList serves GET /folders/trash/items: the
// top-level trashed entries, paged by limit/offset.
func (m *mockBox) handleTrashList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 1000
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.trashTopLevel()
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}
	if offset > len(all) {
		offset = len(all)
	}
	var entries []map[string]any
	for _, e := range all[offset:end] {
		entries = append(entries, m.trashItemJSON(e))
	}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(all), "entries": entries,
		"offset": offset, "limit": limit,
	})
}

// handleGetTrash serves GET /files/{id}/trash and
// /folders/{id}/trash: the trashed item, or 404 when the id is
// live, gone, or the wrong kind.
func (m *mockBox) handleGetTrash(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id string
	if isFolder {
		id = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.0/folders/"), "/trash")
	} else {
		id = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.0/files/"), "/trash")
	}
	typ := "file"
	if isFolder {
		typ = "folder"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[id]; e != nil && e.typ == typ && e.trashed {
		m.writeJSON(w, http.StatusOK, m.trashItemJSON(e))
		return
	}
	m.writeErr(w, http.StatusNotFound, "not_found", "no such trashed item")
}

// handleRestoreFile / handleRestoreFolder serve POST
// /files/{id} and /folders/{id}: {} restores in place,
// {"parent": {"id": "0"}} restores to the root (and an
// optional "name" renames on the way, which the driver never
// asks for).
func (m *mockBox) handleRestoreFile(w http.ResponseWriter, r *http.Request) {
	m.handleRestore(w, r, false)
}

func (m *mockBox) handleRestoreFolder(w http.ResponseWriter, r *http.Request) {
	m.handleRestore(w, r, true)
}

func (m *mockBox) handleRestore(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id string
	if isFolder {
		id = strings.TrimPrefix(r.URL.Path, "/2.0/folders/")
	} else {
		id = strings.TrimPrefix(r.URL.Path, "/2.0/files/")
	}
	typ := "file"
	if isFolder {
		typ = "folder"
	}
	var body struct {
		Name   string `json:"name"`
		Parent *struct {
			ID string `json:"id"`
		} `json:"parent"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.typ != typ || !e.trashed {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such trashed item")
		return
	}
	if body.Name != "" {
		e.name = body.Name
	}
	if body.Parent != nil {
		e.parentID = body.Parent.ID
	}
	m.setTrashed(id, false)
	m.writeJSON(w, http.StatusCreated, m.itemJSON(e))
}

// handleDeleteTrash serves DELETE /files/{id}/trash and
// /folders/{id}/trash: the permanent delete of a trashed item.
// A live item answers 404 — only the trash endpoint removes
// for good.
func (m *mockBox) handleDeleteTrash(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id string
	if isFolder {
		id = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.0/folders/"), "/trash")
	} else {
		id = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2.0/files/"), "/trash")
	}
	typ := "file"
	if isFolder {
		typ = "folder"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.typ != typ || !e.trashed {
		m.writeErr(w, http.StatusNotFound, "not_found", "no such trashed item")
		return
	}
	if isFolder {
		var del func(pid string)
		del = func(pid string) {
			for _, c := range m.entries {
				if c.parentID == pid {
					del(c.id)
					delete(m.entries, c.id)
				}
			}
		}
		del(id)
	}
	delete(m.entries, id)
	w.WriteHeader(http.StatusNoContent)
}

func (m *mockBox) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(r.URL.Query().Get("query"))
	m.mu.Lock()
	var entries []map[string]any
	for _, e := range m.entries {
		if e.typ != "file" || e.trashed {
			continue
		}
		if !strings.Contains(strings.ToLower(e.name), q) {
			continue
		}
		// path_collection: the ancestors' names, root first.
		var pathNames []string
		cur := e
		for cur.parentID != "0" {
			if parent, ok := m.entries[cur.parentID]; ok {
				pathNames = append([]string{parent.name}, pathNames...)
				cur = parent
			} else {
				break
			}
		}
		var pathEntries []map[string]any
		for _, n := range pathNames {
			pathEntries = append(pathEntries, map[string]any{"name": n})
		}
		item := m.itemJSON(e)
		item["path_collection"] = map[string]any{"entries": pathEntries}
		entries = append(entries, item)
	}
	m.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i]["name"].(string) < entries[j]["name"].(string) })
	m.writeJSON(w, http.StatusOK, map[string]any{
		"total_count": len(entries), "entries": entries,
	})
}

func (m *mockBox) handleShare(w http.ResponseWriter, r *http.Request) {
	// Real Box endpoint: PUT /2.0/files/{id} with
	// {"shared_link": {"access": "open"}} (Share) or
	// {"shared_link": null} (RevokeShare). There is no
	// /shared_links endpoint. The response is the file object,
	// whose shared_link.url is the link — but only when the
	// request asked for it with ?fields=shared_link: Box does
	// not return shared_link in the default field set, so the
	// mock mirrors that and omits it otherwise.
	id := strings.TrimPrefix(r.URL.Path, "/2.0/files/")
	if e := m.entryByID(id); e != nil && e.typ == "file" {
		if strings.Contains(r.URL.Query().Get("fields"), "shared_link") && !m.sharePUTOmitsLink {
			m.writeJSON(w, http.StatusOK, m.itemJSON(e))
			return
		}
		// No shared_link in the response: the same file object
		// minus the link, exactly what real Box returns for a
		// PUT without the fields query.
		item := m.itemJSON(e)
		delete(item, "shared_link")
		m.writeJSON(w, http.StatusOK, item)
		return
	}
	m.writeErr(w, http.StatusNotFound, "not_found", "no such file")
}

// --- tests ---

func newTestProvider(t *testing.T, mock *mockBox) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{
			"api_base":    srv.URL + "/2.0",
			"upload_base": srv.URL + "/upload/2.0",
			"token_url":   srv.URL + "/oauth2/token",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv
}

func TestContract(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

// TestBoxStatMkdirRenameDelete (P0-4): the core four had no direct
// mock call — they only ran inside the shared contract suite
// (contracttest.Run), so a grep for p.Stat/p.Mkdir/p.Rename/
// p.Delete in this file found nothing and the verification matrix
// marked all four ❌. This test pins them directly, with each
// state change verified through List/Stat afterwards.
func TestBoxStatMkdirRenameDelete(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()

	// Stat: root, missing, file, folder.
	if n, err := p.Stat(ctx, ""); err != nil || !n.IsDir {
		t.Fatalf("Stat root: %+v, %v", n, err)
	}
	if _, err := p.Stat(ctx, "missing.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat missing: err=%v, want storage.ErrNotFound", err)
	}
	// Mkdir: create, idempotent re-create, nested under it.
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir again: %v (must be idempotent)", err)
	}
	if err := p.Mkdir(ctx, "docs/sub"); err != nil {
		t.Fatalf("Mkdir nested: %v", err)
	}
	if n, err := p.Stat(ctx, "docs/sub"); err != nil || !n.IsDir || n.Name != "sub" {
		t.Fatalf("Stat folder: %+v, %v", n, err)
	}
	if _, err := p.Upload(ctx, "docs/a.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if n, err := p.Stat(ctx, "docs/a.txt"); err != nil || n.Size != 5 || n.Name != "a.txt" || n.IsDir {
		t.Fatalf("Stat file: %+v, %v", n, err)
	}
	// Rename: same-folder file rename, then cross-folder move.
	if err := p.Rename(ctx, "docs/a.txt", "docs/b.txt"); err != nil {
		t.Fatalf("Rename same folder: %v", err)
	}
	if _, err := p.Stat(ctx, "docs/a.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat old name after rename: err=%v, want ErrNotFound", err)
	}
	if err := p.Mkdir(ctx, "archive"); err != nil {
		t.Fatalf("Mkdir archive: %v", err)
	}
	if err := p.Rename(ctx, "docs/b.txt", "archive/b.txt"); err != nil {
		t.Fatalf("Rename across folders: %v", err)
	}
	if n, err := p.Stat(ctx, "archive/b.txt"); err != nil || n.Size != 5 {
		t.Fatalf("Stat after move: %+v, %v", n, err)
	}
	if err := p.Rename(ctx, "docs/nope.txt", "docs/x.txt"); err == nil {
		t.Fatal("Rename of a missing source must fail")
	}
	// Folder rename (Box renames by id, children keep their parent).
	if err := p.Rename(ctx, "docs/sub", "docs/sub2"); err != nil {
		t.Fatalf("Rename folder: %v", err)
	}
	if n, err := p.Stat(ctx, "docs/sub2"); err != nil || !n.IsDir {
		t.Fatalf("Stat renamed folder: %+v, %v", n, err)
	}
	if _, err := p.Upload(ctx, "docs/sub2/inner.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload into renamed folder: %v", err)
	}
	// Delete: file, then a folder with a child (recursive=true).
	if err := p.Delete(ctx, "archive/b.txt"); err != nil {
		t.Fatalf("Delete file: %v", err)
	}
	if _, err := p.Stat(ctx, "archive/b.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after delete: err=%v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, "docs/sub2"); err != nil {
		t.Fatalf("Delete folder: %v", err)
	}
	if _, err := p.Stat(ctx, "docs/sub2/inner.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat child of deleted folder: err=%v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, "docs/sub2"); err == nil {
		t.Fatal("Delete of a missing path must fail")
	}
	// Root listing reflects the deletes: docs + archive left.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("List root: %+v, want docs + archive", nodes)
	}
}

// TestBoxOpenReadRange (Phase 3): the content endpoint must
// receive exactly `Range: bytes=<offset>-<end>`, answer 206
// with that slice, and the driver must reject a 200 (Range
// ignored) instead of streaming byte 0 as the offset.
func TestBoxOpenReadRange(t *testing.T) {
	mock := newMockBox()
	content := make([]byte, 64)
	for i := range content {
		content[i] = byte(i)
	}
	mock.addEntry("range.bin", "file", "0", content)
	mock.addEntry("dir", "folder", "0", nil)
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	readAll := func(rc io.ReadCloser) []byte {
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return got
	}
	// Middle segment: the header must name the exact byte range.
	rc, err := p.OpenReadRange(ctx, "range.bin", 10, 20)
	if err != nil {
		t.Fatalf("OpenReadRange middle: %v", err)
	}
	if mock.seenRange != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", mock.seenRange, "bytes=10-29")
	}
	if got := readAll(rc); !bytes.Equal(got, content[10:30]) {
		t.Fatalf("middle: got %v, want content[10:30]", got)
	}
	// Tail truncation: a range running past EOF is cut to the
	// end of the file, and the header is clamped to match.
	rc, err = p.OpenReadRange(ctx, "range.bin", 60, 100)
	if err != nil {
		t.Fatalf("OpenReadRange tail: %v", err)
	}
	if mock.seenRange != "bytes=60-63" {
		t.Fatalf("Range header (tail): got %q, want %q", mock.seenRange, "bytes=60-63")
	}
	if got := readAll(rc); !bytes.Equal(got, content[60:]) {
		t.Fatalf("tail: got %v, want content[60:]", got)
	}
	// Out-of-range offsets are errors, not empty streams.
	for _, off := range []int64{64, 100, -1} {
		if _, err := p.OpenReadRange(ctx, "range.bin", off, 1); err == nil {
			t.Fatalf("OpenReadRange offset %d must error", off)
		}
	}
	// A folder has no bytes to range over.
	if _, err := p.OpenReadRange(ctx, "dir", 0, 1); err == nil {
		t.Fatal("OpenReadRange of a folder must error")
	}
	// Upstream ignores Range (200 with the whole file): the
	// driver must error, not stream byte 0 as if it were
	// offset 10.
	mock.ignoreRange = true
	if _, err := p.OpenReadRange(ctx, "range.bin", 10, 20); err == nil {
		t.Fatal("OpenReadRange with a 200 (Range ignored) must error")
	}
	if mock.seenRange != "bytes=10-29" {
		t.Fatalf("Range header (ignored): got %q, want %q", mock.seenRange, "bytes=10-29")
	}
}

func TestBoxChunkedUpload(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// 25 MiB: above the 20 MiB session threshold, 4 parts at the
	// mock's 8 MiB part size (8+8+8+1).
	size := int64(25 << 20)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	node, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("Upload chunked: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	rc, err := p.OpenRead(t.Context(), "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("chunked round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestBoxQuota(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	used, total, err := p.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 1_234_567_890 || total != 10_737_418_240 {
		t.Fatalf("Quota: got (%d, %d), want (1234567890, 10737418240)", used, total)
	}
}

// TestBoxTrash (v0.68.0): Delete moves to the trash
// (/folders/trash/items lists it, with the real trashed_at
// and the original path from path_collection), RestoreTrash
// brings it back in place (or to the root when its parent is
// gone), and DeleteTrashForever removes it for good via
// DELETE /files/{id}/trash — the /trash suffix, not the plain
// DELETE that only trashes a live item.
func TestBoxTrash(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if !p.Caps().SupportsTrashList {
		t.Fatalf("Caps must claim SupportsTrashList")
	}
	// An empty trash lists empty.
	items, err := p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash empty: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("ListTrash empty: got %d items, want 0", len(items))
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
	// original path rebuilt from path_collection.
	if err := p.Delete(ctx, "photos/a.jpg"); err != nil {
		t.Fatalf("Delete a.jpg: %v", err)
	}
	if err := p.Delete(ctx, "gone/x.txt"); err != nil {
		t.Fatalf("Delete x.txt: %v", err)
	}
	items, err = p.ListTrash(ctx)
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
		t.Fatalf("a.jpg trash item: DeletedAt must be set (Box reports a real trashed_at)")
	}
	if x := byName["x.txt"]; x.OriginalPath != "/gone/x.txt" {
		t.Fatalf("x.txt trash item: got OriginalPath %q, want /gone/x.txt", x.OriginalPath)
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

	// Restoring or permanently deleting a live item is an error,
	// not a silent no-op: the id is not in the trash.
	if _, err := p.RestoreTrash(ctx, a.Ref); err == nil {
		t.Fatalf("RestoreTrash of a live item: want an error")
	}
	if err := p.DeleteTrashForever(ctx, a.Ref); err == nil {
		t.Fatalf("DeleteTrashForever of a live item: want an error")
	}
}

func TestBoxSearch(t *testing.T) {
	mock := newMockBox()
	mock.addEntry("report.pdf", "file", "0", []byte("pdf"))
	mock.addEntry("notes.txt", "file", "0", []byte("txt"))
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	nodes, err := p.Search(t.Context(), "report")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "report.pdf" {
		t.Fatalf("Search: got %v, want [report.pdf]", nodes)
	}
}

func TestBoxRefresh(t *testing.T) {
	mock := newMockBox()
	mock.validTok = "new-token" // the old token is already dead
	srv := httptest.NewServer(mock)
	defer srv.Close()
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{
			"api_base":      srv.URL + "/2.0",
			"upload_base":   srv.URL + "/upload/2.0",
			"token_url":     srv.URL + "/oauth2/token",
			"refresh_token": "rt1",
			"client_id":     "box-client",
			"client_secret": "box-secret",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The first List 401s, the client refreshes (rt1 -> new-token)
	// and replays: the retry must carry the NEW token (the
	// authTransport attaches it per attempt).
	nodes, err := p.(*Provider).List(t.Context(), "")
	if err != nil {
		t.Fatalf("List after refresh: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("List: got %d nodes, want 0", len(nodes))
	}
}

func TestBoxShare(t *testing.T) {
	mock := newMockBox()
	mock.addEntry("shared.pdf", "file", "0", []byte("pdf"))
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// Share PUTs /2.0/files/{id} with {"shared_link":
	// {"access": "open"}} and reads shared_link.url off the
	// returned file object — there is no /shared_links endpoint.
	info, err := p.Share(t.Context(), "shared.pdf")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	if info.URL != "https://box.test/s/1" {
		t.Fatalf("Share: got %q, want https://box.test/s/1", info.URL)
	}
	if !info.ExpiresAt.IsZero() {
		t.Fatalf("Share ExpiresAt=%v (Box links have no expiry)", info.ExpiresAt)
	}
	// Sharing again is idempotent on Box: same link, no error.
	again, err := p.Share(t.Context(), "shared.pdf")
	if err != nil {
		t.Fatalf("second Share: %v", err)
	}
	if again.URL != info.URL {
		t.Fatalf("second Share: got %q, want %q", again.URL, info.URL)
	}
	// v0.22.0: created_at and shared_link flow into the node.
	nodes, err := p.List(t.Context(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 1 || nodes[0].CreatedAt != "2026-11-20T00:00:00Z" || !nodes[0].Shared {
		t.Fatalf("List node: got %+v, want CreatedAt=2026-11-20T00:00:00Z Shared=true", nodes)
	}
	// RevokeShare PUTs {"shared_link": null}; the mock's PUT
	// file handler answers it with the file JSON.
	if err := p.RevokeShare(t.Context(), "shared.pdf"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
}

// TestBoxShareWithoutLinkInPUTResponse: the PUT may succeed
// while its response carries no shared_link (Box only returns
// shared_link when ?fields=shared_link is asked for). Share must
// then re-read the file once and return the link — not report a
// failure for a link that was actually created.
func TestBoxShareWithoutLinkInPUTResponse(t *testing.T) {
	mock := newMockBox()
	mock.addEntry("shared.pdf", "file", "0", []byte("pdf"))
	// Force the PUT to omit shared_link even with fields asked:
	// Share must fall back to the GET, which returns it.
	mock.sharePUTOmitsLink = true
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	info, err := p.Share(t.Context(), "shared.pdf")
	if err != nil {
		t.Fatalf("Share with link missing from PUT response: %v", err)
	}
	if info.URL != "https://box.test/s/1" {
		t.Fatalf("Share: got %q, want https://box.test/s/1", info.URL)
	}
}

// TestBoxUploadPreservesModTime (v0.72.56): a source mtime in
// the context rides attributes.content_modified_at on BOTH the
// direct upload and the chunked commit, and node ModTime reads
// content_modified_at back ahead of modified_at (the mock's
// modified_at stays at its fixed upload-time value, so an equal
// ModTime can only come from the declared content time). No
// mtime in context = no attribute, ModTime = modified_at.
func TestBoxUploadPreservesModTime(t *testing.T) {
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	// Non-UTC source time: the wire value must be the same
	// instant (driver formats UTC RFC 3339).
	src := time.Date(2020, 1, 2, 11, 4, 5, 0, time.FixedZone("CST", 8*3600))
	ctx := storage.WithUploadModTime(t.Context(), src)
	node, err := p.Upload(ctx, "old.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("Upload direct: %v", err)
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("direct node.ModTime: got %v, want %v", node.ModTime, src)
	}
	if st, err := p.Stat(t.Context(), "old.txt"); err != nil || !st.ModTime.Equal(src) {
		t.Fatalf("Stat ModTime: got %v (err %v), want %v", st.ModTime, err, src)
	}
	nodes, err := p.List(t.Context(), "")
	if err != nil || len(nodes) != 1 || !nodes[0].ModTime.Equal(src) {
		t.Fatalf("List ModTime: got %+v (err %v), want %v", nodes, err, src)
	}
	// Chunked path (exactly the 20 MiB session minimum): the
	// commit attributes carry the same field.
	size := int64(chunkedMinSize)
	node, err = p.Upload(ctx, "big.bin", bytes.NewReader(make([]byte, size)), size)
	if err != nil {
		t.Fatalf("Upload chunked: %v", err)
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("chunked node.ModTime: got %v, want %v", node.ModTime, src)
	}
	// Without a source mtime nothing is declared: ModTime falls
	// back to the mock's modified_at.
	node, err = p.Upload(t.Context(), "plain.txt", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	want := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	if !node.ModTime.Equal(want) {
		t.Fatalf("plain node.ModTime: got %v, want modified_at %v", node.ModTime, want)
	}
}

// handleThumbnail scripts GET /files/{id}/thumbnail.jpg per
// thumbMode (see the mock fields).
func (m *mockBox) handleThumbnail(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.thumbCalls++
	m.thumbQuery = r.URL.RawQuery
	mode := m.thumbMode
	if mode == "202then200" && m.thumb202Left > 0 {
		m.thumb202Left--
		mode = "202"
	} else if mode == "202then200" {
		mode = ""
	}
	m.mu.Unlock()
	switch mode {
	case "202":
		w.Header().Set("Location", "https://placeholder.example/thumb.jpg")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusAccepted)
	case "302":
		w.Header().Set("Location", "https://placeholder.example/thumb.jpg")
		w.WriteHeader(http.StatusFound)
	case "404":
		m.writeErr(w, http.StatusNotFound, "preview_cannot_be_generated", "no preview")
	default:
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xd9})
	}
}
