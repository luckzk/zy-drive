// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// mockGraph is an in-memory Microsoft Graph v1.0 for tests. It speaks
// just enough of the drive API to exercise the driver: no real
// account, no real network to Microsoft. The downloadUrl and the
// upload-session uploadUrl point back at this same server, so
// downloads and chunked uploads run end to end in memory.
type mockItem struct {
	id       string
	name     string
	parentID string
	isDir    bool
	content  []byte
	mime     string
	deleted  bool
	// fsModTime is fileSystemInfo.lastModifiedDateTime
	// (v0.72.56): stamped by the createUploadSession item or a
	// PATCH, reported back in itemJSON. "" = never stamped.
	fsModTime string
}

type mockSession struct {
	parentID string
	name     string
	total    int64
	buf      []byte
	next     int64 // contiguous bytes received from offset 0
	// fsModTime is the createUploadSession item's
	// fileSystemInfo.lastModifiedDateTime (v0.72.56), applied
	// to the item the session completes into.
	fsModTime string
}

type mockGraph struct {
	mu           sync.Mutex
	items        map[string]*mockItem
	nextID       int
	sessions     map[string]*mockSession
	deletedPerms []string // permission ids RevokeShare deleted (v0.22.0)
	fail429      int      // next N Graph calls fail with 429 (Retry-After: 0)
	validTok     string   // accepted Bearer token
	base         string   // server URL, set after httptest.NewServer
	// Chunk-conflict fixtures (each fires once, then clears):
	// chunk409Final answers the chunk that completes the file with
	// 409 resourceModified, after writing the file.
	// chunk409Once answers the first non-final chunk with 409
	// resourceModified, after writing its bytes.
	// chunk409Dead answers a chunk with 409 and deletes the
	// session, simulating an expired session.
	// chunkGoneFinal answers the chunk that completes the file
	// with 404, after writing the file (completed session deleted).
	// chunk409CodeOnce, when set, is the error.code a once409
	// answer carries instead of "resourceModified" (R6: a 409
	// with any other code — or an unparseable body — must get
	// the same recovery chance, not fail outright).
	chunk409Final    bool
	chunk409Once     bool
	chunk409Dead     bool
	chunkGoneFinal   bool
	chunk409CodeOnce string
	// Resume fixtures (v0.23.0): failChunkPUTsAfter, when > 0,
	// makes every chunk PUT after the first N fail with 500
	// without writing bytes (an interrupted upload); chunkPUTs
	// counts the chunk PUTs the mock has seen, and
	// sessionStatusGETs counts the session status GETs (so a
	// test can prove a locally-expired session was rebuilt
	// without asking the server).
	failChunkPUTsAfter int
	chunkPUTs          int
	sessionStatusGETs  int
	// delta fixture: items reported by the token=tok1 delta call.
	deltaChanged []string // item ids
	deltaDeleted []string // item ids reported with the deleted facet
	// versionsPaged makes the versions collection answer in two
	// pages (v1 + @odata.nextLink, then v1+v2) so the Versions
	// pagination loop is exercised.
	versionsPaged bool
	// trash400 makes every drive-scoped recycle-bin call
	// (/drives/{id}/recycleBin/children, .../items/{id}/restore,
	// .../items/{id} DELETE) answer 400 "Resource not found for
	// the segment 'recycleBin'" — the work/school drive that has
	// no recycle-bin surface (v0.33.0).
	trash400 bool
	// Range fixtures (OpenReadRange tests): lastRange records the
	// Range header of the most recent /dl/ or /content download;
	// ignoreRange makes those endpoints answer 200 with the whole
	// body, like a server that does not honour Range;
	// noDownloadURL makes itemJSON omit
	// @microsoft.graph.downloadUrl, so the driver must fall back
	// to GET .../content.
	lastRange     string
	ignoreRange   bool
	noDownloadURL bool
	// v0.72.56 probes: every createUploadSession item's
	// fileSystemInfo.lastModifiedDateTime ("" when absent) and
	// every PATCHed one, in order — so tests can pin which
	// path stamped the source mtime, and that a no-mtime
	// upload stamps nothing.
	sessionItemModTimes []string
	patchModTimes       []string
}

// chunkPUTCount returns how many chunk PUTs the mock has seen.
func (m *mockGraph) chunkPUTCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chunkPUTs
}

// sessionCount returns how many upload sessions the mock still holds.
func (m *mockGraph) sessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// expireUploadSession deletes a server-side upload session, so the
// next status GET answers 404 — exactly as an expired session.
func (m *mockGraph) expireUploadSession(uploadURL string) {
	sid := uploadURL
	if i := strings.LastIndex(uploadURL, "/"); i >= 0 {
		sid = uploadURL[i+1:]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, sid)
}

func newMockGraph() *mockGraph {
	m := &mockGraph{
		items:    map[string]*mockItem{},
		sessions: map[string]*mockSession{},
		nextID:   100,
		validTok: "test-token",
	}
	m.items["root"] = &mockItem{id: "root", name: "root", isDir: true}
	return m
}

func (m *mockGraph) addItem(name, parentID string, isDir bool, content []byte) *mockItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	it := &mockItem{
		id:       strconv.Itoa(m.nextID),
		name:     name,
		parentID: parentID,
		isDir:    isDir,
		content:  content,
		mime:     mimeOf(name),
	}
	m.items[it.id] = it
	return it
}

func (m *mockGraph) itemJSON(it *mockItem) map[string]any {
	out := map[string]any{
		"id": it.id, "name": it.name, "size": int64(len(it.content)),
		"createdDateTime": "2026-01-02T03:04:05Z", "lastModifiedDateTime": "2026-01-02T03:04:05Z",
		"webUrl": "https://onedrive.live.com/?id=" + it.id,
	}
	if it.isDir {
		out["folder"] = map[string]any{"childCount": 0}
	} else {
		h := sha1.Sum(it.content)
		out["file"] = map[string]any{
			"mimeType": it.mime,
			"hashes":   map[string]any{"sha1Hash": fmt.Sprintf("%x", h)},
		}
		if !m.noDownloadURL {
			out["@microsoft.graph.downloadUrl"] = m.base + "/dl/" + it.id
		}
		// v0.22.0: the shared facet, so List/Stat carry Shared.
		out["shared"] = map[string]any{"scope": "anonymous"}
	}
	if it.parentID != "" && it.parentID != "root" {
		out["parentReference"] = map[string]any{"id": it.parentID, "path": "/drive/root:" + m.pathOf(it.parentID)}
	} else if it.parentID == "root" {
		out["parentReference"] = map[string]any{"id": "root", "path": "/drive/root:"}
	}
	if it.deleted {
		out["deleted"] = map[string]any{}
	}
	if it.fsModTime != "" {
		out["fileSystemInfo"] = map[string]any{"lastModifiedDateTime": it.fsModTime}
	}
	return out
}

// pathOf returns the display path of an item id ("/a/b"), "" for root.
func (m *mockGraph) pathOf(id string) string {
	var parts []string
	for id != "" && id != "root" {
		it := m.items[id]
		if it == nil {
			break
		}
		parts = append([]string{it.name}, parts...)
		id = it.parentID
	}
	if len(parts) == 0 {
		return ""
	}
	return "/" + strings.Join(parts, "/")
}

