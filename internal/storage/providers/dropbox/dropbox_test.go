// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
)

// mockFS is an in-memory Dropbox-shaped backend for tests. It speaks
// just enough of API v2 to exercise the driver: no real account, no
// real network to Dropbox.
type mockRev struct {
	rev      string
	data     []byte
	modified string
}

// mockSession is one server-side upload session: the bytes
// accepted so far, and whether finish already committed it
// (a second finish then answers lookup_failed/closed, like
// Dropbox).
type mockSession struct {
	data   []byte
	closed bool
}

type mockFS struct {
	dirs  map[string]bool   // "/a/b" -> dir exists ("" is root)
	files map[string][]byte // "/a/b.txt" -> content
	// revisions: path -> older contents, oldest first. An upload
	// that overwrites a file pushes its old bytes here first.
	revisions map[string][]mockRev
	revSeq    int
	// Quota controls: quotaResp overrides the get_space_usage
	// body (default: individual 2 GiB), quotaStatus/quotaErr
	// make it fail, quotaBody records the raw request body of
	// the last Quota call (to assert the `null` Void form).
	quotaResp   map[string]any
	thumbArg    string
	thumbStatus int
	thumbErr    string
	quotaStatus int
	quotaErr    string
	quotaBody   string
	// 401-refresh controls (2026-12-04): quotaRequireFresh makes
	// get_space_usage answer 401 expired_access_token unless the
	// call carries the refreshed token — the live server only
	// accepts the new token, so a retry that replays the stale
	// Bearer must fail exactly like the user's log. quotaAuth
	// records the Authorization header of every Quota call, in
	// order, so the test can pin which token each attempt sent.
	// tokenErr makes the mock token endpoint reject the refresh
	// with that OAuth error (e.g. invalid_grant: a dead refresh
	// token that only a fresh login can revive).
	quotaRequireFresh bool
	quotaAuth         []string
	tokenErr          string
	// shared records the link create_shared_link_with_settings
	// minted per path, so a second Share of the same file
	// answers 409 shared_link_already_exists like Dropbox.
	shared map[string]string
	// searchRemainder holds the matches a paginated search_v2
	// has not handed out yet; the continue endpoint drains it.
	searchRemainder []map[string]any
	// Upload sessions (v0.23.0 resume tests): sessions holds
	// live server-side sessions by id; startCalls/appendCalls/
	// finishCalls count requests (appendCalls counts only
	// appends the server ACCEPTED, so a retried offset is not
	// double-counted).
	sessions    map[string]*mockSession
	sessSeq     int
	startCalls  int
	appendCalls int
	finishCalls int
	// Failure injection, consumed by exactly one request each
	// unless noted: failAppendOnce makes the next append accept
	// its bytes and then answer that HTTP status (a lost
	// response: the server has the bytes, the client does not
	// know); failFinishCalls fails that many finish calls with
	// 500 without committing; failFinishCommitOnce commits the
	// file and then answers 500 (response lost after commit).
	failAppendOnce       int
	failFinishCalls      int
	failFinishCommitOnce bool
	// Share fallback controls: failListSharedLinks makes the
	// next list_shared_links fail (the 409 fallback must then
	// report the list error, not the original 409);
	// listLinksOverride replaces the links list_shared_links
	// returns, so the fallback's link choice can be pinned.
	failListSharedLinks bool
	listLinksOverride   []map[string]any
	// listLinksPages serves list_shared_links in pages for the
	// ListShares test (v0.26.0): page 0 answers the first call,
	// page 1 the call carrying the cursor, and so on. It takes
	// precedence over listLinksOverride.
	listLinksPages [][]map[string]any
	// Range fixtures (OpenReadRange tests): lastRange records the
	// Range header of the most recent /2/files/download;
	// ignoreRange makes it answer 200 with the whole body, like
	// a server that does not honour Range.
	lastRange   string
	ignoreRange bool
	// v0.72.56: clientModified is the client_modified stamped
	// per path by an upload/finish commit (absent = the
	// entryJSON default); uploadClientModified /
	// finishClientModified record every such stamp in order
	// ("" when the request carried none).
	clientModified       map[string]string
	uploadClientModified []string
	finishClientModified []string
	// deltaPages scripts list_folder/continue answers by
	// cursor (v0.72.73 Delta drain test).
	deltaPages map[string]map[string]any
	// listPageSize, when > 0, pages list_folder answers at
	// that many entries (listRemainder holds the rest for
	// list_folder/continue), so the paged recursive
	// listing's between-pages hook can be exercised.
	listPageSize  int
	listRemainder []map[string]any
	// longpollAuth/longpollContentType/longpollTimeout record
	// the last list_folder/longpoll request's headers and
	// timeout arg: the real notify endpoint is No
	// Authentication and 400s when Authorization is present
	// (user hit this live 2026-12-17), so the regression test
	// pins the header's absence.
	longpollAuth        string
	longpollContentType string
	longpollTimeout     float64
	// curRev is each file's current rev (entryJSON reports
	// it; upload/finish assign a fresh one). lastUploadArg /
	// lastCommitArg record the last upload / session-finish
	// commit args so conditional-write tests can pin mode,
	// autorename and strict_conflict (v0.73.0 P1).
	curRev        map[string]string
	curRevSeq     int
	lastUploadArg map[string]any
	lastCommitArg map[string]any
}

func newMockFS() *mockFS {
	return &mockFS{dirs: map[string]bool{"": true}, files: map[string][]byte{}, revisions: map[string][]mockRev{}, shared: map[string]string{}, sessions: map[string]*mockSession{}, clientModified: map[string]string{}, curRev: map[string]string{}}
}

// truncateSession cuts a server-side session's accepted bytes
// back to n (test hook: the server "lost" the tail the client
// believes it sent, so the next append answers incorrect_offset
// with correct_offset = n).
func (m *mockFS) truncateSession(id string, n int) {
	if s, ok := m.sessions[id]; ok && n < len(s.data) {
		s.data = s.data[:n]
	}
}

// contentHash is the Dropbox content hash of data: SHA-256
// over the concatenated SHA-256 of each 4 MiB block
// (developers/reference/content-hash). The mock stamps real
// hashes on entries so the resume Stat check can compare
// them, exactly like the live API.
func contentHash(data []byte) string {
	h := sha256.New()
	for len(data) > 0 {
		n := 4 << 20
		if len(data) < n {
			n = len(data)
		}
		sum := sha256.Sum256(data[:n])
		h.Write(sum[:])
		data = data[n:]
	}
	return hex.EncodeToString(h.Sum(nil))
}

// pushRevision saves p's current bytes as a new revision before an
// overwrite replaces them (no-op for a file with no content yet).
func (m *mockFS) pushRevision(p string) {
	data, ok := m.files[p]
	if !ok {
		return
	}
	m.revSeq++
	m.revisions[p] = append(m.revisions[p], mockRev{
		rev: fmt.Sprintf("rev-%d", m.revSeq), data: data, modified: "2026-11-24T00:00:00Z",
	})
}

