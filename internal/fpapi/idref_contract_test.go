// SPDX-License-Identifier: MPL-2.0
package fpapi

// OneDrive / Google Drive shaped contract regressions
// (2026-12-19 audit): the Dropbox path-ref bug classes
// applied to the two ID-based drives. The shapes differ in
// the one place that matters: OneDrive nodes carry display
// paths as Ref with the item ID only in StableID, while
// Google Drive nodes carry the file ID as both Ref and
// StableID and uploads address "<parentID>/name".

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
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

func pathParent(p string) string {
	p = strings.Trim(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

func pathBase(p string) string {
	p = strings.Trim(p, "/")
	return p[strings.LastIndex(p, "/")+1:]
}

// --- OneDrive-shaped mock: Ref = display path, StableID =
// item ID, eTag versions, sha1 hashes, conditional write.

type odMock struct {
	mu      sync.Mutex
	nodes   map[string]domain.Node // stableID -> node
	content map[string][]byte
	delta   []domain.Node
	seq     int
}

func newODMock() *odMock {
	m := &odMock{nodes: map[string]domain.Node{}, content: map[string][]byte{}}
	m.put("od-dir", "资料", true, nil)
	m.put("od-note", "资料/笔记.txt", false, []byte("hello"))
	m.put("od-del", "资料/待删.txt", false, []byte("bye"))
	m.put("od-top", "顶层.txt", false, []byte("top"))
	return m
}

func (m *odMock) put(id, ref string, isDir bool, data []byte) domain.Node {
	m.seq++
	n := domain.Node{Ref: ref, StableID: id, Path: "/" + ref,
		Name: pathBase(ref), IsDir: isDir, Size: -1}
	if !isDir {
		sum := sha1.Sum(data)
		n.Size = int64(len(data))
		n.Version = fmt.Sprintf("etag-%d", m.seq)
		n.Hash, n.HashKind = hex.EncodeToString(sum[:]), "sha1"
		m.content[id] = data
	}
	m.nodes[id] = n
	return n
}

func (m *odMock) Caps() domain.Caps {
	return domain.Caps{CanMkdir: true, CanRename: true, CanDelete: true,
		DeleteToTrash: true, SupportsDelta: true, SupportsThumbnail: true,
		SupportsFileProvider: true, SupportsConditionalWrite: true,
		IDBased: true, MaxFileSize: 250 << 30, MaxPathLen: 400,
		IllegalChars:  `"/\\:*?<>|`,
		ReservedNames: []string{"CON", "PRN", "AUX", "NUL"}}
}

func (m *odMock) byRef(ref string) (domain.Node, bool) {
	for _, n := range m.nodes {
		if n.Ref == strings.Trim(ref, "/") {
			return n, true
		}
	}
	return domain.Node{}, false
}

func odNotFound(ref string) error {
	return fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound)
}

func (m *odMock) List(_ context.Context, ref string) ([]domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if ref != "" {
		if n, ok := m.byRef(ref); !ok || !n.IsDir {
			return nil, odNotFound(ref)
		}
	}
	var out []domain.Node
	for _, n := range m.nodes {
		if pathParent(n.Ref) == ref {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *odMock) Stat(_ context.Context, ref string) (domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n, ok := m.byRef(ref); ok {
		return n, nil
	}
	return domain.Node{}, odNotFound(ref)
}

func (m *odMock) OpenRead(_ context.Context, ref string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.byRef(ref)
	if !ok {
		return nil, odNotFound(ref)
	}
	return io.NopCloser(bytes.NewReader(m.content[n.StableID])), nil
}

func (m *odMock) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if parent := pathParent(ref); parent != "" {
		if n, ok := m.byRef(parent); !ok || !n.IsDir {
			return domain.Node{}, odNotFound(parent)
		}
	}
	if old, ok := m.byRef(ref); ok {
		return m.put(old.StableID, ref, false, data), nil
	}
	m.seq++
	return m.put(fmt.Sprintf("od-new-%d", m.seq), ref, false, data), nil
}

func (m *odMock) UploadConditional(ctx context.Context, ref string, r io.Reader, size int64, base string) (domain.Node, error) {
	cur, err := m.Stat(ctx, ref)
	if err != nil {
		return domain.Node{}, err // resolve 404 passthrough, like the driver
	}
	if cur.Version != base {
		return domain.Node{}, storage.ErrConflict
	}
	return m.Upload(ctx, ref, r, size)
}

func (m *odMock) Mkdir(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if parent := pathParent(ref); parent != "" {
		if n, ok := m.byRef(parent); !ok || !n.IsDir {
			return odNotFound(parent)
		}
	}
	m.seq++
	m.put(fmt.Sprintf("od-dir-%d", m.seq), ref, true, nil)
	return nil
}

// moveLocked renames/moves a subtree by path, IDs stable.
func (m *odMock) moveLocked(src, dst string) {
	for id, n := range m.nodes {
		if n.Ref != src && !strings.HasPrefix(n.Ref, src+"/") {
			continue
		}
		n.Ref = dst + n.Ref[len(src):]
		n.Path = "/" + n.Ref
		n.Name = pathBase(n.Ref)
		m.nodes[id] = n
	}
}

func (m *odMock) Rename(_ context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	src, dst = strings.Trim(src, "/"), strings.Trim(dst, "/")
	if _, ok := m.byRef(src); !ok {
		return odNotFound(src)
	}
	if parent := pathParent(dst); parent != "" {
		if n, ok := m.byRef(parent); !ok || !n.IsDir {
			return odNotFound(parent)
		}
	}
	m.moveLocked(src, dst)
	return nil
}

func (m *odMock) Delete(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref = strings.Trim(ref, "/")
	if _, ok := m.byRef(ref); !ok {
		return odNotFound(ref)
	}
	for id, n := range m.nodes {
		if n.Ref == ref || strings.HasPrefix(n.Ref, ref+"/") {
			delete(m.nodes, id)
			delete(m.content, id)
		}
	}
	return nil
}

func (m *odMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cursor == "" {
		return nil, "c1", nil
	}
	out := m.delta
	m.delta = nil
	return out, "c2", nil
}

func (m *odMock) Thumbnail(_ context.Context, _ string) (string, error) {
	return "", fmt.Errorf("mock: no thumbnail")
}

func (m *odMock) contentAt(ref string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.byRef(ref)
	if !ok {
		return "", false
	}
	return string(m.content[n.StableID]), true
}

// --- Google Drive-shaped mock: Ref = StableID = file ID,
// uploads/renames address "<parentID>/name" (or a bare name
// at the root), no conditional write, trashed items answer
// not-found.

type gdMock struct {
	mu      sync.Mutex
	nodes   map[string]domain.Node // file ID -> node
	content map[string][]byte
	trashed map[string]bool
	delta   []domain.Node
	seq     int
}

func newGDMock() *gdMock {
	m := &gdMock{nodes: map[string]domain.Node{}, content: map[string][]byte{},
		trashed: map[string]bool{}}
	m.put("gd-dir-000000000001", "资料", true, nil)
	m.put("gd-note-00000000001", "资料/笔记.txt", false, []byte("hello"))
	m.put("gd-top-000000000001", "顶层.txt", false, []byte("top"))
	return m
}

func (m *gdMock) put(id, displayPath string, isDir bool, data []byte) domain.Node {
	m.seq++
	n := domain.Node{Ref: id, StableID: id, Path: "/" + displayPath,
		Name: pathBase(displayPath), IsDir: isDir, Size: -1}
	if !isDir {
		sum := md5.Sum(data)
		n.Size = int64(len(data))
		n.Version = fmt.Sprintf("rev-%d", m.seq)
		n.Hash, n.HashKind = hex.EncodeToString(sum[:]), "md5"
		m.content[id] = data
	}
	m.nodes[id] = n
	return n
}

func (m *gdMock) Caps() domain.Caps {
	return domain.Caps{CanMkdir: true, CanRename: true, CanDelete: true,
		DeleteToTrash: true, SupportsDelta: true, SupportsThumbnail: true,
		SupportsFileProvider: true, SupportsConditionalWrite: false,
		IDBased: true, MaxFileSize: 5 << 40}
}

func gdNotFound(what string) error {
	return fmt.Errorf("drive: %s: %w", what, storage.ErrNotFound)
}

// resolveID maps a driver ref (bare ID, "<parentID>/name",
// display path, bare root name) to a live file ID; "" is
// the root.
func (m *gdMock) resolveID(ref string) (string, bool) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return "", true
	}
	if _, ok := m.nodes[ref]; ok && !m.trashed[ref] {
		return ref, true
	}
	// "<parentID>/name" or display path walk.
	segs := strings.Split(ref, "/")
	parentPath := ""
	rest := segs
	if n, ok := m.nodes[segs[0]]; ok && !m.trashed[segs[0]] {
		parentPath = strings.Trim(n.Path, "/")
		rest = segs[1:]
	}
	cur := parentPath
	for _, seg := range rest {
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		found := false
		for id, n := range m.nodes {
			if strings.Trim(n.Path, "/") == cur && !m.trashed[id] {
				found = true
				break
			}
		}
		if !found {
			return "", false
		}
	}
	for id, n := range m.nodes {
		if strings.Trim(n.Path, "/") == cur && !m.trashed[id] {
			return id, true
		}
	}
	return "", false
}