func (m *mockGraph) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockGraph) writeErr(w http.ResponseWriter, status int, code, msg string) {
	m.writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func (m *mockGraph) checkAuth(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer "+m.validTok {
		m.writeErr(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "Access token is empty or invalid.")
		return false
	}
	return true
}

func (m *mockGraph) maybe429(w http.ResponseWriter) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail429 > 0 {
		m.fail429--
		w.Header().Set("Retry-After", "0")
		m.writeErr(w, http.StatusTooManyRequests, "TooManyRequests", "Too many requests.")
		return true
	}
	return false
}

func (m *mockGraph) childrenOf(parentID string) []*mockItem {
	var out []*mockItem
	for _, it := range m.items {
		if it.parentID == parentID && !it.deleted {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockGraph) findByPath(p string) *mockItem {
	p = strings.Trim(p, "/")
	if p == "" {
		return m.items["root"]
	}
	parts := strings.Split(p, "/")
	cur := m.items["root"]
	for _, seg := range parts {
		var next *mockItem
		for _, it := range m.items {
			if it.parentID == cur.id && it.name == seg && !it.deleted {
				next = it
				break
			}
		}
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}

func (m *mockGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Token endpoint (refresh flow) — no bearer check here.
	if r.URL.Path == "/token" && r.Method == http.MethodPost {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "rt-1" {
			m.writeJSON(w, http.StatusOK, map[string]any{
				"access_token": "test-token", "refresh_token": "rt-2",
				"expires_in": 3600, "token_type": "Bearer",
			})
			return
		}
		m.writeErr(w, http.StatusBadRequest, "invalid_grant", "Refresh token is invalid.")
		return
	}
	// Download URL: pre-authenticated, no bearer token.
	if strings.HasPrefix(r.URL.Path, "/dl/") {
		id := strings.TrimPrefix(r.URL.Path, "/dl/")
		it := m.items[id]
		if it == nil || it.isDir {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		m.mu.Lock()
		m.lastRange = serveRange(w, r, it.content, m.ignoreRange)
		m.mu.Unlock()
		return
	}
	// Upload session chunk PUTs: pre-authenticated, no bearer token.
	if strings.HasPrefix(r.URL.Path, "/session/") {
		m.serveSession(w, r)
		return
	}
	if !m.checkAuth(w, r) {
		return
	}
	if m.maybe429(w) {
		return
	}
	m.serveGraph(w, r)
}

func (m *mockGraph) serveSession(w http.ResponseWriter, r *http.Request) {
	sid := strings.TrimPrefix(r.URL.Path, "/session/")
	m.mu.Lock()
	s, ok := m.sessions[sid]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, http.StatusNotFound, "resourceNotFound", "Upload session not found.")
		return
	}
	// Session status: GET returns nextExpectedRanges, like Graph.
	if r.Method == http.MethodGet {
		m.mu.Lock()
		next := s.next
		m.sessionStatusGETs++
		m.mu.Unlock()
		m.writeJSON(w, http.StatusOK, map[string]any{
			"expirationDateTime": "2027-01-01T00:00:00Z",
			"nextExpectedRanges": []string{fmt.Sprintf("%d-", next)},
		})
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cr := r.Header.Get("Content-Range") // "bytes start-end/total"
	var start, end, total int64
	if _, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &start, &end, &total); err != nil {
		m.writeErr(w, http.StatusBadRequest, "invalidRequest", "Bad Content-Range.")
		return
	}
	data, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.chunkPUTs++
	if m.failChunkPUTsAfter > 0 && m.chunkPUTs > m.failChunkPUTsAfter {
		// Interrupted upload: the chunk is lost, the session
		// stays. A 500 is final for putChunk (no retry), so the
		// attempt fails with the session row still persisted.
		m.mu.Unlock()
		m.writeErr(w, http.StatusInternalServerError, "internalServerError", "Something went wrong.")
		return
	}
	if s.buf == nil {
		s.buf = make([]byte, total)
		s.total = total
	}
	done := end+1 >= s.total
	// Dead-session fixture: the chunk is lost with the session.
	if m.chunk409Dead {
		m.chunk409Dead = false
		delete(m.sessions, sid)
		m.mu.Unlock()
		m.writeErr(w, http.StatusConflict, "resourceModified", "The resource has changed since the caller last read it; usually an eTag mismatch")
		return
	}
	copy(s.buf[start:end+1], data)
	if start == s.next {
		s.next = end + 1
	}
	var buf []byte
	var parentID, name, fsModTime string
	if done {
		buf = append([]byte(nil), s.buf...)
		parentID, name, fsModTime = s.parentID, s.name, s.fsModTime
		delete(m.sessions, sid)
	}
	final409 := done && m.chunk409Final
	if final409 {
		m.chunk409Final = false
	}
	goneFinal := done && m.chunkGoneFinal
	if goneFinal {
		m.chunkGoneFinal = false
	}
	once409 := !done && m.chunk409Once
	if once409 {
		m.chunk409Once = false
	}
	m.mu.Unlock()
	if done {
		it := m.addItem(name, parentID, false, buf)
		m.mu.Lock()
		it.fsModTime = fsModTime
		m.mu.Unlock()
		if final409 {
			// The file landed, but the answer is a conflict.
			m.writeErr(w, http.StatusConflict, "resourceModified", "The resource has changed since the caller last read it; usually an eTag mismatch")
			return
		}
		if goneFinal {
			// The file landed and the session is gone.
			m.writeErr(w, http.StatusNotFound, "resourceNotFound", "Upload session not found.")
			return
		}
		m.writeJSON(w, http.StatusCreated, m.itemJSON(it))
		return
	}
	if once409 {
		// The bytes landed, but the answer is a conflict.
		// chunk409CodeOnce overrides the code (R6 test).
		code := m.chunk409CodeOnce
		m.chunk409CodeOnce = ""
		if code == "" {
			code = "resourceModified"
		}
		m.writeErr(w, http.StatusConflict, code, "The resource has changed since the caller last read it; usually an eTag mismatch")
		return
	}
	m.writeJSON(w, http.StatusAccepted, map[string]any{
		// The 202 answers a LATER expiry than createUploadSession
		// did: every accepted chunk extends the session, so the
		// test can pin that the driver refreshes the persisted
		// expiry from it (v0.23.0).
		"expirationDateTime": "2027-06-01T00:00:00Z",
		"nextExpectedRanges": []string{fmt.Sprintf("%d-", end+1)},
	})
}

func (m *mockGraph) serveGraph(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path

	// Drive itself: /me/drive (id + quota via $select=id,quota).
	// The id is what the driver caches for the drive-scoped
	// trash endpoints (v0.33.0).
	if p == "/me/drive" {
		m.writeJSON(w, http.StatusOK, map[string]any{
			"id":    "drive-123",
			"quota": map[string]any{"used": 236000000000, "total": 1099511627776, "remaining": 863511627776},
		})
		return
	}

	// Drive-scoped calls (v0.33.0): /drives/{driveId}/recycleBin/children,
	// /drives/{driveId}/items/{id}/restore,
	// /drives/{driveId}/items/{id} (DELETE). The drive id must be
	// the one /me/drive returned ("drive-123"); anything else is
	// a wrong endpoint, not a wrong fixture. The item calls reuse
	// the /me/drive/items/{id} handling below — the item logic is
	// identical, only the drive addressing differs — by
	// re-dispatching a rewritten request (serveGraph, not
	// ServeHTTP, so the 429 fixture is not consumed twice).
	if strings.HasPrefix(p, "/drives/") {
		rest := strings.TrimPrefix(p, "/drives/")
		parts := strings.SplitN(rest, "/", 2)
		driveID, sub := parts[0], ""
		if len(parts) == 2 {
			sub = parts[1]
		}
		if driveID != "drive-123" {
			m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		if m.trash400 {
			m.writeErr(w, http.StatusBadRequest, "BadRequest", "Resource not found for the segment 'recycleBin'.")
			return
		}
		if sub == "recycleBin/children" && r.Method == http.MethodGet {
			var value []any
			for _, it := range m.items {
				if it.id != "root" && it.deleted {
					value = append(value, m.itemJSON(it))
				}
			}
			if value == nil {
				value = []any{}
			}
			m.writeJSON(w, http.StatusOK, map[string]any{"value": value})
			return
		}
		if strings.HasPrefix(sub, "items/") {
			r2 := r.Clone(r.Context())
			r2.URL = &url.URL{Path: "/me/drive/items/" + strings.TrimPrefix(sub, "items/"), RawQuery: r.URL.RawQuery}
			m.serveGraph(w, r2)
			return
		}
		http.NotFound(w, r)
		return
	}

	// Delta: /me/drive/root/delta
	if p == "/me/drive/root/delta" {
		token := r.URL.Query().Get("token")
		if token == "latest" {
			m.writeJSON(w, http.StatusOK, map[string]any{
				"value":            []any{},
				"@odata.deltaLink": m.base + "/me/drive/root/delta?token=tok1",
			})
			return
		}
		if token == "tok1" {
			var value []any
			for _, id := range m.deltaChanged {
				if it := m.items[id]; it != nil {
					value = append(value, m.itemJSON(it))
				}
			}
			for _, id := range m.deltaDeleted {
				if it := m.items[id]; it != nil {
					j := m.itemJSON(it)
					j["deleted"] = map[string]any{}
					value = append(value, j)
				}
			}
			m.writeJSON(w, http.StatusOK, map[string]any{
				"value":            value,
				"@odata.deltaLink": m.base + "/me/drive/root/delta?token=tok2",
			})
			return
		}
		m.writeErr(w, http.StatusBadRequest, "invalidRequest", "Unknown delta token.")
		return
	}

	// Search: /me/drive/root/search(q='...')
	if strings.HasPrefix(p, "/me/drive/root/search(q=") {
		raw := strings.TrimSuffix(strings.TrimPrefix(p, "/me/drive/root/search(q="), ")")
		q, _ := url.QueryUnescape(strings.Trim(raw, "'"))
		q = strings.ToLower(q)
		var value []any
		for _, it := range m.items {
			if it.id == "root" || it.deleted {
				continue
			}
			if strings.Contains(strings.ToLower(it.name), q) {
				value = append(value, m.itemJSON(it))
			}
		}
		m.writeJSON(w, http.StatusOK, map[string]any{"value": value})
		return
	}

	// Path addressing: /me/drive/root:/a/b and /me/drive/root:/a/b:/content
	if strings.HasPrefix(p, "/me/drive/root:/") {
		rest := strings.TrimPrefix(p, "/me/drive/root:/")
		if strings.HasSuffix(rest, ":/content") && r.Method == http.MethodGet {
			rest = strings.TrimSuffix(rest, ":/content")
			it := m.findByPath(rest)
			if it == nil || it.isDir {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(it.content)
			return
		}
		it := m.findByPath(rest)
		if it == nil {
			m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		m.writeJSON(w, http.StatusOK, m.itemJSON(it))
		return
	}

	// /me/drive/items/{id}:/{name}:/content (PUT) and :/createUploadSession (POST)
	if strings.HasPrefix(p, "/me/drive/items/") && strings.Contains(p, ":/") {
		rest := strings.TrimPrefix(p, "/me/drive/items/")
		// rest = "{parentId}:/{name}:/content" or "...:/createUploadSession"
		parts := strings.SplitN(rest, ":/", 2)
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		parentID, tail := parts[0], parts[1]
		if strings.HasSuffix(tail, ":/content") && r.Method == http.MethodPut {
			name := strings.TrimSuffix(tail, ":/content")
			data, _ := io.ReadAll(r.Body)
			m.mu.Lock()
			var it *mockItem
			for _, c := range m.items {
				if c.parentID == parentID && c.name == name && !c.deleted {
					it = c
					break
				}
			}
			m.mu.Unlock()
			if it == nil {
				it = m.addItem(name, parentID, false, data)
			} else {
				m.mu.Lock()
				it.content = data
				m.mu.Unlock()
			}
			m.writeJSON(w, http.StatusCreated, m.itemJSON(it))
			return
		}
		if strings.HasSuffix(tail, ":/createUploadSession") && r.Method == http.MethodPost {
			name := strings.TrimSuffix(tail, ":/createUploadSession")
			var body struct {
				Item struct {
					FileSystemInfo *struct {
						LastModifiedDateTime string `json:"lastModifiedDateTime"`
					} `json:"fileSystemInfo"`
				} `json:"item"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fsModTime := ""
			if body.Item.FileSystemInfo != nil {
				fsModTime = body.Item.FileSystemInfo.LastModifiedDateTime
			}
			m.mu.Lock()
			m.sessionItemModTimes = append(m.sessionItemModTimes, fsModTime)
			sid := fmt.Sprintf("sess-%d", len(m.sessions)+1)
			// Total size is unknown at create time; the session
			// buffer is grown on first chunk (see serveSession).
			// The driver always knows the total when it creates a
			// session, so the mock reads it from the first chunk's
			// Content-Range instead.
			m.sessions[sid] = &mockSession{parentID: parentID, name: name, buf: nil, fsModTime: fsModTime}
			m.mu.Unlock()
			m.writeJSON(w, http.StatusOK, map[string]any{
				"uploadUrl":          m.base + "/session/" + sid,
				"expirationDateTime": "2027-01-01T00:00:00Z",
			})
			return
		}
		http.NotFound(w, r)
		return
	}

	// /me/drive/items/{id}[/*]
	if strings.HasPrefix(p, "/me/drive/items/") {
		rest := strings.TrimPrefix(p, "/me/drive/items/")
		parts := strings.SplitN(rest, "/", 2)
		id, sub := parts[0], ""
		if len(parts) == 2 {
			sub = parts[1]
		}
		switch {
		case sub == "children" && r.Method == http.MethodGet:
			// Paginated at 2 per page via $skiptoken.
			kids := m.childrenOf(id)
			skip := 0
			if v := r.URL.Query().Get("$skiptoken"); v != "" {
				skip, _ = strconv.Atoi(v)
			}
			end := skip + 2
			if end > len(kids) {
				end = len(kids)
			}
			var value []any
			for _, k := range kids[skip:end] {
				value = append(value, m.itemJSON(k))
			}
			resp := map[string]any{"value": value}
			if end < len(kids) {
				resp["@odata.nextLink"] = m.base + "/me/drive/items/" + id + "/children?$skiptoken=" + strconv.Itoa(end)
			}
			m.writeJSON(w, http.StatusOK, resp)
			return
		case sub == "children" && r.Method == http.MethodPost:
			var body struct {
				Name   string    `json:"name"`
				Folder *struct{} `json:"folder"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, k := range m.childrenOf(id) {
				if k.name == body.Name {
					m.writeErr(w, http.StatusConflict, "nameAlreadyExists", "A file or folder with this name already exists.")
					return
				}
			}
			it := m.addItem(body.Name, id, true, nil)
			m.writeJSON(w, http.StatusCreated, m.itemJSON(it))
			return
		case sub == "content" && r.Method == http.MethodGet:
			it := m.items[id]
			if it == nil || it.isDir {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			m.mu.Lock()
			m.lastRange = serveRange(w, r, it.content, m.ignoreRange)
			m.mu.Unlock()
			return
		case sub == "createLink" && r.Method == http.MethodPost:
			if m.items[id] == nil {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			m.writeJSON(w, http.StatusOK, map[string]any{
				"link": map[string]any{"webUrl": "https://1drv.ms/u/s!share-" + id},
			})
			return
		case sub == "permissions" && r.Method == http.MethodGet:
			// RevokeShare lists permissions and deletes the ones
			// carrying a link. The mock returns one of each, so
			// the test pins that only the view/anonymous link
			// permission is deleted: the edit link and the
			// organisation-scoped link (made elsewhere, for other
			// purposes) and the plain user grant must survive.
			m.writeJSON(w, http.StatusOK, map[string]any{"value": []any{
				map[string]any{"id": "perm-link", "link": map[string]any{"type": "view", "scope": "anonymous", "webUrl": "https://1drv.ms/u/s!share-" + id}},
				map[string]any{"id": "perm-edit", "link": map[string]any{"type": "edit", "scope": "anonymous", "webUrl": "https://1drv.ms/u/s!edit-" + id}},
				map[string]any{"id": "perm-org", "link": map[string]any{"type": "view", "scope": "organization", "webUrl": "https://1drv.ms/u/s!org-" + id}},
				map[string]any{"id": "perm-user"},
			}})
			return
		case strings.HasPrefix(sub, "permissions/") && r.Method == http.MethodDelete:
			m.mu.Lock()
			m.deletedPerms = append(m.deletedPerms, strings.TrimPrefix(sub, "permissions/"))
			m.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		case sub == "versions" && r.Method == http.MethodGet:
			if m.versionsPaged && r.URL.Query().Get("page") == "" {
				m.writeJSON(w, http.StatusOK, map[string]any{"value": []any{
					map[string]any{"id": "v1", "lastModifiedDateTime": "2026-01-01T00:00:00Z", "size": 3},
				}, "@odata.nextLink": m.base + "/me/drive/items/" + id + "/versions?page=2"})
				return
			}
			if m.versionsPaged && r.URL.Query().Get("page") == "2" {
				m.writeJSON(w, http.StatusOK, map[string]any{"value": []any{
					map[string]any{"id": "v2", "lastModifiedDateTime": "2026-01-02T00:00:00Z", "size": 5},
				}})
				return
			}
			m.writeJSON(w, http.StatusOK, map[string]any{"value": []any{
				map[string]any{"id": "v1", "lastModifiedDateTime": "2026-01-01T00:00:00Z", "size": 3},
				map[string]any{"id": "v2", "lastModifiedDateTime": "2026-01-02T00:00:00Z", "size": 5},
			}})
			return
		case strings.HasPrefix(sub, "versions/") && strings.HasSuffix(sub, "/restoreVersion") && r.Method == http.MethodPost:
			m.writeJSON(w, http.StatusNoContent, map[string]any{})
			return
		case sub == "thumbnails" && r.Method == http.MethodGet:
			m.writeJSON(w, http.StatusOK, map[string]any{"value": []any{
				map[string]any{
					"large":  map[string]any{"url": m.base + "/thumb/large-" + id},
					"medium": map[string]any{"url": m.base + "/thumb/med-" + id},
					"small":  map[string]any{"url": m.base + "/thumb/small-" + id},
				},
			}})
			return
		case sub == "restore" && r.Method == http.MethodPost:
			// Restore a recycle-bin item (v0.32.0): un-delete it,
			// honouring an explicit parentReference override
			// (restore-to-root) when the body carries one.
			it := m.items[id]
			if it == nil {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			var body struct {
				ParentReference *struct {
					ID string `json:"id"`
				} `json:"parentReference"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			if body.ParentReference != nil && body.ParentReference.ID != "" {
				it.parentID = body.ParentReference.ID
			}
			it.deleted = false
			m.mu.Unlock()
			m.writeJSON(w, http.StatusOK, m.itemJSON(it))
			return
		case sub == "" && r.Method == http.MethodGet:
			it := m.items[id]
			if it == nil {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			// Deleted items stay addressable by id (the trash
			// page's RestoreTrash reads the trashed item to
			// find its original parent); path addressing
			// (findByPath) still hides them.
			m.writeJSON(w, http.StatusOK, m.itemJSON(it))
			return
		case sub == "" && r.Method == http.MethodPatch:
			it := m.items[id]
			if it == nil {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			var body struct {
				Name            string `json:"name"`
				ParentReference *struct {
					ID string `json:"id"`
				} `json:"parentReference"`
				FileSystemInfo *struct {
					LastModifiedDateTime string `json:"lastModifiedDateTime"`
				} `json:"fileSystemInfo"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.mu.Lock()
			if body.FileSystemInfo != nil {
				it.fsModTime = body.FileSystemInfo.LastModifiedDateTime
				m.patchModTimes = append(m.patchModTimes, it.fsModTime)
			}
			if body.Name != "" {
				it.name = body.Name
			}
			if body.ParentReference != nil && body.ParentReference.ID != "" {
				it.parentID = body.ParentReference.ID
			}
			m.mu.Unlock()
			m.writeJSON(w, http.StatusOK, m.itemJSON(it))
			return
		case sub == "" && r.Method == http.MethodDelete:
			it := m.items[id]
			if it == nil {
				m.writeErr(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
				return
			}
			m.mu.Lock()
			if it.deleted {
				// Deleting a recycle-bin item permanently
				// deletes it (DeleteTrashForever).
				delete(m.items, id)
			} else {
				it.deleted = true
			}
			m.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
		return
	}

	http.NotFound(w, r)
}

// serveRange answers a file download with HTTP Range support and
// returns the Range header the client sent ("" when it sent
// none). With ignoreRange the whole body is answered with 200,
// like a server that does not honour Range. A start past the end
// is 416 with "bytes */<total>"; an end past the end is clamped
// to the last byte.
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

// newTestProvider builds a driver against a fresh mock Graph.
func newTestProvider(t *testing.T, seed func(m *mockGraph)) (*Provider, *mockGraph) {
	t.Helper()
	m := newMockGraph()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	m.base = srv.URL
	if seed != nil {
		seed(m)
	}
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{"api_base": srv.URL},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), m
}

func TestCaps(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	c := p.Caps()
	if !c.IDBased || !c.SupportsDelta || !c.SupportsVersions || !c.SupportsShare || !c.SupportsSearch || !c.SupportsThumbnail {
		t.Fatalf("caps missing OneDrive features: %+v", c)
	}
	if c.SupportsServerSideCopy {
		t.Fatalf("caps must not claim server-side copy")
	}
	if c.MaxFileSize != 250<<30 {
		t.Fatalf("MaxFileSize=%d, want 250 GiB", c.MaxFileSize)
	}
	if c.MinPartSize != 5<<20 {
		t.Fatalf("MinPartSize=%d, want 5 MiB", c.MinPartSize)
	}
	if c.MaxPathLen != 400 {
		t.Fatalf("MaxPathLen=%d, want 400", c.MaxPathLen)
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(storage.Config{}); err == nil {
		t.Fatalf("New without token: want an error")
	}
}

func TestListPaginationAndStat(t *testing.T) {
	p, _ := newTestProvider(t, func(m *mockGraph) {
		m.addItem("photos", "root", true, nil)
		for i := 0; i < 4; i++ {
			m.addItem(fmt.Sprintf("file%d.txt", i), "root", false, []byte(fmt.Sprintf("content-%d", i)))
		}
	})
	ctx := context.Background()
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 5 {
		t.Fatalf("List root: got %d nodes, want 5 (pagination must be consumed)", len(nodes))
	}
	st, err := p.Stat(ctx, "file2.txt")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.Name != "file2.txt" || st.Size != 9 {
		t.Fatalf("Stat: %+v", st)
	}
	if st.HashKind != "sha1" || len(st.Hash) != 40 {
		t.Fatalf("Stat hash: kind=%q hash=%q, want sha1 hex", st.HashKind, st.Hash)
	}
	rc, err := p.OpenRead(ctx, "file2.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "content-2" {
		t.Fatalf("OpenRead content=%q", string(data))
	}
	if _, err := p.Stat(ctx, "missing.txt"); err == nil {
		t.Fatalf("Stat missing: want an error")
	}
}

func TestUploadSmallAndSession(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	ctx := context.Background()
	small := []byte("hello onedrive")
	n, err := p.Upload(ctx, "small.txt", bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("Upload small: %v", err)
	}
	if n.Size != int64(len(small)) {
		t.Fatalf("Upload small size=%d", n.Size)
	}
	// Overwrite the same name via the path PUT.
	bigger := []byte("hello onedrive, again")
	if _, err := p.Upload(ctx, "small.txt", bytes.NewReader(bigger), int64(len(bigger))); err != nil {
		t.Fatalf("Upload overwrite: %v", err)
	}
	rc, err := p.OpenRead(ctx, "small.txt")
	if err != nil {
		t.Fatalf("OpenRead after overwrite: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, bigger) {
		t.Fatalf("overwrite content=%q", string(data))
	}
	// Large file: 5 MiB + 123 bytes, two chunks through the session.
	large := make([]byte, (5<<20)+123)
	for i := range large {
		large[i] = byte(i % 251)
	}
	n, err = p.Upload(ctx, "big.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload session: %v", err)
	}
	if n.Size != int64(len(large)) {
		t.Fatalf("Upload session size=%d, want %d", n.Size, len(large))
	}
	rc, err = p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead big: %v", err)
	}
	data, _ = io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, large) {
		t.Fatalf("session upload content mismatch: got %d bytes", len(data))
	}
}

func TestUploadUnknownSize(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	ctx := context.Background()
	// Unknown size, small: buffered, simple PUT.
	if _, err := p.Upload(ctx, "unk.txt", bytes.NewReader([]byte("abc")), -1); err != nil {
		t.Fatalf("Upload unknown small: %v", err)
	}
	// Unknown size, large: spooled to a temp file, then session.
	large := make([]byte, (5<<20)+7)
	if _, err := p.Upload(ctx, "unkbig.bin", bytes.NewReader(large), -1); err != nil {
		t.Fatalf("Upload unknown large: %v", err)
	}
	st, err := p.Stat(ctx, "unkbig.bin")
	if err != nil {
		t.Fatalf("Stat unkbig: %v", err)
	}
	if st.Size != int64(len(large)) {
		t.Fatalf("Stat unkbig size=%d", st.Size)
	}
}

// TestUploadSession409FinalChunkComplete is the reported bug: a
// 135 MB .dmg drag-upload failed with "chunk PUT returned 409
// Conflict (resourceModified)" although the file had landed. The
// mock answers the final chunk with 409 after writing the file
// (first attempt landed, its response was lost, the retry
// conflicted). Upload must report success, with the right size and
// hash, and the file must really be there byte for byte.
func TestUploadSession409FinalChunkComplete(t *testing.T) {
	p, m := newTestProvider(t, nil)
	m.chunk409Final = true
	ctx := context.Background()
	large := make([]byte, (5<<20)+123)
	for i := range large {
		large[i] = byte(i % 251)
	}
	n, err := p.Upload(ctx, "big409.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload with 409 on final chunk: %v", err)
	}
	if n.Size != int64(len(large)) {
		t.Fatalf("Upload size=%d, want %d", n.Size, len(large))
	}
	wantHash := fmt.Sprintf("%x", sha1.Sum(large))
	if n.HashKind != "sha1" || n.Hash != wantHash {
		t.Fatalf("Upload hash kind=%q hash=%q, want sha1 %q", n.HashKind, n.Hash, wantHash)
	}
	rc, err := p.OpenRead(ctx, "big409.bin")
	if err != nil {
		t.Fatalf("OpenRead after 409: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, large) {
		t.Fatalf("content mismatch after 409: got %d bytes", len(data))
	}
}

// TestUploadSession409FinalChunkGone is the same lost-response shape
// with the other status: the final chunk's retry finds the session
// already deleted and gets 404. Upload must still report success.
func TestUploadSession409FinalChunkGone(t *testing.T) {
	p, m := newTestProvider(t, nil)
	m.chunkGoneFinal = true
	ctx := context.Background()
	large := make([]byte, (5<<20)+9)
	for i := range large {
		large[i] = byte(i % 251)
	}
	n, err := p.Upload(ctx, "gone409.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload with 404 on final chunk: %v", err)
	}
	if n.Size != int64(len(large)) {
		t.Fatalf("Upload size=%d, want %d", n.Size, len(large))
	}
}

// TestUploadSession409MidChunkResume covers the mid-upload 409: the
// first chunk's bytes land but the PUT answers 409. The driver must
// query the session, see the server already holds that range, and
// continue with the next chunk instead of failing.
func TestUploadSession409MidChunkResume(t *testing.T) {
	p, m := newTestProvider(t, nil)
	m.chunk409Once = true
	ctx := context.Background()
	large := make([]byte, (10<<20)+7) // three chunks: 5 MiB, 5 MiB, 7 B
	for i := range large {
		large[i] = byte(i % 251)
	}
	n, err := p.Upload(ctx, "resume409.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload with mid-upload 409: %v", err)
	}
	if n.Size != int64(len(large)) {
		t.Fatalf("Upload size=%d, want %d", n.Size, len(large))
	}
	rc, err := p.OpenRead(ctx, "resume409.bin")
	if err != nil {
		t.Fatalf("OpenRead after resume: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, large) {
		t.Fatalf("content mismatch after resume: got %d bytes", len(data))
	}
}

// TestUploadSession409DeadSessionRestart covers a session that dies
// mid-upload (409 + session gone). With a seekable source the driver
// starts a fresh session and re-uploads from the beginning.
func TestUploadSession409DeadSessionRestart(t *testing.T) {
	p, m := newTestProvider(t, nil)
	m.chunk409Dead = true
	ctx := context.Background()
	large := make([]byte, (5<<20)+9)
	for i := range large {
		large[i] = byte(i % 251)
	}
	n, err := p.Upload(ctx, "dead409.bin", bytes.NewReader(large), int64(len(large)))
	if err != nil {
		t.Fatalf("Upload with dead session: %v", err)
	}
	if n.Size != int64(len(large)) {
		t.Fatalf("Upload size=%d, want %d", n.Size, len(large))
	}
	rc, err := p.OpenRead(ctx, "dead409.bin")
	if err != nil {
		t.Fatalf("OpenRead after restart: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, large) {
		t.Fatalf("content mismatch after restart: got %d bytes", len(data))
	}
}

// nonSeekableReader hides Seek even though the underlying bytes
// could be re-read: the driver must treat it as forward-only.
type nonSeekableReader struct{ io.Reader }

// TestUploadSession409DeadSessionNonSeekable is the guardrail for the
// restart path: same dead session, but the source cannot be re-read,
// so the upload must fail with a clear error — never a false
// success, never a loop.
func TestUploadSession409DeadSessionNonSeekable(t *testing.T) {
	p, m := newTestProvider(t, nil)
	m.chunk409Dead = true
	ctx := context.Background()
	large := make([]byte, (5<<20)+9)
	src := nonSeekableReader{bytes.NewReader(large)}
	_, err := p.Upload(ctx, "dead409ns.bin", src, int64(len(large)))
	if err == nil {
		t.Fatalf("Upload with dead session and non-seekable source: want an error")
	}
	if !strings.Contains(err.Error(), "non-seekable") {
		t.Fatalf("err=%v, want a clear non-seekable error", err)
	}
}

func TestMkdirRenameDelete(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	ctx := context.Background()
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	// Idempotent: creating it again is success.
	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir again: %v", err)
	}
	if _, err := p.Upload(ctx, "docs/a.txt", bytes.NewReader([]byte("a")), 1); err != nil {
		t.Fatalf("Upload into docs: %v", err)
	}
	if err := p.Rename(ctx, "docs/a.txt", "docs/b.txt"); err != nil {
		t.Fatalf("Rename same folder: %v", err)
	}
	if err := p.Mkdir(ctx, "archive"); err != nil {
		t.Fatalf("Mkdir archive: %v", err)
	}
	if err := p.Rename(ctx, "docs/b.txt", "archive/b.txt"); err != nil {
		t.Fatalf("Rename across folders: %v", err)
	}
	if _, err := p.Stat(ctx, "archive/b.txt"); err != nil {
		t.Fatalf("Stat after move: %v", err)
	}
	if err := p.Delete(ctx, "archive/b.txt"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.Stat(ctx, "archive/b.txt"); err == nil {
		t.Fatalf("Stat after delete: want an error")
	}
}

// TestOneDriveTrash (v0.32.0): ListTrash lists recycle-bin items
// with their original path, RestoreTrash brings one back (to the
// root when its parent is permanently gone),
// DeleteTrashForever removes one for good. Seeded in the mock
// (addItem), deleted through the driver, so the round-trip runs
// end to end against the mock Graph.
func TestOneDriveTrash(t *testing.T) {
	var photos, gone, aFile, xFile, bFile *mockItem
	p, _ := newTestProvider(t, func(m *mockGraph) {
		photos = m.addItem("photos", "root", true, nil)
		aFile = m.addItem("a.jpg", photos.id, false, []byte("A"))
		bFile = m.addItem("b.txt", "root", false, []byte("B"))
		gone = m.addItem("gone", "root", true, nil)
		xFile = m.addItem("x.txt", gone.id, false, []byte("X"))
	})
	ctx := context.Background()
	if !p.Caps().SupportsTrashList {
		t.Fatalf("Caps must claim SupportsTrashList")
	}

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
	if a.Ref != aFile.id || a.OriginalPath != "/photos/a.jpg" || a.IsDir || a.Size != 1 {
		t.Fatalf("a.jpg trash item: got %+v, want ref %s, OriginalPath /photos/a.jpg, file, size 1", a, aFile.id)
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

	// Parent gone: trash the "gone" folder, delete it forever,
	// then restoring x.txt must land it in the root.
	if err := p.Delete(ctx, "gone"); err != nil {
		t.Fatalf("Delete gone folder: %v", err)
	}
	if err := p.DeleteTrashForever(ctx, gone.id); err != nil {
		t.Fatalf("DeleteTrashForever gone folder: %v", err)
	}
	x := byName["x.txt"]
	if x.Ref != xFile.id || x.OriginalPath != "/gone/x.txt" {
		t.Fatalf("x.txt trash item: got %+v, want ref %s, OriginalPath /gone/x.txt", x, xFile.id)
	}
	toRoot, err = p.RestoreTrash(ctx, x.Ref)
	if err != nil {
		t.Fatalf("RestoreTrash x.txt: %v", err)
	}
	if !toRoot {
		t.Fatalf("RestoreTrash x.txt: restoredToRoot must be true (parent is permanently gone)")
	}
	if _, err := p.Stat(ctx, "x.txt"); err != nil {
		t.Fatalf("Stat x.txt at root after restore: %v", err)
	}
	if _, err := p.Stat(ctx, "gone/x.txt"); err == nil {
		t.Fatalf("Stat gone/x.txt after root restore: want an error")
	}

	// Permanent delete: trash b.txt, delete it forever, and it
	// is gone from the trash and from the drive.
	if err := p.Delete(ctx, "b.txt"); err != nil {
		t.Fatalf("Delete b.txt: %v", err)
	}
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash before permanent delete: %v", err)
	}
	if len(items) != 1 || items[0].Ref != bFile.id {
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

// TestOneDriveTrashDriveScoped (v0.33.0): the trash calls go
// through the drive-scoped endpoints — /drives/{driveId}/
// recycleBin/children, .../items/{id}/restore,
// .../items/{id} (DELETE) — with the drive id taken from the
// /me/drive quota response, not from a second lookup. The mock
// only answers "drive-123" (the id /me/drive returns) and no
// longer serves /me/drive/recycleBin at all, so a driver still
// on the old path fails here instead of passing silently.
func TestOneDriveTrashDriveScoped(t *testing.T) {
	var aFile, bFile *mockItem
	p, _ := newTestProvider(t, func(m *mockGraph) {
		aFile = m.addItem("a.txt", "root", false, []byte("A"))
		bFile = m.addItem("b.txt", "root", false, []byte("B"))
	})
	ctx := context.Background()
	if err := p.Delete(ctx, "a.txt"); err != nil {
		t.Fatalf("Delete a.txt: %v", err)
	}
	if err := p.Delete(ctx, "b.txt"); err != nil {
		t.Fatalf("Delete b.txt: %v", err)
	}
	items, err := p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListTrash: got %d items, want 2", len(items))
	}
	if p.driveID != "drive-123" {
		t.Fatalf("driveID: got %q, want %q (the id /me/drive returned)", p.driveID, "drive-123")
	}
	toRoot, err := p.RestoreTrash(ctx, aFile.id)
	if err != nil {
		t.Fatalf("RestoreTrash a.txt: %v", err)
	}
	if toRoot {
		t.Fatalf("RestoreTrash a.txt: restoredToRoot must be false (parent is root)")
	}
	if _, err := p.Stat(ctx, "a.txt"); err != nil {
		t.Fatalf("Stat after restore: %v", err)
	}
	if err := p.DeleteTrashForever(ctx, bFile.id); err != nil {
		t.Fatalf("DeleteTrashForever b.txt: %v", err)
	}
	items, err = p.ListTrash(ctx)
	if err != nil {
		t.Fatalf("ListTrash after permanent delete: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("ListTrash after permanent delete: got %+v, want empty", items)
	}
}

// TestOneDriveTrashUnsupportedDrive (v0.33.0): a drive with no
// recycle-bin surface answers the drive-scoped calls with 400,
// and all three trash operations report the plain-language
// "这个 OneDrive 账号不支持…" error instead of a generic retry.
func TestOneDriveTrashUnsupportedDrive(t *testing.T) {
	var aFile *mockItem
	p, m := newTestProvider(t, func(m *mockGraph) {
		aFile = m.addItem("a.txt", "root", false, []byte("A"))
	})
	ctx := context.Background()
	if err := p.Delete(ctx, "a.txt"); err != nil {
		t.Fatalf("Delete a.txt: %v", err)
	}
	m.trash400 = true
	if _, err := p.ListTrash(ctx); err == nil || !strings.Contains(err.Error(), "这个 OneDrive 账号不支持查看回收站") {
		t.Fatalf("ListTrash on an unsupported drive: got error %v, want it to say 这个 OneDrive 账号不支持查看回收站", err)
	}
	if _, err := p.RestoreTrash(ctx, aFile.id); err == nil || !strings.Contains(err.Error(), "这个 OneDrive 账号不支持从回收站恢复文件") {
		t.Fatalf("RestoreTrash on an unsupported drive: got error %v, want it to say 这个 OneDrive 账号不支持从回收站恢复文件", err)
	}
	if err := p.DeleteTrashForever(ctx, aFile.id); err == nil || !strings.Contains(err.Error(), "这个 OneDrive 账号不支持永久删除回收站里的文件") {
		t.Fatalf("DeleteTrashForever on an unsupported drive: got error %v, want it to say 这个 OneDrive 账号不支持永久删除回收站里的文件", err)
	}
}

// TestOneDriveQuotaCachesDriveID (v0.33.0): the quota call
// (GET /me/drive?$select=id,quota) caches the drive id, so the
// trash calls reuse it with no extra round trip.
func TestOneDriveQuotaCachesDriveID(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	ctx := context.Background()
	used, total, err := p.Quota(ctx)
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 236000000000 || total != 1099511627776 {
		t.Fatalf("Quota: got used=%d total=%d, want 236000000000 / 1099511627776", used, total)
	}
	if p.driveID != "drive-123" {
		t.Fatalf("driveID after Quota: got %q, want %q", p.driveID, "drive-123")
	}
}

// TestOneDriveStatByID (v0.32.0): looking an item up by its
// OneDrive item ID returns the CURRENT path after a rename, and
// a deleted ID is storage.ErrNotFound — the lookup favorites /
// recents use to stay rename-proof on ID-based mounts.
func TestOneDriveStatByID(t *testing.T) {
	var file *mockItem
	p, _ := newTestProvider(t, func(m *mockGraph) {
		photos := m.addItem("photos", "root", true, nil)
		file = m.addItem("a.jpg", photos.id, false, []byte("A"))
	})
	ctx := context.Background()
	if _, err := p.Stat(ctx, "photos/a.jpg"); err != nil {
		t.Fatalf("Stat before rename: %v", err)
	}
	if err := p.Rename(ctx, "photos/a.jpg", "photos/b.jpg"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	got, err := p.StatByID(ctx, file.id)
	if err != nil {
		t.Fatalf("StatByID after rename: %v", err)
	}
	if got.Path != "/photos/b.jpg" || got.Name != "b.jpg" {
		t.Fatalf("StatByID after rename: got Path=%q Name=%q, want /photos/b.jpg b.jpg", got.Path, got.Name)
	}
	if _, err := p.StatByID(ctx, "999999"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("StatByID missing: err=%v, want storage.ErrNotFound", err)
	}
	if err := p.Delete(ctx, "photos/b.jpg"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.StatByID(ctx, file.id); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("StatByID deleted: err=%v, want storage.ErrNotFound", err)
	}
}

func TestSearchDeltaShareVersionsThumbnail(t *testing.T) {
	var changedID, deletedID string
	p, m := newTestProvider(t, func(m *mockGraph) {
		f := m.addItem("quarterly-report.docx", "root", false, []byte("report"))
		changedID = f.id
		d := m.addItem("old-notes.txt", "root", false, []byte("old"))
		deletedID = d.id
	})
	m.deltaChanged = []string{changedID}
	m.deltaDeleted = []string{deletedID}
	ctx := context.Background()

	hits, err := p.Search(ctx, "quarterly")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].Name != "quarterly-report.docx" {
		t.Fatalf("Search: %+v", hits)
	}
	if hits[0].Ref != "quarterly-report.docx" {
		t.Fatalf("Search ref=%q, want operable display path", hits[0].Ref)
	}

	_, cursor, err := p.Delta(ctx, "")
	if err != nil {
		t.Fatalf("Delta latest: %v", err)
	}
	if cursor == "" {
		t.Fatalf("Delta latest: empty cursor")
	}
	changes, cursor2, err := p.Delta(ctx, cursor)
	if err != nil {
		t.Fatalf("Delta: %v", err)
	}
	if cursor2 == "" {
		t.Fatalf("Delta: empty new cursor")
	}
	if len(changes) != 2 {
		t.Fatalf("Delta: got %d changes, want 2", len(changes))
	}
	removed := 0
	for _, n := range changes {
		if n.Extra["removed"] == "true" {
			removed++
		} else if n.Path != "/quarterly-report.docx" {
			// v0.72.73: a live delta change carries its full
			// display path for the incremental planner.
			t.Fatalf("Delta live change path = %q, want /quarterly-report.docx", n.Path)
		}
	}
	if removed != 1 {
		t.Fatalf("Delta: %d removed, want 1", removed)
	}

	link, err := p.Share(ctx, "quarterly-report.docx")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	if !strings.HasPrefix(link.URL, "https://1drv.ms/") {
		t.Fatalf("Share link=%q", link.URL)
	}
	if !link.ExpiresAt.IsZero() {
		t.Fatalf("Share ExpiresAt=%v (OneDrive links have no expiry)", link.ExpiresAt)
	}
	// v0.22.0: createdDateTime is the creation time, the shared
	// facet marks the file shared.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	foundReport := false
	for _, n := range nodes {
		if n.Name != "quarterly-report.docx" {
			continue
		}
		foundReport = true
		if n.CreatedAt != "2026-01-02T03:04:05Z" || !n.Shared {
			t.Fatalf("List node: got %+v, want CreatedAt=2026-01-02T03:04:05Z Shared=true", n)
		}
		// v0.72.10: webUrl lands in Node.WebURL.
		if !strings.HasPrefix(n.WebURL, "https://onedrive.live.com/?id=") {
			t.Fatalf("List node WebURL: got %q, want the webUrl", n.WebURL)
		}
	}
	if !foundReport {
		t.Fatalf("List node: quarterly-report.docx missing from %+v", nodes)
	}
	// RevokeShare must delete exactly the link permission, not
	// the plain user grant.
	if err := p.RevokeShare(ctx, "quarterly-report.docx"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	if len(m.deletedPerms) != 1 || m.deletedPerms[0] != "perm-link" {
		t.Fatalf("RevokeShare deleted permissions %v, want [perm-link]", m.deletedPerms)
	}

	versions, err := p.Versions(ctx, "quarterly-report.docx")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(versions) != 2 || versions[0].Extra["versionId"] != "v1" {
		t.Fatalf("Versions: %+v", versions)
	}
	if err := p.Restore(ctx, "quarterly-report.docx", "v1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	thumb, err := p.Thumbnail(ctx, "quarterly-report.docx")
	if err != nil {
		t.Fatalf("Thumbnail: %v", err)
	}
	if !strings.Contains(thumb, "/thumb/large-") {
		t.Fatalf("Thumbnail=%q, want the large URL", thumb)
	}
}

// TestVersionsFollowsNextLink: the versions collection pages with
// @odata.nextLink — Versions must follow it instead of silently
// dropping every version past the first page.
func TestVersionsFollowsNextLink(t *testing.T) {
	p, _ := newTestProvider(t, func(m *mockGraph) {
		m.addItem("quarterly-report.docx", "root", false, []byte("report"))
		m.versionsPaged = true
	})
	versions, err := p.Versions(context.Background(), "quarterly-report.docx")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("Versions: got %d, want 2 (v1 from page 1, v2 from page 2)", len(versions))
	}
	if versions[0].Extra["versionId"] != "v1" || versions[1].Extra["versionId"] != "v2" {
		t.Fatalf("Versions: %+v, want v1 then v2", versions)
	}
}

func TestAuthRefreshAnd429(t *testing.T) {
	m := newMockGraph()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	m.base = srv.URL
	m.addItem("a.txt", "root", false, []byte("a"))
	ctx := context.Background()

	// 401 on a stale token: the shared client refreshes once via
	// the mock token endpoint and replays with the new token.
	p, err := New(storage.Config{
		Token: "expired-token",
		Extra: map[string]string{
			"api_base":      srv.URL,
			"refresh_token": "rt-1",
			"token_url":     srv.URL + "/token",
			"client_id":     "test-client",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List after 401 refresh: %v", err)
	}

	// One 429 with Retry-After: retried and succeeds.
	m.fail429 = 1
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List after one 429: %v", err)
	}

	// Repeated 429s: give up with a plain-language error, no loop.
	m.fail429 = 10
	_, err = p.List(ctx, "")
	if err == nil || !strings.Contains(err.Error(), "rate limited (429)") {
		t.Fatalf("List after repeated 429s: err=%v, want rate-limited give-up", err)
	}
}

func TestPathTooLong(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	ctx := context.Background()
	long := strings.Repeat("a", 401)
	if _, err := p.Upload(ctx, long, bytes.NewReader([]byte("x")), 1); err == nil {
		t.Fatalf("Upload 401-char path: want an error")
	} else if !strings.Contains(err.Error(), "路径太长") {
		t.Fatalf("Upload 401-char path: err=%v, want plain-language path error", err)
	}
	if err := p.Mkdir(ctx, long); err == nil {
		t.Fatalf("Mkdir 401-char path: want an error")
	}
}

func TestRootStat(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	st, err := p.Stat(context.Background(), "")
	if err != nil {
		t.Fatalf("Stat root: %v", err)
	}
	if !st.IsDir || st.Ref != "" {
		t.Fatalf("Stat root: %+v", st)
	}
}

func TestOneDriveQuota(t *testing.T) {
	p, _ := newTestProvider(t, func(m *mockGraph) {})
	qs, ok := any(p).(storage.QuotaSource)
	if !ok {
		t.Fatal("onedrive provider must implement storage.QuotaSource")
	}
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 236000000000 || total != 1099511627776 {
		t.Fatalf("Quota: got used=%d total=%d, want 236000000000 / 1099511627776", used, total)
	}
}

// TestOneDriveDirectURL pins @microsoft.graph.downloadUrl as the
// preview URL: the mock item carries one, DirectURL returns it
// verbatim, and the provider advertises storage.DirectURLer.
func TestOneDriveDirectURL(t *testing.T) {
	p, m := newTestProvider(t, func(m *mockGraph) {
		m.addItem("photo.png", "root", false, []byte("png-bytes"))
	})
	du, ok := any(p).(storage.DirectURLer)
	if !ok {
		t.Fatal("onedrive provider must implement storage.DirectURLer")
	}
	u, err := du.DirectURL(context.Background(), "photo.png")
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	// The mock's item id is the sequence number (nextID starts at
	// 100, so the first file is "101"): the download URL is base
	// + "/dl/" + id.
	if u != m.base+"/dl/101" {
		t.Fatalf("DirectURL = %q, want %q", u, m.base+"/dl/101")
	}
	if _, err := du.DirectURL(context.Background(), "missing.png"); err == nil {
		t.Fatal("DirectURL missing file: want an error")
	}
}

// TestOpenReadDownloadHasNoTotalTimeout (v0.47.0): the OpenRead body
// streams must not run under any total timeout — http.Client.Timeout
// covers the whole body read, and a file that legitimately streams
// longer than the budget died mid-body. Cancellation comes from ctx.
func TestOpenReadDownloadHasNoTotalTimeout(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	if p.download == nil {
		t.Fatal("download client is nil")
	}
	if got := p.download.Timeout; got != 0 {
		t.Fatalf("download.Timeout: got %v want 0 (no total timeout)", got)
	}
	if p.downloadAPI == nil {
		t.Fatal("downloadAPI client is nil")
	}
	if got := p.downloadAPI.HTTP.Timeout; got != 0 {
		t.Fatalf("downloadAPI.HTTP.Timeout: got %v want 0 (no total timeout)", got)
	}
}

// TestOpenReadDownloadFlowsThroughDownloadClient: shrinking the
// download client's timeout must break a slow body read. That pins
// the wiring — under the old code the byte stream ran on the 180s
// plain client, so a 400ms stall would have succeeded and this test
// would fail.
func TestOpenReadDownloadFlowsThroughDownloadClient(t *testing.T) {
	m := newMockGraph()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dl/") {
			time.Sleep(400 * time.Millisecond)
		}
		m.ServeHTTP(w, r)
	}))
	defer srv.Close()
	m.base = srv.URL
	m.addItem("slow.bin", "root", false, []byte("slow-bytes"))
	p, err := New(storage.Config{Token: "test-token", Extra: map[string]string{"api_base": srv.URL}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pp := p.(*Provider)
	// Shrink only the download client's budget: the body read must
	// now fail with a client timeout.
	pp.download.Timeout = 50 * time.Millisecond
	_, err = pp.OpenRead(t.Context(), "slow.bin")
	if err == nil || !strings.Contains(err.Error(), "Client.Timeout") {
		t.Fatalf("slow body read with a 50ms download timeout: got err %v, want a Client.Timeout error", err)
	}
}