// currentRev is p's live rev ("rev-0" before any upload
// assigned one, e.g. fixtures seeded straight into files).
func (m *mockFS) currentRev(p string) string {
	if r := m.curRev[p]; r != "" {
		return r
	}
	return "rev-0"
}

// assignRev mints a fresh rev for p after a commit.
func (m *mockFS) assignRev(p string) {
	m.curRevSeq++
	m.curRev[p] = fmt.Sprintf("cur-rev-%d", m.curRevSeq)
}

// checkWriteMode enforces WriteMode.update: a rev mismatch
// (or a missing file under strict_conflict) is a 409
// path/conflict, like Dropbox with autorename:false.
// Returns false when it already answered the request.
func (m *mockFS) checkWriteMode(w http.ResponseWriter, pth string, arg map[string]any) bool {
	mode, _ := arg["mode"].(map[string]any)
	if mode == nil || mode[".tag"] != "update" {
		return true
	}
	want, _ := mode["update"].(string)
	if _, exists := m.files[pth]; exists && m.currentRev(pth) == want {
		return true
	}
	writeErr(w, http.StatusConflict, "path/conflict/file/")
	return false
}

func (m *mockFS) revisionJSON(p string, r mockRev) map[string]any {
	name := p[strings.LastIndex(p, "/")+1:]
	return map[string]any{".tag": "file", "name": name, "path_display": p, "path_lower": strings.ToLower(p),
		"id": "id:" + p, "rev": r.rev, "size": len(r.data), "server_modified": r.modified}
}

func (m *mockFS) parent(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return ""
	}
	return p[:i]
}

func (m *mockFS) entryJSON(p string) map[string]any {
	if m.dirs[p] {
		name := p[strings.LastIndex(p, "/")+1:]
		return map[string]any{".tag": "folder", "name": name, "path_display": p, "path_lower": strings.ToLower(p), "id": "id:" + p}
	}
	data := m.files[p]
	name := p[strings.LastIndex(p, "/")+1:]
	clientModified := m.clientModified[p]
	if clientModified == "" {
		clientModified = "2026-11-20T00:00:00Z"
	}
	return map[string]any{".tag": "file", "name": name, "path_display": p, "path_lower": strings.ToLower(p), "id": "id:" + p,
		"rev":  m.currentRev(p),
		"size": len(data), "content_hash": contentHash(data), "server_modified": "2026-11-24T00:00:00Z",
		"client_modified": clientModified,
		"sharing_info":    map[string]any{"read_only": true, "parent_shared_folder_id": "shared-folder-id"}}
}

