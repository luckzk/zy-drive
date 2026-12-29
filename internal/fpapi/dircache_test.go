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
	return newCacheEnvWrapped(t, nil)
}

// newCacheEnvWrapped lets a test wrap the provider (blocking
// or failing List) while keeping the same fixture.
func newCacheEnvWrapped(t *testing.T, wrap func(storage.Provider) storage.Provider) *cacheEnv {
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
	var prov storage.Provider = count
	if wrap != nil {
		prov = wrap(count)
	}
	env := &cacheEnv{mock: mock, count: count, db: db, signals: make(chan string, 16)}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return prov, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return prov, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "工作", Provider: domain.ProviderOneDrive,
				Status: domain.MountOK, Caps: mock.Caps()}, nil
		},
		MountWritable:    func(string) bool { return true },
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
	p.index = map[string]int{}
	p.mu.Unlock()
	p.enqueue(dom, "refresh-dir", prioRefresh, 0)
	p.enqueue(dom, "frontier-dir", prioFrontier, 3)
	p.enqueue(dom, "child-dir", prioChildren, 2)
	p.enqueue(dom, "user-dir", prioUser, 1)
	p.mu.Lock()
	job, ok := p.pickLocked(time.Now())
	p.mu.Unlock()
	if !ok || job.parentID != "user-dir" {
		t.Fatalf("first pick = %+v, want user-dir", job)
	}
	// No deep-idle pause (2026-12-29): background frontier
	// work runs however long Finder has been untouched.
	// One in flight per drive: clear the user job's mark.
	p.mu.Lock()
	delete(p.inflight, "dom-1")
	job, ok = p.pickLocked(time.Now())
	p.mu.Unlock()
	if !ok || job.parentID != "child-dir" {
		t.Fatalf("second pick = %+v, want child-dir", job)
	}
	p.mu.Lock()
	delete(p.inflight, "dom-1")
	job, ok = p.pickLocked(time.Now())
	p.mu.Unlock()
	if !ok || job.parentID != "frontier-dir" {
		t.Fatalf("frontier must outrank refresh, got %+v", job)
	}
	// Battery: background pauses (visibly), user still runs.
	off := false
	onACPowerOverride = &off
	defer func() { onACPowerOverride = nil }()
	p.mu.Lock()
	delete(p.inflight, "dom-1")
	_, ok = p.pickLocked(time.Now())
	remaining := len(p.queue)
	p.mu.Unlock()
	if ok || remaining != 1 {
		t.Fatalf("battery pick ok=%v remaining=%d, want refresh queued", ok, remaining)
	}
	// Backoff pause: background stays queued on AC too.
	on := true
	onACPowerOverride = &on
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute)
	_, ok = p.pickLocked(time.Now())
	p.mu.Unlock()
	if ok {
		t.Fatal("background job ran during domain backoff pause")
	}
}

// Whole-tree prefetch (2026-12-21): no depth/count caps —
// a chain deeper than the old 6-level limit and a drive
// with more than the old 2000-folder cap both warm fully,
// and pending drains to zero.
func TestPrefetchWholeTreeNoCaps(t *testing.T) {
	oldPace := PrefetchPace
	PrefetchPace = 0
	defer func() { PrefetchPace = oldPace }()
	env := newCacheEnv(t)
	// 12-deep chain.
	path := ""
	for i := 1; i <= 12; i++ {
		path += fmt.Sprintf("/deep%d", i)
		id := fmt.Sprintf("deep%d", i)
		env.mock.put(domain.Node{Ref: id, StableID: id, Path: path,
			Name: fmt.Sprintf("deep%d", i), IsDir: true, Size: -1}, nil)
	}
	// 2100 sibling folders (past the old 2000 cap).
	for i := 0; i < 2100; i++ {
		id := fmt.Sprintf("bulk%04d", i)
		env.mock.put(domain.Node{Ref: id, StableID: id, Path: "/" + id,
			Name: id, IsDir: true, Size: -1}, nil)
	}
	// Root may already be cached without the new folders:
	// mark stale and re-seed, like a restart resume.
	_ = env.db.FPDirCacheMarkStale("dom-1", "")
	env.srv.prefetch.seed()
	deadline := time.Now().Add(60 * time.Second)
	for {
		rows, err := env.db.FPDirCacheList("dom-1")
		split, perr := env.db.FPDirCachePendingSplit("dom-1", time.Now().Add(-DirCacheTTL))
		pending := split.Uncached
		if err == nil && perr == nil && len(rows) >= 2113 && pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("whole tree not warmed: rows=%d pending=%d err=%v perr=%v",
				len(rows), pending, err, perr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A folder pointing back at its own ancestor is
// circuit-broken (log + Settings warning), not crawled.
func TestPrefetchCycleCircuitBreaker(t *testing.T) {
	env := newCacheEnv(t)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	for _, it := range []*cache.FPItem{
		{DomainID: "dom-1", ItemID: "cyc-a", ParentID: "", Name: "a", IsDir: true, Ref: "cyc-a"},
		{DomainID: "dom-1", ItemID: "cyc-b", ParentID: "cyc-a", Name: "b", IsDir: true, Ref: "cyc-b"},
	} {
		if err := env.db.UpsertFPItem(it); err != nil {
			t.Fatal(err)
		}
	}
	p := env.srv.prefetch
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute) // hold the worker
	p.queue = nil
	p.index = map[string]int{}
	p.mu.Unlock()
	// b's listing contains a again — a cycle.
	env.srv.enqueueChildren(dom, "cyc-b",
		[]*cache.FPItem{{ItemID: "cyc-a", Name: "a", IsDir: true}}, prioFrontier, 2)
	p.mu.Lock()
	queued := len(p.queue)
	p.mu.Unlock()
	if queued != 0 {
		t.Fatalf("cycle branch queued %d jobs, want 0", queued)
	}
	row, err := env.db.FPDomainByID("dom-1")
	if err != nil || row == nil || row.LastError == "" {
		t.Fatalf("cycle warning not recorded: %+v err=%v", row, err)
	}
}

// Restart resume: a known folder with no cached listing
// (frontier left by a previous run) is re-queued by seed.
func TestPrefetchSeedResumesFrontier(t *testing.T) {
	env := newCacheEnv(t)
	waitFor(t, "initial BFS", func() bool {
		rows, err := env.db.FPDirCacheList("dom-1")
		return err == nil && len(rows) >= 3
	})
	if err := env.db.UpsertFPItem(&cache.FPItem{
		DomainID: "dom-1", ItemID: "resume-dir", ParentID: "",
		Name: "resume", IsDir: true, Ref: "dir1"}); err != nil {
		t.Fatal(err)
	}
	p := env.srv.prefetch
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute)
	p.queue = nil
	p.index = map[string]int{}
	p.mu.Unlock()
	p.seed()
	p.mu.Lock()
	found := false
	for _, q := range p.queue {
		if q.parentID == "resume-dir" {
			found = true
		}
	}
	p.mu.Unlock()
	if !found {
		t.Fatal("seed did not re-queue uncached frontier folder")
	}
}

func TestPrefetchNotFoundClassification(t *testing.T) {
	for _, msg := range []string{
		"onedrive: no such file or folder: /AiGo/x: storage: not found",
		"drive: 404 not found", "dropbox: path/not_found/..",
	} {
		if !isNotFoundErr(fmt.Errorf("%s", msg)) {
			t.Fatalf("not classified as not-found: %s", msg)
		}
	}
	if isNotFoundErr(fmt.Errorf("429 too many requests")) {
		t.Fatal("429 misclassified as not-found")
	}
}
