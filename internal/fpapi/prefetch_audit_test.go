// SPDX-License-Identifier: MPL-2.0
package fpapi

// Mount audit items 4-6 (2026-12-29): weekly calibration
// actually fires, a change during refresh is not swallowed,
// one poison folder does not starve the drive.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// hookProvider wraps the fixture provider with a List hook
// (block / fail specific refs) while keeping Delta visible.
type hookProvider struct {
	storage.Provider
	mu   sync.Mutex
	hook func(ctx context.Context, ref string) ([]domain.Node, error, bool)
}

func (h *hookProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	h.mu.Lock()
	hook := h.hook
	h.mu.Unlock()
	if hook != nil {
		if nodes, err, handled := hook(ctx, ref); handled {
			return nodes, err
		}
	}
	return h.Provider.List(ctx, ref)
}

func (h *hookProvider) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	if ds, ok := h.Provider.(storage.DeltaSource); ok {
		return ds.Delta(ctx, cursor)
	}
	return nil, cursor, nil
}

func (h *hookProvider) setHook(hook func(ctx context.Context, ref string) ([]domain.Node, error, bool)) {
	h.mu.Lock()
	h.hook = hook
	h.mu.Unlock()
}

// Item 4: calibration is due from last_calibrated_at even
// though a small round completed just now; a restart seed
// with no work invents no round and moves no clock.
func TestCalibrationFiresAfterSmallRounds(t *testing.T) {
	env := newCacheEnv(t)
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	_ = env.db.SetFeedState("mnt-1", "cursor-1", "")
	// Calibrated 8 days ago; listings TTL-expired.
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := env.db.SQL.Exec(`UPDATE fp_prefetch_state
		SET last_completed_at = ?, last_calibrated_at = ?, active = 0
		WHERE domain_id = 'dom-1'`, old, old); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Add(-DirCacheTTL - time.Minute).Format(time.RFC3339Nano)
	if _, err := env.db.SQL.Exec(
		`UPDATE fp_dir_cache SET cached_at = ? WHERE domain_id = 'dom-1'`, expired); err != nil {
		t.Fatal(err)
	}
	// A small change-driven round completes right now — the
	// old code reset the calibration clock here.
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	_ = env.db.FPPrefetchJobDone("dom-1")
	if err := env.db.FPPrefetchCompleteRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	if st, _ := env.db.FPPrefetchStateGet("dom-1"); st == nil ||
		time.Since(st.LastCalibratedAt) < 7*24*time.Hour {
		t.Fatalf("small round moved calibration clock: %+v", st)
	}
	// Seed must now start the calibration round.
	p.seedDomain(dom)
	p.mu.Lock()
	queued := len(p.queue)
	p.mu.Unlock()
	st, _ := env.db.FPPrefetchStateGet("dom-1")
	if queued == 0 || st == nil || !st.Active || !st.Calibrating || !st.FullRound {
		t.Fatalf("calibration did not fire: queued=%d state=%+v", queued, st)
	}
}

// Item 4 (restart half): a fresh process seeding a drive
// with no work owed opens no fake round and stamps no
// fake completion time.
func TestRestartSeedInventsNoRound(t *testing.T) {
	env := newCacheEnv(t)
	holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	_ = env.db.SetFeedState("mnt-1", "cursor-1", "")
	before, _ := env.db.FPPrefetchStateGet("dom-1")
	if before == nil || before.Active || before.LastCompletedAt.IsZero() {
		t.Fatalf("fixture state = %+v", before)
	}
	p2 := newPrefetcher(env.srv) // fresh process: modes/ensured empty
	p2.seedDomain(dom)
	after, _ := env.db.FPPrefetchStateGet("dom-1")
	if after.Active || after.Round != before.Round ||
		!after.LastCompletedAt.Equal(before.LastCompletedAt) ||
		!after.LastCalibratedAt.Equal(before.LastCalibratedAt) {
		t.Fatalf("restart seed invented work: before=%+v after=%+v", before, after)
	}
}