func (m *gdMock) List(_ context.Context, ref string) ([]domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.resolveID(ref)
	if !ok {
		return nil, gdNotFound("file is in trash or gone: " + ref)
	}
	parentPath := ""
	if id != "" {
		parentPath = strings.Trim(m.nodes[id].Path, "/")
	}
	var out []domain.Node
	for nid, n := range m.nodes {
		if !m.trashed[nid] && pathParent(n.Path) == parentPath {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *gdMock) Stat(_ context.Context, ref string) (domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.resolveID(ref)
	if !ok || id == "" {
		return domain.Node{}, gdNotFound("file is in trash or gone: " + ref)
	}
	return m.nodes[id], nil
}

func (m *gdMock) OpenRead(_ context.Context, ref string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.resolveID(ref)
	if !ok {
		return nil, gdNotFound("file is in trash or gone: " + ref)
	}
	return io.NopCloser(bytes.NewReader(m.content[id])), nil
}

// parentAndName splits an upload/mkdir/rename-dst ref into
// the parent display path and the name.
func (m *gdMock) parentAndName(ref string) (parentPath, name string, ok bool) {
	ref = strings.Trim(ref, "/")
	name = pathBase(ref)
	parentRef := pathParent(ref)
	if parentRef == "" {
		return "", name, true
	}
	id, found := m.resolveID(parentRef)
	if !found {
		return "", "", false
	}
	if id == "" {
		return "", name, true
	}
	return strings.Trim(m.nodes[id].Path, "/"), name, true
}

func (m *gdMock) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, _ := io.ReadAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	parentPath, name, ok := m.parentAndName(ref)
	if !ok {
		return domain.Node{}, gdNotFound("parent gone: " + ref)
	}
	display := name
	if parentPath != "" {
		display = parentPath + "/" + name
	}
	for id, n := range m.nodes {
		if strings.Trim(n.Path, "/") == display && !m.trashed[id] && !n.IsDir {
			return m.put(id, display, false, data), nil
		}
	}
	m.seq++
	return m.put(fmt.Sprintf("gd-new-%012d", m.seq), display, false, data), nil
}

func (m *gdMock) Mkdir(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	parentPath, name, ok := m.parentAndName(ref)
	if !ok {
		return gdNotFound("parent gone: " + ref)
	}
	display := name
	if parentPath != "" {
		display = parentPath + "/" + name
	}
	m.seq++
	m.put(fmt.Sprintf("gd-dir-%012d", m.seq), display, true, nil)
	return nil
}

func (m *gdMock) moveLocked(id, dstDisplay string) {
	old := strings.Trim(m.nodes[id].Path, "/")
	for nid, n := range m.nodes {
		p := strings.Trim(n.Path, "/")
		if p != old && !strings.HasPrefix(p, old+"/") {
			continue
		}
		p = dstDisplay + p[len(old):]
		n.Path = "/" + p
		n.Name = pathBase(p)
		m.nodes[nid] = n
	}
}

func (m *gdMock) Rename(_ context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.resolveID(src)
	if !ok || id == "" {
		return gdNotFound("file is in trash or gone: " + src)
	}
	parentPath, name, ok := m.parentAndName(dst)
	if !ok {
		return gdNotFound("parent gone: " + dst)
	}
	display := name
	if parentPath != "" {
		display = parentPath + "/" + name
	}
	m.moveLocked(id, display)
	return nil
}

func (m *gdMock) Delete(_ context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.resolveID(ref)
	if !ok || id == "" {
		return gdNotFound("file is in trash or gone: " + ref)
	}
	// Trash the subtree.
	old := strings.Trim(m.nodes[id].Path, "/")
	for nid, n := range m.nodes {
		p := strings.Trim(n.Path, "/")
		if p == old || strings.HasPrefix(p, old+"/") {
			m.trashed[nid] = true
		}
	}
	return nil
}

func (m *gdMock) Delta(_ context.Context, cursor string) ([]domain.Node, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cursor == "" {
		return nil, "c1", nil
	}
	out := m.delta
	m.delta = nil
	return out, "c2", nil
}

func (m *gdMock) Thumbnail(_ context.Context, _ string) (string, error) {
	return "", fmt.Errorf("mock: no thumbnail")
}

func (m *gdMock) contentAt(displayPath string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, n := range m.nodes {
		if strings.Trim(n.Path, "/") == displayPath && !m.trashed[id] {
			return string(m.content[id]), true
		}
	}
	return "", false
}

func (m *gdMock) countLive(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, node := range m.nodes {
		if node.Name == name && !m.trashed[id] {
			n++
		}
	}
	return n
}

// --- shared env ---

func newIDRefEnv(t *testing.T, provider storage.Provider, kind domain.ProviderKind, caps domain.Caps) (*testEnv, *changefeed.Feed) {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	env := &testEnv{db: db, token: "test-token", pro: true, staging: t.TempDir()}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return provider, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return provider, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "测试盘", Provider: kind,
				Status: domain.MountOK, Caps: caps}, nil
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
		DisplayName: "测试盘", State: "on", Token: env.token}); err != nil {
		t.Fatal(err)
	}
	if err := feed.RoundOnce(context.Background(), "mnt-1"); err != nil {
		t.Fatal(err)
	}
	return env, feed
}

