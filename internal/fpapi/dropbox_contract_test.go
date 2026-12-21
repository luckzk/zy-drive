// SPDX-License-Identifier: MPL-2.0
package fpapi

// Dropbox-shaped contract test (v0.73.0 P1): path-based
// refs, stable "id:" IDs surviving rename, rev versions,
// content_hash, case-insensitive same-name rejection, and
// remote move/delete arriving through the change log
// (delete-old + upsert-new, tombstone by ref).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/changefeed"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type dbxMock struct {
	mu      sync.Mutex
	nodes   map[string]domain.Node // ref (path) -> node
	content map[string][]byte
	delta   []domain.Node
	revSeq  int
}

func newDbxMock() *dbxMock {
	m := &dbxMock{nodes: map[string]domain.Node{}, content: map[string][]byte{}}
	m.put("资料", true, nil)
	m.put("资料/笔记.txt", false, []byte("hello"))
	m.put("顶层.txt", false, []byte("top"))
	return m
}

func (m *dbxMock) put(ref string, isDir bool, data []byte) domain.Node {
	m.revSeq++
	name := ref[strings.LastIndex(ref, "/")+1:]
	n := domain.Node{Ref: ref, StableID: "id:" + ref, Path: "/" + ref,
		Name: name, IsDir: isDir, Size: -1}
	if !isDir {
		n.Size = int64(len(data))
		n.Version = fmt.Sprintf("rev-%d", m.revSeq)
		n.Hash, n.HashKind = "hash-"+n.Version, "content_hash"
		m.content[ref] = data
	}
	m.nodes[ref] = n
	return n
}

func (m *dbxMock) Caps() domain.Caps {
	return domain.Caps{CanMkdir: true, CanRename: true, CanDelete: true,
		DeleteToTrash: true, SupportsDelta: true, SupportsThumbnail: true,
		SupportsFileProvider: true, SupportsConditionalWrite: true,
		IDBased: false, MaxFileSize: 2 << 40}
}

func parentOf(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i]
	}
	return ""
}

