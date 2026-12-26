// SPDX-License-Identifier: MPL-2.0
package pcloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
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

// mockPcloud is an in-memory pCloud API for tests. All endpoints
// are GET with query parameters (except /uploadfile, which is a
// multipart POST); errors are HTTP 200 with {"result": N}.
type mockEntry struct {
	id       int64
	name     string
	isFolder bool
	parentID int64
	size     int64
	content  []byte
	modified string
	// trashed models pCloud's Trash: Delete marks the entry
	// (and, for a folder, its descendants) instead of removing
	// it, so ListTrash / RestoreTrash / DeleteTrashForever can
	// be tested end to end. origParentID is where the entry
	// lived before deletion (the API's origparentfolderid);
	// parentID is where it sits in the trash (0 = trash root,
	// or the trashed parent folder for entries deleted with
	// their folder).
	trashed      bool
	origParentID int64
}

type mockPcloud struct {
	mu        sync.Mutex
	entries   map[int64]*mockEntry
	nextID    int64
	validTok  string
	quota     int64
	usedQuota int64
	// links tracks public links by fileid (linkid), so
	// RevokeShare can find and delete them (v0.22.0).
	links map[int64]int64
	// failUserinfo makes /userinfo return a non-zero result (used
	// to simulate "this data center does not serve this account").
	failUserinfo bool
	// failUpload makes /uploadfile return a non-zero result (used
	// to check that Upload propagates upload errors).
	failUpload bool
	// failListPublinks makes /listpublinks return a non-zero
	// result (used to check that ListShares propagates list
	// errors instead of an empty list).
	failListPublinks bool
	// directHost is the host getfilelink advertises (the test
	// server's own host, so the link is fetchable).
	directHost string
	// seenRange records the last Range header the direct link
	// received (Phase 3); ignoreRange makes /d/ answer 200 with
	// the whole file even when a Range was sent, so the driver
	// must reject the response instead of streaming byte 0.
	seenRange   string
	ignoreRange bool
	// lastUploadMtime is the mtime query param of the last
	// /uploadfile call ("" = absent, v0.72.56).
	lastUploadMtime string
	// thumbResult scripts /getthumblink: 0 = link, else that
	// pCloud result code (1014 cannot, 3001 failed).
	thumbResult int
	thumbSize   string
}

func newMockPcloud() *mockPcloud {
	return &mockPcloud{
		entries:   map[int64]*mockEntry{},
		links:     map[int64]int64{},
		validTok:  "test-token",
		quota:     20_000_000_000,
		usedQuota: 5_000_000_000,
	}
}

func (m *mockPcloud) addEntry(name string, isFolder bool, parentID int64, content []byte) *mockEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	e := &mockEntry{
		id: m.nextID, name: name, isFolder: isFolder, parentID: parentID,
		size: int64(len(content)), content: content,
		modified: "2026-11-25T00:00:00Z",
	}
	m.entries[e.id] = e
	return e
}

func (m *mockPcloud) metaJSON(e *mockEntry) map[string]any {
	v := map[string]any{
		"name": e.name, "isfolder": e.isFolder, "size": e.size,
		"modified": e.modified,
		// v0.22.0: pCloud listfolder metadata carries both.
		"created":  "Tue, 20 Jan 2026 03:04:05 +0000",
		"isshared": !e.isFolder,
		// Trash fields (live entries carry the zero values):
		// the API's own id ("f123" / "d456"), where the entry
		// sits in the trash, where it lived before deletion,
		// and whether it is deleted.
		"parentfolderid":     e.parentID,
		"origparentfolderid": e.origParentID,
		"isdeleted":          e.trashed,
	}
	if e.isFolder {
		v["folderid"] = e.id
		v["id"] = "d" + strconv.FormatInt(e.id, 10)
	} else {
		v["fileid"] = e.id
		v["id"] = "f" + strconv.FormatInt(e.id, 10)
	}
	return v
}

// pathOf returns a folder's display path ("/Photos") by walking
// its live ancestors; "" when the folder is gone or trashed.
// Caller holds m.mu.
func (m *mockPcloud) pathOf(folderID int64) string {
	if folderID == 0 {
		return "/"
	}
	var parts []string
	cur, ok := m.entries[folderID]
	if !ok || cur.trashed || !cur.isFolder {
		return ""
	}
	for cur.parentID != 0 {
		parent, ok := m.entries[cur.parentID]
		if !ok || parent.trashed {
			return ""
		}
		parts = append([]string{parent.name}, parts...)
		cur = parent
	}
	parts = append(parts, m.entries[folderID].name)
	return "/" + strings.Join(parts, "/")
}