func createFile(t *testing.T, env *testEnv, parentID, name string, data []byte) string {
	t.Helper()
	rel := env.stageUpload(t, data)
	code, out := env.do(t, "POST", "/dom-1/upload", map[string]any{
		"parentId": parentID, "name": name, "stagingRelPath": rel, "size": len(data)})
	if code != 200 {
		t.Fatalf("create %s: %d %v", name, code, out)
	}
	task := env.waitTask(t, out["taskId"].(string))
	if task["item"] == nil {
		t.Fatalf("new-file upload task returned no item: %v", task)
	}
	return task["item"].(map[string]any)["id"].(string)
}

func errCode(out map[string]any) string {
	if e, ok := out["error"].(map[string]any); ok {
		if c, ok := e["code"].(string); ok {
			return c
		}
	}
	return ""
}

// OneDrive: Ref is a display path despite IDBased=true, so
// folder rename/move must rewrite known descendants' refs
// exactly like Dropbox, local and remote (Graph delta
// reports the folder, not each descendant).
func TestOneDriveContractPathRefRegressions(t *testing.T) {
	mock := newODMock()
	env, feed := newIDRefEnv(t, mock, domain.ProviderOneDrive, mock.Caps())
	ctx := context.Background()

	items := childrenItems(t, env)
	dirID := findItem(items, "资料")["id"].(string)
	topID := findItem(items, "顶层.txt")["id"].(string)
	kids := folderKids(t, env, dirID)
	noteID := findItem(kids, "笔记.txt")["id"].(string)
	delID := findItem(kids, "待删.txt")["id"].(string)
	downloadItem(t, env, noteID)
	downloadItem(t, env, topID)

	// Local folder rename: materialised children keep
	// working by surrogate ID without re-enumerating the
	// renamed folder.
	code, out := env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": dirID, "newName": "资料2"})
	if code != 200 {
		t.Fatalf("folder rename: %d %v", code, out)
	}
	downloadItem(t, env, noteID)
	uploadEdit(t, env, noteID, []byte("after folder rename"))
	if got, ok := mock.contentAt("资料2/笔记.txt"); !ok || got != "after folder rename" {
		t.Fatalf("child after folder rename = %q ok=%v", got, ok)
	}
	if _, ok := mock.contentAt("资料/笔记.txt"); ok {
		t.Fatal("old folder resurrected")
	}
	// Child delete after folder rename must delete the real
	// file, not 404-idempotent against the stale path.
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": delID})
	if code != 200 {
		t.Fatalf("child delete: %d %v", code, out)
	}
	if _, ok := mock.contentAt("资料2/待删.txt"); ok {
		t.Fatal("child delete reported success but file remains under renamed folder")
	}

	// Remote folder rename: delta carries the folder upsert
	// only; children must follow before the next save.
	mock.mu.Lock()
	mock.moveLocked("资料2", "资料3")
	mock.delta = []domain.Node{mock.nodes["od-dir"]}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil); code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("after remote folder rename"))
	if got, ok := mock.contentAt("资料3/笔记.txt"); !ok || got != "after remote folder rename" {
		t.Fatalf("child after remote folder rename = %q ok=%v", got, ok)
	}

	// Remote move into a folder Finder has never enumerated:
	// two saves, both land in the new folder.
	mock.mu.Lock()
	mock.put("od-newdir", "新夹", true, nil)
	mock.moveLocked("资料3/笔记.txt", "新夹/笔记.txt")
	mock.delta = []domain.Node{mock.nodes["od-note"]}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil); code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("edit one"))
	uploadEdit(t, env, noteID, []byte("edit two"))
	if got, ok := mock.contentAt("新夹/笔记.txt"); !ok || got != "edit two" {
		t.Fatalf("upload after remote move = %q ok=%v", got, ok)
	}
	if _, ok := mock.contentAt("资料3/笔记.txt"); ok {
		t.Fatal("stale-parent upload resurrected old path")
	}

	// Already deleted remotely: delete is result-idempotent;
	// children of a gone folder are 404, not 409/500.
	mock.mu.Lock()
	delete(mock.nodes, "od-top")
	delete(mock.content, "od-top")
	mock.mu.Unlock()
	for i := 0; i < 2; i++ {
		code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": topID})
		if code != 200 {
			t.Fatalf("delete already-gone #%d = %d %v, want 200", i, code, out)
		}
	}
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": "临时夹"})
	if code != 200 {
		t.Fatalf("mkdir: %d %v", code, out)
	}
	tmpID := out["id"].(string)
	mock.mu.Lock()
	for id, n := range mock.nodes {
		if n.Ref == "临时夹" {
			delete(mock.nodes, id)
		}
	}
	mock.mu.Unlock()
	code, out = env.do(t, "GET", "/dom-1/children?parentId="+tmpID, nil)
	if code != 404 {
		t.Fatalf("children of gone folder = %d %v, want 404", code, out)
	}

	// Materialised file deleted remotely, then saved: the
	// local version lands as a conflict copy in place, the
	// original name is not silently resurrected.
	mock.mu.Lock()
	delete(mock.nodes, "od-note")
	delete(mock.content, "od-note")
	mock.mu.Unlock()
	uploadEdit(t, env, noteID, []byte("local after remote delete"))
	if _, ok := mock.contentAt("新夹/笔记.txt"); ok {
		t.Fatal("remote-deleted file silently resurrected under original name")
	}
	foundCopy := false
	mock.mu.Lock()
	for _, n := range mock.nodes {
		if strings.HasPrefix(n.Ref, "新夹/") && strings.Contains(n.Name, "conflict copy") {
			foundCopy = true
		}
	}
	mock.mu.Unlock()
	if !foundCopy {
		t.Fatal("no conflict copy after remote delete + save")
	}

	// New file: task carries the item; case-only rename
	// works even when the stored row has no stable ID
	// (mkdir Stat-failure fallback shape); trash restore
	// resurrects the same surrogate ID.
	caseID := createFile(t, env, "", "Case.txt", []byte("case"))
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_items SET stable_id='' WHERE item_id=?`, caseID); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": caseID, "newName": "case.txt"})
	if code != 200 {
		t.Fatalf("case-only rename (no stable id) = %d %v, want 200", code, out)
	}
	row, err := env.db.FPItemByID("dom-1", caseID)
	if err != nil || row == nil || row.StableID == "" {
		t.Fatalf("case row before delete = %+v err=%v, want healed stable id", row, err)
	}
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": caseID})
	if code != 200 {
		t.Fatalf("delete case.txt: %d %v", code, out)
	}
	mock.mu.Lock()
	mock.put(row.StableID, "case.txt", false, []byte("case"))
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

	// Illegal characters and over-long paths are
	// invalid_name, never internal.
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": `a\b`})
	if code != 400 || errCode(out) != "invalid_name" {
		t.Fatalf("backslash mkdir = %d %v, want 400 invalid_name", code, out)
	}
	long := strings.Repeat("a", 200)
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": long})
	if code != 200 {
		t.Fatalf("long mkdir: %d %v", code, out)
	}
	longID := out["id"].(string)
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": longID, "name": long})
	if code != 400 || errCode(out) != "invalid_name" {
		t.Fatalf("over-long path mkdir = %d %v, want 400 invalid_name", code, out)
	}

	// Remote delete + recreate at the same path (different
	// item ID): the replacement is a new item, not the old
	// surrogate resurrected with its stale base version.
	repID := createFile(t, env, "", "Rep.txt", []byte("old"))
	downloadItem(t, env, repID)
	mock.mu.Lock()
	var oldNode domain.Node
	for id, n := range mock.nodes {
		if n.Ref == "Rep.txt" {
			oldNode = n
			delete(mock.nodes, id)
			delete(mock.content, id)
		}
	}
	gone := oldNode
	gone.Extra = map[string]string{"removed": "true"}
	replacement := mock.put("od-rep-new", "Rep.txt", false, []byte("new"))
	mock.delta = []domain.Node{gone, replacement}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	{
		raw, _ := json.Marshal(out["items"])
		var changed []map[string]any
		_ = json.Unmarshal(raw, &changed)
		var sawDelete, sawNew bool
		for _, it := range changed {
			if it["id"] == repID && it["deleted"] == true {
				sawDelete = true
			}
			if it["name"] == "Rep.txt" && it["deleted"] != true && it["id"] != repID {
				sawNew = true
			}
		}
		if !sawDelete || !sawNew {
			t.Fatalf("replaced file changes delete=%v new=%v: %v", sawDelete, sawNew, changed)
		}
	}
	// SWR: poll like Finder re-enumerating on signal.
	var item map[string]any
	for i := 0; i < 100; i++ {
		item = findItem(childrenItems(t, env), "Rep.txt")
		if item != nil && item["id"] != repID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if item == nil || item["id"] == repID {
		t.Fatalf("replacement enumerated as old surrogate: %v", item)
	}
}

// Google Drive: Ref is the file ID, so folder renames do
// not stale children; the residual classes are the
// parentRef shape flip after a remote move, trashed-item
// error shapes, and the no-stable-ID fallback row whose
// ref shape never matches a listed node's ID ref.
func TestDriveContractIDRefRegressions(t *testing.T) {
	mock := newGDMock()
	env, feed := newIDRefEnv(t, mock, domain.ProviderDrive, mock.Caps())
	ctx := context.Background()

	items := childrenItems(t, env)
	dirID := findItem(items, "资料")["id"].(string)
	topID := findItem(items, "顶层.txt")["id"].(string)
	noteID := findItem(folderKids(t, env, dirID), "笔记.txt")["id"].(string)
	downloadItem(t, env, noteID)
	downloadItem(t, env, topID)

	// Local folder rename: child save by ID unaffected.
	code, out := env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": dirID, "newName": "资料2"})
	if code != 200 {
		t.Fatalf("folder rename: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("after folder rename"))
	if got, ok := mock.contentAt("资料2/笔记.txt"); !ok || got != "after folder rename" {
		t.Fatalf("child after folder rename = %q ok=%v", got, ok)
	}

	// Move the file to the root, then save: same file, no
	// duplicate left in the folder.
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": noteID, "newName": "笔记.txt", "newParentId": RootID("dom-1")})
	if code != 200 {
		t.Fatalf("move to root: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("at root"))
	if got, ok := mock.contentAt("笔记.txt"); !ok || got != "at root" {
		t.Fatalf("root save = %q ok=%v", got, ok)
	}
	if n := mock.countLive("笔记.txt"); n != 1 {
		t.Fatalf("live 笔记.txt count = %d, want 1", n)
	}

	// Remote move into a folder Finder has enumerated: the
	// changes DTO must report the new parent, not the old
	// one (the parent row's ref is its file ID, while the
	// change entry's parent ref is a display path).
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": "已知夹"})
	if code != 200 {
		t.Fatalf("mkdir 已知夹: %d %v", code, out)
	}
	knownDirID := out["id"].(string)
	_ = childrenItems(t, env)
	mock.mu.Lock()
	mock.moveLocked("gd-note-00000000001", "已知夹/笔记.txt")
	mock.delta = []domain.Node{mock.nodes["gd-note-00000000001"]}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	{
		raw, _ := json.Marshal(out["items"])
		var changed []map[string]any
		_ = json.Unmarshal(raw, &changed)
		found := false
		for _, it := range changed {
			if it["id"] == noteID {
				found = true
				if it["parentId"] != knownDirID {
					t.Fatalf("moved item parentId = %v, want 已知夹 %s", it["parentId"], knownDirID)
				}
			}
		}
		if !found {
			t.Fatalf("changes missing moved note: %v", changed)
		}
	}
	uploadEdit(t, env, noteID, []byte("in known folder"))
	if got, ok := mock.contentAt("已知夹/笔记.txt"); !ok || got != "in known folder" {
		t.Fatalf("save in known folder = %q ok=%v", got, ok)
	}

	// Remote move into a folder Finder has never enumerated:
	// two saves land in the new folder, still one file.
	mock.mu.Lock()
	mock.put("gd-newdir-000000001", "新夹", true, nil)
	mock.moveLocked("gd-note-00000000001", "新夹/笔记.txt")
	mock.delta = []domain.Node{mock.nodes["gd-note-00000000001"]}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	if code, out := env.do(t, "GET", "/dom-1/changes?anchor=0", nil); code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	uploadEdit(t, env, noteID, []byte("edit one"))
	uploadEdit(t, env, noteID, []byte("edit two"))
	if got, ok := mock.contentAt("新夹/笔记.txt"); !ok || got != "edit two" {
		t.Fatalf("upload after remote move = %q ok=%v", got, ok)
	}
	if n := mock.countLive("笔记.txt"); n != 1 {
		t.Fatalf("live 笔记.txt count = %d, want 1", n)
	}

	// Already trashed remotely: delete idempotent, children
	// of a trashed folder 404.
	mock.mu.Lock()
	mock.trashed["gd-top-000000000001"] = true
	mock.mu.Unlock()
	for i := 0; i < 2; i++ {
		code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": topID})
		if code != 200 {
			t.Fatalf("delete already-trashed #%d = %d %v, want 200", i, code, out)
		}
	}
	code, out = env.do(t, "POST", "/dom-1/mkdir", map[string]any{
		"parentId": "", "name": "临时夹"})
	if code != 200 {
		t.Fatalf("mkdir: %d %v", code, out)
	}
	tmpID := out["id"].(string)
	mock.mu.Lock()
	for id, n := range mock.nodes {
		if n.Name == "临时夹" {
			mock.trashed[id] = true
		}
	}
	mock.mu.Unlock()
	code, out = env.do(t, "GET", "/dom-1/children?parentId="+tmpID, nil)
	if code != 404 {
		t.Fatalf("children of trashed folder = %d %v, want 404", code, out)
	}

	// Materialised file trashed remotely, then saved:
	// conflict copy in place, no silent resurrection.
	mock.mu.Lock()
	mock.trashed["gd-note-00000000001"] = true
	mock.mu.Unlock()
	uploadEdit(t, env, noteID, []byte("local after remote trash"))
	if _, ok := mock.contentAt("新夹/笔记.txt"); ok {
		t.Fatal("remote-trashed file silently resurrected under original name")
	}
	foundCopy := false
	mock.mu.Lock()
	for id, n := range mock.nodes {
		if !mock.trashed[id] && strings.HasPrefix(strings.Trim(n.Path, "/"), "新夹/") &&
			strings.Contains(n.Name, "conflict copy") {
			foundCopy = true
		}
	}
	mock.mu.Unlock()
	if !foundCopy {
		t.Fatal("no conflict copy after remote trash + save")
	}

	// New file task item; case-only rename with a
	// no-stable-ID fallback row (ref is the create ref, not
	// the file ID a listing reports); trash restore keeps
	// the surrogate ID.
	caseID := createFile(t, env, "", "Case.txt", []byte("case"))
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_items SET stable_id='', ref='Case.txt' WHERE item_id=?`, caseID); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": caseID, "newName": "case.txt"})
	if code != 200 {
		t.Fatalf("case-only rename (no stable id) = %d %v, want 200", code, out)
	}
	code, out = env.do(t, "POST", "/dom-1/delete", map[string]any{"id": caseID})
	if code != 200 {
		t.Fatalf("delete case.txt: %d %v", code, out)
	}
	mock.mu.Lock()
	for id, n := range mock.nodes {
		if n.Name == "case.txt" {
			mock.trashed[id] = false
		}
	}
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

	// Backslash is a legal Drive name: create, save and
	// rename round-trip as one file.
	bsID := createFile(t, env, "", `a\b.txt`, []byte("bs"))
	downloadItem(t, env, bsID)
	uploadEdit(t, env, bsID, []byte("bs v2"))
	if got, ok := mock.contentAt(`a\b.txt`); !ok || got != "bs v2" {
		t.Fatalf("backslash save = %q ok=%v", got, ok)
	}
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": bsID, "newName": `a\b2.txt`})
	if code != 200 {
		t.Fatalf("backslash rename = %d %v, want 200", code, out)
	}
	if n := mock.countLive(`a\b2.txt`); n != 1 {
		t.Fatalf("live a\\b2.txt count = %d, want 1", n)
	}

	// Rename onto a case-variant sibling is still a
	// same-name conflict (FP policy), not a self-exemption.
	upperID := createFile(t, env, "", "Report.txt", []byte("r"))
	mock.mu.Lock()
	mock.put("gd-lower-0000000001", "report.txt", false, []byte("remote"))
	mock.mu.Unlock()
	_ = childrenItems(t, env)
	code, out = env.do(t, "POST", "/dom-1/rename", map[string]any{
		"id": upperID, "newName": "report.txt"})
	if code != 409 {
		t.Fatalf("rename onto case-variant sibling = %d %v, want 409", code, out)
	}

	// Same-name create rejected (user decision for Drive).
	rel := env.stageUpload(t, []byte("x"))
	code, _ = env.do(t, "POST", "/dom-1/upload", map[string]any{
		"parentId": "", "name": "report.txt", "stagingRelPath": rel, "size": 1})
	if code != 409 {
		t.Fatalf("same-name create = %d, want 409", code)
	}

	// Remote delete + recreate at the same path (different
	// file ID): the replacement is a new item, not the old
	// surrogate resurrected with the old base version.
	repID := createFile(t, env, "", "Rep.txt", []byte("old"))
	downloadItem(t, env, repID)
	mock.mu.Lock()
	var oldStable string
	for id, n := range mock.nodes {
		if n.Name == "Rep.txt" && !mock.trashed[id] {
			oldStable = id
			mock.trashed[id] = true
		}
	}
	gone := mock.nodes[oldStable]
	gone.Extra = map[string]string{"removed": "true"}
	replacement := mock.put("gd-rep-new-000000001", "Rep.txt", false, []byte("new"))
	mock.delta = []domain.Node{gone, replacement}
	mock.mu.Unlock()
	if err := feed.RoundOnce(ctx, "mnt-1"); err != nil {
		t.Fatal(err)
	}
	code, out = env.do(t, "GET", "/dom-1/changes?anchor=0", nil)
	if code != 200 {
		t.Fatalf("changes: %d %v", code, out)
	}
	{
		// The replacement's ref is a new file ID, outside
		// known scope until enumeration: changes carries
		// the delete, enumeration mints the new surrogate.
		raw, _ := json.Marshal(out["items"])
		var changed []map[string]any
		_ = json.Unmarshal(raw, &changed)
		sawDelete := false
		for _, it := range changed {
			if it["id"] == repID && it["deleted"] == true {
				sawDelete = true
			}
			if it["name"] == "Rep.txt" && it["deleted"] != true {
				t.Fatalf("replacement pushed before enumeration: %v", it)
			}
		}
		if !sawDelete {
			t.Fatalf("replaced file delete missing: %v", changed)
		}
	}
	// SWR: poll like Finder re-enumerating on signal.
	var item map[string]any
	for i := 0; i < 100; i++ {
		item = findItem(childrenItems(t, env), "Rep.txt")
		if item != nil && item["id"] != repID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if item == nil || item["id"] == repID {
		t.Fatalf("replacement enumerated as old surrogate: %v", item)
	}
}