// Item 5: a remote change landing while a folder List is
// in flight stays stale, stays queued (memory + persisted),
// and the follow-up refresh sees the new file.
func TestChangeDuringRefreshNotSwallowed(t *testing.T) {
	var hook *hookProvider
	env := newCacheEnvWrapped(t, func(inner storage.Provider) storage.Provider {
		hook = &hookProvider{Provider: inner}
		return hook
	})
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	hook.setHook(func(ctx context.Context, ref string) ([]domain.Node, error, bool) {
		if ref != "" {
			return nil, nil, false
		}
		// Snapshot BEFORE the change, then block: the
		// classic pre-change listing.
		nodes, err := env.count.List(ctx, ref)
		once.Do(func() { close(entered) })
		<-release
		return nodes, err, true
	})
	done := make(chan error, 1)
	go func() {
		_, err := env.srv.refreshDir(context.Background(), dom, "", "")
		done <- err
	}()
	<-entered
	// Remote adds a file mid-List.
	env.mock.put(domain.Node{Ref: "f9", StableID: "f9", Path: "/新文件.txt",
		Name: "新文件.txt", Size: 1, Version: "v1"}, []byte("x"))
	env.srv.InvalidateForChanges("mnt-1", []cache.ChangeEntry{
		{Kind: "upsert", Ref: "f9", StableID: "f9", ParentRef: "", Name: "新文件.txt"},
	})
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	hook.setHook(nil)
	row, _ := env.db.FPDirCacheGet("dom-1", "")
	if row == nil || !row.Stale {
		t.Fatalf("change during refresh swallowed, row=%+v", row)
	}
	p.mu.Lock()
	queued := false
	for _, q := range p.queue {
		if q.parentID == "" {
			queued = true
		}
	}
	p.mu.Unlock()
	if !queued {
		t.Fatal("follow-up refresh not queued")
	}
	if n, _ := env.db.FPPrefetchJobsCount("dom-1"); n == 0 {
		t.Fatal("follow-up refresh not persisted")
	}
	// Finishing the raced job must not delete the new
	// entry's persisted row.
	p.finishJob(prefetchJob{domainID: "dom-1", mountID: "mnt-1", parentID: ""}, dom, true)
	if n, _ := env.db.FPPrefetchJobsCount("dom-1"); n == 0 {
		t.Fatal("finishJob deleted the re-queued entry's persisted row")
	}
	// Unpause: the queued refresh runs and sees the file.
	p.mu.Lock()
	delete(p.paused, "dom-1")
	p.mu.Unlock()
	waitFor(t, "follow-up refresh lands", func() bool {
		row, _ := env.db.FPDirCacheGet("dom-1", "")
		if row == nil || row.Stale {
			return false
		}
		_, items := env.children(t, "")
		return findItem(items, "新文件.txt") != nil
	})
}

// Item 6: one folder that always fails (403) parks after
// bounded retries; other folders complete, the round
// completes reporting the failure, seeding skips the parked
// folder until its cooldown, then retries it.
func TestPoisonFolderParksOthersComplete(t *testing.T) {
	var hook *hookProvider
	env := newCacheEnvWrapped(t, func(inner storage.Provider) storage.Provider {
		hook = &hookProvider{Provider: inner}
		return hook
	})
	p := holdWorker(t, env)
	dom := &cache.FPDomain{DomainID: "dom-1", MountID: "mnt-1", DisplayName: "工作"}
	oldDelays := PrefetchFolderRetryDelays
	PrefetchFolderRetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { PrefetchFolderRetryDelays = oldDelays }()

	_, items := env.children(t, "")
	dir := findItem(items, "照片")
	if dir == nil {
		t.Fatal("照片 missing")
	}
	dirID := dir["id"].(string)
	hook.setHook(func(_ context.Context, ref string) ([]domain.Node, error, bool) {
		if ref == "dir1" {
			return nil, fmt.Errorf("403 forbidden: no permission"), true
		}
		return nil, nil, false
	})
	_ = env.db.FPDirCacheMarkStale("dom-1", "", dirID)
	if _, err := env.db.FPPrefetchEnsureRound("dom-1"); err != nil {
		t.Fatal(err)
	}
	p.enqueueKind(dom, "", prioRefresh, 0, kindRefresh)
	p.enqueueKind(dom, dirID, prioRefresh, 1, kindRefresh)
	p.mu.Lock()
	delete(p.paused, "dom-1")
	p.mu.Unlock()

	waitFor(t, "poison parked and round complete", func() bool {
		st, _ := env.db.FPPrefetchStateGet("dom-1")
		parked, _ := env.db.FPPrefetchParkedCount("dom-1")
		return st != nil && !st.Active && st.FailedDirs == 1 && parked == 1
	})
	if row, _ := env.db.FPDirCacheGet("dom-1", ""); row == nil || row.Stale {
		t.Fatalf("healthy root did not complete: %+v", row)
	}
	// Seeding during cooldown does not requeue the poison.
	p.mu.Lock()
	p.paused["dom-1"] = time.Now().Add(time.Minute)
	p.queue = nil
	p.index = map[string]int{}
	p.mu.Unlock()
	p.seedDomain(dom)
	p.mu.Lock()
	queued := len(p.queue)
	p.mu.Unlock()
	if queued != 0 {
		t.Fatalf("parked folder reseeded during cooldown: %d queued", queued)
	}
	// Cooldown elapsed: next seed retries it, count reset.
	ago := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	if _, err := env.db.SQL.Exec(`UPDATE fp_prefetch_jobs SET failed_at = ?
		WHERE domain_id = 'dom-1' AND parent_id = ?`, ago, dirID); err != nil {
		t.Fatal(err)
	}
	p.seedDomain(dom)
	p.mu.Lock()
	found := false
	for _, q := range p.queue {
		if q.parentID == dirID {
			found = true
		}
	}
	p.mu.Unlock()
	if !found {
		t.Fatal("parked folder not retried after cooldown")
	}
	if n, _ := env.db.FPPrefetchParkedCount("dom-1"); n != 0 {
		t.Fatalf("failure count not reset on retry, parked=%d", n)
	}
}
