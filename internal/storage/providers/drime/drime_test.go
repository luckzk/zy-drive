// SPDX-License-Identifier: MPL-2.0
package drime

import (
	"bytes"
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

	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
	shttp "github.com/luckzk/zy-drive/internal/storage/http"
)

// mockDrime is an in-memory Drime API v1 for tests. It speaks just
// enough of the API to exercise the driver: no real account, no real
// network to Drime. Presigned part URLs point back at this same
// server (/r2part), so multipart uploads run end to end in memory.
type mockEntry struct {
	id        int64
	name      string
	typ       string // "folder" or a file type
	parentID  *int64
	size      int64
	content   []byte
	mime      string
	thumbURL  string
	createdAt string
	updatedAt string
	// clientLastModified is the declared source mtime in ms
	// (v0.72.56); nil = never declared.
	clientLastModified *int64
}

type mockUpload struct {
	key     string
	uuid    string
	content []byte // assembled on complete
	parts   map[int][]byte
}

type mockDrime struct {
	mu       sync.Mutex
	entries  map[int64]*mockEntry
	nextID   int64
	uploads  map[string]*mockUpload // by uploadId
	links    map[int64]string       // entry id -> share hash
	fail429  int                    // next N API calls fail with 429
	validTok string                 // accepted Bearer token
	// spaceUsageSeen records every workspaceId the quota endpoint
	// was asked for, in order — the quota is workspace-scoped, so
	// a test can prove the driver asked for the mount's workspace
	// instead of the account default.
	spaceUsageSeen []int
	// failModel429 makes the next N /file-entries/{id}/model
	// calls fail with 429 (only that endpoint — the #14 test needs
	// the throttle to land mid-rebuild, after a successful search
	// listing, which the global fail429 cannot aim).
	failModel429 int
	// partPUTs counts every presigned part PUT the mock received
	// (including retries); failPartPUTsAfter, when > 0, makes
	// every part PUT after that count fail with 500 — the
	// interrupt injection for resume tests (v0.9.1).
	partPUTs          int
	failPartPUTsAfter int
	// redirectDownloadTo, when non-empty, makes handleDownload
	// answer 302 to this URL instead of streaming the content —
	// the real API redirects GET /file-entries/{id} to a presigned
	// R2 URL (v0.45.0). The redirect target is expected to be a
	// separate server (different host:port) so the test can prove
	// the Bearer token does not leak onto the R2 hop.
	redirectDownloadTo string
	// lastSimpleLastModified / lastRegisterLastModified record
	// the raw lastModified values the simple-upload form and
	// the register body carried (""/nil = absent, v0.72.56).
	lastSimpleLastModified   string
	lastRegisterLastModified *int64
}

// partPUTCount returns how many presigned part PUTs the mock has
// received so far (including retries).
func (m *mockDrime) partPUTCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.partPUTs
}

// expireUpload deletes a server-side multipart session, so the
// next get-uploaded-parts for it answers 404 — the "session
// expired" case for resume tests.
func (m *mockDrime) expireUpload(uploadID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.uploads, uploadID)
}

func newMockDrime() *mockDrime {
	return &mockDrime{
		entries:  map[int64]*mockEntry{},
		nextID:   1000,
		uploads:  map[string]*mockUpload{},
		links:    map[int64]string{},
		validTok: "test-token",
	}
}

func (m *mockDrime) entryJSON(e *mockEntry) map[string]any {
	parent := any(nil)
	if e.parentID != nil {
		parent = *e.parentID
	}
	return map[string]any{
		"id": e.id, "name": e.name, "type": e.typ,
		"hash":                 fmt.Sprintf("hash-%d", e.id),
		"file_hash":            "",
		"file_size":            e.size,
		"mime":                 e.mime,
		"extension":            "",
		"parent_id":            parent,
		"workspace_id":         0,
		"url":                  "",
		"thumbnail_url":        e.thumbURL,
		"created_at":           e.createdAt,
		"updated_at":           e.updatedAt,
		"client_last_modified": e.clientLastModified,
	}
}

func (m *mockDrime) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockDrime) writeErr(w http.ResponseWriter, status int, msg string) {
	m.writeJSON(w, status, map[string]any{"message": msg})
}

func (m *mockDrime) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+m.validTok {
		m.writeErr(w, http.StatusUnauthorized, "Unauthenticated.")
		return false
	}
	return true
}

func (m *mockDrime) maybe429(w http.ResponseWriter) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail429 > 0 {
		m.fail429--
		m.writeErr(w, http.StatusTooManyRequests, "Too many requests.")
		return true
	}
	return false
}

func (m *mockDrime) addEntry(name, typ string, parentID *int64, content []byte) *mockEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	e := &mockEntry{
		id: m.nextID, name: name, typ: typ, parentID: parentID,
		size: int64(len(content)), content: content,
		createdAt: "2026-11-25T00:00:00.000000Z",
		updatedAt: "2026-11-25T00:00:00.000000Z",
	}
	if typ == "folder" {
		e.size = 0
	}
	m.entries[e.id] = e
	return e
}

