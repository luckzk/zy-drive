// SPDX-License-Identifier: MPL-2.0
package fpapi

// Round persistence / fairness / pause visibility /
// change-driven maintenance tests (2026-12-29).

import (
	"fmt"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
)

func holdWorker(t *testing.T, env *cacheEnv) *prefetcher {
	t.Helper()
	waitFor(t, "initial BFS", func() bool {
		rows, err := env.db.FPDirCacheList("dom-1")
		return err == nil && len(rows) >= 3
	})
	p := env.srv.prefetch
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute)
	p.queue = nil
	p.index = map[string]int{}
	p.mu.Unlock()
	return p
}

// Restart resume: persisted queue + round progress are
// restored, done count is not reset.
func TestPrefetchPersistedResume(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1"}
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := env.db.FPPrefetchJobDone("dom-1"); err != nil {
			t.Fatal(err)
		}
	}
	p.enqueueKind(dom, "resume-a", prioFrontier, 1, kindFrontier)
	p.enqueueKind(dom, "resume-b", prioRefresh, -1, kindRefresh)
	// Simulate a fresh process: new prefetcher, same DB.
	p2 := newPrefetcher(env.srv)
	p2.loadPersisted()
	p2.mu.Lock()
	queued := len(p2.queue)
	p2.mu.Unlock()
	if queued != 2 {
		t.Fatalf("resumed queue = %d, want 2", queued)
	}
	st, err := env.db.FPPrefetchStateGet("dom-1")
	if err != nil || st == nil || !st.Active || st.DoneDirs != 5 {
		t.Fatalf("round state after resume = %+v err=%v", st, err)
	}
}

// Round completion: only when queue drained AND nothing
// uncached; refresh-owed does not block.
func TestPrefetchRoundCompletion(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	p.mu.Lock()
	delete(p.paused, "dom-1")
	p.mu.Unlock()
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	// Known-but-uncached folder blocks completion.
	if err := env.db.UpsertFPItem(&cache.FPItem{DomainID: "dom-1",
		ItemID: "uncached-1", Name: "u", IsDir: true, Ref: "dir1"}); err != nil {
		t.Fatal(err)
	}
	p.maybeComplete(dom)
	if st, _ := env.db.FPPrefetchStateGet("dom-1"); st == nil || !st.Active {
		t.Fatalf("round completed with uncached folder: %+v", st)
	}
	// Cache it (stale = refresh-owed) — completion now fires.
	if err := env.db.FPDirCachePut(&cache.FPDirCache{DomainID: "dom-1",
		ParentID: "uncached-1", ItemCount: 0}); err != nil {
		t.Fatal(err)
	}
	_ = env.db.FPDirCacheMarkStale("dom-1", "uncached-1")
	p.maybeComplete(dom)
	st, _ := env.db.FPPrefetchStateGet("dom-1")
	if st == nil || st.Active || st.LastCompletedAt.IsZero() {
		t.Fatalf("round not completed: %+v", st)
	}
}

// Pending split: uncached vs refresh counted separately.
func TestPendingSplit(t *testing.T) {
	env := newCacheEnv(t)
	holdWorker(t, env)
	if err := env.db.UpsertFPItem(&cache.FPItem{DomainID: "dom-1",
		ItemID: "uncached-2", Name: "u2", IsDir: true, Ref: "dir1"}); err != nil {
		t.Fatal(err)
	}
	_ = env.db.FPDirCacheMarkStale("dom-1", "")
	split, err := env.db.FPDirCachePendingSplit("dom-1", time.Now().Add(-DirCacheTTL))
	if err != nil {
		t.Fatal(err)
	}
	if split.Uncached != 1 || split.Refresh < 1 {
		t.Fatalf("split = %+v, want uncached=1 refresh>=1", split)
	}
}

// Round-robin: two drives alternate instead of one tree
// draining first.
func TestPrefetchRoundRobin(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	p.mu.Lock()
	delete(p.paused, "dom-1")
	p.served = map[string]int64{}
	p.mu.Unlock()
	a := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1"}
	b := &cache.FPDomain{DomainID: "dom-2", MountID: "mnt-2"}
	for i := 0; i < 4; i++ {
		p.enqueueKind(a, fmt.Sprintf("a-%d", i), prioFrontier, 1, kindFrontier)
	}
	p.enqueueKind(b, "b-0", prioFrontier, 1, kindFrontier)
	p.enqueueKind(b, "b-1", prioFrontier, 1, kindFrontier)
	var order []string
	for i := 0; i < 4; i++ {
		p.mu.Lock()
		job, ok := p.pickLocked(time.Now())
		if ok {
			delete(p.inflight, job.domainID)
			order = append(order, job.domainID)
		}
		p.mu.Unlock()
		if !ok {
			t.Fatal("pick failed")
		}
	}
	// dom-2 must appear within the first two picks.
	if order[0] == order[1] {
		t.Fatalf("no round-robin fairness: %v", order)
	}
}