func (m *mockFS) list(p string) []map[string]any {
	var out []map[string]any
	for d := range m.dirs {
		if d != "" && m.parent(d) == p {
			out = append(out, m.entryJSON(d))
		}
	}
	for f := range m.files {
		if m.parent(f) == p {
			out = append(out, m.entryJSON(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"].(string) < out[j]["name"].(string) })
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, summary string) {
	w.WriteHeader(status)
	body := map[string]any{"error_summary": summary}
	// The real API answers path errors as a tagged union
	// ({"error": {".tag": "path", "path": {".tag": "not_found"}}}).
	// Without it the driver's Stat ErrNotFound branch — which keys
	// on the top-level tag — can never fire in tests, so a missing
	// path would come back as a bare "dropbox api 409" instead of
	// storage.ErrNotFound and no test could tell.
	if rest, ok := strings.CutPrefix(summary, "path/"); ok {
		seg, _, _ := strings.Cut(rest, "/")
		body["error"] = map[string]any{".tag": "path", "path": map[string]any{".tag": seg}}
	}
	writeJSON(w, body)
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
	w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(content[start : end+1])
	return rangeHeader
}

// writeLookupErr answers a session lookup failure the way
// Dropbox does: a 409 whose error object is the flat
// UploadSessionLookupError union ({".tag": tag}).
func writeLookupErr(w http.ResponseWriter, tag string) {
	w.WriteHeader(http.StatusConflict)
	writeJSON(w, map[string]any{
		"error_summary": "lookup_failed/" + tag + "/",
		"error":         map[string]any{".tag": tag},
	})
}

// handler serves both the RPC and content endpoints on one server.
func (m *mockFS) handler(w http.ResponseWriter, r *http.Request) {
	var arg map[string]any
	rawBody := ""
	if h := r.Header.Get("Dropbox-API-Arg"); h != "" {
		_ = json.Unmarshal([]byte(h), &arg)
	} else if r.Body != nil {
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		_ = json.Unmarshal(data, &arg)
	}
	pth := ""
	if v, ok := arg["path"].(string); ok {
		pth = v
	}
	switch r.URL.Path {
	case "/2/files/list_folder":
		if !m.dirs[pth] {
			writeErr(w, http.StatusConflict, "path/not_found/")
			return
		}
		entries := m.list(pth)
		if recursive, _ := arg["recursive"].(bool); recursive {
			// v0.72.62: recursive=true returns the whole
			// subtree, like the real API — a mock that
			// ignored it would make ListRecursive look
			// like it only ever sees direct children.
			entries = nil
			for d := range m.dirs {
				if d != "" && d != pth && (pth == "" || strings.HasPrefix(d, pth+"/")) {
					entries = append(entries, m.entryJSON(d))
				}
			}
			for f := range m.files {
				if pth == "" || strings.HasPrefix(f, pth+"/") {
					entries = append(entries, m.entryJSON(f))
				}
			}
			sort.Slice(entries, func(i, j int) bool {
				return entries[i]["path_display"].(string) < entries[j]["path_display"].(string)
			})
		}
		hasMore := false
		if m.listPageSize > 0 && len(entries) > m.listPageSize {
			m.listRemainder = entries[m.listPageSize:]
			entries = entries[:m.listPageSize]
			hasMore = true
		}
		writeJSON(w, map[string]any{"entries": entries, "cursor": "cur-" + pth, "has_more": hasMore})
	case "/2/files/list_folder/continue":
		if page, ok := m.deltaPages[arg["cursor"].(string)]; ok {
			writeJSON(w, page)
			return
		}
		if m.listRemainder != nil {
			entries := m.listRemainder
			hasMore := false
			if m.listPageSize > 0 && len(entries) > m.listPageSize {
				m.listRemainder = entries[m.listPageSize:]
				entries = entries[:m.listPageSize]
				hasMore = true
			} else {
				m.listRemainder = nil
			}
			writeJSON(w, map[string]any{"entries": entries, "cursor": arg["cursor"], "has_more": hasMore})
			return
		}
		writeJSON(w, map[string]any{"entries": []any{}, "cursor": arg["cursor"], "has_more": false})
	case "/2/files/list_folder/get_latest_cursor":
		writeJSON(w, map[string]any{"cursor": "latest-cur"})
	case "/2/files/list_folder/longpoll":
		m.longpollAuth = r.Header.Get("Authorization")
		m.longpollContentType = r.Header.Get("Content-Type")
		if v, ok := arg["timeout"].(float64); ok {
			m.longpollTimeout = v
		}
		if m.longpollAuth != "" {
			// Mirror the real notify host.
			writeErr(w, http.StatusBadRequest, "Your request includes an Authorization header, but this function does not use it.")
			return
		}
		writeJSON(w, map[string]any{"changes": true})
	case "/2/files/get_metadata":
		if m.dirs[pth] || m.files[pth] != nil {
			writeJSON(w, m.entryJSON(pth))
			return
		}
		writeErr(w, http.StatusConflict, "path/not_found/")
	case "/2/files/create_folder_v2":
		if m.dirs[pth] {
			writeErr(w, http.StatusConflict, "path/conflict/folder/")
			return
		}
		m.dirs[pth] = true
		writeJSON(w, map[string]any{"metadata": m.entryJSON(pth)})
	case "/2/files/move_v2":
		from, _ := arg["from_path"].(string)
		to, _ := arg["to_path"].(string)
		if data, ok := m.files[from]; ok {
			delete(m.files, from)
			m.files[to] = data
			m.clientModified[to] = m.clientModified[from]
			delete(m.clientModified, from)
			writeJSON(w, map[string]any{"metadata": m.entryJSON(to)})
			return
		}
		if m.dirs[from] {
			delete(m.dirs, from)
			m.dirs[to] = true
			writeJSON(w, map[string]any{"metadata": m.entryJSON(to)})
			return
		}
		writeErr(w, http.StatusConflict, "path/not_found/")
	case "/2/files/delete_v2":
		if m.files[pth] != nil {
			delete(m.files, pth)
			writeJSON(w, map[string]any{"metadata": m.entryJSON(pth)})
			return
		}
		if m.dirs[pth] {
			delete(m.dirs, pth)
			writeJSON(w, map[string]any{"metadata": m.entryJSON(pth)})
			return
		}
		writeErr(w, http.StatusConflict, "path/not_found/")
	case "/2/files/download":
		data, ok := m.files[pth]
		if !ok {
			writeErr(w, http.StatusConflict, "path/not_found/")
			return
		}
		w.Header().Set("Dropbox-API-Result", `{"name":"x"}`)
		m.lastRange = serveRange(w, r, data, m.ignoreRange)
	case "/2/files/list_revisions":
		// The real API answers newest first and pages by
		// revision: limit per page, has_more, and before_rev
		// ("only revisions older than this one", path mode).
		revs := m.revisions[pth]
		var all []map[string]any
		for i := len(revs) - 1; i >= 0; i-- {
			all = append(all, m.revisionJSON(pth, revs[i]))
		}
		if br, _ := arg["before_rev"].(string); br != "" {
			cut := -1
			for i, e := range all {
				if e["rev"] == br {
					cut = i
					break
				}
			}
			if cut >= 0 {
				all = all[cut+1:]
			} else {
				all = nil
			}
		}
		limit := 100
		if l, ok := arg["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		hasMore := len(all) > limit
		if len(all) > limit {
			all = all[:limit]
		}
		if all == nil {
			all = []map[string]any{}
		}
		writeJSON(w, map[string]any{"entries": all, "has_more": hasMore, "is_deleted": false})
	case "/2/files/restore":
		rev, _ := arg["rev"].(string)
		for _, r := range m.revisions[pth] {
			if r.rev == rev {
				// Restoring creates a new head version: the old
				// head becomes a revision first.
				m.pushRevision(pth)
				m.files[pth] = r.data
				writeJSON(w, m.entryJSON(pth))
				return
			}
		}
		writeErr(w, http.StatusConflict, "path/not_found/")
	case "/2/files/copy_v2":
		from, _ := arg["from_path"].(string)
		to, _ := arg["to_path"].(string)
		if data, ok := m.files[from]; ok {
			m.files[to] = data
			m.clientModified[to] = m.clientModified[from]
			m.dirs[m.parent(to)] = true
			writeJSON(w, map[string]any{"metadata": m.entryJSON(to)})
			return
		}
		if m.dirs[from] {
			m.dirs[to] = true
			for d := range m.dirs {
				if strings.HasPrefix(d, from+"/") {
					m.dirs[to+strings.TrimPrefix(d, from)] = true
				}
			}
			for f, data := range m.files {
				if strings.HasPrefix(f, from+"/") {
					m.files[to+strings.TrimPrefix(f, from)] = data
				}
			}
			writeJSON(w, map[string]any{"metadata": m.entryJSON(to)})
			return
		}
		writeErr(w, http.StatusConflict, "path/not_found/")
	case "/2/files/upload":
		data, _ := io.ReadAll(r.Body)
		m.lastUploadArg = arg
		if !m.checkWriteMode(w, pth, arg) {
			return
		}
		cm, _ := arg["client_modified"].(string)
		m.uploadClientModified = append(m.uploadClientModified, cm)
		m.pushRevision(pth)
		m.files[pth] = data
		m.assignRev(pth)
		if cm != "" {
			m.clientModified[pth] = cm
		} else {
			delete(m.clientModified, pth)
		}
		m.dirs[m.parent(pth)] = true
		writeJSON(w, m.entryJSON(pth))
	case "/2/files/upload_session/start":
		m.sessSeq++
		sid := fmt.Sprintf("sess-%d", m.sessSeq)
		m.sessions[sid] = &mockSession{}
		m.startCalls++
		writeJSON(w, map[string]any{"session_id": sid})
	case "/2/files/upload_session/append_v2":
		cursor, _ := arg["cursor"].(map[string]any)
		sid, _ := cursor["session_id"].(string)
		off, _ := cursor["offset"].(float64)
		s, ok := m.sessions[sid]
		if !ok {
			writeLookupErr(w, "not_found")
			return
		}
		if s.closed {
			writeLookupErr(w, "closed")
			return
		}
		if int64(off) != int64(len(s.data)) {
			// Flat UploadSessionLookupError: the server's
			// collected byte count is authoritative.
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{
				"error_summary": "incorrect_offset/",
				"error":         map[string]any{".tag": "incorrect_offset", "correct_offset": len(s.data)},
			})
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.data = append(s.data, body...)
		m.appendCalls++
		if m.failAppendOnce != 0 {
			// Lost response: the bytes ARE stored, the client
			// only sees the failure (its retry then meets
			// incorrect_offset with the true offset).
			status := m.failAppendOnce
			m.failAppendOnce = 0
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusOK)
	case "/2/files/upload_session/finish":
		m.finishCalls++
		commit, _ := arg["commit"].(map[string]any)
		cp, _ := commit["path"].(string)
		cm, _ := commit["client_modified"].(string)
		m.finishClientModified = append(m.finishClientModified, cm)
		stampClientModified := func() {
			if cm != "" {
				m.clientModified[cp] = cm
			} else {
				delete(m.clientModified, cp)
			}
		}
		cursor, _ := arg["cursor"].(map[string]any)
		sid, _ := cursor["session_id"].(string)
		off, _ := cursor["offset"].(float64)
		s, ok := m.sessions[sid]
		if !ok {
			writeLookupErr(w, "not_found")
			return
		}
		if s.closed {
			writeLookupErr(w, "closed")
			return
		}
		if m.failFinishCommitOnce {
			// Lost response after commit: the file IS there,
			// the client only sees the 500 (its retry then
			// meets lookup_failed/closed).
			m.failFinishCommitOnce = false
			body, _ := io.ReadAll(r.Body)
			data := append(append([]byte{}, s.data...), body...)
			m.pushRevision(cp)
			m.files[cp] = data
			stampClientModified()
			m.dirs[m.parent(cp)] = true
			s.closed = true
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if m.finishCalls <= m.failFinishCalls {
			// Hard failure without committing (the client
			// retries inside its own retry budget, then the
			// driver attempt fails with the session intact).
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if int64(off) != int64(len(s.data)) {
			// Nested UploadSessionFinishError.lookup_failed.
			w.WriteHeader(http.StatusConflict)
			writeJSON(w, map[string]any{
				"error_summary": "lookup_failed/incorrect_offset/",
				"error": map[string]any{".tag": "lookup_failed",
					"lookup_failed": map[string]any{".tag": "incorrect_offset", "correct_offset": len(s.data)}},
			})
			return
		}
		m.lastCommitArg = commit
		if !m.checkWriteMode(w, cp, commit) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		data := append(append([]byte{}, s.data...), body...)
		m.pushRevision(cp)
		m.files[cp] = data
		m.assignRev(cp)
		stampClientModified()
		m.dirs[m.parent(cp)] = true
		s.closed = true
		writeJSON(w, m.entryJSON(cp))
	case "/2/files/search_v2":
		q, _ := arg["query"].(string)
		var matches []map[string]any
		for f := range m.files {
			if strings.Contains(f, q) {
				matches = append(matches, map[string]any{"metadata": m.entryJSON(f)})
			}
		}
		// Paginated at 2 matches per page so the driver's
		// has_more / continue walk is exercised (S7): more than
		// 2 matches come back with has_more + a cursor, the rest
		// on /2/files/search_v2/continue.
		if len(matches) > 2 {
			m.searchRemainder = matches[2:]
			writeJSON(w, map[string]any{"matches": matches[:2], "has_more": true, "cursor": "search-page-2"})
			return
		}
		writeJSON(w, map[string]any{"matches": matches, "has_more": false})
	case "/2/files/search_v2/continue":
		rest := m.searchRemainder
		m.searchRemainder = nil
		writeJSON(w, map[string]any{"matches": rest, "has_more": false})
	case "/2/sharing/create_shared_link_with_settings":
		if m.shared[pth] != "" {
			writeErr(w, http.StatusConflict, "shared_link_already_exists/")
			return
		}
		m.shared[pth] = "https://dl.dropboxusercontent.com/s/x"
		writeJSON(w, map[string]any{"url": "https://dl.dropboxusercontent.com/s/x"})
	case "/2/sharing/list_shared_links":
		// RevokeShare lists direct links, then revokes each.
		if m.failListSharedLinks {
			writeErr(w, http.StatusInternalServerError, "internal_error/")
			return
		}
		if m.listLinksPages != nil {
			idx := 0
			if c, ok := arg["cursor"].(string); ok && c != "" {
				_, _ = fmt.Sscanf(c, "page-%d", &idx)
				idx--
			}
			if idx < 0 || idx >= len(m.listLinksPages) {
				idx = len(m.listLinksPages) - 1
			}
			hasMore := idx+1 < len(m.listLinksPages)
			cursor := ""
			if hasMore {
				cursor = fmt.Sprintf("page-%d", idx+2)
			}
			writeJSON(w, map[string]any{"links": m.listLinksPages[idx], "has_more": hasMore, "cursor": cursor})
			return
		}
		if m.listLinksOverride != nil {
			writeJSON(w, map[string]any{"links": m.listLinksOverride, "has_more": false})
			return
		}
		writeJSON(w, map[string]any{"links": []any{
			map[string]any{"url": "https://dl.dropboxusercontent.com/s/x"},
		}, "has_more": false})
	case "/2/sharing/revoke_shared_link":
		writeJSON(w, map[string]any{})
	case "/2/files/get_temporary_link":
		writeJSON(w, map[string]any{"link": "https://dl.dropboxusercontent.com/s/tmp"})
	case "/2/files/get_thumbnail_v2":
		m.thumbArg = r.Header.Get("Dropbox-API-Arg")
		if m.thumbStatus != 0 {
			writeErr(w, m.thumbStatus, m.thumbErr)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("\xff\xd8thumb-bytes"))
	case "/2/users/get_space_usage":
		m.quotaBody = rawBody
		m.quotaAuth = append(m.quotaAuth, r.Header.Get("Authorization"))
		if m.quotaRequireFresh && r.Header.Get("Authorization") != "Bearer new-access-token" {
			writeErr(w, http.StatusUnauthorized, "expired_access_token/")
			return
		}
		if m.quotaStatus != 0 {
			writeErr(w, m.quotaStatus, m.quotaErr)
			return
		}
		if m.quotaResp != nil {
			writeJSON(w, m.quotaResp)
			return
		}
		writeJSON(w, map[string]any{"used": 123456789, "allocation": map[string]any{"allocated": 2147483648, ".tag": "individual"}})
	case "/oauth2/token":
		if m.tokenErr != "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"error": m.tokenErr, "error_description": "refresh token is dead"})
			return
		}
		writeJSON(w, map[string]any{"access_token": "new-access-token", "token_type": "bearer", "expires_in": 14400})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestProvider(t *testing.T) (*Provider, *httptest.Server) {
	t.Helper()
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, srv
}

// TestWaitChangesLongpollSendsNoAuth (2026-12-17, user live
// account): list_folder/longpoll on notify.dropboxapi.com is
// No Authentication — Dropbox 400s when an Authorization
// header is present. WaitChanges used to ride downloadClient,
// whose authTransport stamps Bearer on every request. Pin:
// no Authorization header, JSON content type, timeout
// clamped into Dropbox's 30–480s window.
func TestWaitChangesLongpollSendsNoAuth(t *testing.T) {
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	changed, err := p.WaitChanges(t.Context(), "cursor-1", 5*time.Second)
	if err != nil {
		t.Fatalf("WaitChanges: %v", err)
	}
	if !changed {
		t.Fatal("WaitChanges = false, want true")
	}
	if fs.longpollAuth != "" {
		t.Fatalf("longpoll carried Authorization %q, want none", fs.longpollAuth)
	}
	if fs.longpollContentType != "application/json" {
		t.Fatalf("longpoll Content-Type = %q, want application/json", fs.longpollContentType)
	}
	if fs.longpollTimeout != 30 {
		t.Fatalf("longpoll timeout = %v, want clamped to 30", fs.longpollTimeout)
	}
	if _, err := p.WaitChanges(t.Context(), "cursor-1", 900*time.Second); err != nil {
		t.Fatalf("WaitChanges long timeout: %v", err)
	}
	if fs.longpollTimeout != 480 {
		t.Fatalf("longpoll timeout = %v, want clamped to 480", fs.longpollTimeout)
	}
}

func TestDropboxContractAgainstMock(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

// TestDropboxStatMkdirRenameDelete (P0-4): the core four had no
// direct mock call — they only ran inside the shared contract
// suite (contracttest.Run), so a grep for p.Stat/p.Mkdir/p.Rename/
// p.Delete in this file found nothing and the verification matrix
// marked all four ❌. This test pins them directly, with each
// state change verified through List/Stat afterwards.
func TestDropboxStatMkdirRenameDelete(t *testing.T) {
	p, srv := newTestProvider(t)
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
	// Folder rename (empty folder: the mock's move_v2 renames the
	// directory key only, it does not re-parent children).
	if err := p.Rename(ctx, "docs/sub", "docs/sub2"); err != nil {
		t.Fatalf("Rename folder: %v", err)
	}
	if n, err := p.Stat(ctx, "docs/sub2"); err != nil || !n.IsDir {
		t.Fatalf("Stat renamed folder: %+v, %v", n, err)
	}
	// Delete: file, then folder; Stat afterwards must fail.
	if err := p.Delete(ctx, "archive/b.txt"); err != nil {
		t.Fatalf("Delete file: %v", err)
	}
	if _, err := p.Stat(ctx, "archive/b.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat after delete: err=%v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, "archive"); err != nil {
		t.Fatalf("Delete folder: %v", err)
	}
	if _, err := p.Stat(ctx, "archive"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat deleted folder: err=%v, want ErrNotFound", err)
	}
	if err := p.Delete(ctx, "archive"); err == nil {
		t.Fatal("Delete of a missing path must fail")
	}
	// Root listing reflects the deletes: only docs (with sub2) left.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List root: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "docs" {
		t.Fatalf("List root: %+v, want only docs", nodes)
	}
}

// TestDropboxCopyServerSide (P0-4): Copy already ran in
// TestDropboxVersionsRestoreCopy, but through a storage.Copier
// interface variable (cp.Copy), so the verification matrix's
// `p.Copy(` grep missed it and the Copier cell stayed ❌. This
// is the direct-call twin: same behavior, pinned on p.Copy.
func TestDropboxCopyServerSide(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if err := p.Copy(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	// The source stays and the destination has the same bytes.
	for _, ref := range []string{"a.txt", "b.txt"} {
		rc, err := p.OpenRead(ctx, ref)
		if err != nil {
			t.Fatalf("OpenRead %s: %v", ref, err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "v1" {
			t.Fatalf("OpenRead %s: %q, want %q", ref, got, "v1")
		}
	}
	if err := p.Copy(ctx, "missing.txt", "c.txt"); err == nil {
		t.Fatal("Copy of a missing source must fail")
	}
}

func TestDropboxSearchShareThumbnail(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	found, err := p.Search(ctx, "a.txt")
	if err != nil || len(found) != 1 {
		t.Fatalf("Search: %v, %d results", err, len(found))
	}
	// v0.25.0: Dropbox reports no creation time — client_modified
	// is a client mtime, not a creation time, so CreatedAt stays
	// empty instead of mislabelling it; sharing_info marks the
	// file shared. ModTime carries client_modified (v0.72.56:
	// the preserved source mtime), not server_modified (the
	// upload time) — the mock reports 2026-11-20 / 2026-11-24.
	if found[0].CreatedAt != "" {
		t.Fatalf("Search node CreatedAt: got %q, want empty (Dropbox reports no creation time)", found[0].CreatedAt)
	}
	if found[0].ModTime.Format("2006-01-02T15:04:05Z") != "2026-11-20T00:00:00Z" {
		t.Fatalf("Search node ModTime: got %v, want client_modified 2026-11-20T00:00:00Z", found[0].ModTime)
	}
	if !found[0].Shared {
		t.Fatalf("Search node Shared: got false, want true")
	}
	// v0.72.10: sharing_info.read_only refines Shared; the mock
	// omits is_downloadable, which must not read as not-downloadable.
	if !found[0].SharedReadOnly {
		t.Fatalf("Search node SharedReadOnly: got false, want true")
	}
	if found[0].NotDownloadable {
		t.Fatalf("Search node NotDownloadable: got true, want false (field absent)")
	}
	if info, err := p.Share(ctx, "a.txt"); err != nil {
		t.Fatalf("Share: %v", err)
	} else if info.URL == "" || !info.ExpiresAt.IsZero() {
		t.Fatalf("Share: URL=%q ExpiresAt=%v (Dropbox links have no expiry)", info.URL, info.ExpiresAt)
	}
	if err := p.RevokeShare(ctx, "a.txt"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	// Thumbnail is byte-form now (get_thumbnail_v2); a.txt is
	// not a thumbnaillable type, so ErrNoThumbnail — never a
	// temporary link to the original file.
	if _, _, err := p.ThumbnailBytes(ctx, "a.txt", 320); !errors.Is(err, storage.ErrNoThumbnail) {
		t.Fatalf("ThumbnailBytes a.txt: %v, want ErrNoThumbnail", err)
	}
	if _, _, err := p.Delta(ctx, ""); err != nil {
		t.Fatalf("Delta: %v", err)
	}
}

// TestDropboxSearchFollowsPagination (S7): search_v2 pages — a
// has_more + cursor must be followed with search_v2/continue, or
// matches past the first page are silently dropped. The mock
// paginates at 2 matches per page, so 5 matching files need 3
// calls to come back whole.
func TestDropboxSearchFollowsPagination(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("report-%d.txt", i)
		if _, err := p.Upload(ctx, name, strings.NewReader("hi"), 2); err != nil {
			t.Fatalf("Upload %s: %v", name, err)
		}
	}
	found, err := p.Search(ctx, "report")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(found) != 5 {
		t.Fatalf("Search: got %d results, want 5 (all pages)", len(found))
	}
	seen := map[string]bool{}
	for _, n := range found {
		seen[n.Name] = true
	}
	for i := 1; i <= 5; i++ {
		if !seen[fmt.Sprintf("report-%d.txt", i)] {
			t.Fatalf("Search missed report-%d.txt: %v", i, seen)
		}
	}
}

// TestDropboxShareTwiceReturnsExistingLink: sharing the same
// file twice must not surface Dropbox's 409
// shared_link_already_exists — the second Share falls back to
// list_shared_links and returns the existing link.
func TestDropboxShareTwiceReturnsExistingLink(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	first, err := p.Share(ctx, "a.txt")
	if err != nil {
		t.Fatalf("first Share: %v", err)
	}
	if first.URL == "" {
		t.Fatal("first Share returned an empty URL")
	}
	second, err := p.Share(ctx, "a.txt")
	if err != nil {
		t.Fatalf("second Share must not fail on shared_link_already_exists: %v", err)
	}
	if second.URL != first.URL {
		t.Fatalf("second Share: got %q, want the existing link %q", second.URL, first.URL)
	}
}

// TestDropboxShareFallbackListFailure: when the 409 fallback's
// list_shared_links itself fails, Share must report the list
// error — not the original 409, which would blame the wrong step.
func TestDropboxShareFallbackListFailure(t *testing.T) {
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := p.Share(ctx, "a.txt"); err != nil {
		t.Fatalf("first Share: %v", err)
	}
	fs.failListSharedLinks = true
	_, err = p.Share(ctx, "a.txt")
	if err == nil {
		t.Fatal("second Share with a failing list must fail")
	}
	if strings.Contains(err.Error(), "shared_link_already_exists") {
		t.Fatalf("Share error %q must be the list error, not the original 409", err.Error())
	}
}

// TestDropboxShareFallbackPrefersMatchingLink: when several direct
// links exist, the fallback returns the one matching the link
// this call would have created (no expiry, public visibility) —
// not just the first link in the list.
func TestDropboxShareFallbackPrefersMatchingLink(t *testing.T) {
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := t.Context()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("hi"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := p.Share(ctx, "a.txt"); err != nil {
		t.Fatalf("first Share: %v", err)
	}
	fs.listLinksOverride = []map[string]any{
		{"url": "https://dl.dropboxusercontent.com/s/expired",
			"expires":          "2026-01-01T00:00:00Z",
			"link_permissions": map[string]any{"requested_visibility": map[string]any{".tag": "public"}}},
		{"url": "https://dl.dropboxusercontent.com/s/matching",
			"link_permissions": map[string]any{"requested_visibility": map[string]any{".tag": "public"}}},
	}
	second, err := p.Share(ctx, "a.txt")
	if err != nil {
		t.Fatalf("second Share: %v", err)
	}
	if second.URL != "https://dl.dropboxusercontent.com/s/matching" {
		t.Fatalf("second Share: got %q, want the no-expiry public link", second.URL)
	}
}

// TestDropboxListShares: list_shared_links with no path lists
// every shared link (v0.26.0, share page) — a file with an
// expiry, a file without one, and a folder — and pagination is
// followed to the last page. Ref is the link's path_lower.
func TestDropboxListShares(t *testing.T) {
	fs := newMockFS()
	fs.listLinksPages = [][]map[string]any{
		{{"url": "https://dl.dropboxusercontent.com/s/a", ".tag": "file",
			"name": "a.txt", "path_lower": "/a.txt", "expires": "2027-01-15T00:00:00Z"}},
		{{"url": "https://dl.dropboxusercontent.com/s/b", ".tag": "file",
			"name": "b.txt", "path_lower": "/docs/b.txt",
			"link_permissions": map[string]any{"require_password": true}},
			{"url": "https://dl.dropboxusercontent.com/s/f", ".tag": "folder",
				"name": "photos", "path_lower": "/photos"}},
	}
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	items, err := p.ListShares(t.Context())
	if err != nil {
		t.Fatalf("ListShares: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("ListShares: got %d items, want 3 (both pages)", len(items))
	}
	byRef := map[string]storage.SharedItem{}
	for _, it := range items {
		byRef[it.Ref] = it
	}
	a := byRef["/a.txt"]
	if a.Name != "a.txt" || a.URL != "https://dl.dropboxusercontent.com/s/a" || a.IsDir {
		t.Fatalf("a.txt item: got %+v", a)
	}
	if a.ExpiresAt.Format("2006-01-02") != "2027-01-15" {
		t.Fatalf("a.txt ExpiresAt: got %v, want 2027-01-15", a.ExpiresAt)
	}
	b := byRef["/docs/b.txt"]
	if b.Name != "b.txt" || b.URL != "https://dl.dropboxusercontent.com/s/b" || b.IsDir {
		t.Fatalf("b.txt item: got %+v", b)
	}
	// link_permissions.require_password (v0.53.0): b.txt is the
	// password-protected link; a.txt has no link_permissions
	// and must not be reported as password-protected.
	if !b.HasPassword {
		t.Fatalf("b.txt HasPassword: got false, want true")
	}
	if a.HasPassword {
		t.Fatalf("a.txt HasPassword: got true, want false (no link_permissions reported)")
	}
	if !b.ExpiresAt.IsZero() {
		t.Fatalf("b.txt ExpiresAt: got %v, want zero (no expires in the response)", b.ExpiresAt)
	}
	f := byRef["/photos"]
	if f.Name != "photos" || f.URL != "https://dl.dropboxusercontent.com/s/f" || !f.IsDir {
		t.Fatalf("photos item: got %+v", f)
	}
	if !f.ExpiresAt.IsZero() {
		t.Fatalf("photos ExpiresAt: got %v, want zero (no expires in the response)", f.ExpiresAt)
	}
}

// TestDropboxListSharesFailure: a failing list_shared_links
// must fail the list, not return an empty list as if nothing
// were shared.
func TestDropboxListSharesFailure(t *testing.T) {
	fs := newMockFS()
	fs.failListSharedLinks = true
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	if _, err := p.ListShares(t.Context()); err == nil {
		t.Fatal("ListShares with a failing list_shared_links must fail")
	}
}

func TestDropboxTokenRefresh(t *testing.T) {
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	// No access token, only a refresh token: the driver must refresh
	// against the mock token endpoint before its first call.
	p, err := newWithBases(storage.Config{Extra: map[string]string{
		"refresh_token": "rt-1", "token_url": srv.URL + "/oauth2/token",
	}}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	nodes, err := p.List(t.Context(), "")
	if err != nil {
		t.Fatalf("List after refresh: %v", err)
	}
	if len(nodes) != 0 {
		t.Fatalf("expected empty root, got %d", len(nodes))
	}
}

func TestDropboxUploadSessionLarge(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	// size -1 forces the session path even for a small body.
	data := bytes.Repeat([]byte("x"), 100)
	node, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(data), -1)
	if err != nil {
		t.Fatalf("session Upload: %v", err)
	}
	if node.Size != int64(len(data)) {
		t.Fatalf("session upload size: got %d want %d", node.Size, len(data))
	}
}

func TestDropboxQuota(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	qs, ok := any(p).(storage.QuotaSource)
	if !ok {
		t.Fatal("dropbox provider must implement storage.QuotaSource")
	}
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 123456789 || total != 2147483648 {
		t.Fatalf("Quota: got used=%d total=%d, want 123456789 / 2147483648", used, total)
	}
}

// TestDropboxQuotaTeamAllocation: a team account reports
// allocation {.tag: "team", allocated, used} — the total still
// comes from `allocated`. (The reporting user is personal, so
// this is a regression guard, not the live root cause.)
func TestDropboxQuotaTeamAllocation(t *testing.T) {
	fs := newMockFS()
	fs.quotaResp = map[string]any{"used": 111, "allocation": map[string]any{".tag": "team", "allocated": 1099511627776, "used": 222}}
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota(team): %v", err)
	}
	if used != 111 || total != 1099511627776 {
		t.Fatalf("Quota(team): got used=%d total=%d, want 111 / 1099511627776", used, total)
	}
}

// TestDropboxQuotaMissingScope (2026-11-25): the live root cause
// of the user's "容量暂不可用" — get_space_usage requires
// account_info.read, which the 0.8.4 token did not have, so
// Dropbox answers 403 missing_scope while file browsing works.
// The driver must surface that error (not swallow it, not turn
// it into a zero quota) so the quota layer can map it to the
// scope + re-authorize guidance.
func TestDropboxQuotaMissingScope(t *testing.T) {
	fs := newMockFS()
	fs.quotaStatus = http.StatusForbidden
	fs.quotaErr = "missing_scope/"
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	// A refresher is configured (as a real mount has one): the
	// shared client refreshes once on the 403 and retries, and
	// the retry still 403s — that second 403 is the error the
	// quota layer sees. Without a refresher the refresh failure
	// would mask the 403 entirely.
	p, err := newWithBases(storage.Config{Token: "test-token", Extra: map[string]string{
		"refresh_token": "test-refresh", "token_url": srv.URL + "/oauth2/token", "client_id": "x",
	}}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	_, _, err = qs.Quota(t.Context())
	if err == nil {
		t.Fatal("Quota must fail on 403 missing_scope")
	}
	if !strings.Contains(err.Error(), "missing_scope") || !strings.Contains(err.Error(), "403") {
		t.Fatalf("Quota error must carry the 403 missing_scope, got: %v", err)
	}
}

// TestDropboxQuotaSendsNullBody: Void RPC input is sent as a
// literal JSON `null` body (the documented form), not an empty
// body.
func TestDropboxQuotaSendsNullBody(t *testing.T) {
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	if _, _, err := qs.Quota(t.Context()); err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if fs.quotaBody != "null" {
		t.Fatalf("Quota request body: %q, want JSON null", fs.quotaBody)
	}
}

// TestDropboxDirectURL pins get_temporary_link as the preview URL:
// the mock returns the same link Thumbnail uses, and the provider
// advertises storage.DirectURLer.
func TestDropboxDirectURL(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	du, ok := any(p).(storage.DirectURLer)
	if !ok {
		t.Fatal("dropbox provider must implement storage.DirectURLer")
	}
	u, err := du.DirectURL(context.Background(), "/a.txt")
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	if u != "https://dl.dropboxusercontent.com/s/tmp" {
		t.Fatalf("DirectURL = %q, want the mock temporary link", u)
	}
}

// TestDropboxVersionsRestoreCopy: two uploads of the same file
// leave one revision behind; restoring it brings the old bytes
// back as the new head (and the v2 head becomes a revision, so a
// restore is undoable); copy_v2 duplicates server-side without
// touching the source.
func TestDropboxVersionsRestoreCopy(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	if _, ok := any(p).(storage.Versioner); !ok {
		t.Fatal("dropbox provider must implement storage.Versioner")
	}
	cp, ok := any(p).(storage.Copier)
	if !ok {
		t.Fatal("dropbox provider must implement storage.Copier")
	}
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload v1: %v", err)
	}
	if vs, err := p.Versions(ctx, "a.txt"); err != nil || len(vs) != 0 {
		t.Fatalf("Versions after first upload: %v, %d versions, want 0", err, len(vs))
	}
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v2"), 2); err != nil {
		t.Fatalf("Upload v2: %v", err)
	}
	vs, err := p.Versions(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(vs) != 1 {
		t.Fatalf("Versions: got %d, want 1", len(vs))
	}
	if vs[0].Extra["versionId"] == "" {
		t.Fatalf("version node must carry Extra[versionId], got %+v", vs[0])
	}
	if vs[0].Name != "a.txt" || vs[0].Size != 2 {
		t.Fatalf("version node: %+v, want name a.txt size 2", vs[0])
	}
	if err := p.Restore(ctx, "a.txt", vs[0].Extra["versionId"]); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	rc, err := p.OpenRead(ctx, "a.txt")
	if err != nil {
		t.Fatalf("OpenRead after restore: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "v1" {
		t.Fatalf("content after restore: %q, want %q", got, "v1")
	}
	vs, err = p.Versions(ctx, "a.txt")
	if err != nil || len(vs) != 2 {
		t.Fatalf("Versions after restore: %v, %d versions, want 2", err, len(vs))
	}
	if err := p.Restore(ctx, "a.txt", "rev-nope"); err == nil {
		t.Fatal("Restore of an unknown revision must fail")
	}

	// copy_v2: the source stays, the destination has the same bytes.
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
		if string(got) != "v1" {
			t.Fatalf("OpenRead %s: %q, want %q", ref, got, "v1")
		}
	}
	if err := cp.Copy(ctx, "missing.txt", "c.txt"); err == nil {
		t.Fatal("Copy of a missing source must fail")
	}
}

// TestDropboxVersionsPaginatesPast100: list_revisions caps at 100
// per page — with 101 revisions Versions must follow has_more /
// before_rev and return all of them, oldest first.
func TestDropboxVersionsPaginatesPast100(t *testing.T) {
	p, srv := newTestProvider(t)
	defer srv.Close()
	ctx := t.Context()
	for i := 0; i < 102; i++ {
		if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v"), 1); err != nil {
			t.Fatalf("Upload %d: %v", i, err)
		}
	}
	vs, err := p.Versions(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if len(vs) != 101 {
		t.Fatalf("Versions: got %d, want 101 (100 on page 1, 1 on page 2)", len(vs))
	}
	seen := map[string]bool{}
	for _, v := range vs {
		if v.Extra["versionId"] == "" {
			t.Fatalf("version node must carry Extra[versionId], got %+v", v)
		}
		seen[v.Extra["versionId"]] = true
	}
	if len(seen) != 101 {
		t.Fatalf("Versions: %d distinct version ids, want 101 (pages must not repeat)", len(seen))
	}
	if vs[0].Extra["versionId"] != "rev-1" {
		t.Fatalf("Versions[0]: got %q, want rev-1 (oldest first)", vs[0].Extra["versionId"])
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
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/2/files/download" {
			time.Sleep(400 * time.Millisecond)
		}
		fs.handler(w, r)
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

// TestDropboxQuotaExpiredAccessTokenRefreshesAndRetries (2026-12-04,
// user log: "dropbox api 401: expired_access_token/"): the stored
// access token is dead, the refresh token is alive. Quota must
// refresh once and retry the call with the NEW token — not replay
// the stale Bearer it was built with (the old code baked the
// Authorization header into the request at build time, so the
// refreshed token never reached the retry and every call 401d
// again). The mock only accepts the refreshed token.
func TestDropboxQuotaExpiredAccessTokenRefreshesAndRetries(t *testing.T) {
	fs := newMockFS()
	fs.quotaRequireFresh = true
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "stale-token", Extra: map[string]string{
		"refresh_token": "test-refresh", "token_url": srv.URL + "/oauth2/token", "client_id": "x",
	}}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	used, total, err := qs.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota after refresh: %v (want the retry to carry the new token)", err)
	}
	if used != 123456789 || total != 2147483648 {
		t.Fatalf("Quota: got used=%d total=%d, want 123456789 / 2147483648", used, total)
	}
	if len(fs.quotaAuth) != 2 {
		t.Fatalf("Quota attempts: got %d, want 2 (stale, then refreshed)", len(fs.quotaAuth))
	}
	if fs.quotaAuth[0] != "Bearer stale-token" {
		t.Fatalf("first Quota attempt: got %q, want the stored stale token", fs.quotaAuth[0])
	}
	if fs.quotaAuth[1] != "Bearer new-access-token" {
		t.Fatalf("retry Quota attempt: got %q, want the refreshed token (a stale replay 401s again)", fs.quotaAuth[1])
	}
}

// TestDropboxQuotaRefreshFailureIsSessionExpired: the refresh token
// itself is dead (invalid_grant) — no retry can revive this mount,
// only a fresh login. The error must carry the typed
// storage.ErrSessionExpired marker so the app layer can flip the
// mount to "needs re-authorisation" instead of logging a 401 on
// every quota poll.
func TestDropboxQuotaRefreshFailureIsSessionExpired(t *testing.T) {
	fs := newMockFS()
	fs.quotaRequireFresh = true
	fs.tokenErr = "invalid_grant"
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "stale-token", Extra: map[string]string{
		"refresh_token": "dead-refresh", "token_url": srv.URL + "/oauth2/token", "client_id": "x",
	}}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	_, _, err = qs.Quota(t.Context())
	if err == nil {
		t.Fatal("Quota with a dead refresh token must fail")
	}
	if !errors.Is(err, storage.ErrSessionExpired) {
		t.Fatalf("Quota error: %v — want it to wrap storage.ErrSessionExpired (dead refresh token = re-authorise)", err)
	}
}

// TestDropboxQuotaNoRefreshTokenStill401s: a mount saved with only
// an access token (no refresh token) has nothing to refresh with —
// the 401 must reach the caller as a 401 (not a bogus refresh
// error), and the app layer maps it to "needs re-authorisation".
func TestDropboxQuotaNoRefreshTokenStill401s(t *testing.T) {
	fs := newMockFS()
	fs.quotaRequireFresh = true
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "stale-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	qs := any(p).(storage.QuotaSource)
	_, _, err = qs.Quota(t.Context())
	if err == nil {
		t.Fatal("Quota with a dead token and no refresher must fail")
	}
	if !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "expired_access_token") {
		t.Fatalf("Quota error: %v — want the live 401 expired_access_token, not a refresh error", err)
	}
	if errors.Is(err, storage.ErrSessionExpired) {
		t.Fatalf("Quota error: %v — a bare 401 without a refresh attempt must not claim the session is expired", err)
	}
}

// TestDropboxNodeNotDownloadable (v0.72.10): is_downloadable=false
// on a file marks NotDownloadable; folders (field absent) and
// downloadable files stay false.
func TestDropboxNodeNotDownloadable(t *testing.T) {
	no, yes := false, true
	cases := []struct {
		entry dbxEntry
		want  bool
	}{
		{dbxEntry{Tag: "file", Name: "a.txt", PathDisplay: "/a.txt", IsDownloadable: &no}, true},
		{dbxEntry{Tag: "file", Name: "b.txt", PathDisplay: "/b.txt", IsDownloadable: &yes}, false},
		{dbxEntry{Tag: "file", Name: "c.txt", PathDisplay: "/c.txt"}, false},
		{dbxEntry{Tag: "folder", Name: "d", PathDisplay: "/d", IsDownloadable: &no}, false},
	}
	for _, c := range cases {
		if got := c.entry.node().NotDownloadable; got != c.want {
			t.Errorf("%s: NotDownloadable=%v, want %v", c.entry.Name, got, c.want)
		}
	}
}

// TestDeltaDrainsPagesAndMarksDeleted (v0.72.73): Delta
// follows has_more to the end of the batch (a cursor advanced
// past unread pages would lose changes) and marks deleted
// entries with Extra["removed"], path intact.
func TestDeltaDrainsPagesAndMarksDeleted(t *testing.T) {
	fs := newMockFS()
	fs.deltaPages = map[string]map[string]any{
		"cur-1": {
			"entries": []any{map[string]any{
				".tag": "file", "name": "a.txt", "id": "id:a",
				"path_display": "/photos/a.txt", "path_lower": "/photos/a.txt",
				"size": 3, "server_modified": "2026-12-17T00:00:00Z",
			}},
			"cursor": "cur-2", "has_more": true,
		},
		"cur-2": {
			"entries": []any{map[string]any{
				".tag": "deleted", "name": "b.txt", "id": "id:b",
				"path_display": "/photos/b.txt", "path_lower": "/photos/b.txt",
			}},
			"cursor": "cur-3", "has_more": false,
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	changes, cursor, err := p.Delta(t.Context(), "cur-1")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "cur-3" || len(changes) != 2 {
		t.Fatalf("cursor=%q changes=%d, want cur-3/2 (both pages drained)", cursor, len(changes))
	}
	if changes[0].Path != "/photos/a.txt" || changes[0].Extra["removed"] == "true" {
		t.Fatalf("live change = %+v", changes[0])
	}
	if changes[1].Extra["removed"] != "true" || changes[1].Path != "/photos/b.txt" {
		t.Fatalf("deleted change = %+v, want removed marker + path", changes[1])
	}
}

// TestDropboxListRecursivePagedHook: the page hook runs
// between list_folder cursor pages (so the sync scan can
// hold the listing at the pause gate mid-pagination), a
// hook error aborts the listing unwrapped, and plain
// ListRecursive (nil hook) returns the same subtree.
func TestDropboxListRecursivePagedHook(t *testing.T) {
	fs := newMockFS()
	fs.listPageSize = 2
	for i := 0; i < 5; i++ {
		fs.files[fmt.Sprintf("/f%d.txt", i)] = []byte("x")
	}
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	defer srv.Close()
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	ctx := context.Background()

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
