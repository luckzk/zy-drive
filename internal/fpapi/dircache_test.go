// SPDX-License-Identifier: MPL-2.0
package fpapi

// Directory-metadata cache tests (2026-12-19): miss→hit,
// stale-while-revalidate, change invalidation, TTL,
// prefetch priority/power policy and BFS warm-up.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/changefeed"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

type countingProvider struct {
	*mockProvider
	mu     sync.Mutex
	counts map[string]int
}

func (c *countingProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	c.mu.Lock()
	c.counts[ref]++
	c.mu.Unlock()
	return c.mockProvider.List(ctx, ref)
}

func (c *countingProvider) count(ref string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[ref]
}

type cacheEnv struct {
	srv     *Server
	mock    *mockProvider
	count   *countingProvider
	db      *cache.DB
	base    string
	signals chan string
}

func newCacheEnv(t *testing.T) *cacheEnv {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	mock := newMock()
	// Nested folders for BFS: /照片/2026 with a file inside.
	mock.put(domain.Node{Ref: "dir2", StableID: "dir2", Path: "/照片/2026",
		Name: "2026", IsDir: true, Size: -1}, nil)
	mock.put(domain.Node{Ref: "f2", StableID: "f2", Path: "/照片/2026/a.jpg",
		Name: "a.jpg", Size: 3, Version: "v1"}, []byte("jpg"))
	count := &countingProvider{mockProvider: mock, counts: map[string]int{}}
	env := &cacheEnv{mock: mock, count: count, db: db, signals: make(chan string, 16)}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return count, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return count, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "工作", Provider: domain.ProviderOneDrive,
				Status: domain.MountOK, Caps: mock.Caps()}, nil
		},
		ProEntitled:      func() bool { return true },
		Feed:             feed,
		StagingRoot:      t.TempDir(),
		Version:          "test",
		SignalEnumerator: func(id string) { env.signals <- id },
	})
	// Domain row before Start so the prefetch seeder sees it.
	if err := db.UpsertFPDomain(&cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "工作", State: "on", Token: "test-token"}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.srv.Close)
	env.base = fmt.Sprintf("http://127.0.0.1:%d/fp/v1", env.srv.Port())
	return env
}

func (e *cacheEnv) children(t *testing.T, parentID string) (bool, []map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", e.base+"/dom-1/children?parentId="+parentID, nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Items  []map[string]any `json:"items"`
		Cached bool             `json:"cached"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("children %d %s", resp.StatusCode, raw)
	}
	return out.Cached, out.Items
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 250; i++ {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestDirCacheMissThenHit(t *testing.T) {
	env := newCacheEnv(t)
	// Prefetch may warm the root first; either way the
	// second enumeration is a cache hit with no new List.
	_, items := env.children(t, "")
	if findItem(items, "报告.docx") == nil {
		t.Fatalf("root items missing: %v", items)
	}
	waitFor(t, "root cached", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		return row != nil && !row.Stale
	})
	before := env.count.count("")
	cached, _ := env.children(t, "")
	if !cached {
		t.Fatal("second enumeration not cached")
	}
	if got := env.count.count(""); got != before {
		t.Fatalf("cache hit still listed root: %d -> %d", before, got)
	}
}

func TestDirCacheStaleWhileRevalidate(t *testing.T) {
	env := newCacheEnv(t)
	_, _ = env.children(t, "")
	waitFor(t, "root cached", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		return row != nil
	})
	// Remote adds a file; invalidation marks root stale.
	env.mock.put(domain.Node{Ref: "f9", StableID: "f9", Path: "/新文件.txt",
		Name: "新文件.txt", Size: 1, Version: "v1"}, []byte("x"))
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Ref: "f9", StableID: "f9", ParentRef: "", Name: "新文件.txt"},
	})
	if row, _ := env.db.FPDirCacheGet("dom-1", ""); row == nil || !row.Stale {
		t.Fatalf("root not marked stale: %+v", row)
	}
	// SWR: cached listing served immediately (new file may
	// or may not be in yet — refresh is async), then the
	// refresh lands and signals Finder.
	cached, _ := env.children(t, "")
	if !cached {
		t.Fatal("stale enumeration should serve cache")
	}
	waitFor(t, "refresh lands", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		if row == nil || row.Stale {
			return false
		}
		_, items := env.children(t, "")
		return findItem(items, "新文件.txt") != nil
	})
	select {
	case <-env.signals:
	case <-time.After(2 * time.Second):
		t.Fatal("no enumerator signal after stale refresh")
	}
}

func TestDirCacheTTLExpiryRefreshes(t *testing.T) {
	env := newCacheEnv(t)
	_, _ = env.children(t, "")
	waitFor(t, "root cached", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		return row != nil
	})
	old := time.Now().UTC().Add(-DirCacheTTL - time.Minute).Format(time.RFC3339Nano)
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_dir_cache SET cached_at = ? WHERE domain_id = 'dom-1'`, old); err != nil {
		t.Fatal(err)
	}
	before := env.count.count("")
	cached, _ := env.children(t, "")
	if !cached {
		t.Fatal("TTL-expired enumeration should still serve cache first")
	}
	waitFor(t, "TTL refresh", func() bool {
		return env.count.count("") > before
	})
}

func TestPrefetchBFSWarmsSubfolders(t *testing.T) {
	env := newCacheEnv(t)
	// No enumeration at all: the seeder BFS must cache root
	// and the nested folders on its own.
	waitFor(t, "BFS caches nested dirs", func() bool {
		rows, err := env.db.FPDirCacheList("dom-1")
		return err == nil && len(rows) >= 3 // root, 照片, 2026
	})
	// Opening the second level is now a local hit.
	_, items := env.children(t, "")
	dir := findItem(items, "照片")
	if dir == nil {
		t.Fatalf("照片 missing: %v", items)
	}
	cached, kids := env.children(t, dir["id"].(string))
	if !cached || findItem(kids, "2026") == nil {
		t.Fatalf("second level not a cache hit: cached=%v kids=%v", cached, kids)
	}
}

func TestPrefetchPriorityAndPowerPolicy(t *testing.T) {
	env := newCacheEnv(t)
	p := env.srv.prefetch
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1"}
	// Drain whatever the seeder queued, then queue in
	// reverse priority order.
	p.mu.Lock()
	p.queue = nil
	p.mu.Unlock()
	p.enqueue(dom, "bg-dir", prioBackground, 3)
	p.enqueue(dom, "child-dir", prioChildren, 2)
	p.enqueue(dom, "user-dir", prioUser, 1)
	p.mu.Lock()
	job, ok := p.pickLocked(time.Now())
	p.mu.Unlock()
	if !ok || job.parentID != "user-dir" {
		t.Fatalf("first pick = %+v, want user-dir", job)
	}
	// Deep idle: background pauses, children/user still run.
	env.srv.activityMu.Lock()
	env.srv.activityAt = time.Now().Add(-PrefetchDeepIdleAfter - time.Minute)
	env.srv.activityMu.Unlock()
	p.mu.Lock()
	job, ok = p.pickLocked(time.Now())
	remaining := len(p.queue)
	p.mu.Unlock()
	if !ok || job.parentID != "child-dir" || remaining != 1 {
		t.Fatalf("deep-idle pick = %+v remaining=%d, want child-dir + bg queued", job, remaining)
	}
	// Backoff pause: background stays queued.
	env.srv.touchActivity()
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute)
	_, ok = p.pickLocked(time.Now())
	p.mu.Unlock()
	if ok {
		t.Fatal("background job ran during domain backoff pause")
	}
}
