// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// fakeDeltaProvider scripts Delta answers for the watcher:
// first call establishes the cursor, then batches arrive.
type fakeDeltaProvider struct {
	storage.Provider
	mu      sync.Mutex
	batches [][]domain.Node
	errs    []error
	calls   int
	// byCursor answers Delta keyed by the cursor fed in
	// (baseline-cursor mode: the same cursor re-reads the same
	// batch until a round completes and advances it).
	byCursor map[string]fakeDeltaAnswer
	// prefix distinguishes one drive's cursors from another's
	// (source-mount-change test); seen records every cursor
	// this drive was fed.
	prefix string
	seen   []string
}

func (f *fakeDeltaProvider) cursorPrefix() string {
	if f.prefix != "" {
		return f.prefix
	}
	return "cursor"
}

func (f *fakeDeltaProvider) snapshot() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]string(nil), f.seen...)
}

// fakeWaitDeltaProvider adds a Dropbox-style long-poll that
// never reports changes: it only returns on timeout/cancel.
type fakeWaitDeltaProvider struct {
	*fakeDeltaProvider
}

func (f fakeWaitDeltaProvider) WaitChanges(ctx context.Context, cursor string, timeout time.Duration) (bool, error) {
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(timeout):
		return false, nil
	}
}

func (f *fakeDeltaProvider) Caps() domain.Caps {
	return domain.Caps{SupportsDelta: true}
}

func (f *fakeDeltaProvider) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.seen = append(f.seen, cursor)
	if ans, ok := f.byCursor[cursor]; ok {
		return ans.changes, ans.newCursor, ans.err
	}
	if cursor == "" {
		return nil, f.cursorPrefix() + "-1", nil
	}
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return nil, "", err
		}
	}
	if len(f.batches) == 0 {
		return nil, cursor, nil
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, fmt.Sprintf("%s-%d", f.cursorPrefix(), f.calls), nil
}

func shrinkContinuousTimers(t *testing.T) {
	t.Helper()
	oldPoll, oldDeb, oldRetry := continuousPollInterval, continuousDebounce, continuousRetryDelay
	oldGrace := continuousRoundStartGrace
	continuousPollInterval = 10 * time.Millisecond
	continuousDebounce = 10 * time.Millisecond
	continuousRetryDelay = 10 * time.Millisecond
	continuousRoundStartGrace = 200 * time.Millisecond
	t.Cleanup(func() {
		continuousPollInterval, continuousDebounce, continuousRetryDelay = oldPoll, oldDeb, oldRetry
		continuousRoundStartGrace = oldGrace
	})
}

func installFakeDelta(t *testing.T, a *App, fake storage.Provider) *domain.SyncJob {
	t.Helper()
	a.setHandle("m-src", MountHandle{
		Mount:    &domain.Mount{ID: "m-src", Provider: domain.ProviderDrive, Status: domain.MountOK},
		Provider: fake,
	})
	job := &domain.SyncJob{
		ID: "j-cont", Name: "cont",
		SrcMount: "m-src", SrcRef: "", DstMount: domain.LocalMountID, DstRef: "local:///tmp",
		Direction: domain.DirectionCopy, Compare: domain.CompareSize,
		RunOn: domain.RunOnLocal, Enabled: true, Continuous: true,
	}
	if err := a.DB.SaveSyncJob(job); err != nil {
		t.Fatal(err)
	}
	return job
}