// trashChildren lists the trashed entries sitting directly in
// a trash folder (0 = trash root), by name. Caller holds m.mu.
func (m *mockPcloud) trashChildren(parentID int64) []*mockEntry {
	var out []*mockEntry
	for _, e := range m.entries {
		if e.trashed && e.parentID == parentID {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// trashEntry moves a live entry to the trash (what deletefile /
// deletefolder do): the entry keeps its contents, records
// where it lived, and sits at the trash root unless its parent
// is itself trashed — then it stays inside that parent. A
// folder takes its descendants with it. Caller holds m.mu.
func (m *mockPcloud) trashEntry(id int64) {
	e, ok := m.entries[id]
	if !ok || e.trashed {
		return
	}
	e.trashed = true
	e.origParentID = e.parentID
	if e.parentID != 0 {
		if parent, ok := m.entries[e.parentID]; ok && parent.trashed {
			// Stays inside the trashed parent.
		} else {
			e.parentID = 0
		}
	}
	if e.isFolder {
		for _, c := range m.entries {
			if c.parentID == id {
				m.trashEntry(c.id)
			}
		}
	}
}

// restoreDest is the mock of /trash_restorepath: the nearest
// live ancestor of the entry's original parent, or 0 (the
// root) when every ancestor is gone. Caller holds m.mu.
func (m *mockPcloud) restoreDest(e *mockEntry) int64 {
	pid := e.origParentID
	for pid != 0 {
		parent, ok := m.entries[pid]
		if !ok {
			return 0
		}
		if parent.trashed {
			pid = parent.origParentID
			continue
		}
		return pid
	}
	return 0
}

// untrashEntry brings a trashed entry back to the live tree at
// dest (a folder brings its descendants with it). Caller
// holds m.mu.
func (m *mockPcloud) untrashEntry(e *mockEntry, dest int64) {
	e.trashed = false
	e.parentID = dest
	e.origParentID = 0
	if e.isFolder {
		for _, c := range m.entries {
			if c.parentID == e.id && c.trashed {
				m.untrashEntry(c, e.id)
			}
		}
	}
}

func (m *mockPcloud) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockPcloud) writeErr(w http.ResponseWriter, result int, msg string) {
	m.writeJSON(w, map[string]any{"result": result, "error": msg})
}

func (m *mockPcloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The direct download link (/d/<id>) is unauthenticated —
	// the link itself is the credential, as in production.
	if !strings.HasPrefix(r.URL.Path, "/d/") && r.Header.Get("Authorization") != "Bearer "+m.validTok {
		m.writeErr(w, 1000, "Log in required.")
		return
	}
	p := r.URL.Path
	switch {
	case p == "/userinfo" && r.Method == http.MethodGet:
		if m.failUserinfo {
			m.writeErr(w, 5001, "internal error")
			return
		}
		m.writeJSON(w, map[string]any{
			"result": 0, "quota": m.quota, "usedquota": m.usedQuota,
			"locationid": 1, "email": "test@pcloud.test",
		})
	case p == "/listfolder" && r.Method == http.MethodGet:
		m.handleList(w, r)
	case p == "/createfolder" && r.Method == http.MethodGet:
		m.handleMkdir(w, r)
	case p == "/uploadfile" && r.Method == http.MethodPost:
		m.handleUpload(w, r)
	case p == "/getfilelink" && r.Method == http.MethodGet:
		m.handleGetFileLink(w, r)
	case p == "/getthumblink" && r.Method == http.MethodGet:
		m.handleGetThumbLink(w, r)
	case strings.HasPrefix(p, "/d/") && r.Method == http.MethodGet:
		m.handleDirect(w, r)
	case p == "/deletefile" && r.Method == http.MethodGet:
		m.handleDelete(w, r, false)
	case p == "/deletefolder" && r.Method == http.MethodGet:
		m.handleDelete(w, r, true)
	case p == "/trash_list" && r.Method == http.MethodGet:
		m.handleTrashList(w, r)
	case p == "/trash_restorepath" && r.Method == http.MethodGet:
		m.handleTrashRestorePath(w, r)
	case p == "/trash_restore" && r.Method == http.MethodGet:
		m.handleTrashRestore(w, r)
	case p == "/renamefile" && r.Method == http.MethodGet:
		m.handleRename(w, r, false)
	case p == "/renamefolder" && r.Method == http.MethodGet:
		m.handleRename(w, r, true)
	case p == "/movefile" && r.Method == http.MethodGet:
		m.handleMove(w, r, false)
	case p == "/movefolder" && r.Method == http.MethodGet:
		m.handleMove(w, r, true)
	case p == "/search" && r.Method == http.MethodGet:
		m.handleSearch(w, r)
	case p == "/stat" && r.Method == http.MethodGet:
		m.handleStat(w, r)
	case p == "/getfilepublink" && r.Method == http.MethodGet:
		m.handleShare(w, r)
	case p == "/listpublinks" && r.Method == http.MethodGet:
		m.handleListPublinks(w, r)
	case p == "/deletepublink" && r.Method == http.MethodGet:
		m.handleDeletePublink(w, r)
	default:
		m.writeErr(w, 2000, "mock: no such route "+p)
	}
}

func (m *mockPcloud) children(parentID int64) []*mockEntry {
	var out []*mockEntry
	for _, e := range m.entries {
		if e.parentID == parentID && !e.trashed {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

func (m *mockPcloud) handleList(w http.ResponseWriter, r *http.Request) {
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	m.mu.Lock()
	defer m.mu.Unlock()
	var contents []map[string]any
	for _, e := range m.children(folderID) {
		contents = append(contents, m.metaJSON(e))
	}
	m.writeJSON(w, map[string]any{
		"result": 0,
		"metadata": map[string]any{
			"name": "root", "isfolder": true, "folderid": folderID,
			"path":     m.pathOf(folderID),
			"contents": contents,
		},
	})
}

func (m *mockPcloud) handleMkdir(w http.ResponseWriter, r *http.Request) {
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	name := r.URL.Query().Get("name")
	m.mu.Lock()
	for _, e := range m.children(folderID) {
		if e.name == name && e.isFolder {
			m.mu.Unlock()
			m.writeErr(w, 2004, "File or folder already exists.")
			return
		}
	}
	m.mu.Unlock()
	e := m.addEntry(name, true, folderID, nil)
	m.writeJSON(w, map[string]any{"result": 0, "metadata": m.metaJSON(e)})
}

func (m *mockPcloud) handleUpload(w http.ResponseWriter, r *http.Request) {
	if m.failUpload {
		m.writeErr(w, 2000, "simulated upload failure")
		return
	}
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	// The driver promises an exact Content-Length (no chunked
	// encoding): verify it against the bytes actually received.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		m.writeErr(w, 2000, "read body: "+err.Error())
		return
	}
	if r.ContentLength > 0 && int64(len(body)) != r.ContentLength {
		m.writeErr(w, 2000, fmt.Sprintf("Content-Length %d but got %d bytes", r.ContentLength, len(body)))
		return
	}
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		m.writeErr(w, 2000, "bad content-type: "+err.Error())
		return
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var name string
	var content []byte
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			m.writeErr(w, 2000, "bad multipart: "+err.Error())
			return
		}
		if part.FormName() == "file" {
			name = part.FileName()
			content, _ = io.ReadAll(part)
		}
	}
	if name == "" {
		m.writeErr(w, 2000, "no file part")
		return
	}
	e := m.addEntry(name, false, folderID, content)
	m.mu.Lock()
	m.lastUploadMtime = r.URL.Query().Get("mtime")
	mtime := m.lastUploadMtime
	m.mu.Unlock()
	if mtime != "" {
		if sec, err := strconv.ParseInt(mtime, 10, 64); err == nil {
			e.modified = time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
	}
	m.writeJSON(w, map[string]any{
		"result":   0,
		"metadata": []map[string]any{m.metaJSON(e)},
	})
}

func (m *mockPcloud) handleGetFileLink(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	m.mu.Lock()
	_, ok := m.entries[fileID]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, 2005, "File not found.")
		return
	}
	m.writeJSON(w, map[string]any{
		"result": 0,
		"hosts":  []string{m.directHost},
		"path":   fmt.Sprintf("/d/%d", fileID),
	})
}

func (m *mockPcloud) handleDirect(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/d/"), 10, 64)
	m.mu.Lock()
	e, ok := m.entries[id]
	if rg := r.Header.Get("Range"); rg != "" {
		m.seenRange = rg
	}
	ignore := m.ignoreRange
	m.mu.Unlock()
	if !ok || e.isFolder {
		m.writeErr(w, 2005, "File not found.")
		return
	}
	if rg := r.Header.Get("Range"); rg != "" && !ignore {
		var start, end int64
		if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &start, &end); err != nil || start < 0 || end < start || end >= int64(len(e.content)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(e.content)))
		w.Header().Set("Content-Length", strconv.Itoa(int(end-start+1)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(e.content[start : end+1])
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(e.content)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(e.content)
}

func (m *mockPcloud) handleDelete(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id int64
	if isFolder {
		id, _ = strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	} else {
		id, _ = strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.isFolder != isFolder {
		m.writeErr(w, 2005, "File or folder not found.")
		return
	}
	if e.trashed {
		// Already in the trash: deletefile / deletefolder
		// removes it for good (what DeleteTrashForever does).
		if isFolder {
			var del func(pid int64)
			del = func(pid int64) {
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
		m.writeJSON(w, map[string]any{"result": 0})
		return
	}
	// A live entry goes to the trash (pCloud's default).
	m.trashEntry(id)
	m.writeJSON(w, map[string]any{"result": 0})
}

// handleTrashList serves GET /trash_list: the contents of a
// trash folder (0 = trash root), top-level only unless
// recursive=1.
func (m *mockPcloud) handleTrashList(w http.ResponseWriter, r *http.Request) {
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	recursive := r.URL.Query().Get("recursive") != ""
	m.mu.Lock()
	defer m.mu.Unlock()
	var contents []map[string]any
	var walk func(pid int64)
	walk = func(pid int64) {
		for _, e := range m.trashChildren(pid) {
			contents = append(contents, m.metaJSON(e))
			if recursive && e.isFolder {
				walk(e.id)
			}
		}
	}
	walk(folderID)
	name := "/"
	if folderID != 0 {
		if e, ok := m.entries[folderID]; ok {
			name = e.name
		}
	}
	m.writeJSON(w, map[string]any{
		"result": 0,
		"metadata": map[string]any{
			"name": name, "isfolder": true, "folderid": folderID,
			"path": m.pathOf(folderID), "contents": contents,
		},
	})
}

// handleTrashRestorePath serves GET /trash_restorepath: where
// a restore would land (nearest live ancestor of the original
// parent, or the root).
func (m *mockPcloud) handleTrashRestorePath(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	var id int64
	isFolder := folderID != 0
	if isFolder {
		id = folderID
	} else {
		id = fileID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.isFolder != isFolder || !e.trashed {
		m.writeErr(w, 2009, "File not found.")
		return
	}
	dest := m.restoreDest(e)
	destName := "The destination folder"
	if dest == 0 {
		destName = "root"
	} else if d, ok := m.entries[dest]; ok {
		destName = d.name
	}
	m.writeJSON(w, map[string]any{
		"result":   0,
		"metadata": m.metaJSON(e),
		"destination": map[string]any{
			"name": destName, "folderid": dest,
			"isfolder": true, "ismine": true,
		},
	})
}

// handleTrashRestore serves GET /trash_restore: restores one
// trashed file or folder, to restoreto= when given, else to
// the destination /trash_restorepath would calculate.
func (m *mockPcloud) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	folderID, _ := strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	var id int64
	isFolder := folderID != 0
	if isFolder {
		id = folderID
	} else {
		id = fileID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.isFolder != isFolder || !e.trashed {
		m.writeErr(w, 2009, "File not found.")
		return
	}
	dest := m.restoreDest(e)
	if v := r.URL.Query().Get("restoreto"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			dest = n
		}
	}
	m.untrashEntry(e, dest)
	m.writeJSON(w, map[string]any{"result": 0, "metadata": m.metaJSON(e)})
}

func (m *mockPcloud) handleRename(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id int64
	if isFolder {
		id, _ = strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	} else {
		id, _ = strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	}
	name := r.URL.Query().Get("toname")
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.isFolder != isFolder {
		m.writeErr(w, 2005, "File or folder not found.")
		return
	}
	e.name = name
	m.writeJSON(w, map[string]any{"result": 0, "metadata": m.metaJSON(e)})
}

func (m *mockPcloud) handleMove(w http.ResponseWriter, r *http.Request, isFolder bool) {
	var id int64
	if isFolder {
		id, _ = strconv.ParseInt(r.URL.Query().Get("folderid"), 10, 64)
	} else {
		id, _ = strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	}
	toFolderID, _ := strconv.ParseInt(r.URL.Query().Get("tofolderid"), 10, 64)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok || e.isFolder != isFolder {
		m.writeErr(w, 2005, "File or folder not found.")
		return
	}
	e.parentID = toFolderID
	m.writeJSON(w, map[string]any{"result": 0, "metadata": m.metaJSON(e)})
}

func (m *mockPcloud) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(r.URL.Query().Get("query"))
	m.mu.Lock()
	defer m.mu.Unlock()
	var entries []map[string]any
	for _, e := range m.entries {
		if e.isFolder || e.trashed || !strings.Contains(strings.ToLower(e.name), q) {
			continue
		}
		v := m.metaJSON(e)
		// Build the full path from the ancestors.
		var parts []string
		cur := e
		for cur.parentID != 0 {
			if parent, ok := m.entries[cur.parentID]; ok {
				parts = append([]string{parent.name}, parts...)
				cur = parent
			} else {
				break
			}
		}
		parts = append(parts, e.name)
		v["path"] = "/" + strings.Join(parts, "/")
		entries = append(entries, v)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i]["name"].(string) < entries[j]["name"].(string) })
	m.writeJSON(w, map[string]any{"result": 0, "entries": entries})
}

func (m *mockPcloud) handleStat(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	m.mu.Lock()
	e, ok := m.entries[id]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, 2005, "File not found.")
		return
	}
	m.writeJSON(w, map[string]any{"result": 0, "metadata": m.metaJSON(e)})
}

