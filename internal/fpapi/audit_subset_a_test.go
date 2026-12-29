// SPDX-License-Identifier: MPL-2.0
package fpapi

// Audit subset A (2026-12-29): content-cache version
// safety — hash-skip against a moved remote, desktop
// invalidation, feed-unhealthy degradation, vault
// exclusion on the hit side and on moves, asynchronous
// prefetch queueing with caps that count already-queued
// files, mid-download yield, and store/lookup atomicity.

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

func sha1HexA(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func cachedDoc(t *testing.T, env *contentEnv) (string, *cache.FPDomain, *cache.FPItem) {
	t.Helper()
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	if doc == nil {
		t.Fatalf("children missing doc: %v", items)
	}
	waitContentFor(t, "prefetch cache file", func() bool { return len(env.cacheBins(t)) == 1 })
	dom, _ := env.db.FPDomainByID("dom-1")
	it, err := env.db.FPItemByID("dom-1", doc["id"].(string))
	if err != nil || it == nil {
		t.Fatalf("item row: %v %v", it, err)
	}
	return doc["id"].(string), dom, it
}

// Item 2: saving an unchanged local copy after the cloud
// moved on hash-skips, but the old bytes must not enter
// the cache under the new version and the base must not
// advance to it.
func TestHashSkipRemoteChangedDoesNotCacheOldBytes(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	docID, _, _ := cachedDoc(t, env)
	if got := env.download(t, docID); got != "hello" {
		t.Fatalf("download = %q", got)
	}
	// Materialisation base = v1 / sha1("hello").
	it, _ := env.db.FPItemByID("dom-1", docID)
	it.BaseVersion = "v1"
	it.BaseHash = sha1HexA("hello")
	it.HashKind = "sha1"
	_ = env.db.UpsertFPItem(it)
	// Cloud moves to v2 behind our back.
	env.mock.mu.Lock()
	n := env.mock.nodes["f1"]
	n.Version = "v2"
	n.Hash = sha1HexA("world")
	env.mock.nodes["f1"] = n
	env.mock.content["f1"] = []byte("world")
	env.mock.mu.Unlock()

	rel := env.stageUpload(t, []byte("hello"))
	code, out := env.do(t, "POST", "/dom-1/upload", map[string]any{
		"id": docID, "stagingRelPath": rel, "size": 5,
	})
	if code != 200 {
		t.Fatalf("upload: %d %v", code, out)
	}
	done := env.waitTask(t, out["taskId"].(string))
	if done["skipped"] != true {
		t.Fatalf("task = %v, want hash-skip", done)
	}
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("old bytes cached under new version: %v", bins)
	}
	row, _ := env.db.FPItemByID("dom-1", docID)
	if row.BaseVersion != "v1" || row.Version != "v2" {
		t.Fatalf("row base=%q version=%q, want base v1 / version v2",
			row.BaseVersion, row.Version)
	}
	// Next open fetches the new cloud version.
	if got := env.download(t, docID); got != "world" {
		t.Fatalf("download after skip = %q, want world", got)
	}
}