// seedBaseline gives the job a usable incremental baseline
// under its current settings, as a completed round would.
func seedBaseline(t *testing.T, a *App, job *domain.SyncJob) {
	t.Helper()
	if err := a.DB.SaveSyncBaseline(&cache.SyncBaselineRow{
		JobID: job.ID, Fingerprint: a.jobFingerprint(job),
		SrcJSON: "{}", DstJSON: "{}", ScannedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func waitTriggers(t *testing.T, mu *sync.Mutex, triggers *[]bool, n int) []bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		got := append([]bool(nil), (*triggers)...)
		mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("triggers = %v, want at least %d", got, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestContinuousWatcherBatches (v0.72.57): changes arriving on
// the cursor are batched into one incremental trigger, the
// cursor + pending state persist, and stopping the switch
// stops the watcher.
func TestContinuousWatcherBatches(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{batches: [][]domain.Node{
		{{Name: "a.txt"}, {Name: "b.txt"}},
	}}
	job := installFakeDelta(t, a, fake)
	seedBaseline(t, a, job)
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	if !w.Watching(job.ID) {
		t.Fatal("watcher not started for eligible job")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(triggers)
		mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no incremental trigger from change batch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	if len(triggers) != 1 || !triggers[0] {
		t.Fatalf("triggers = %v, want one incremental", triggers)
	}
	mu.Unlock()
	state, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || state.Cursor == "" || state.LastCheckAt == nil {
		t.Fatalf("watch state not persisted: %+v ok=%v", state, ok)
	}
	// Manual stop: switch off → reconcile stops the watcher.
	job.Continuous = false
	w.Reconcile([]*domain.SyncJob{job})
	if w.Watching(job.ID) {
		t.Fatal("watcher still running after switch off")
	}
}

// TestContinuousWatcherCursorInvalid (v0.72.57): a dead cursor
// falls back to one full round and a fresh cursor instead of
// watching a token that can no longer prove changes.
func TestContinuousWatcherCursorInvalid(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{errs: []error{fmt.Errorf("drive api 410: invalid page token")}}
	// Pre-seed a persisted cursor so the first Delta is the
	// failing one (restart resume path).
	job := installFakeDelta(t, a, fake)
	if err := a.DB.SaveSyncWatchState(&cache.SyncWatchState{JobID: job.ID, SrcMount: job.SrcMount, Cursor: "stale-cursor"}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(triggers)
		mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no full-round fallback trigger")
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if triggers[0] {
		t.Fatalf("triggers = %v, want full round (incremental=false) first", triggers)
	}
}

// TestContinuousWatcherNoBaselineRunsFull (v0.72.57 复查):
// with no usable baseline the first batch must trigger a FULL
// round. Both executors start rounds asynchronously, so an
// incremental trigger would "succeed" here and fail inside
// the task — the watcher has to pre-check the baseline
// instead of expecting the error back. Covers both no
// baseline at all and a fingerprint mismatch after a settings
// change.
func TestContinuousWatcherNoBaselineRunsFull(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, a *App, job *domain.SyncJob)
	}{
		{"no baseline", func(t *testing.T, a *App, job *domain.SyncJob) {}},
		{"settings changed", func(t *testing.T, a *App, job *domain.SyncJob) {
			other := *job
			other.SrcRef = "somewhere-else"
			seedBaseline(t, a, &other) // baseline under old settings
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shrinkContinuousTimers(t)
			a := newTestApp(t)
			fake := &fakeDeltaProvider{batches: [][]domain.Node{{{Name: "a.txt"}}}}
			job := installFakeDelta(t, a, fake)
			tc.seed(t, a, job)
			var mu sync.Mutex
			var triggers []bool
			w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
				mu.Lock()
				triggers = append(triggers, incremental)
				mu.Unlock()
				return nil // async start: success here, error would be inside the task
			}, func(string) bool { return false })
			defer w.StopAll()
			w.Reconcile([]*domain.SyncJob{job})
			got := waitTriggers(t, &mu, &triggers, 1)
			if got[0] {
				t.Fatalf("triggers = %v, want full round (incremental=false) without a usable baseline", got)
			}
		})
	}
}

// TestContinuousWatcherSourceMountChange (v0.72.57 复查):
// changing the job's source to another delta drive restarts
// the watcher on the new drive; the old drive's cursor is
// never fed to it, the persisted state is re-owned by the
// new mount, and a first (full, fingerprint changed) round
// runs instead of waiting for the next change.
func TestContinuousWatcherSourceMountChange(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	oldFake := &fakeDeltaProvider{prefix: "old"}
	job := installFakeDelta(t, a, oldFake)
	seedBaseline(t, a, job)
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	// Wait until the old watcher persisted its cursor.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if s, ok, _ := a.DB.GetSyncWatchState(job.ID); ok && strings.HasPrefix(s.Cursor, "old-") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old watcher never persisted a cursor")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Switch the source to another delta drive.
	newFake := &fakeDeltaProvider{prefix: "new"}
	a.setHandle("m-src2", MountHandle{
		Mount:    &domain.Mount{ID: "m-src2", Provider: domain.ProviderDropbox, Status: domain.MountOK},
		Provider: newFake,
	})
	job2 := *job
	job2.SrcMount = "m-src2"
	if err := a.DB.SaveSyncJob(&job2); err != nil {
		t.Fatal(err)
	}
	w.Reconcile([]*domain.SyncJob{&job2})
	got := waitTriggers(t, &mu, &triggers, 1)
	if got[0] {
		t.Fatalf("triggers = %v, want full round after source change", got)
	}
	// Persisted state now belongs to the new mount with its
	// own cursor, and the new drive never saw an old cursor.
	deadline = time.Now().Add(3 * time.Second)
	for {
		s, ok, _ := a.DB.GetSyncWatchState(job.ID)
		if ok && s.SrcMount == "m-src2" && strings.HasPrefix(s.Cursor, "new-") && s.Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watch state after source change = %+v ok=%v", s, ok)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, seen := newFake.snapshot()
	for _, c := range seen {
		if strings.HasPrefix(c, "old-") {
			t.Fatalf("new drive was fed old cursor %q (seen %v)", c, seen)
		}
	}
	// The old watcher is really stopped.
	calls, _ := oldFake.snapshot()
	time.Sleep(120 * time.Millisecond)
	if after, _ := oldFake.snapshot(); after != calls {
		t.Fatalf("old drive still polled after source change: %d -> %d calls", calls, after)
	}
}

// TestContinuousWatcherRestartSourceMismatch (v0.72.57 复查):
// after a restart, a persisted cursor owned by a different
// source mount than the job's current one is discarded, not
// fed to the new drive, and a first round runs.
func TestContinuousWatcherRestartSourceMismatch(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{prefix: "new"}
	job := installFakeDelta(t, a, fake)
	if err := a.DB.SaveSyncWatchState(&cache.SyncWatchState{
		JobID: job.ID, SrcMount: "m-other-drive", Cursor: "old-99", Pending: 5,
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	got := waitTriggers(t, &mu, &triggers, 1)
	if got[0] {
		t.Fatalf("triggers = %v, want full round (no baseline under current settings)", got)
	}
	_, seen := fake.snapshot()
	for _, c := range seen {
		if c == "old-99" {
			t.Fatalf("persisted cursor from another drive was fed to the new drive (seen %v)", seen)
		}
	}
	s, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || s.SrcMount != job.SrcMount || s.Pending != 0 {
		t.Fatalf("watch state = %+v ok=%v, want re-owned by %q with pending cleared", s, ok, job.SrcMount)
	}
}

// TestContinuousWatcherPendingOnRestart (v0.72.57 复查): a
// batch persisted before shutdown runs at startup even when
// the drive reports no new changes — with a Dropbox-style
// long-poll that would otherwise wait indefinitely, since
// the cursor already advanced past those changes.
func TestContinuousWatcherPendingOnRestart(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{prefix: "dbx"}
	job := installFakeDelta(t, a, fakeWaitDeltaProvider{fake})
	seedBaseline(t, a, job)
	if err := a.DB.SaveSyncWatchState(&cache.SyncWatchState{
		JobID: job.ID, SrcMount: job.SrcMount, Cursor: "dbx-9", Pending: 2,
	}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	got := waitTriggers(t, &mu, &triggers, 1)
	if !got[0] {
		t.Fatalf("triggers = %v, want incremental for the persisted batch", got)
	}
	s, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || s.Pending != 0 {
		t.Fatalf("watch state = %+v ok=%v, want pending cleared after trigger", s, ok)
	}
}

// TestContinuousWatcherTriggerFailureRetries (v0.72.57 复查):
// a trigger error keeps the batch pending (visible in the
// persisted state the panel reads) and retries after the
// backoff instead of dropping changes the cursor has already
// advanced past.
func TestContinuousWatcherTriggerFailureRetries(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{batches: [][]domain.Node{{{Name: "a.txt"}, {Name: "b.txt"}}}}
	job := installFakeDelta(t, a, fake)
	seedBaseline(t, a, job)
	var mu sync.Mutex
	var triggers []bool
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		n := len(triggers)
		mu.Unlock()
		if n == 1 {
			return fmt.Errorf("boom: executor busy")
		}
		close(entered)
		<-release
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("trigger was not retried after failure")
	}
	// While the retry is in flight the batch is still pending
	// and the error is where the panel reads it.
	s, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || s.Pending != 2 || !strings.Contains(s.LastError, "boom") {
		t.Fatalf("watch state during retry = %+v ok=%v, want pending=2 and the trigger error", s, ok)
	}
	once.Do(func() { close(release) })
	got := waitTriggers(t, &mu, &triggers, 2)
	if !got[0] || !got[1] {
		t.Fatalf("triggers = %v, want two incremental attempts", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		s, ok, _ := a.DB.GetSyncWatchState(job.ID)
		if ok && s.Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending not cleared after successful retry: %+v", s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// seedBaselineCursor gives the job a baseline carrying a
// change cursor, as a completed round on a Delta source would
// (v0.72.73).
func seedBaselineCursor(t *testing.T, a *App, job *domain.SyncJob, cursor string) {
	t.Helper()
	if err := a.DB.SaveSyncBaseline(&cache.SyncBaselineRow{
		JobID: job.ID, Fingerprint: a.jobFingerprint(job),
		SrcJSON: "{}", DstJSON: "{}", ScannedAt: time.Now(),
		DeltaCursor: cursor,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestContinuousWatcherBaselineCursor (v0.72.73): with a cursor
// bound to the baseline, the watcher polls THAT cursor (never
// advancing it), triggers one incremental for the batch, and
// once the round completes and the baseline cursor moves, the
// same batch is not retriggered.
func TestContinuousWatcherBaselineCursor(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{byCursor: map[string]fakeDeltaAnswer{
		"base-1": {changes: []domain.Node{{Name: "a.txt"}}, newCursor: "base-2"},
		"base-2": {changes: nil, newCursor: "base-2"},
	}}
	job := installFakeDelta(t, a, fake)
	seedBaselineCursor(t, a, job, "base-1")
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		// Simulate the round completing: the baseline cursor
		// advances to the batch head.
		seedBaselineCursor(t, a, j, "base-2")
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &mu, &triggers, 1)
	// Let several poll cycles pass: no retrigger of the same
	// batch, pending cleared.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	if len(triggers) != 1 || !triggers[0] {
		t.Fatalf("triggers = %v, want exactly one incremental", triggers)
	}
	mu.Unlock()
	if _, seen := fake.snapshot(); len(seen) == 0 || seen[0] != "base-1" {
		t.Fatalf("watcher fed cursors %v, want it to poll the baseline cursor base-1 first", seen)
	}
	state, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || state.Pending != 0 {
		t.Fatalf("watch state = %+v ok=%v, want pending cleared", state, ok)
	}
}

// TestContinuousWatcherBaselineCursorFailedBatch (v0.72.73): a
// batch whose round does not complete (baseline cursor
// unmoved) is not retriggered in a loop; it stays pending
// until newer changes arrive.
func TestContinuousWatcherBaselineCursorFailedBatch(t *testing.T) {
	shrinkContinuousTimers(t)
	a := newTestApp(t)
	fake := &fakeDeltaProvider{byCursor: map[string]fakeDeltaAnswer{
		"base-1": {changes: []domain.Node{{Name: "a.txt"}}, newCursor: "base-2"},
	}}
	job := installFakeDelta(t, a, fake)
	seedBaselineCursor(t, a, job, "base-1")
	var mu sync.Mutex
	var triggers []bool
	w := NewContinuousWatcher(a, func(j *domain.SyncJob, incremental bool) error {
		mu.Lock()
		triggers = append(triggers, incremental)
		mu.Unlock()
		// Round "ran" but did not complete: baseline cursor
		// stays at base-1.
		return nil
	}, func(string) bool { return false })
	defer w.StopAll()
	w.Reconcile([]*domain.SyncJob{job})
	waitTriggers(t, &mu, &triggers, 1)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	if len(triggers) != 1 {
		t.Fatalf("triggers = %v, want exactly one (failed batch must not spin)", triggers)
	}
	mu.Unlock()
	state, ok, _ := a.DB.GetSyncWatchState(job.ID)
	if !ok || state.Pending != 1 || !strings.Contains(state.LastError, "未完成") {
		t.Fatalf("watch state = %+v ok=%v, want pending=1 with the incomplete-round error", state, ok)
	}
}