func (m *mockDrime) children(parentID *int64) []*mockEntry {
	var out []*mockEntry
	for _, e := range m.entries {
		if (e.parentID == nil && parentID == nil) ||
			(e.parentID != nil && parentID != nil && *e.parentID == *parentID) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockDrime) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Presigned part PUTs carry no credential.
	if r.URL.Path == "/r2part" && r.Method == http.MethodPut {
		data, _ := io.ReadAll(r.Body)
		up := r.URL.Query().Get("up")
		n, _ := strconv.Atoi(r.URL.Query().Get("part"))
		m.mu.Lock()
		m.partPUTs++
		fail := m.failPartPUTsAfter > 0 && m.partPUTs > m.failPartPUTsAfter
		if !fail {
			if u, ok := m.uploads[up]; ok {
				u.parts[n] = data
			}
		}
		m.mu.Unlock()
		if fail {
			// The part is NOT stored: the server never saw it.
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("\"etag-%d-%d\"", n, len(data)))
		w.WriteHeader(http.StatusOK)
		return
	}
	// OAuth token endpoint (no Bearer check: it mints one).
	if r.URL.Path == "/oauth/token" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") != "" {
			m.writeJSON(w, http.StatusOK, map[string]any{
				"access_token": "new-token", "refresh_token": "rt2",
				"expires_in": 3600, "token_type": "Bearer",
			})
			return
		}
		m.writeErr(w, http.StatusBadRequest, "unsupported grant")
		return
	}
	if !m.checkAuth(w, r) {
		return
	}
	if m.maybe429(w) {
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v1")
	switch {
	case p == "/drive/file-entries" && r.Method == http.MethodGet:
		m.handleList(w, r)
	case strings.HasPrefix(p, "/file-entries/") && strings.HasSuffix(p, "/model") && r.Method == http.MethodGet:
		m.handleModel(w, r)
	case strings.HasPrefix(p, "/file-entries/") && strings.HasSuffix(p, "/shareable-link"):
		m.handleShareLink(w, r)
	case p == "/file-entries/move" && r.Method == http.MethodPost:
		m.handleMove(w, r)
	case p == "/file-entries/delete" && r.Method == http.MethodPost:
		m.handleDelete(w, r)
	case strings.HasPrefix(p, "/file-entries/") && r.Method == http.MethodPut:
		m.handleRename(w, r)
	case strings.HasPrefix(p, "/file-entries/") && r.Method == http.MethodGet:
		m.handleDownload(w, r)
	case p == "/uploads" && r.Method == http.MethodPost:
		m.handleSimpleUpload(w, r)
	case p == "/folders" && r.Method == http.MethodPost:
		m.handleMkdir(w, r)
	case p == "/s3/multipart/create" && r.Method == http.MethodPost:
		m.handleMultipartCreate(w, r)
	case p == "/s3/multipart/batch-sign-part-urls" && r.Method == http.MethodPost:
		m.handleSign(w, r)
	case p == "/s3/multipart/complete" && r.Method == http.MethodPost:
		m.handleComplete(w, r)
	case p == "/s3/multipart/get-uploaded-parts" && r.Method == http.MethodPost:
		m.handleUploadedParts(w, r)
	case p == "/s3/multipart/abort" && r.Method == http.MethodPost:
		m.writeJSON(w, http.StatusOK, map[string]any{"status": "success"})
	case p == "/s3/entries" && r.Method == http.MethodPost:
		m.handleRegister(w, r)
	case p == "/me/workspaces" && r.Method == http.MethodGet:
		// The real shape: {"workspaces": [{"id": N, "name": "...",
		// "currentUser": {"role_name": "..."}}]}. The personal
		// workspace (0) is never in the list — ListWorkspaces
		// prepends it client-side.
		m.writeJSON(w, http.StatusOK, map[string]any{"workspaces": []map[string]any{
			{"id": 8762, "name": "sese", "currentUser": map[string]any{"role_name": "Workspace Owner"}},
			{"id": 1234, "name": "设计组", "currentUser": map[string]any{"role_name": "Member"}},
		}})
	case p == "/user/space-usage" && r.Method == http.MethodGet:
		// Workspace-scoped, like the real endpoint: each workspace
		// reports its own numbers, so a test that asks for 8762
		// and gets the personal numbers back fails loudly.
		ws, _ := strconv.Atoi(r.URL.Query().Get("workspaceId"))
		m.mu.Lock()
		m.spaceUsageSeen = append(m.spaceUsageSeen, ws)
		m.mu.Unlock()
		used, avail := int64(100_000_000_000), int64(412_000_000_000) // personal (0)
		if ws == 8762 {
			used, avail = 312345678901, 237165364723
		}
		m.writeJSON(w, http.StatusOK, map[string]any{"used": used, "available": avail})
	default:
		m.writeErr(w, http.StatusNotFound, "mock: no such route "+p)
	}
}

func (m *mockDrime) handleList(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := r.URL.Query()
	var parentID *int64
	if v := q.Get("parentIds[]"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			m.writeErr(w, http.StatusBadRequest, "bad parentIds")
			return
		}
		parentID = &n
	}
	query := strings.ToLower(q.Get("query"))
	var all []*mockEntry
	if query != "" && q.Get("parentIds[]") == "" {
		// A query searches the whole workspace, not just one folder.
		for _, e := range m.entries {
			if strings.Contains(strings.ToLower(e.name), query) {
				all = append(all, e)
			}
		}
		sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	} else {
		for _, e := range m.children(parentID) {
			if query != "" && !strings.Contains(strings.ToLower(e.name), query) {
				continue
			}
			all = append(all, e)
		}
	}
	perPage := 50
	if v := q.Get("perPage"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			perPage = n
		}
	}
	page := 1
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
	}
	lastPage := (len(all) + perPage - 1) / perPage
	if lastPage == 0 {
		lastPage = 1
	}
	start := (page - 1) * perPage
	if start > len(all) {
		start = len(all)
	}
	end := start + perPage
	if end > len(all) {
		end = len(all)
	}
	data := []map[string]any{}
	for _, e := range all[start:end] {
		data = append(data, m.entryJSON(e))
	}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"data": data, "current_page": page, "last_page": lastPage,
		"per_page": perPage, "total": len(all),
	})
}

func (m *mockDrime) entryByID(w http.ResponseWriter, r *http.Request) (*mockEntry, bool) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/file-entries/"), "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad entry id")
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		m.writeErr(w, http.StatusNotFound, "entry not found")
		return nil, false
	}
	return e, true
}