// Item 3: desktop-side invalidation entry points drop the
// copy (by ref, by stable ID, by folder prefix), and an
// unhealthy feed degrades an old copy to a re-download
// instead of serving it indefinitely.
func TestDesktopInvalidationAndFeedDegrade(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	_, dom, it := cachedDoc(t, env)

	if n := env.srv.InvalidateContentForDesktopChange("mnt-1", []string{"f1"}, nil); n != 1 {
		t.Fatalf("desktop invalidation dropped %d, want 1", n)
	}
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("cache survived desktop invalidation: %v", bins)
	}
	// Re-cache via download, then drop by stable ID through
	// the file-level entry point (other process).
	if got := env.download(t, it.ItemID); got != "hello" {
		t.Fatalf("download = %q", got)
	}
	waitContentFor(t, "re-cached", func() bool { return len(env.cacheBins(t)) == 1 })
	if n := DropContentCacheForRefs(env.staging, "mnt-1", nil, []string{"f1"}); n != 1 {
		t.Fatalf("stable-ID invalidation dropped %d, want 1", n)
	}
	// Folder-prefix matching on sidecars.
	dir := filepath.Join(env.staging, "content-cache", "dom-1")
	meta := contentMeta{ItemID: "x1", MountID: "mnt-1", Ref: "docs/a.txt",
		Bin: "x1.bin", Bytes: 1, Version: "v1", StoredAt: time.Now().Unix()}
	raw, _ := json.Marshal(meta)
	_ = os.WriteFile(filepath.Join(dir, "x1.json"), raw, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "x1.bin"), []byte("x"), 0o600)
	if n := DropContentCacheForRefs(env.staging, "mnt-1", []string{"docs"}, nil); n != 1 {
		t.Fatalf("folder-prefix invalidation dropped %d, want 1", n)
	}

	// Feed degrade: the fixture feed never runs, so a copy
	// older than the unhealthy bound must not hit, but the
	// entry is kept for when the feed recovers.
	if got := env.download(t, it.ItemID); got != "hello" {
		t.Fatalf("download = %q", got)
	}
	waitContentFor(t, "re-cached again", func() bool { return len(env.cacheBins(t)) == 1 })
	row, _ := env.db.FPItemByID("dom-1", it.ItemID)
	if _, _, ok := env.srv.contentCacheLookupHit(dom, row); !ok {
		t.Fatal("fresh copy should hit even with the feed down")
	}
	_, metaPath := env.srv.contentCachePaths("dom-1", it.ItemID)
	m, ok := readContentMeta(metaPath)
	if !ok {
		t.Fatal("sidecar missing")
	}
	m.StoredAt = time.Now().Add(-2 * contentCacheUnhealthyMaxAge).Unix()
	raw, _ = json.Marshal(m)
	_ = os.WriteFile(metaPath, raw, 0o600)
	if _, _, ok := env.srv.contentCacheLookupHit(dom, row); ok {
		t.Fatal("old copy served while feed unhealthy")
	}
	if bins := env.cacheBins(t); len(bins) != 1 {
		t.Fatalf("degraded entry should be kept, bins=%v", bins)
	}
}

// Item 4: vault exclusion on the hit side — a vault
// registered after caching, a move into a vault, and a
// vault-list error all refuse and drop the plaintext
// copy.
func TestVaultHitSideExclusion(t *testing.T) {
	env := newContentEnv(t, nil, nil)
	_, dom, it := cachedDoc(t, env)
	// Register a vault over the cached file after the fact
	// (DB source; the app callback knows nothing).
	if err := env.db.InsertVault(&cache.VaultRow{
		ID: "vault-1", MountID: "mnt-1", Path: "报告.docx",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := env.srv.contentCacheLookupHit(dom, it); ok {
		t.Fatal("vault content served from plaintext cache")
	}
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("vault plaintext copy not dropped: %v", bins)
	}
}

func TestVaultMoveDropsPlaintextAndListErrorFailsClosed(t *testing.T) {
	env := newContentEnv(t, nil, []string{"保险库"})
	_, dom, it := cachedDoc(t, env)
	// Move the cached file under the vault folder row.
	vdir := &cache.FPItem{DomainID: "dom-1", ItemID: "vdir-item",
		StableID: "vdir", Ref: "vdir", Name: "保险库", IsDir: true, Size: -1}
	_ = env.db.UpsertFPItem(vdir)
	it.ParentID = "vdir-item"
	_ = env.db.UpsertFPItem(it)
	if _, _, ok := env.srv.contentCacheLookupHit(dom, it); ok {
		t.Fatal("moved-into-vault file served from cache")
	}
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("plaintext copy survived vault move: %v", bins)
	}
	// Renaming the vault folder itself: wasVault drops the
	// whole tree even though the registered path no
	// longer matches afterwards.
	it.ParentID = ""
	_ = env.db.UpsertFPItem(it)
	node := domain.Node{Ref: "f1", StableID: "f1", Name: "报告.docx",
		Size: 5, Version: "v1", Hash: "abc", HashKind: "sha1"}
	env.srv.storeContentCopy(dom, it, node,
		filepath.Join(env.staging, "seed.bin"))
	// seed.bin does not exist yet; write then store again.
	_ = os.WriteFile(filepath.Join(env.staging, "seed.bin"), []byte("hello"), 0o600)
	env.srv.storeContentCopy(dom, it, node,
		filepath.Join(env.staging, "seed.bin"))
	if bins := env.cacheBins(t); len(bins) != 1 {
		t.Fatalf("setup cache bins=%v", bins)
	}
	it.ParentID = "vdir-item"
	_ = env.db.UpsertFPItem(it)
	env.srv.dropContentForVaultMove(dom, vdir, true)
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("descendant plaintext survived vault rename: %v", bins)
	}
	// Vault list error: fail closed on store and hit.
	if _, err := env.db.SQL.Exec(`DROP TABLE vaults`); err != nil {
		t.Fatal(err)
	}
	it.ParentID = ""
	_ = env.db.UpsertFPItem(it)
	if !env.srv.vaultExcluded(dom, it) {
		t.Fatal("vault list error must fail closed")
	}
	env.srv.storeContentCopy(dom, it, node,
		filepath.Join(env.staging, "seed.bin"))
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("stored despite vault list error: %v", bins)
	}
}

