// SPDX-License-Identifier: MPL-2.0
package app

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

// fakeDeltaProvider scripts Delta answers for the watcher:
// first call establishes the cursor, then batches arrive.
type fakeDeltaProvider struct {
	storage.Provider
	mu      sync.Mutex
	batches [][]domain.Node
	errs    []error
	calls   int
}

func (f *fakeDeltaProvider) Caps() domain.Caps {
	return domain.Caps{SupportsDelta: true}
}

func (f *fakeDeltaProvider) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if cursor == "" {
		return nil, "cursor-1", nil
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
	return b, fmt.Sprintf("cursor-%d", f.calls), nil
}

func shrinkContinuousTimers(t *testing.T) {
	t.Helper()
	oldPoll, oldDeb, oldRetry := continuousPollInterval, continuousDebounce, continuousRetryDelay
	continuousPollInterval = 10 * time.Millisecond
	continuousDebounce = 10 * time.Millisecond
	continuousRetryDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		continuousPollInterval, continuousDebounce, continuousRetryDelay = oldPoll, oldDeb, oldRetry
	})
}

func installFakeDelta(t *testing.T, a *App, fake *fakeDeltaProvider) *domain.SyncJob {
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
	if err := a.DB.SaveSyncWatchState(&cache.SyncWatchState{JobID: job.ID, Cursor: "stale-cursor"}); err != nil {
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
