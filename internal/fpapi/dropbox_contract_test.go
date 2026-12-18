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
	var out []domain.Node
	for _, n := range m.nodes {
		if parentOf(n.Ref) == strings.Trim(ref, "/") {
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
	n, ok := m.nodes[src]
	if !ok {
		return fmt.Errorf("dropbox api 409: path/not_found/")
	}
	delete(m.nodes, src)
	n.Ref, n.Path = dst, "/"+dst
	n.Name = dst[strings.LastIndex(dst, "/")+1:]
	m.nodes[dst] = n // StableID unchanged: id survives rename
	if data, ok := m.content[src]; ok {
		m.content[dst] = data
		delete(m.content, src)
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
	delete(m.nodes, ref)
	delete(m.content, ref)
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
		ProEntitled: func() bool { return env.pro },
		Feed:        feed, StagingRoot: env.staging, Version: "test",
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