func (m *mockPcloud) handleShare(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	m.mu.Lock()
	_, ok := m.entries[fileID]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, 2005, "File not found.")
		return
	}
	m.mu.Lock()
	m.links[fileID] = 1000 + fileID
	m.mu.Unlock()
	m.writeJSON(w, map[string]any{
		"result": 0, "link": fmt.Sprintf("https://pcloud.test/l/%d", fileID),
		"linkid": 1000 + fileID,
	})
}

// handleListPublinks answers RevokeShare's lookup and
// ListShares: every live public link with the metadata of the
// file it points at (name + folder flag included, so ListShares
// can fill the item without a second call).
func (m *mockPcloud) handleListPublinks(w http.ResponseWriter, r *http.Request) {
	if m.failListPublinks {
		m.writeErr(w, 5000, "Internal error.")
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var publinks []map[string]any
	for fileID, linkID := range m.links {
		meta := map[string]any{"fileid": fileID, "isfolder": false}
		if e, ok := m.entries[fileID]; ok {
			meta["name"] = e.name
			meta["isfolder"] = e.isFolder
			if e.isFolder {
				meta["folderid"] = e.id
				delete(meta, "fileid")
			}
		}
		publinks = append(publinks, map[string]any{
			"linkid":   linkID,
			"link":     fmt.Sprintf("https://pcloud.test/l/%d", fileID),
			"metadata": meta,
		})
	}
	if publinks == nil {
		publinks = []map[string]any{}
	}
	m.writeJSON(w, map[string]any{"result": 0, "publinks": publinks})
}

// handleDeletePublink answers deletepublink?linkid=: it removes
// the link with that id, or errors when there is none.
func (m *mockPcloud) handleDeletePublink(w http.ResponseWriter, r *http.Request) {
	linkID, _ := strconv.ParseInt(r.URL.Query().Get("linkid"), 10, 64)
	m.mu.Lock()
	defer m.mu.Unlock()
	for fileID, id := range m.links {
		if id == linkID {
			delete(m.links, fileID)
			m.writeJSON(w, map[string]any{"result": 0})
			return
		}
	}
	m.writeErr(w, 2005, "Public link not found.")
}

// --- tests ---

func newTestProvider(t *testing.T, mock *mockPcloud) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	mock.directHost = srv.URL
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{"api_base": srv.URL},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv
}

