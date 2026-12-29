// SPDX-License-Identifier: MPL-2.0
package fpapi

// Content cache + small-file prefetch tests
// (contentcache.go): enumeration triggers prefetch, the
// threshold / per-folder caps bound it, disabling stops
// it, a cache hit needs no provider read, a cloud change
// (feed entry or fingerprint move) invalidates, LRU trim
// evicts oldest-access first, vault content never enters,
// and removing a domain drops its cache.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/changefeed"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// openCountingProvider wraps mockProvider counting OpenRead
// calls (the provider read a cache hit must avoid) and
// tracking peak concurrency.
type openCountingProvider struct {
	*mockProvider
	opens   atomic.Int32
	cur     atomic.Int32
	peak    atomic.Int32
	delay   time.Duration
	failFor map[string]bool
}

func (c *openCountingProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	c.opens.Add(1)
	n := c.cur.Add(1)
	for {
		p := c.peak.Load()
		if n <= p || c.peak.CompareAndSwap(p, n) {
			break
		}
	}
	defer c.cur.Add(-1)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	if c.failFor[ref] {
		return nil, fmt.Errorf("mock: 500 boom")
	}
	return c.mockProvider.OpenRead(ctx, ref)
}

type contentEnv struct {
	*testEnv
	prov *openCountingProvider
}

func newContentEnv(t *testing.T, settings map[string]string, vaultPaths []string) *contentEnv {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SQL.Close() })
	for k, v := range settings {
		if err := db.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
	}
	mock := newMock()
	prov := &openCountingProvider{mockProvider: mock}
	env := &testEnv{mock: mock, db: db, token: "test-token", pro: true,
		staging: t.TempDir()}
	feed := changefeed.New(db, func(string) (storage.Provider, error) { return prov, nil }, nil)
	env.srv = New(Deps{
		DB:          db,
		ProviderFor: func(string) (storage.Provider, error) { return prov, nil },
		MountInfo: func(string) (MountInfo, error) {
			return MountInfo{DisplayName: "工作", Provider: domain.ProviderOneDrive,
				Status: domain.MountOK, Caps: mock.Caps()}, nil
		},
		MountWritable: func(string) bool { return true },
		Feed:          feed, StagingRoot: env.staging, Version: "test",
		VaultPaths: func(string) []string { return vaultPaths },
	})
	if err := env.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.srv.Close)
	env.base = fmt.Sprintf("http://127.0.0.1:%d/fp/v1", env.srv.Port())
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1",
		DisplayName: "工作", State: "on", Token: env.token}
	if err := db.UpsertFPDomain(dom); err != nil {
		t.Fatal(err)
	}
	return &contentEnv{env, prov}
}

func (e *contentEnv) cacheBins(t *testing.T) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(e.staging, "content-cache", "dom-1", "*.bin"))
	return files
}

func waitContentFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 250; i++ {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func (e *contentEnv) download(t *testing.T, itemID string) string {
	t.Helper()
	code, out := e.do(t, "POST", "/dom-1/download", map[string]any{"id": itemID})
	if code != 200 {
		t.Fatalf("download: %d %v", code, out)
	}
	done := e.waitTask(t, out["taskId"].(string))
	raw, err := os.ReadFile(filepath.Join(e.staging, done["stagingPath"].(string)))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestContentPrefetchOnEnumerateThenHit(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	if doc == nil {
		t.Fatalf("children missing doc: %v", items)
	}
	// Prefetch warms the 5-byte file; the native doc (size
	// unknown) is not prefetched.
	waitContentFor(t, "prefetch cache file", func() bool { return len(env.cacheBins(t)) == 1 })
	opensAfterPrefetch := env.prov.opens.Load()
	if opensAfterPrefetch != 1 {
		t.Fatalf("prefetch opens = %d, want 1", opensAfterPrefetch)
	}
	if got := env.download(t, doc["id"].(string)); got != "hello" {
		t.Fatalf("cache-hit content = %q", got)
	}
	if env.prov.opens.Load() != opensAfterPrefetch {
		t.Fatalf("cache hit still read provider: opens %d -> %d",
			opensAfterPrefetch, env.prov.opens.Load())
	}
}

func TestContentPrefetchDisabled(t *testing.T) {
	env := newContentEnv(t, map[string]string{SettingContentPrefetchEnabled: "0"}, nil)
	childrenItems(t, env.testEnv)
	time.Sleep(400 * time.Millisecond)
	if n := len(env.cacheBins(t)); n != 0 {
		t.Fatalf("disabled prefetch cached %d files", n)
	}
	if env.prov.opens.Load() != 0 {
		t.Fatalf("disabled prefetch opened provider %d times", env.prov.opens.Load())
	}
}

func TestContentPrefetchThresholdAndFolderCap(t *testing.T) {
	oldCap := contentPrefetchFolderMaxBytes
	contentPrefetchFolderMaxBytes = 250 // bytes, test-shrunk
	t.Cleanup(func() { contentPrefetchFolderMaxBytes = oldCap })
	env := newContentEnv(t, map[string]string{
		SettingContentPrefetchThresholdKB: "256",
	}, nil)
	// Three 100-byte files + one over-threshold file.
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("s%d", i)
		env.mock.put(domain.Node{Ref: id, StableID: id,
			Path: fmt.Sprintf("/小文件%d.txt", i), Name: fmt.Sprintf("小文件%d.txt", i),
			Size: 100, Version: "v1"}, bytes.Repeat([]byte("x"), 100))
	}
	env.mock.put(domain.Node{Ref: "big", StableID: "big",
		Path: "/大文件.bin", Name: "大文件.bin",
		Size: 300 << 10, Version: "v1"}, bytes.Repeat([]byte("y"), 300<<10))
	childrenItems(t, env.testEnv)
	// Folder cap 250B: the 5-byte doc + two 100-byte files
	// fit (205B); the third small file and the big file do
	// not get prefetched.
	waitContentFor(t, "capped prefetch", func() bool { return len(env.cacheBins(t)) == 3 })
	time.Sleep(300 * time.Millisecond)
	if n := len(env.cacheBins(t)); n != 3 {
		t.Fatalf("cached %d files, want 3 (folder cap + threshold)", n)
	}
}

func TestContentCacheChangeInvalidation(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	waitContentFor(t, "prefetch", func() bool { return len(env.cacheBins(t)) == 1 })

	// Cloud edit + remote change entry: cache drops at once.
	env.mock.mu.Lock()
	n := env.mock.nodes["f1"]
	n.Version = "v2"
	n.Size = 5
	env.mock.nodes["f1"] = n
	env.mock.content["f1"] = []byte("world")
	env.mock.mu.Unlock()
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{MountID: "mnt-1", StableID: "f1", Ref: "f1", Kind: "upsert", Origin: "remote"},
	})
	if n := len(env.cacheBins(t)); n != 0 {
		t.Fatalf("cache survived remote change: %d files", n)
	}
	// Next open re-downloads the new version, never stale.
	if got := env.download(t, doc["id"].(string)); got != "world" {
		t.Fatalf("after change content = %q, want world", got)
	}
}

func TestContentCacheFingerprintMismatchDrops(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	waitContentFor(t, "prefetch", func() bool { return len(env.cacheBins(t)) == 1 })
	// Item row moves to a new version without a feed entry
	// (listing discovered it): lookup must refuse + drop.
	it, err := env.db.FPItemByID("dom-1", doc["id"].(string))
	if err != nil || it == nil {
		t.Fatalf("item row: %v %v", it, err)
	}
	it.Version = "v9"
	_ = env.db.UpsertFPItem(it)
	dom, _ := env.db.FPDomainByID("dom-1")
	if _, _, ok := env.srv.contentCacheLookup(dom, it); ok {
		t.Fatal("stale fingerprint served from cache")
	}
	if n := len(env.cacheBins(t)); n != 0 {
		t.Fatalf("mismatched entry not dropped: %d files", n)
	}
}