func (m *mockDrime) handleModel(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	if m.failModel429 > 0 {
		m.failModel429--
		m.mu.Unlock()
		m.writeErr(w, http.StatusTooManyRequests, "Too many requests.")
		return
	}
	m.mu.Unlock()
	e, ok := m.entryByID(w, r)
	if !ok {
		return
	}
	m.writeJSON(w, http.StatusOK, map[string]any{"fileEntry": m.entryJSON(e), "status": "success"})
}

func (m *mockDrime) handleDownload(w http.ResponseWriter, r *http.Request) {
	e, ok := m.entryByID(w, r)
	if !ok {
		return
	}
	if e.typ == "folder" {
		m.writeErr(w, http.StatusBadRequest, "cannot download a folder here")
		return
	}
	if m.redirectDownloadTo != "" {
		http.Redirect(w, r, m.redirectDownloadTo, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", e.name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(e.content)
}

func (m *mockDrime) handleSimpleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad multipart form")
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		m.writeErr(w, http.StatusUnprocessableEntity, "The file field is required.")
		return
	}
	defer f.Close()
	data, _ := io.ReadAll(f)
	var parentID *int64
	if v := r.FormValue("parentId"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			m.writeErr(w, http.StatusBadRequest, "bad parentId")
			return
		}
		parentID = &n
	}
	e := m.addEntry(hdr.Filename, "file", parentID, data)
	e.mime = mimeOf(hdr.Filename)
	m.mu.Lock()
	m.lastSimpleLastModified = r.FormValue("lastModified")
	m.mu.Unlock()
	if v := r.FormValue("lastModified"); v != "" {
		if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
			e.clientLastModified = &ms
		}
	}
	m.writeJSON(w, http.StatusCreated, map[string]any{"fileEntry": m.entryJSON(e), "status": "success"})
}

func (m *mockDrime) handleMkdir(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		ParentID *int64 `json:"parentId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		m.writeErr(w, http.StatusUnprocessableEntity, "The name field is required.")
		return
	}
	for _, e := range m.children(body.ParentID) {
		if e.typ == "folder" && e.name == body.Name {
			m.writeErr(w, http.StatusUnprocessableEntity, "The name has already been taken.")
			return
		}
	}
	e := m.addEntry(body.Name, "folder", body.ParentID, nil)
	m.writeJSON(w, http.StatusOK, map[string]any{"folder": m.entryJSON(e), "status": "success"})
}

func (m *mockDrime) handleRename(w http.ResponseWriter, r *http.Request) {
	e, ok := m.entryByID(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		m.writeErr(w, http.StatusBadRequest, "name is required")
		return
	}
	m.mu.Lock()
	e.name = body.Name
	e.updatedAt = "2026-11-25T01:00:00.000000Z"
	m.mu.Unlock()
	m.writeJSON(w, http.StatusOK, map[string]any{"fileEntry": m.entryJSON(e), "status": "success"})
}

func (m *mockDrime) handleMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EntryIDs      []int64 `json:"entryIds"`
		DestinationID *int64  `json:"destinationId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var moved []map[string]any
	for _, id := range body.EntryIDs {
		if e, ok := m.entries[id]; ok {
			e.parentID = body.DestinationID
			moved = append(moved, m.entryJSON(e))
		}
	}
	m.writeJSON(w, http.StatusOK, map[string]any{"entries": moved, "status": "success"})
}

func (m *mockDrime) handleDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EntryIDs []int64 `json:"entryIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range body.EntryIDs {
		delete(m.entries, id)
	}
	m.writeJSON(w, http.StatusOK, map[string]any{"status": "success"})
}

func (m *mockDrime) handleMultipartCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	uuid := fmt.Sprintf("uuid-%d", m.nextID)
	m.nextID++
	upID := fmt.Sprintf("up-%d", m.nextID)
	m.uploads[upID] = &mockUpload{key: "uploads/" + uuid + "/" + uuid, uuid: uuid, parts: map[int][]byte{}}
	m.writeJSON(w, http.StatusOK, map[string]any{
		"key": m.uploads[upID].key, "uploadId": upID,
		"acl": "private", "status": "success",
	})
}

func (m *mockDrime) handleSign(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key         string `json:"key"`
		UploadID    string `json:"uploadId"`
		PartNumbers []int  `json:"partNumbers"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	_, ok := m.uploads[body.UploadID]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, http.StatusNotFound, "unknown uploadId")
		return
	}
	var urls []map[string]any
	for _, n := range body.PartNumbers {
		urls = append(urls, map[string]any{
			"partNumber": n,
			"url":        fmt.Sprintf("http://%s/r2part?up=%s&part=%d", r.Host, body.UploadID, n),
		})
	}
	m.writeJSON(w, http.StatusOK, map[string]any{"urls": urls, "status": "success"})
}

func (m *mockDrime) handleComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key      string `json:"key"`
		UploadID string `json:"uploadId"`
		Parts    []struct {
			PartNumber int    `json:"PartNumber"`
			ETag       string `json:"ETag"`
		} `json:"parts"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[body.UploadID]
	if !ok {
		m.writeErr(w, http.StatusNotFound, "unknown uploadId")
		return
	}
	var buf bytes.Buffer
	for _, p := range body.Parts {
		chunk, ok := u.parts[p.PartNumber]
		if !ok {
			m.writeErr(w, http.StatusBadRequest, "missing part")
			return
		}
		buf.Write(chunk)
	}
	u.content = buf.Bytes()
	m.writeJSON(w, http.StatusOK, map[string]any{"location": "https://mock/r2/" + u.key, "status": "success"})
}

func (m *mockDrime) handleUploadedParts(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key      string `json:"key"`
		UploadID string `json:"uploadId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.uploads[body.UploadID]
	if !ok {
		// The real endpoint answers 4xx for an unknown upload
		// id; the driver treats that as "session expired".
		m.writeErr(w, http.StatusNotFound, "upload not found")
		return
	}
	var parts []map[string]any
	for n, data := range u.parts {
		parts = append(parts, map[string]any{
			"PartNumber": n,
			// Opaque on purpose (like a non-MD5 ETag): the
			// driver verifies parts with the MD5 it recorded
			// locally, never with this value.
			"ETag": fmt.Sprintf("\"etag-%d-%d\"", n, len(data)),
			"Size": len(data),
		})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i]["PartNumber"].(int) < parts[j]["PartNumber"].(int) })
	m.writeJSON(w, http.StatusOK, map[string]any{"parts": parts, "status": "success"})
}