func TestContract(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	contracttest.Run(t, func() (storage.Provider, error) { return p, nil })
}

// TestPcloudRenameDelete (P0-4): Rename and Delete had no direct
// mock call — they only ran inside the shared contract suite
// (contracttest.Run), so a grep for p.Rename/p.Delete in this file
// found nothing and the verification matrix marked both ❌. (Stat
// and Mkdir already have direct calls: TestPcloudListShares and
// TestPcloudMkdirExisting.) This test pins Rename/Delete directly,
// with each state change verified through Stat afterwards.
func TestPcloudRenameDelete(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()

	if err := p.Mkdir(ctx, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := p.Upload(ctx, "docs/a.txt", strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// Same-folder file rename.
	if err := p.Rename(ctx, "docs/a.txt", "docs/b.txt"); err != nil {
		t.Fatalf("Rename same folder: %v", err)
	}
	if _, err := p.Stat(ctx, "docs/a.txt"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat old name after rename: err=%v, want ErrNotFound", err)
	}
	if n, err := p.Stat(ctx, "docs/b.txt"); err != nil || n.Size != 5 {
		t.Fatalf("Stat after rename: %+v, %v", n, err)
	}
	// Cross-folder move (rename + movefile).
	if err := p.Mkdir(ctx, "archive"); err != nil {
		t.Fatalf("Mkdir archive: %v", err)
	}
	if err := p.Rename(ctx, "docs/b.txt", "archive/b.txt"); err != nil {
		t.Fatalf("Rename across folders: %v", err)
	}
	if n, err := p.Stat(ctx, "archive/b.txt"); err != nil || n.Size != 5 {
		t.Fatalf("Stat after move: %+v, %v", n, err)
	}
	// Folder rename.
	if err := p.Mkdir(ctx, "docs/sub"); err != nil {
		t.Fatalf("Mkdir nested: %v", err)
	}
	if err := p.Rename(ctx, "docs/sub", "docs/sub2"); err != nil {
		t.Fatalf("Rename folder: %v", err)
	}
	if n, err := p.Stat(ctx, "docs/sub2"); err != nil || !n.IsDir {
		t.Fatalf("Stat renamed folder: %+v, %v", n, err)
	}
	// Invalid renames must fail: missing source, same name.
	if err := p.Rename(ctx, "docs/nope.txt", "docs/x.txt"); err == nil {
		t.Fatal("Rename of a missing source must fail")
	}
	if err := p.Rename(ctx, "archive/b.txt", "archive/b.txt"); err == nil {
		t.Fatal("Rename to the same name must fail")
	}
	// Delete: file, then a folder with a child (recursive).
	if _, err := p.Upload(ctx, "docs/sub2/inner.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatalf("Upload into renamed folder: %v", err)
	}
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
	// Delete of a missing path, and of the root, must fail.
	if err := p.Delete(ctx, "docs/sub2"); err == nil {
		t.Fatal("Delete of a missing path must fail")
	}
	if err := p.Delete(ctx, ""); err == nil {
		t.Fatal("Delete of the root must fail")
	}
}

// TestPcloudTrash (v0.68.0): Delete moves to the trash
// (/trash_list lists it, with the original path rebuilt from
// origparentfolderid), RestoreTrash brings it back in place
// (or to the root when its parent is gone, via
// /trash_restorepath + /trash_restore), and
// DeleteTrashForever removes it for good with the same
// /deletefile / /deletefolder calls Delete uses — on a
// trashed entry they permanently remove it instead of moving
// it anywhere.
func TestPcloudTrash(t *testing.T) {
	mock := newMockPcloud()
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
	// original path rebuilt from origparentfolderid, and refs
	// are the pCloud id refs ("f123"), not display paths.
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
	if !strings.HasPrefix(a.Ref, "f") {
		t.Fatalf("a.jpg trash item: Ref %q, want a pCloud id ref (f...)", a.Ref)
	}
	if a.DeletedAt.IsZero() {
		t.Fatalf("a.jpg trash item: DeletedAt must be set (last-modified time)")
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
			if !strings.HasPrefix(it.Ref, "d") {
				t.Fatalf("gone trash item: Ref %q, want a pCloud id ref (d...)", it.Ref)
			}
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

	// Restoring a live item fails (the restore-path probe
	// answers "not found"), and so does permanently deleting
	// an id that is not in the trash at all.
	if _, err := p.RestoreTrash(ctx, a.Ref); err == nil {
		t.Fatalf("RestoreTrash of a live item: want an error")
	}
	if err := p.DeleteTrashForever(ctx, "f99999"); err == nil {
		t.Fatalf("DeleteTrashForever of an unknown id: want an error")
	}
}

func TestPcloudUploadSmall(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	content := []byte("hello pcloud\n")
	node, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if node.Ref != "hello.txt" || node.Size != int64(len(content)) {
		t.Fatalf("node: got %+v", node)
	}
	rc, err := p.OpenRead(t.Context(), "hello.txt")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, content) {
		t.Fatalf("round-trip mismatch")
	}
}

// A failed small-file upload must surface the error instead of
// returning a zero node with a nil error (ineffassign caught a
// shadowed err that dropped it).
func TestPcloudUploadSmallError(t *testing.T) {
	mock := newMockPcloud()
	mock.failUpload = true
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	content := []byte("hello pcloud\n")
	if _, err := p.Upload(t.Context(), "hello.txt", bytes.NewReader(content), int64(len(content))); err == nil {
		t.Fatalf("Upload: got nil error, want upload failure")
	}
}

// nonSeeker hides io.ReadSeeker so the driver must take the
// spool path for a large upload.
type nonSeeker struct{ r io.Reader }

func (n nonSeeker) Read(p []byte) (int, error) { return n.r.Read(p) }

func TestPcloudUploadLargeSeekable(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// 25 MiB through a bytes.Reader (a ReadSeeker): the driver
	// streams it with an exact Content-Length, no spool.
	size := int64(25 << 20)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	node, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("Upload large seekable: %v", err)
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
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("large seekable round-trip mismatch (%d bytes, err %v)", len(got), err)
	}
}

func TestPcloudUploadLargeSpooled(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	// 25 MiB through a non-seekable reader: the driver spools to
	// a temp file, then streams with an exact Content-Length.
	size := int64(25 << 20)
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i % 251)
	}
	node, err := p.Upload(t.Context(), "big2.bin", nonSeeker{r: bytes.NewReader(content)}, size)
	if err != nil {
		t.Fatalf("Upload large spooled: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	rc, err := p.OpenRead(t.Context(), "big2.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("large spooled round-trip mismatch (%d bytes, err %v)", len(got), err)
	}
}