func TestContentCacheMaterialiseThenHit(t *testing.T) {
	env := newContentEnv(t, map[string]string{SettingContentPrefetchEnabled: "0"}, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	if got := env.download(t, doc["id"].(string)); got != "hello" {
		t.Fatalf("first download = %q", got)
	}
	if env.prov.opens.Load() != 1 {
		t.Fatalf("opens = %d, want 1", env.prov.opens.Load())
	}
	// Materialised copy stayed cached: second open is a hit
	// even with prefetch disabled.
	if got := env.download(t, doc["id"].(string)); got != "hello" {
		t.Fatalf("second download = %q", got)
	}
	if env.prov.opens.Load() != 1 {
		t.Fatalf("second open re-read provider: opens=%d", env.prov.opens.Load())
	}
}

func TestContentCacheVaultExcluded(t *testing.T) {
	env := newContentEnv(t, nil, []string{"保险库"})
	env.mock.put(domain.Node{Ref: "vdir", StableID: "vdir", Path: "/保险库",
		Name: "保险库", IsDir: true, Size: -1}, nil)
	env.mock.put(domain.Node{Ref: "vf", StableID: "vf", Path: "/保险库/秘密.txt",
		Name: "秘密.txt", Size: 6, Version: "v1"}, []byte("secret"))
	items := childrenItems(t, env.testEnv)
	vdir := findItem(items, "保险库")
	if vdir == nil {
		t.Fatalf("vault folder missing: %v", items)
	}
	code, out := env.do(t, "GET", "/dom-1/children?parentId="+vdir["id"].(string), nil)
	if code != 200 {
		t.Fatalf("vault children: %d %v", code, out)
	}
	time.Sleep(400 * time.Millisecond)
	// Only the plain doc from the root enumeration may be
	// cached; the vault file must not be.
	bins := env.cacheBins(t)
	for _, b := range bins {
		raw, _ := os.ReadFile(b)
		if string(raw) == "secret" {
			t.Fatal("vault content entered plaintext cache via prefetch")
		}
	}
	// Materialising the vault file must not cache it either.
	vaultItems := out["items"].([]any)
	vfID := vaultItems[0].(map[string]any)["id"].(string)
	if got := env.download(t, vfID); got != "secret" {
		t.Fatalf("vault download = %q", got)
	}
	for _, b := range env.cacheBins(t) {
		raw, _ := os.ReadFile(b)
		if string(raw) == "secret" {
			t.Fatal("vault content entered plaintext cache via materialise")
		}
	}
}

func TestContentCacheLRUTrimAndRemoveDomain(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "content-cache", "dom-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, size int, age time.Duration) string {
		p := filepath.Join(dir, name+".bin")
		if err := os.WriteFile(p, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, name+".json"), []byte("{}"), 0o600)
		mt := time.Now().Add(-age)
		_ = os.Chtimes(p, mt, mt)
		return p
	}
	oldest := write("a", 100, 3*time.Hour)
	write("b", 100, 2*time.Hour)
	newest := write("c", 100, time.Hour)
	// Limit 250: total 300 -> evict oldest-access first
	// until <= 225, i.e. only "a" goes.
	TrimContentCache(root, 250, "")
	if _, err := os.Stat(oldest); !os.IsNotExist(err) {
		t.Fatal("oldest entry not evicted")
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatal("newest entry wrongly evicted")
	}
	usage := ContentCacheUsage(root)
	if len(usage) != 1 || usage[0].FileCount != 2 || usage[0].SizeBytes != 200 {
		t.Fatalf("usage = %+v", usage)
	}
	RemoveContentCacheDomain(root, "dom-1")
	if usage := ContentCacheUsage(root); len(usage) != 0 {
		t.Fatalf("domain cache survived removal: %+v", usage)
	}
}

func TestFingerprintMatches(t *testing.T) {
	base := &cache.FPItem{Version: "v1", Hash: "ABC", Size: 10, ModTime: "2026-12-29T00:00:00Z"}
	cases := []struct {
		meta contentMeta
		want bool
	}{
		{contentMeta{Version: "v1"}, true},
		{contentMeta{Version: "v2"}, false},
		{contentMeta{Hash: "abc"}, true},
		{contentMeta{Hash: "def"}, false},
		{contentMeta{NodeSize: 10}, true},
		{contentMeta{NodeSize: 11}, false},
		{contentMeta{ModTime: "2026-12-29T00:00:00Z"}, true},
		{contentMeta{ModTime: "2026-12-28T00:00:00Z"}, false},
		{contentMeta{}, false}, // nothing comparable: untrusted
		{contentMeta{Version: "v1", NodeSize: 11}, false},
	}
	for i, c := range cases {
		if got := c.meta.fingerprintMatches(base); got != c.want {
			t.Errorf("case %d: got %v want %v", i, got, c.want)
		}
	}
}

// Prefetch concurrency: at most 1 per drive even with many
// queued small files (same-account serial), and it yields
// while a user download is in flight.
func TestContentPrefetchPerDriveSerial(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	env.prov.delay = 30 * time.Millisecond
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("p%d", i)
		env.mock.put(domain.Node{Ref: id, StableID: id,
			Path: fmt.Sprintf("/文件%d.txt", i), Name: fmt.Sprintf("文件%d.txt", i),
			Size: 10, Version: "v1"}, bytes.Repeat([]byte("z"), 10))
	}
	childrenItems(t, env.testEnv)
	waitContentFor(t, "all prefetched", func() bool { return len(env.cacheBins(t)) == 7 })
	if peak := env.prov.peak.Load(); peak != 1 {
		t.Fatalf("prefetch peak concurrency on one drive = %d, want 1", peak)
	}
}