func (m *dbxMock) List(_ context.Context, ref string) ([]domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if ref != "" {
		// list_folder on a missing path answers 409
		// path/not_found, not an empty listing.
		if n, ok := m.nodes[ref]; !ok || !n.IsDir {
			return nil, fmt.Errorf("dropbox api 409: path/not_found/")
		}
	}
	var out []domain.Node
	for _, n := range m.nodes {
		if parentOf(n.Ref) == ref {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *dbxMock) Stat(_ context.Context, ref string) (domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.nodes[strings.Trim(ref, "/")]; ok {
		return n, nil
	}
	return domain.Node{}, fmt.Errorf("dropbox api 409: path/not_found/")
}

func (m *dbxMock) OpenRead(_ context.Context, ref string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.content[strings.Trim(ref, "/")]
	if !ok {
		return nil, fmt.Errorf("dropbox api 409: path/not_found/")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *dbxMock) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	old, existed := m.nodes[ref]
	n := m.put(ref, false, data)
	if existed {
		n.StableID = old.StableID // id survives overwrite
		m.nodes[ref] = n
	}
	return n, nil
}

func (m *dbxMock) UploadConditional(ctx context.Context, ref string, r io.Reader, size int64, base string) (domain.Node, error) {
	cur, err := m.Stat(ctx, ref)
	if err != nil || cur.Version != base {
		return domain.Node{}, storage.ErrConflict
	}
	return m.Upload(ctx, ref, r, size)
}

func (m *dbxMock) Mkdir(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.put(strings.Trim(ref, "/"), true, nil)
	return nil
}

func (m *dbxMock) Rename(_ context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	src, dst = strings.Trim(src, "/"), strings.Trim(dst, "/")
	if _, ok := m.nodes[src]; !ok {
		return fmt.Errorf("dropbox api 409: path/not_found/")
	}
	// move_v2 moves the whole subtree; every descendant's
	// path changes, ids survive.
	for ref, n := range m.nodes {
		if ref != src && !strings.HasPrefix(ref, src+"/") {
			continue
		}
		newRef := dst + ref[len(src):]
		delete(m.nodes, ref)
		n.Ref, n.Path = newRef, "/"+newRef
		n.Name = newRef[strings.LastIndex(newRef, "/")+1:]
		m.nodes[newRef] = n // StableID unchanged: id survives rename
		if data, ok := m.content[ref]; ok {
			m.content[newRef] = data
			delete(m.content, ref)
		}
	}
	return nil
}

func (m *dbxMock) Delete(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if _, ok := m.nodes[ref]; !ok {
		return fmt.Errorf("dropbox api 409: path/not_found/")
	}
	// delete_v2 removes the whole subtree.
	for r := range m.nodes {
		if r == ref || strings.HasPrefix(r, ref+"/") {
			delete(m.nodes, r)
			delete(m.content, r)
		}
	}
	return nil
}

func (m *dbxMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cursor == "" {
		return nil, "c1", nil
	}
	out := m.delta
	m.delta = nil
	return out, "c2", nil
}

func (m *dbxMock) Thumbnail(_ context.Context, _ string) (string, error) {
	return "", fmt.Errorf("mock: no thumbnail")
}

func TestDropboxContractFlow(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	mock := newDbxMock()
	env := &testEnv{db: db, token: "test-token", pro: true, staging: t.TempDir()}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return mock, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "Dropbox个人", Provider: domain.ProviderDropbox,
				Status: domain.MountOK, Caps: mock.Caps()}, nil
		},
		MountWritable: func(string) bool { return env.pro },
		Feed:          feed, StagingRoot: env.staging, Version: "test",
	})
	if err := env.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.srv.Close)
	env.base = fmt.Sprintf("http://127.0.0.1:%d/fp/v1", env.srv.Port())
	if err := db.UpsertFPDomain(&cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "Dropbox个人", State: "on", Token: env.token}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil { // baseline
		t.Fatal(err)
	}

	// Enumerate root, then the folder.
	items := childrenItems(t, env)
	dir := findItem(items, "资料")
	if dir == nil || findItem(items, "顶层.txt") == nil {
		t.Fatalf("root children: %v", items)
	}
	code, out := env.do(t, "GET", "/dom-1/children?parentId="+dir["id"].(string), nil)
	if code != 200 {
		t.Fatalf("folder children: %d %v", code, out)
	}
	raw, _ := json.Marshal(out["items"])
	var kids []map[string]any
	_ = json.Unmarshal(raw, &kids)
	note := findItem(kids, "笔记.txt")
	if note == nil {
		t.Fatalf("folder kids: %v", kids)
	}
	noteID := note["id"].(string)

	// Materialise, then save a local edit (rev-conditional).
	code, out = env.do(t, "POST", "/dom-1/download", map[string]any{"id": noteID})
	if code != 200 {
		t.Fatalf("download: %d %v", code, out)
	}
	env.waitTask(t, out["taskId"].(string))
	rel := env.stageUpload(t, []byte("hello v2"))
	code, out = env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": noteID, "stagingRelPath": rel, "size": 8})
	if code != 200 {
		t.Fatalf("upload: %d %v", code, out)
	}
	env.waitTask(t, out["taskId"].(string))
	if got := string(mock.content["资料/笔记.txt"]); got != "hello v2" {
		t.Fatalf("remote = %q", got)
	}

	// Remote edit behind our back: local save must conflict-copy.
	mock.mu.Lock()
	n := mock.nodes["资料/笔记.txt"]
	n.Version = "rev-remote"
	mock.nodes["资料/笔记.txt"] = n
	mock.content["资料/笔记.txt"] = []byte("remote")
	mock.mu.Unlock()
	rel = env.stageUpload(t, []byte("local edit"))
	code, out = env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": noteID, "stagingRelPath": rel, "size": 10})
	if code != 200 {
		t.Fatalf("conflict upload: %d %v", code, out)
	}
	env.waitTask(t, out["taskId"].(string))
	if got := string(mock.content["资料/笔记.txt"]); got != "remote" {
		t.Fatalf("remote overwritten: %q", got)
	}
	foundCopy := false
	for ref := range mock.nodes {
		if strings.Contains(ref, "conflict copy") && strings.HasPrefix(ref, "资料/") {
			foundCopy = true
		}
	}
	if !foundCopy {
		t.Fatalf("no conflict copy in folder: %v", mock.nodes)
	}

	// Rename keeps surrogate ID; case-insensitive same-name
	// create rejected (Dropbox paths are case-insensitive).
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": noteID, "newName": "笔记2.txt"})
	if code != 200 || out["id"] != noteID {
		t.Fatalf("rename: %d %v", code, out)
	}
	rel = env.stageUpload(t, []byte("x"))
	code, _ = env.do(t, "POST", "/dom-1/upload", map[string]any{
		"parentId": "", "name": "顶层.TXT", "stagingRelPath": rel, "size": 1})
	if code != 409 {
		t.Fatalf("case-insensitive same-name = %d, want 409", code)
	}

	// Remote move + delete via delta: delete-old/upsert-new
	// with the same stable ID, tombstone by ref (deleted
	// entries carry no id).
	top := findItem(childrenItems(t, env), "顶层.txt")
	topID := top["id"].(string)
	mock.mu.Lock()
	moved := mock.nodes["资料/笔记2.txt"]
	delete(mock.nodes, "资料/笔记2.txt")
	moved.Ref, moved.Path, moved.Name = "笔记2.txt", "/笔记2.txt", "笔记2.txt"
	mock.nodes["笔记2.txt"] = moved
	mock.delta = []domain.Node{
		{Ref: "资料/笔记2.txt", Path: "/资料/笔记2.txt", Name: "笔记2.txt",
			Extra: map[string]string{"removed": "true"}},
		moved,
		{Ref: "顶层.txt", Path: "/顶层.txt", Name: "顶层.txt",
			Extra: map[string]string{"removed": "true"}},
	}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	raw, _ = json.Marshal(out["items"])
	var changed []map[string]any
	_ = json.Unmarshal(raw, &changed)
	var sawMoved, sawDelete bool
	for _, it := range changed {
		if it["id"] == noteID && it["deleted"] != true && it["name"] == "笔记2.txt" {
			sawMoved = true
			if it["parentId"] != RootID("dom-1") {
				t.Fatalf("moved item parentId = %v, want root", it["parentId"])
			}
		}
		if it["id"] == topID && it["deleted"] == true {
			sawDelete = true
		}
	}
	if !sawMoved || !sawDelete {
		t.Fatalf("changes moved=%v delete=%v: %v", sawMoved, sawDelete, changed)
	}
}