func TestPcloudQuota(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	used, total, err := p.Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 5_000_000_000 || total != 20_000_000_000 {
		t.Fatalf("Quota: got (%d, %d), want (5000000000, 20000000000)", used, total)
	}
}

// TestPcloudOpenReadRange (Phase 3): the getfilelink direct
// URL must receive exactly `Range: bytes=<offset>-<end>`,
// answer 206 with that slice, and the driver must reject a 200
// (Range ignored) instead of streaming byte 0 as offset.
func TestPcloudOpenReadRange(t *testing.T) {
	mock := newMockPcloud()
	content := make([]byte, 64)
	for i := range content {
		content[i] = byte(i)
	}
	mock.addEntry("range.bin", false, 0, content)
	mock.addEntry("dir", true, 0, nil)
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
		t.Fatalf("middle: got %d bytes %v, want content[10:30]", len(got), got[:min(8, len(got))])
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

func TestPcloudDirectURL(t *testing.T) {
	mock := newMockPcloud()
	mock.addEntry("video.mp4", false, 0, []byte("video-bytes"))
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	link, err := p.DirectURL(t.Context(), "video.mp4")
	if err != nil {
		t.Fatalf("DirectURL: %v", err)
	}
	// The link must be fetchable (it is the preview streaming
	// path) and return exactly the file's bytes.
	resp, err := http.Get(link)
	if err != nil {
		t.Fatalf("GET direct link: %v", err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(got, []byte("video-bytes")) {
		t.Fatalf("direct link content mismatch: %q", got)
	}
}

func TestPcloudShareRevoke(t *testing.T) {
	mock := newMockPcloud()
	mock.addEntry("shared.pdf", false, 0, []byte("pdf"))
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	info, err := p.Share(ctx, "shared.pdf")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	if info.URL != "https://pcloud.test/l/1" {
		t.Fatalf("Share: got %q, want https://pcloud.test/l/1", info.URL)
	}
	if !info.ExpiresAt.IsZero() {
		t.Fatalf("Share ExpiresAt=%v (pCloud links have no expiry)", info.ExpiresAt)
	}
	// v0.22.0: created and isshared flow into the node.
	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 1 || nodes[0].CreatedAt != "2026-01-20T03:04:05Z" || !nodes[0].Shared {
		t.Fatalf("List node: got %+v, want CreatedAt=2026-01-20T03:04:05Z Shared=true", nodes)
	}
	// RevokeShare finds the link by fileid in listpublinks and
	// deletes it by linkid; a second revoke finds nothing, which
	// is success, not an error.
	if err := p.RevokeShare(ctx, "shared.pdf"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	if len(mock.links) != 0 {
		t.Fatalf("RevokeShare left links behind: %v", mock.links)
	}
	if err := p.RevokeShare(ctx, "shared.pdf"); err != nil {
		t.Fatalf("RevokeShare again: %v", err)
	}
}

// TestPcloudListShares: /listpublinks lists every public link
// (v0.26.0, share page) — a shared file and a shared folder,
// but not the unshared file. Refs are the metadata ids ("f1" /
// "d2"): listpublinks reports no path, and resolve()
// understands the id form, so the share page can pass them back
// to RevokeShare or Browse. pCloud links carry no expiry, so
// ExpiresAt stays zero.
func TestPcloudListShares(t *testing.T) {
	mock := newMockPcloud()
	mock.addEntry("shared.pdf", false, 0, []byte("pdf"))
	mock.addEntry("album", true, 0, nil)
	mock.addEntry("inner.txt", false, 2, []byte("txt"))
	mock.addEntry("notes.txt", false, 0, []byte("txt"))
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	ctx := t.Context()
	if _, err := p.Share(ctx, "shared.pdf"); err != nil {
		t.Fatalf("Share: %v", err)
	}
	// The driver cannot share a folder (getfilepublink only), so
	// the folder link is seeded the way a pre-existing account
	// link would arrive: straight into the mock's link table.
	mock.mu.Lock()
	mock.links[2] = 1002
	mock.mu.Unlock()
	items, err := p.ListShares(ctx)
	if err != nil {
		t.Fatalf("ListShares: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListShares: got %d items, want 2 (shared file + shared folder, not the unshared notes.txt)", len(items))
	}
	byRef := map[string]storage.SharedItem{}
	for _, it := range items {
		byRef[it.Ref] = it
	}
	f := byRef["f1"]
	if f.Name != "shared.pdf" || f.URL != "https://pcloud.test/l/1" || f.IsDir {
		t.Fatalf("shared.pdf item: got %+v", f)
	}
	if !f.ExpiresAt.IsZero() {
		t.Fatalf("shared.pdf ExpiresAt: got %v, want zero (pCloud links have no expiry)", f.ExpiresAt)
	}
	d := byRef["d2"]
	if d.Name != "album" || d.URL != "https://pcloud.test/l/2" || !d.IsDir {
		t.Fatalf("album item: got %+v", d)
	}
	if !d.ExpiresAt.IsZero() {
		t.Fatalf("album ExpiresAt: got %v, want zero (pCloud links have no expiry)", d.ExpiresAt)
	}
	// The id refs resolve back: Stat on "f1" finds the file,
	// Browse on "d2" lists the folder, and a path under an id
	// ref ("d2/inner.txt") walks from that folder.
	if n, err := p.Stat(ctx, "f1"); err != nil || n.Name != "shared.pdf" {
		t.Fatalf("Stat(f1): got %+v, %v", n, err)
	}
	nodes, err := p.List(ctx, "d2")
	if err != nil {
		t.Fatalf("List(d2): %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "inner.txt" {
		t.Fatalf("List(d2): got %v, want [inner.txt]", nodes)
	}
	if n, err := p.Stat(ctx, "d2/inner.txt"); err != nil || n.Name != "inner.txt" {
		t.Fatalf("Stat(d2/inner.txt): got %+v, %v", n, err)
	}
}

// TestPcloudListSharesFailure: a failing listpublinks must fail
// the list, not return an empty list as if nothing were shared.
func TestPcloudListSharesFailure(t *testing.T) {
	mock := newMockPcloud()
	mock.failListPublinks = true
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if _, err := p.ListShares(t.Context()); err == nil {
		t.Fatal("ListShares with a failing listpublinks must fail")
	}
}

func TestPcloudSearch(t *testing.T) {
	mock := newMockPcloud()
	mock.addEntry("report.pdf", false, 0, []byte("pdf"))
	mock.addEntry("notes.txt", false, 0, []byte("txt"))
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

func TestPcloudMkdirExisting(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if err := p.Mkdir(t.Context(), "dup"); err != nil {
		t.Fatalf("Mkdir 1: %v", err)
	}
	// The mock returns result 2004 ("already exists"); the driver
	// re-resolves and succeeds instead of surfacing the error.
	if err := p.Mkdir(t.Context(), "dup"); err != nil {
		t.Fatalf("Mkdir existing: %v", err)
	}
}

func TestPcloudRegionProbe(t *testing.T) {
	// The "US" mock fails userinfo (this account is not served
	// there); the "EU" mock answers. The driver must probe in
	// order and settle on the working host.
	usMock := newMockPcloud()
	usMock.failUserinfo = true
	usSrv := httptest.NewServer(usMock)
	defer usSrv.Close()
	euMock := newMockPcloud()
	euSrv := httptest.NewServer(euMock)
	defer euSrv.Close()
	euMock.directHost = euSrv.URL
	p, err := New(storage.Config{
		Token: "test-token",
		Extra: map[string]string{"probe_hosts": usSrv.URL + "," + euSrv.URL},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Quota goes through apiBase, which probes US then EU.
	used, total, err := p.(*Provider).Quota(t.Context())
	if err != nil {
		t.Fatalf("Quota after probe: %v", err)
	}
	if used != 5_000_000_000 || total != 20_000_000_000 {
		t.Fatalf("Quota: got (%d, %d)", used, total)
	}
}

func TestParseModified(t *testing.T) {
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2026-11-25T00:00:00Z", time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)},
		{"Tue, 25 Nov 2026 00:00:00 +0000", time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)},
		{"not-a-date", time.Time{}},
		{"", time.Time{}},
	}
	for _, c := range cases {
		if got := parseModified(c.in); !got.Equal(c.want) {
			t.Fatalf("parseModified(%q): got %v, want %v", c.in, got, c.want)
		}
	}
}

// TestPcloudUploadPreservesModTime (v0.72.56): a source mtime
// in the context rides uploadfile's mtime param (unix seconds)
// and metadata.modified reads it back as node ModTime. No
// mtime in context = no param, ModTime = the server's modified.
func TestPcloudUploadPreservesModTime(t *testing.T) {
	mock := newMockPcloud()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	src := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	ctx := storage.WithUploadModTime(t.Context(), src)
	node, err := p.Upload(ctx, "old.txt", strings.NewReader("hello"), 5)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if want := strconv.FormatInt(src.Unix(), 10); mock.lastUploadMtime != want {
		t.Fatalf("mtime param: got %q, want %q (unix seconds)", mock.lastUploadMtime, want)
	}
	if !node.ModTime.Equal(src) {
		t.Fatalf("node.ModTime: got %v, want %v", node.ModTime, src)
	}
	if st, err := p.Stat(t.Context(), "old.txt"); err != nil || !st.ModTime.Equal(src) {
		t.Fatalf("Stat ModTime: got %v (err %v), want %v", st.ModTime, err, src)
	}
	node, err = p.Upload(t.Context(), "plain.txt", strings.NewReader("x"), 1)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	if mock.lastUploadMtime != "" {
		t.Fatalf("mtime param without source mtime: got %q, want absent", mock.lastUploadMtime)
	}
	want := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	if !node.ModTime.Equal(want) {
		t.Fatalf("plain node.ModTime: got %v, want modified %v", node.ModTime, want)
	}
}

// handleGetThumbLink scripts GET /getthumblink per thumbResult.
func (m *mockPcloud) handleGetThumbLink(w http.ResponseWriter, r *http.Request) {
	fileID, _ := strconv.ParseInt(r.URL.Query().Get("fileid"), 10, 64)
	m.mu.Lock()
	m.thumbSize = r.URL.Query().Get("size")
	result := m.thumbResult
	_, ok := m.entries[fileID]
	m.mu.Unlock()
	if !ok {
		m.writeErr(w, 2005, "File not found.")
		return
	}
	if result != 0 {
		m.writeErr(w, result, "thumbnail error")
		return
	}
	m.writeJSON(w, map[string]any{
		"result": 0,
		"hosts":  []string{m.directHost},
		"path":   fmt.Sprintf("/thumb/%d.jpg", fileID),
	})
}