// Pause visibility: 429 names rate_limit in the state
// row; battery pause is written and cleared on AC.
func TestPrefetchPauseVisible(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	p.noteError(dom, fmt.Errorf("429 too many requests"))
	st, _ := env.db.FPPrefetchStateGet("dom-1")
	if st == nil || st.PauseReason != "rate_limit" || st.PauseUntil.IsZero() {
		t.Fatalf("rate-limit pause not visible: %+v", st)
	}
	_ = env.db.FPPrefetchSetPause("dom-1", "", time.Time{})
	// Battery pause is only meaningful with work owed: an
	// active round. Bookkeeping alone must not invent one
	// (audit item 4), so ensure the round as real work would.
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	off := false
	onACPowerOverride = &off
	defer func() { onACPowerOverride = nil }()
	p.noteBatteryPause([]*cache.FPDomain{dom})
	if st, _ := env.db.FPPrefetchStateGet("dom-1"); st == nil || st.PauseReason != "battery" {
		t.Fatalf("battery pause not visible: %+v", st)
	}
	on := true
	onACPowerOverride = &on
	p.noteBatteryPause([]*cache.FPDomain{dom})
	if st, _ := env.db.FPPrefetchStateGet("dom-1"); st == nil || st.PauseReason != "" {
		t.Fatalf("battery pause not cleared on AC: %+v", st)
	}
}

// Change-driven maintenance: delete tombstones + drops
// listing, rename updates the known row, a known
// uncached folder enters the frontier.
func TestChangeMaintainsCache(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	_, items := env.children(t, "")
	dir := findItem(items, "照片")
	if dir == nil {
		t.Fatalf("照片 missing: %v", items)
	}
	dirID := dir["id"].(string)
	// Rename via change entry.
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Ref: "dir1", StableID: "dir1", ParentRef: "", Name: "照片2", IsDir: true},
	})
	if it, _ := env.db.FPItemByID("dom-1", dirID); it == nil || it.Name != "照片2" {
		t.Fatalf("rename not applied: %+v", it)
	}
	// Known uncached folder enters frontier on change.
	if err := env.db.UpsertFPItem(&cache.FPItem{DomainID: "dom-1",
		ItemID: "new-dir", ParentID: "", Name: "new", IsDir: true,
		Ref: "newdir", StableID: "newdir"}); err != nil {
		t.Fatal(err)
	}
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Ref: "newdir", StableID: "newdir", ParentRef: "", Name: "new", IsDir: true},
	})
	p.mu.Lock()
	found := false
	for _, q := range p.queue {
		if q.parentID == "new-dir" && q.kind == kindFrontier {
			found = true
		}
	}
	p.mu.Unlock()
	if !found {
		t.Fatal("new folder not queued into frontier")
	}
	// Delete tombstones and drops the cached listing.
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "delete", Ref: "dir1", StableID: "dir1", ParentRef: "", Name: "照片2", IsDir: true},
	})
	if it, _ := env.db.FPItemByID("dom-1", dirID); it == nil || !it.Deleted {
		t.Fatalf("delete not tombstoned: %+v", it)
	}
	if row, _ := env.db.FPDirCacheGet("dom-1", dirID); row != nil {
		t.Fatalf("deleted folder listing kept: %+v", row)
	}
}

// Cursor loss / weekly calibration: a channel drive with
// a completed round re-checks TTL-expired folders only in
// a calibration round, not on every seed.
func TestCalibrationRound(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	// Complete a round, establish cursor, expire listings.
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if err := env.db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	_ = env.db.SetFeedState("mnt-1", "cursor-1", "")
	old := time.Now().UTC().Add(-DirCacheTTL - time.Minute).Format(time.RFC3339Nano)
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_dir_cache SET cached_at = ? WHERE domain_id = 'dom-1'`, old); err != nil {
		t.Fatal(err)
	}
	// Normal seed: TTL expiry alone queues nothing on a
	// channel drive.
	p.seedDomain(dom)
	p.mu.Lock()
	queued := len(p.queue)
	p.mu.Unlock()
	if queued != 0 {
		t.Fatalf("channel drive TTL-scanned on seed: %d queued", queued)
	}
	// Cursor lost -> calibration queues the refresh round.
	p.mu.Lock()
	p.calib["mnt-1"] = true
	p.mu.Unlock()
	p.seedDomain(dom)
	p.mu.Lock()
	queued = len(p.queue)
	p.mu.Unlock()
	if queued == 0 {
		t.Fatal("calibration round queued nothing")
	}
	if st, _ := env.db.FPPrefetchStateGet("dom-1"); st == nil || !st.Calibrating || !st.Active {
		t.Fatalf("calibration state not recorded: %+v", st)
	}
}