// newDbxEnv builds the Dropbox-shaped fpapi environment for
// the path-ref regression test below (same wiring as
// TestDropboxContractFlow).
func newDbxEnv(t *testing.T) (*testEnv, *dbxMock, *changefeed.Feed) {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	mock := newDbxMock()
	env := &testEnv{db: db, token: "test-token", pro: true, staging: t.TempDir()}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return mock, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return mock, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "Dropbox个人", Provider: domain.ProviderDropbox,
				Status: domain.MountOK, Caps: mock.Caps()}, nil
		},
		MountWritable: func(string) bool { return env.pro },
		Feed:          feed, StagingRoot: env.staging, Version: "test",
	})
	if err := env.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.srv.Close)
	env.base = fmt.Sprintf("http://127.0.0.1:%d/fp/v1", env.srv.Port())
	if err := db.UpsertFPDomain(&cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "Dropbox个人", State: "on", Token: env.token}); err != nil {
		t.Fatal(err)
	}
	if err := feed.RoundOnce(context.Background(), "mnt-1"); err != nil {
		t.Fatal(err)
	}
	return env, mock, feed
}

func folderKids(t *testing.T, env *testEnv, parentID string) []map[string]any {
	t.Helper()
	code, out := env.do(t, "GET", "/dom-1/children?parentId="+parentID, nil)
	if code != 200 {
		t.Fatalf("children %s: %d %v", parentID, code, out)
	}
	raw, _ := json.Marshal(out["items"])
	var kids []map[string]any
	_ = json.Unmarshal(raw, &kids)
	return kids
}