func (m *mockDrime) handleRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Filename     string `json:"filename"`
		Size         int64  `json:"size"`
		ClientName   string `json:"clientName"`
		ParentID     *int64 `json:"parentId"`
		LastModified *int64 `json:"lastModified"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		m.writeErr(w, http.StatusBadRequest, "bad body")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var content []byte
	for _, u := range m.uploads {
		if u.uuid == body.Filename {
			content = u.content
			break
		}
	}
	if content == nil {
		m.writeErr(w, http.StatusNotFound, "no completed upload for filename")
		return
	}
	if int64(len(content)) != body.Size {
		m.writeErr(w, http.StatusBadRequest, "size mismatch")
		return
	}
	e := &mockEntry{
		name: body.ClientName, typ: "file", parentID: body.ParentID,
		size: body.Size, content: content,
		createdAt: "2026-11-25T00:00:00.000000Z",
		updatedAt: "2026-11-25T00:00:00.000000Z",
	}
	m.nextID++
	e.id = m.nextID
	e.mime = mimeOf(e.name)
	e.clientLastModified = body.LastModified
	m.lastRegisterLastModified = body.LastModified
	m.entries[e.id] = e
	m.writeJSON(w, http.StatusOK, map[string]any{"fileEntry": m.entryJSON(e), "status": "success"})
}

func (m *mockDrime) handleShareLink(w http.ResponseWriter, r *http.Request) {
	e, ok := m.entryByID(w, r)
	if !ok {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Method == http.MethodGet {
		hash, ok := m.links[e.id]
		if !ok {
			m.writeErr(w, http.StatusNotFound, "Shareable link not found")
			return
		}
		m.writeJSON(w, http.StatusOK, map[string]any{
			"link": map[string]any{"id": 789, "hash": hash, "entry_id": e.id, "expires_at": "2027-01-01T00:00:00.000000Z"}, "status": "success",
		})
		return
	}
	if r.Method == http.MethodDelete {
		// RevokeShare: delete the link; a second delete is a
		// 404, which the driver reads as "already revoked".
		if _, ok := m.links[e.id]; !ok {
			m.writeErr(w, http.StatusNotFound, "Shareable link not found")
			return
		}
		delete(m.links, e.id)
		m.writeJSON(w, http.StatusOK, map[string]any{"status": "success"})
		return
	}
	hash := fmt.Sprintf("hash-%d", e.id)
	m.links[e.id] = hash
	m.writeJSON(w, http.StatusOK, map[string]any{
		"link": map[string]any{"id": 789, "hash": hash, "entry_id": e.id, "expires_at": "2027-01-01T00:00:00.000000Z"}, "status": "success",
	})
}

// --- tests ---

func newTestProvider(t *testing.T, mock *mockDrime) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{"api_base": srv.URL + "/api/v1"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv
}

func TestContract(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

// TestDrimeDelete (P0-4): Delete had no direct mock call — it only
// ran inside the shared contract suite (contracttest.Run), so a
// grep for p.Delete in this file found nothing and the verification
// matrix marked Delete ❌. This test pins it directly, with each
// state change verified through List/Stat afterwards. (The mock's
// delete removes one entry only: a folder delete is not recursive
// in the mock, so only an empty folder is deleted here.)
func TestDrimeDelete(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()

	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "docs/a.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if err := p.Mkdir(ctx, "empty"); err != nil {
		t.Fatalf("Mkdir empty: %v", err)
	}
	// Delete the file: Stat afterwards must fail, the folder stays.
	if err := p.Delete(ctx, "docs/a.txt"); err != nil {
		t.Fatalf("Delete file: %v", err)
	}
	if _, err := p.Stat(ctx, "docs/a.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after delete: err=%v, want ErrNotFound", err)
	}
	if n, err := p.Stat(ctx, "docs"); err != nil || !n.IsDir {
		t.Fatalf("Stat parent folder after file delete: %+v, %v", n, err)
	}
	nodes, err := p.List(ctx, "docs")
	if err != nil {
		t.Fatalf("List docs: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("List docs after delete: %+v, want empty", nodes)
	}
	// Delete the empty folder.
	if err := p.Delete(ctx, "empty"); err != nil {
		t.Fatalf("Delete folder: %v", err)
	}
	if _, err := p.Stat(ctx, "empty"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after folder delete: err=%v, want ErrNotFound", err)
	}
	// Delete of a missing path must fail (resolve fails first).
	if err := p.Delete(ctx, "empty"); err == nil {
		t.Fatal("Delete of a missing path must fail")
	}
	if err := p.Delete(ctx, "docs/nope.txt"); err == nil {
		t.Fatal("Delete of a missing file must fail")
	}
}

func TestListPagination(t *testing.T) {
	mock := newMockDrime()
	for i := 0; i < 250; i++ {
		mock.addEntry(fmt.Sprintf("file-%03d.txt", i), "file", nil, []byte("x"))
	}
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	nodes, err := p.List(t.Context(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 250 {
		t.Fatalf("List: got %d nodes, want 250 (pagination)", len(nodes))
	}
}

func TestMultipartUpload(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	size := int64(singleUploadLimit) + 123
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	node, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("Upload multipart: %v", err)
	}
	if node.Size != size {
		t.Fatalf("Upload size: got %d want %d", node.Size, size)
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
		t.Fatalf("multipart round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestOpenReadRedirectWithoutBearer: the real Drime API answers
// GET /file-entries/{id} with 302 to a presigned R2 URL. R2 rejects
// a presigned GET that also carries an Authorization header with
// 400 InvalidRequest "Missing x-amz-content-sha256" (verified
// against the live API 2026-12-01: the same URL returns 200 with
// no Authorization header). The fake R2 below reproduces exactly
// that: any Authorization header -> the S3 400; without it -> the
// content. Regression test for v0.45.0 (Drime2sp sync failed on
// the first copied file with that 400).
func TestOpenReadRedirectWithoutBearer(t *testing.T) {
	const r2Body = "bytes-from-r2"
	r2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidRequest</Code><Message>Missing x-amz-content-sha256</Message></Error>`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r2Body))
	}))
	defer r2.Close()

	mock := newMockDrime()
	mock.redirectDownloadTo = r2.URL + "/content"
	p, srv := newTestProvider(t, mock)
	defer srv.Close()

	content := []byte("hello drime")
	if _, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	rc, err := p.OpenRead(t.Context(), "hello.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != r2Body {
		t.Fatalf("OpenRead via redirect: got %q want %q", got, r2Body)
	}
}