// Item 11: enqueueing must not do per-file IO on the
// enumeration path. Holding the candidate's entry lock
// blocks the background scan's lookup; enqueue still
// returns immediately and queues nothing until released.
func TestEnqueueContentPrefetchIsAsync(t *testing.T) {
	env := newContentEnv(t, map[string]string{SettingContentPrefetchEnabled: "0"}, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	dom, _ := env.db.FPDomainByID("dom-1")
	kids, err := env.db.FPChildren("dom-1", "")
	if err != nil || len(kids) == 0 {
		t.Fatalf("kids: %v %v", kids, err)
	}
	// Enable prefetch for the manual enqueue.
	_ = env.db.SetSetting(SettingContentPrefetchEnabled, "1")
	env.srv.content.cfgMu.Lock()
	env.srv.content.cfgAt = time.Time{}
	env.srv.content.cfgMu.Unlock()

	unlock := env.srv.lockContentEntry("dom-1", doc["id"].(string))
	done := make(chan struct{})
	go func() {
		env.srv.enqueueContentPrefetch(dom, kids)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue blocked on per-file scan work")
	}
	time.Sleep(150 * time.Millisecond)
	env.srv.content.mu.Lock()
	queued := len(env.srv.content.queue)
	env.srv.content.mu.Unlock()
	if queued != 0 {
		t.Fatalf("scan queued %d while blocked on lookup", queued)
	}
	unlock()
	waitContentFor(t, "async prefetch caches", func() bool {
		return len(env.cacheBins(t)) == 1
	})
}

// Prefetch caps count already-queued files: a second
// scan cannot walk past the per-folder byte budget by
// re-selecting files an earlier open already queued.
func TestPrefetchCapsCountAlreadyQueued(t *testing.T) {
	oldCap := contentPrefetchFolderMaxBytes
	contentPrefetchFolderMaxBytes = 250
	t.Cleanup(func() { contentPrefetchFolderMaxBytes = oldCap })
	env := newContentEnv(t, nil, nil)
	dom, _ := env.db.FPDomainByID("dom-1")
	// Park the workers so the queue is observable.
	env.srv.userDownloads.Add(1)
	defer env.srv.userDownloads.Add(-1)
	var cands []*cache.FPItem
	for i := 0; i < 3; i++ {
		cands = append(cands, &cache.FPItem{
			DomainID: "dom-1", ItemID: fmt.Sprintf("cap-%d", i),
			Name: fmt.Sprintf("f%d.txt", i), Size: 100, Version: "v1",
		})
	}
	// cap-0 already queued by an earlier open.
	c := env.srv.content
	c.mu.Lock()
	c.queued["dom-1\x00cap-0"] = true
	c.queue = append(c.queue, contentJob{"dom-1", "mnt-1", "cap-0"})
	c.mu.Unlock()

	env.srv.scanContentPrefetch(dom, cands)
	c.mu.Lock()
	n := len(c.queue)
	c.mu.Unlock()
	// Budget 250B selects cap-0+cap-1 (200B); cap-2 would
	// exceed it even though only one new job was added.
	if n != 2 {
		t.Fatalf("queue=%d, want 2 (already-queued counts toward cap)", n)
	}
}

// Yield applies during the download, not only before it:
// a user download starting mid-prefetch parks the job
// (requeued, no cache entry), and it completes after.
func TestPrefetchYieldsMidDownload(t *testing.T) {
	oldCheck := contentPrefetchYieldCheck
	contentPrefetchYieldCheck = 10 * time.Millisecond
	t.Cleanup(func() { contentPrefetchYieldCheck = oldCheck })
	env := newContentEnv(t, nil, nil)
	env.prov.delay = 400 * time.Millisecond
	childrenItems(t, env.testEnv)
	waitContentFor(t, "prefetch open started", func() bool {
		return env.prov.opens.Load() >= 1
	})
	env.srv.userDownloads.Add(1)
	waitContentFor(t, "job requeued after yield", func() bool {
		env.srv.content.mu.Lock()
		defer env.srv.content.mu.Unlock()
		return len(env.srv.content.queue) == 1
	})
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("yielded prefetch cached anyway: %v", bins)
	}
	env.srv.userDownloads.Add(-1)
	env.prov.delay = 0
	waitContentFor(t, "prefetch completes after yield", func() bool {
		return len(env.cacheBins(t)) == 1
	})
}