func downloadItem(t *testing.T, env *testEnv, id string) {
	t.Helper()
	code, out := env.do(t, "POST", "/dom-1/download", map[string]any{"id": id})
	if code != 200 {
		t.Fatalf("download %s: %d %v", id, code, out)
	}
	env.waitTask(t, out["taskId"].(string))
}

func uploadEdit(t *testing.T, env *testEnv, id string, data []byte) {
	t.Helper()
	rel := env.stageUpload(t, data)
	code, out := env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": id, "stagingRelPath": rel, "size": len(data)})
	if code != 200 {
		t.Fatalf("upload %s: %d %v", id, code, out)
	}
	env.waitTask(t, out["taskId"].(string))
}

// Path-ref regressions (2026-12-19 audit): the class of bug
// the OneDrive/Google Drive real-account tests found —
// stored refs going stale after a rename — applied to
// Dropbox's path-based refs, plus its 409 path/not_found
// error shape, which fileops.IsNotFound did not recognise.
func TestDropboxContractPathRefRegressions(t *testing.T) {
	env, mock, feed := newDbxEnv(t)
	ctx := context.Background()

	items := childrenItems(t, env)
	dirID := findItem(items, "资料")["id"].(string)
	topID := findItem(items, "顶层.txt")["id"].(string)
	noteID := findItem(folderKids(t, env, dirID), "笔记.txt")["id"].(string)
	downloadItem(t, env, topID)
	downloadItem(t, env, noteID)

	// Root file: existing-file upload lands at the root
	// (ParentRef "" join), and a conflict copy also lands
	// at the root, not under a "" or "/" folder.
	uploadEdit(t, env, topID, []byte("top v2"))
	if got := string(mock.content["顶层.txt"]); got != "top v2" {
		t.Fatalf("root upload = %q", got)
	}
	mock.mu.Lock()
	n := mock.nodes["顶层.txt"]
	n.Version = "rev-remote"
	mock.nodes["顶层.txt"] = n
	mock.content["顶层.txt"] = []byte("remote top")
	mock.mu.Unlock()
	uploadEdit(t, env, topID, []byte("local top"))
	foundRootCopy := false
	for ref := range mock.nodes {
		if strings.Contains(ref, "conflict copy") {
			if strings.Contains(ref, "/") {
				t.Fatalf("root conflict copy landed in a folder: %q", ref)
			}
			foundRootCopy = true
		}
	}
	if !foundRootCopy || string(mock.content["顶层.txt"]) != "remote top" {
		t.Fatalf("root conflict copy missing or remote overwritten: %v", mock.nodes)
	}

	// Folder rename: descendants' stored path refs must
	// follow immediately, without re-enumerating the renamed
	// folder (a materialised file edited in an app uploads
	// by ID before any enumeration or delta round heals it).
	code, out := env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": dirID, "newName": "资料2"})
	if code != 200 {
		t.Fatalf("folder rename: %d %v", code, out)
	}
	downloadItem(t, env, noteID)
	uploadEdit(t, env, noteID, []byte("after folder rename"))
	if got := string(mock.content["资料2/笔记.txt"]); got != "after folder rename" {
		t.Fatalf("child upload after folder rename = %q (nodes %v)", got, mock.nodes)
	}
	for ref := range mock.nodes {
		if strings.HasPrefix(ref, "资料/") {
			t.Fatalf("old folder resurrected: %q", ref)
		}
	}

	// Remote move into a folder Finder has never enumerated:
	// changes updates ParentRef but keeps the old ParentID.
	// The first save must land in the new folder and must not
	// corrupt the stored ParentRef back to the old folder,
	// or the second save conflict-copies into the old one.
	mock.mu.Lock()
	moved := mock.nodes["资料2/笔记.txt"]
	delete(mock.nodes, "资料2/笔记.txt")
	delete(mock.content, "资料2/笔记.txt")
	moved.Ref, moved.Path = "新夹/笔记.txt", "/新夹/笔记.txt"
	mock.nodes["新夹"] = domain.Node{Ref: "新夹", StableID: "id:新夹",
		Path: "/新夹", Name: "新夹", IsDir: true, Size: -1}
	mock.nodes["新夹/笔记.txt"] = moved
	mock.content["新夹/笔记.txt"] = []byte("after folder rename")
	mock.delta = []domain.Node{
		{Ref: "资料2/笔记.txt", Path: "/资料2/笔记.txt", Name: "笔记.txt",
			Extra: map[string]string{"removed": "true"}},
		moved,
	}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil); code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("edit one"))
	uploadEdit(t, env, noteID, []byte("edit two"))
	if got := string(mock.content["新夹/笔记.txt"]); got != "edit two" {
		t.Fatalf("upload after remote move = %q (nodes %v)", got, mock.nodes)
	}
	for ref := range mock.nodes {
		if strings.HasPrefix(ref, "资料2/") && strings.Contains(ref, "笔记") {
			t.Fatalf("stale-parent upload resurrected old path: %q", ref)
		}
	}

	// Already deleted remotely: delete is result-idempotent,
	// and Dropbox's 409 path/not_found is not_found, not
	// already_exists.
	mock.mu.Lock()
	delete(mock.nodes, "顶层.txt")
	delete(mock.content, "顶层.txt")
	mock.mu.Unlock()
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": topID})
	if code != 200 {
		t.Fatalf("delete already-gone = %d %v, want 200", code, out)
	}
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": topID})
	if code != 200 {
		t.Fatalf("delete again = %d %v, want 200", code, out)
	}

	// Children of a folder deleted remotely: 404, not 409.
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": "临时夹"})
	if code != 200 {
		t.Fatalf("mkdir: %d %v", code, out)
	}
	tmpID := out["id"].(string)
	mock.mu.Lock()
	delete(mock.nodes, "临时夹")
	mock.mu.Unlock()
	code, out = env.do(t, "GET", "/dom-1/children?parentId="+tmpID, nil)
	if code != 404 {
		t.Fatalf("children of gone folder = %d %v, want 404", code, out)
	}

	// Case-only rename when the stored row has no stable ID
	// (mkdir Stat-failure fallback shape): the same-name
	// check must exempt the item itself by ref, not report
	// it as its own sibling.
	rel := env.stageUpload(t, []byte("case"))
	code, out = env.do(t, "POST", "/dom-1/upload", map[string]any{
		"parentId": "", "name": "Case.txt", "stagingRelPath": rel, "size": 4})
	if code != 200 {
		t.Fatalf("create Case.txt: %d %v", code, out)
	}
	caseTask := env.waitTask(t, out["taskId"].(string))
	if caseTask["item"] == nil {
		t.Fatalf("new-file upload task returned no item: %v", caseTask)
	}
	caseID := caseTask["item"].(map[string]any)["id"].(string)
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_items SET stable_id='' WHERE item_id=?`, caseID); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": caseID, "newName": "case.txt"})
	if code != 200 {
		t.Fatalf("case-only rename = %d %v, want 200", code, out)
	}

	// Trash restore (same Dropbox id reappears at the same
	// path): enumeration must resurrect the tombstone's
	// surrogate ID, not mint a second identity for the
	// same stable ID.
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": caseID})
	if code != 200 {
		t.Fatalf("delete case.txt: %d %v", code, out)
	}
	mock.mu.Lock()
	mock.nodes["case.txt"] = domain.Node{Ref: "case.txt", StableID: "id:Case.txt",
		Path: "/case.txt", Name: "case.txt", Size: 4,
		Version: "rev-restored", Hash: "hash-rev-restored", HashKind: "content_hash"}
	mock.content["case.txt"] = []byte("case")
	mock.mu.Unlock()
	// SWR: the stale cached listing serves first, the
	// priority refresh resurrects the tombstone, Finder
	// re-enumerates on signal — poll like Finder would.
	var restored map[string]any
	for i := 0; i < 100 && restored == nil; i++ {
		restored = findItem(childrenItems(t, env), "case.txt")
		if restored == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if restored == nil || restored["id"] != caseID {
		t.Fatalf("restored item = %v, want surrogate id %s", restored, caseID)
	}
}