func TestOpenReadDownloadHasNoTotalTimeout(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// v0.46.0: the R2 byte stream must not run under any total
	// timeout — http.Client.Timeout covers the whole body read, and
	// a file that legitimately streams longer than the budget died
	// mid-body at the 120s wall. Cancellation comes from ctx.
	if p.downloadClient == nil {
		t.Fatal("downloadClient is nil")
	}
	if got := p.downloadClient.Timeout; got != 0 {
		t.Fatalf("downloadClient.Timeout: got %v want 0 (no total timeout)", got)
	}
}

// TestOpenReadSlowDownload: the fake R2 drips the body one byte at a
// time, slower than any fixed per-request budget a streaming
// download should have to fit in. The full body must still come
// back — the download no longer races a total timeout (v0.46.0).
func TestOpenReadSlowDownload(t *testing.T) {
	const r2Body = "slow-drip-bytes"
	r2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		for i := 0; i < len(r2Body); i++ {
			_, _ = w.Write([]byte{r2Body[i]})
			fl.Flush()
			time.Sleep(250 * time.Millisecond)
		}
	}))
	defer r2.Close()

	mock := newMockDrime()
	mock.redirectDownloadTo = r2.URL + "/content"
	p, srv := newTestProvider(t, mock)
	defer srv.Close()

	content := []byte("hello drime")
	if _, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	rc, err := p.OpenRead(t.Context(), "hello.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll of a slow-dripping body: %v", err)
	}
	if string(got) != r2Body {
		t.Fatalf("slow download: got %q want %q", got, r2Body)
	}
}

// TestOpenReadDownloadFlowsThroughDownloadClient: shrinking the
// download client's timeout must break a slow body read. That pins
// the wiring — under the old code the byte stream ran on the API
// client's 120s timeout, so a 300ms stall would have succeeded and
// this test would fail.
func TestOpenReadDownloadFlowsThroughDownloadClient(t *testing.T) {
	const r2Body = "slow-drip-bytes"
	r2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		fl.Flush()
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(r2Body))
	}))
	defer r2.Close()

	mock := newMockDrime()
	mock.redirectDownloadTo = r2.URL + "/content"
	p, srv := newTestProvider(t, mock)
	defer srv.Close()

	content := []byte("hello drime")
	if _, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// Shrink only the download client's budget: the body read must
	// now fail with a client timeout.
	p.downloadClient.Timeout = 50 * time.Millisecond
	rc, err := p.OpenRead(t.Context(), "hello.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	_, err = io.ReadAll(rc)
	_ = rc.Close()
	if err == nil || !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("slow body read with a 50ms download timeout: got err %v, want a Client.Timeout error", err)
	}
}

func TestUnknownSizeUpload(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// Just over the simple limit with unknown size: exercises the
	// temp-file spool path.
	size := int64(singleUploadLimit) + 10
	content := bytes.Repeat([]byte("z"), int(size))
	node, err := p.Upload(t.Context(), "spooled.bin", bytes.NewReader(content), -1)
	if err != nil {
		t.Fatalf("Upload unknown size: %v", err)
	}
	if node.Size != size {
		t.Fatalf("Upload size: got %d want %d", node.Size, size)
	}
}