// Store guards: an invalidation during the download
// (generation bump), a row that moved to another
// version, and a fingerprint with nothing comparable all
// refuse the store.
func TestStoreGuards(t *testing.T) {
	env := newContentEnv(t, map[string]string{SettingContentPrefetchEnabled: "0"}, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	dom, _ := env.db.FPDomainByID("dom-1")
	it, _ := env.db.FPItemByID("dom-1", doc["id"].(string))
	seed := filepath.Join(env.staging, "seed.bin")
	_ = os.WriteFile(seed, []byte("hello"), 0o600)
	node := domain.Node{Ref: "f1", StableID: "f1", Name: "报告.docx",
		Size: 5, Version: "v1", Hash: "abc", HashKind: "sha1"}

	gen := env.srv.contentGeneration("dom-1", it.ItemID)
	env.srv.dropContentCacheEntry("dom-1", it.ItemID) // invalidation lands
	env.srv.storeContentCopyGen(dom, it, node, seed, gen, true)
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("store resurrected invalidated entry: %v", bins)
	}
	// Row moved to v2; storing v1 bytes refused.
	it.Version = "v2"
	_ = env.db.UpsertFPItem(it)
	env.srv.storeContentCopy(dom, it, node, seed)
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("stale-version store accepted: %v", bins)
	}
	// Nothing comparable in the fingerprint: refused.
	it.Version = "v1"
	_ = env.db.UpsertFPItem(it)
	env.srv.storeContentCopy(dom, it, domain.Node{Ref: "f1"}, seed)
	if bins := env.cacheBins(t); len(bins) != 0 {
		t.Fatalf("unfingerprintable store accepted: %v", bins)
	}
}

// Store/lookup atomicity: while stores alternate two
// versions, a reader following the sidecar always finds
// bytes matching the sidecar's version — never new bytes
// under an old fingerprint.
func TestStoreLookupAtomicity(t *testing.T) {
	env := newContentEnv(t, map[string]string{SettingContentPrefetchEnabled: "0"}, nil)
	items := childrenItems(t, env.testEnv)
	doc := findItem(items, "报告.docx")
	dom, _ := env.db.FPDomainByID("dom-1")
	it, _ := env.db.FPItemByID("dom-1", doc["id"].(string))
	seeds := map[string]string{}
	for version, body := range map[string]string{"v1": "hello", "v2": "world"} {
		p := filepath.Join(env.staging, "seed-"+version+".bin")
		_ = os.WriteFile(p, []byte(body), 0o600)
		seeds[version] = p
	}
	store := func(version string) {
		row, _ := env.db.FPItemByID("dom-1", it.ItemID)
		row.Version = version
		_ = env.db.UpsertFPItem(row)
		env.srv.storeContentCopy(dom, row, domain.Node{
			Ref: "f1", StableID: "f1", Size: 5, Version: version,
		}, seeds[version])
	}
	store("v1")
	_, metaPath := env.srv.contentCachePaths("dom-1", it.ItemID)
	dir := env.srv.contentCacheDir("dom-1")
	var wg sync.WaitGroup
	errs := make(chan string, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m, ok := readContentMeta(metaPath)
			if !ok {
				continue
			}
			bin, ok := m.binPath(dir, it.ItemID)
			if !ok {
				continue
			}
			raw, err := os.ReadFile(bin)
			if err != nil {
				continue // superseded bin already removed
			}
			want := map[string]string{"v1": "hello", "v2": "world"}[m.Version]
			if string(raw) != want {
				select {
				case errs <- fmt.Sprintf("meta version %s but bytes %q", m.Version, raw):
				default:
				}
				return
			}
		}
	}()
	for i := 0; i < 30; i++ {
		if i%2 == 0 {
			store("v2")
		} else {
			store("v1")
		}
	}
	wg.Wait()
	select {
	case msg := <-errs:
		t.Fatal(msg)
	default:
	}
	if !strings.HasPrefix(filepath.Base(metaPath), it.ItemID) {
		t.Fatal("meta path sanity")
	}
}