// TestDrimeOpenReadRange (Phase 3): the fake R2 behind the
// API's 302 must receive exactly `Range:
// bytes=<offset>-<end>`, answer 206 with that slice, and the
// driver must reject a 200 (Range ignored) — on either hop —
// instead of streaming byte 0 as the offset. No request ever
// leaves httptest servers: the ~15h Drime 429 penalty makes
// live calls off-limits for tests.
func TestDrimeOpenReadRange(t *testing.T) {
	content := make([]byte, 64)
	for i := range content {
		content[i] = byte(i % 251)
	}
	// fake R2 serving the same bytes the mock API holds, honouring
	// Range; ignoreRange flips it to answer 200 with the whole
	// file even when a Range was sent.
	var seenRange string
	ignoreRange := false
	r2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if rg := r.Header.Get("Range"); rg != "" {
			seenRange = rg
			if !ignoreRange {
				var start, end int
				if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= len(content) {
					w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
				w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(content[start : end+1])
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer r2.Close()

	mock := newMockDrime()
	mock.redirectDownloadTo = r2.URL + "/content"
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Upload(ctx, "range.bin", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	readAll := func(rc io.ReadCloser) []byte {
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return got
	}
	// Middle segment: the header must name the exact byte range,
	// and no Authorization may leak onto the R2 hop (the handler
	// 400s on it, like the real R2).
	rc, err := p.OpenReadRange(ctx, "range.bin", 10, 20)
	if err != nil {
		t.Fatalf("OpenReadRange middle: %v", err)
	}
	if seenRange != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", seenRange, "bytes=10-29")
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
	if seenRange != "bytes=60-63" {
		t.Fatalf("Range header (tail): got %q, want %q", seenRange, "bytes=60-63")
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
	mock.addEntry("dir", "folder", nil, nil)
	if _, err := p.OpenReadRange(ctx, "dir", 0, 1); err == nil {
		t.Fatal("OpenReadRange of a folder must error")
	}
	// R2 ignores Range (200 with the whole file): the driver
	// must error, not stream byte 0 as if it were offset 10.
	ignoreRange = true
	if _, err := p.OpenReadRange(ctx, "range.bin", 10, 20); err == nil {
		t.Fatal("OpenReadRange with a 200 from R2 (Range ignored) must error")
	}
	if seenRange != "bytes=10-29" {
		t.Fatalf("Range header (ignored): got %q, want %q", seenRange, "bytes=10-29")
	}
}

// TestDrimeOpenReadRangeDirect200: without the redirect the API
// hop itself answers 200 with the whole file (Range ignored) —
// the driver must error there too, not stream the body.
func TestDrimeOpenReadRangeDirect200(t *testing.T) {
	content := []byte("hello drime")
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if _, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := p.OpenReadRange(t.Context(), "hello.txt", 2, 4); err == nil {
		t.Fatal("OpenReadRange with a direct 200 (Range ignored) must error")
	}
}

func TestAuthErrors(t *testing.T) {
	mock := newMockDrime()
	srv := httptest.NewServer(mock)
	defer srv.Close()
	p, err := New(storage.Config{
		Token: "wrong-token",
		Extra: map[string]string{"api_base": srv.URL + "/api/v1"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.List(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("List with bad token: got %v, want a 401 error", err)
	}
}

func TestRateLimitGivesUp(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// Shorten the 429 wait for the test (production waits 60s and
	// retries once — the count, not the duration, is what this
	// test proves).
	p.client.Policy.Backoff429 = time.Millisecond
	mock.mu.Lock()
	mock.fail429 = 2 // first call + the one retry both hit 429
	mock.mu.Unlock()
	if _, err := p.List(t.Context(), ""); err == nil || !strings.Contains(err.Error(), "rate limited (429)") {
		t.Fatalf("List under 429: got %v, want a rate-limited give-up", err)
	}
}

func TestRateLimitOneRetrySucceeds(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	p.client.Policy.Backoff429 = time.Millisecond
	mock.mu.Lock()
	mock.fail429 = 1 // first call 429s, the single retry succeeds
	mock.mu.Unlock()
	if _, err := p.List(t.Context(), ""); err != nil {
		t.Fatalf("List after one 429: %v", err)
	}
}

func TestOAuthRefresh(t *testing.T) {
	mock := newMockDrime()
	// The stale token 401s; the token endpoint mints "new-token",
	// which the mock then accepts, so the replayed request succeeds.
	mock.validTok = "new-token"
	srv := httptest.NewServer(mock)
	defer srv.Close()
	p, err := New(storage.Config{
		Token: "old-token",
		Extra: map[string]string{
			"api_base":      srv.URL + "/api/v1",
			"refresh_token": "rt",
			"client_id":     "cid",
			"token_url":     srv.URL + "/oauth/token",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.List(t.Context(), ""); err != nil {
		t.Fatalf("List after refresh: %v", err)
	}
}

func TestShareAndSearch(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if err := p.Mkdir(ctx, "photos"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "photos/sunset.jpg", strings.NewReader("jpeg-bytes"), 10); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	info, err := p.Share(ctx, "photos/sunset.jpg")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	if !strings.HasPrefix(info.URL, "https://app.drime.cloud/drive/shares/") {
		t.Fatalf("Share URL: %q", info.URL)
	}
	// v0.22.0: Drime is the one driver whose link object carries
	// a real expiry — it must surface, not be dropped.
	if info.ExpiresAt.Format("2006-01-02") != "2027-01-01" {
		t.Fatalf("Share ExpiresAt: got %v, want 2027-01-01", info.ExpiresAt)
	}
	// Sharing again reuses the same link.
	info2, err := p.Share(ctx, "photos/sunset.jpg")
	if err != nil || info2.URL != info.URL {
		t.Fatalf("Share twice: %q vs %q (%v)", info.URL, info2.URL, err)
	}
	// RevokeShare deletes the link; a second revoke is already
	// gone, which is success, not an error.
	if err := p.RevokeShare(ctx, "photos/sunset.jpg"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	if err := p.RevokeShare(ctx, "photos/sunset.jpg"); err != nil {
		t.Fatalf("RevokeShare again: %v", err)
	}
	// v0.22.0: created_at is the creation time (the mock entry
	// stamps 2026-11-25T00:00:00.000000Z).
	nodes, err := p.Search(ctx, "sunset")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("Search: got %d nodes, want 1", len(nodes))
	}
	if nodes[0].CreatedAt != "2026-11-25T00:00:00Z" {
		t.Fatalf("Search node CreatedAt: got %q, want 2026-11-25T00:00:00Z", nodes[0].CreatedAt)
	}
	if nodes[0].Ref != "photos/sunset.jpg" {
		t.Fatalf("Search ref: %q, want photos/sunset.jpg", nodes[0].Ref)
	}
	// The search ref must resolve: Stat on it works.
	if _, err := p.Stat(ctx, nodes[0].Ref); err != nil {
		t.Fatalf("Stat(search ref): %v", err)
	}
	thumb, err := p.Thumbnail(ctx, "photos/sunset.jpg")
	if err == nil {
		t.Fatalf("Thumbnail without one: got %q, want an error", thumb)
	}
}

// TestSearchSkipsHitWithUnrebuildablePath (#14): a search hit
// whose parent no longer exists must be skipped, never silently
// downgraded to the bare file name — the bare name is not an
// operable ref, and same-named files in different folders would
// collide on it. The good hit in the same search still comes back
// with its rebuilt path.
func TestSearchSkipsHitWithUnrebuildablePath(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if err := p.Mkdir(ctx, "photos"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "photos/orphan-good.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// An entry whose parent id points nowhere: the listing finds
	// it, the rebuild cannot.
	missing := int64(999999)
	mock.addEntry("orphan.txt", "file", &missing, []byte("gone"))

	nodes, err := p.Search(ctx, "orphan")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("Search: got %d nodes, want 1 (only the rebuildable hit)", len(nodes))
	}
	if nodes[0].Ref != "photos/orphan-good.txt" {
		t.Fatalf("Search ref: %q, want photos/orphan-good.txt", nodes[0].Ref)
	}
}

// TestSearchRateLimitedMidRebuild (#14): a 429 while rebuilding a
// hit's path aborts the whole search as rate-limited — the caller
// marks the mount throttled and no further request goes to the
// throttled server — instead of degrading the hit to a bare name
// and carrying on with the next one.
func TestSearchRateLimitedMidRebuild(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	// Shorten the 429 wait for the test (production waits 60s).
	p.client.Policy.Backoff429 = time.Millisecond
	if err := p.Mkdir(ctx, "photos"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "photos/sunset.jpg", strings.NewReader("jpeg-bytes"), 10); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// The listing succeeds; the rebuild's getModel 429s twice
	// (first call + the one retry) and gives up.
	mock.mu.Lock()
	mock.failModel429 = 2
	mock.mu.Unlock()

	_, err := p.Search(ctx, "sunset")
	if err == nil || !shttp.IsRateLimited(err) {
		t.Fatalf("Search under a mid-rebuild 429: err=%v, want a rate-limited error", err)
	}
}

func TestMkdirIdempotentAndMoveRename(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if err := p.Mkdir(ctx, "a"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := p.Mkdir(ctx, "a"); err != nil {
		t.Fatalf("Mkdir twice: %v (must be idempotent)", err)
	}
	if _, err := p.Upload(ctx, "a/f.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// Same-folder rename.
	if err := p.Rename(ctx, "a/f.txt", "a/g.txt"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	// Cross-folder move (creates the target folder first).
	if err := p.Mkdir(ctx, "b"); err != nil {
		t.Fatalf("Mkdir b: %v", err)
	}
	if err := p.Rename(ctx, "a/g.txt", "b/g.txt"); err != nil {
		t.Fatalf("Move: %v", err)
	}
	nodes, err := p.List(ctx, "b")
	if err != nil {
		t.Fatalf("List b: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "g.txt" {
		t.Fatalf("List b: %+v", nodes)
	}
	// Old path is gone.
	if _, err := p.Stat(ctx, "a/g.txt"); err == nil {
		t.Fatalf("old path still resolves after move")
	}
}

func TestNewRequiresToken(t *testing.T) {
	if _, err := New(storage.Config{}); err == nil {
		t.Fatalf("New without token: want an error")
	}
	if _, err := New(storage.Config{Extra: map[string]string{"workspace_id": "abc"}}); err == nil {
		t.Fatalf("New with bad workspace_id: want an error")
	}
}

func TestCaps(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	caps := p.Caps()
	if !caps.IDBased || !caps.SupportsSearch || !caps.SupportsShare || !caps.SupportsThumbnail || !caps.SupportsPreserveModTime {
		t.Fatalf("Caps missing Drime features: %+v", caps)
	}
	if caps.SupportsVersions || caps.SupportsDelta || caps.SupportsServerSideCopy {
		t.Fatalf("Caps claims unsupported features: %+v", caps)
	}
	if caps.MinPartSize != singleUploadLimit {
		t.Fatalf("MinPartSize: got %d want %d", caps.MinPartSize, singleUploadLimit)
	}
}

// TestDrimeQuotaIsWorkspaceScoped: the quota is the MOUNT's
// workspace usage, not the account total. Two providers against
// the same mock — one bound to team workspace 8762, one to the
// personal workspace (no workspace_id) — must ask for their own
// workspaceId and get back different numbers. (The old mock
// returned one fixed pair whatever the query said, so a driver
// that always asked for workspace 0 would still have passed.)
func TestDrimeQuotaIsWorkspaceScoped(t *testing.T) {
	mock := newMockDrime()
	srv := httptest.NewServer(mock)
	defer srv.Close()
	newProv := func(workspace string) *Provider {
		t.Helper()
		extra := map[string]string{"api_base": srv.URL + "/api/v1"}
		if workspace != "" {
			extra["workspace_id"] = workspace
		}
		p, err := New(storage.Config{Token: "test-token", Extra: extra})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return p.(*Provider)
	}
	team := newProv("8762")
	used, total, err := team.Quota(t.Context())
	if err != nil {
		t.Fatalf("team Quota: %v", err)
	}
	// Mock team workspace 8762: used=312345678901,
	// available=237165364723, total is their sum.
	if used != 312345678901 || total != 549511043624 {
		t.Fatalf("team Quota: got used=%d total=%d, want 312345678901 / 549511043624", used, total)
	}
	personal := newProv("")
	used, total, err = personal.Quota(t.Context())
	if err != nil {
		t.Fatalf("personal Quota: %v", err)
	}
	if used != 100_000_000_000 || total != 512_000_000_000 {
		t.Fatalf("personal Quota: got used=%d total=%d, want 100000000000 / 512000000000", used, total)
	}
	mock.mu.Lock()
	seen := append([]int(nil), mock.spaceUsageSeen...)
	mock.mu.Unlock()
	if len(seen) != 2 || seen[0] != 8762 || seen[1] != 0 {
		t.Fatalf("space-usage workspaceIds: got %v, want [8762 0]", seen)
	}
}

// TestListWorkspaces: GET /me/workspaces returns the team
// workspaces; the personal workspace (id 0, "个人空间") is
// prepended client-side because the server never lists it. The
// shape mirrors the real API (verified 2026-11-19: 8762 "sese",
// holder is Workspace Owner).
func TestListWorkspaces(t *testing.T) {
	mock := newMockDrime()
	srv := httptest.NewServer(mock)
	defer srv.Close()
	ws, err := ListWorkspaces(t.Context(), srv.URL+"/api/v1", "test-token")
	if err != nil {
		t.Fatalf("ListWorkspaces: %v", err)
	}
	want := []Workspace{
		{ID: 0, Name: "个人空间"},
		{ID: 8762, Name: "sese", Role: "Workspace Owner"},
		{ID: 1234, Name: "设计组", Role: "Member"},
	}
	if len(ws) != len(want) {
		t.Fatalf("workspaces = %+v, want %+v", ws, want)
	}
	for i, w := range want {
		if ws[i] != w {
			t.Fatalf("workspaces[%d] = %+v, want %+v", i, ws[i], w)
		}
	}
}

// TestListWorkspacesBadToken: a wrong token is a plain-language
// 401, not a raw dump — and the wizard shows it next to the token
// field.
func TestListWorkspacesBadToken(t *testing.T) {
	mock := newMockDrime()
	srv := httptest.NewServer(mock)
	defer srv.Close()
	if _, err := ListWorkspaces(t.Context(), srv.URL+"/api/v1", "wrong-token"); err == nil {
		t.Fatal("wrong token must fail")
	} else if !strings.Contains(err.Error(), "令牌") {
		t.Fatalf("bad-token error = %v, want it to mention the token", err)
	}
}

// TestListWorkspacesEmptyToken: no token, no request.
func TestListWorkspacesEmptyToken(t *testing.T) {
	if _, err := ListWorkspaces(t.Context(), "", ""); err == nil {
		t.Fatal("empty token must fail before any request")
	}
}

// TestFetchAccountID: GET /users/me resolves the token's account
// id (the per-account dimension of the duplicate guard); a
// string id and the email fallback both normalize.
func TestFetchAccountID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/users/me" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer numeric":
			_, _ = w.Write([]byte(`{"user":{"id":42,"email":"a@example.com"}}`))
		case "Bearer stringy":
			_, _ = w.Write([]byte(`{"user":{"id":"77","email":"b@example.com"}}`))
		case "Bearer email-only":
			_, _ = w.Write([]byte(`{"user":{"email":"C@Example.com"}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Unauthenticated."}`))
		}
	}))
	defer srv.Close()
	for token, want := range map[string]string{
		"numeric": "42", "stringy": "77", "email-only": "c@example.com",
	} {
		id, err := FetchAccountID(t.Context(), srv.URL+"/api/v1", token, netproxy.Config{})
		if err != nil || id != want {
			t.Fatalf("FetchAccountID(%s) = %q, %v; want %q", token, id, err, want)
		}
	}
	if _, err := FetchAccountID(t.Context(), srv.URL+"/api/v1", "wrong", netproxy.Config{}); err == nil {
		t.Fatal("wrong token must fail")
	}
	if _, err := FetchAccountID(t.Context(), "", "", netproxy.Config{}); err == nil {
		t.Fatal("empty token must fail before any request")
	}
}

// TestDrimeUploadPreservesModTime (v0.72.56): a source mtime in
// the context rides lastModified (ms since epoch) on BOTH the
// simple-upload form and the multipart register body, and node
// ModTime reads client_last_modified back ahead of updated_at
// (the mock's updated_at stays fixed, so an equal ModTime can
// only come from the declared client time — milliseconds and
// all). No mtime in context = no field, ModTime = updated_at.
func TestDrimeUploadPreservesModTime(t *testing.T) {
	mock := newMockDrime()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	src := time.Date(2020, 1, 2, 3, 4, 5, 123_000_000, time.UTC)
	ctx := storage.WithUploadModTime(t.Context(), src)
	node, err := p.Upload(ctx, "old.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("Upload simple: %v", err)
	}
	if want := strconv.FormatInt(src.UnixMilli(), 10); mock.lastSimpleLastModified != want {
		t.Fatalf("simple lastModified: got %q, want %q (ms)", mock.lastSimpleLastModified, want)
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("simple node.ModTime: got %v, want %v", node.ModTime, src)
	}
	if st, err := p.Stat(t.Context(), "old.txt"); err != nil || !st.ModTime.Equal(src) {
		t.Fatalf("Stat ModTime: got %v (err %v), want %v", st.ModTime, err, src)
	}
	// Multipart path: the register body carries the same field.
	size := int64(singleUploadLimit) + 123
	node, err = p.Upload(ctx, "big.bin", bytes.NewReader(make([]byte, size)), size)
	if err != nil {
		t.Fatalf("Upload multipart: %v", err)
	}
	if mock.lastRegisterLastModified == nil || *mock.lastRegisterLastModified != src.UnixMilli() {
		t.Fatalf("register lastModified: got %v, want %d (ms)", mock.lastRegisterLastModified, src.UnixMilli())
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("multipart node.ModTime: got %v, want %v", node.ModTime, src)
	}
	// Without a source mtime nothing is declared.
	node, err = p.Upload(t.Context(), "plain.txt", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	if mock.lastSimpleLastModified != "" {
		t.Fatalf("simple lastModified without source mtime: got %q, want absent", mock.lastSimpleLastModified)
	}
	want := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	if !node.ModTime.Equal(want) {
		t.Fatalf("plain node.ModTime: got %v, want updated_at %v", node.ModTime, want)
	}
}
