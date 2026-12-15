// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Continuous sync (v0.72.57 持续同步, user-directed: 先三大盘).
// When a job's source is Google Drive / OneDrive / Dropbox and
// the job has Continuous on, the executor (desktop for local
// jobs, Agent otherwise) watches the source's change cursor —
// Drive changes.list, OneDrive delta, Dropbox list_folder
// longpoll — batches what arrives, and auto-runs an incremental
// round (the v0.72.51 baseline machinery, delete mode + safety
// gate unchanged). The cursor persists in sync_watch_state so
// a restart resumes where it left off; a cursor the provider
// rejects (expired token / reset) falls back to one full round
// and a fresh cursor, never to silent staleness.
//
// The watcher only decides WHEN to run: what runs is the same
// incremental plan a manual 增量同步 click produces (source
// rescan vs baseline, target per-item check), so a change the
// cursor reports outside the job's source folder, or one the
// job itself caused on a bidirectional target, costs one
// no-op incremental check, not a wrong transfer.

var (
	// continuousPollInterval is how often Drive/OneDrive (no
	// client long-poll) are asked for changes. Vars so tests
	// can shrink them.
	continuousPollInterval = 30 * time.Second
	// continuousLongpollTimeout is one Dropbox longpoll wait.
	continuousLongpollTimeout = 90 * time.Second
	// continuousDebounce is the quiet window after the last
	// change before the batch runs — a burst of uploads lands
	// as one incremental round, not one per file.
	continuousDebounce = 5 * time.Second
	// continuousRetryDelay backs off after a watcher error
	// (network, 429) before asking again.
	continuousRetryDelay = 30 * time.Second
)

// ContinuousTrigger starts one round for a job: incremental
// for a change batch, full for cursor-invalid fallback. It
// must refuse (error) while a round is already running; the
// watcher then keeps the batch pending and retries.
type ContinuousTrigger func(job *domain.SyncJob, incremental bool) error

// ContinuousWatcher owns one watch goroutine per continuous
// job on this executor.
type ContinuousWatcher struct {
	app     *App
	trigger ContinuousTrigger
	running func(jobID string) bool
	logf    func(format string, args ...any)

	mu      sync.Mutex
	watches map[string]context.CancelFunc
}

// NewContinuousWatcher builds a watcher. trigger/running are
// executor-specific: desktop starts local async tasks, the
// Agent runner starts its own executeJobMode.
func NewContinuousWatcher(a *App, trigger ContinuousTrigger, running func(jobID string) bool) *ContinuousWatcher {
	return &ContinuousWatcher{
		app: a, trigger: trigger, running: running,
		logf:    log.Printf,
		watches: map[string]context.CancelFunc{},
	}
}

// ContinuousEligible reports whether a job can continuous-sync:
// enabled, switch on, and the source mount's provider exposes
// a change cursor (Caps.SupportsDelta — the three big drives).
func (a *App) ContinuousEligible(job *domain.SyncJob) bool {
	if job == nil || !job.Continuous || !job.Enabled {
		return false
	}
	p, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return false
	}
	_, ok := p.(storage.DeltaSource)
	return ok && p.Caps().SupportsDelta
}

// Reconcile starts/stops watchers to match the job list: call
// after startup load and after every job save/delete. Jobs not
// eligible (switch off, paused, source without a cursor) have
// their watcher stopped — that is the manual stop.
func (w *ContinuousWatcher) Reconcile(jobs []*domain.SyncJob) {
	want := map[string]*domain.SyncJob{}
	for _, j := range jobs {
		if w.app.ContinuousEligible(j) {
			want[j.ID] = j
		}
	}
	w.mu.Lock()
	for id, cancel := range w.watches {
		if _, ok := want[id]; !ok {
			cancel()
			delete(w.watches, id)
		}
	}
	for id, job := range want {
		if _, ok := w.watches[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		w.watches[id] = cancel
		j := *job
		go w.watch(ctx, &j)
	}
	w.mu.Unlock()
}

// StopAll ends every watcher (process shutdown / tests).
func (w *ContinuousWatcher) StopAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for id, cancel := range w.watches {
		cancel()
		delete(w.watches, id)
	}
}

// Watching reports whether a job currently has a live watcher
// on this executor (panel status).
func (w *ContinuousWatcher) Watching(jobID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.watches[jobID]
	return ok
}

func (w *ContinuousWatcher) saveState(s *cache.SyncWatchState) {
	if w.app.DB != nil {
		_ = w.app.DB.SaveSyncWatchState(s)
	}
}

func (w *ContinuousWatcher) watch(ctx context.Context, job *domain.SyncJob) {
	state := &cache.SyncWatchState{JobID: job.ID}
	if w.app.DB != nil {
		if s, ok, _ := w.app.DB.GetSyncWatchState(job.ID); ok {
			state = s
		}
	}
	pending := state.Pending
	for {
		if ctx.Err() != nil {
			return
		}
		p, err := w.app.ProviderFor(job.SrcMount)
		if err != nil {
			w.noteError(state, pending, err)
			if !sleepCtx(ctx, continuousRetryDelay) {
				return
			}
			continue
		}
		ds, ok := p.(storage.DeltaSource)
		if !ok {
			return // source lost its cursor support; stop quietly
		}
		// Establish the cursor first: empty means "from now",
		// no history replay — the baseline already covers the
		// past, the cursor only has to catch the future.
		if state.Cursor == "" {
			_, cursor, err := ds.Delta(ctx, "")
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				w.noteError(state, pending, err)
				if !sleepCtx(ctx, continuousRetryDelay) {
					return
				}
				continue
			}
			state.Cursor = cursor
			w.noteCheck(state, pending, "")
		}
		// Wait for changes: Dropbox long-polls, the other two
		// are polled on an interval.
		if waiter, ok := p.(storage.DeltaWaiter); ok {
			changed, err := waiter.WaitChanges(ctx, state.Cursor, continuousLongpollTimeout)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				// A rejected cursor surfaces here too (reset):
				// fall through to Delta, which errors the same
				// way and takes the invalid-cursor path below.
				if !isCursorInvalid(err) {
					w.noteError(state, pending, err)
					if !sleepCtx(ctx, continuousRetryDelay) {
						return
					}
					continue
				}
			} else if !changed {
				w.noteCheck(state, pending, "")
				continue
			}
		} else {
			if !sleepCtx(ctx, continuousPollInterval) {
				return
			}
		}
		changes, cursor, err := ds.Delta(ctx, state.Cursor)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if isCursorInvalid(err) {
				// Token expired / reset: the cursor can no
				// longer prove what changed. Fall back to one
				// full round (both sides rescanned, baseline
				// rebuilt) and a fresh cursor — never keep
				// watching from a dead token.
				w.logf("continuous: job %q change cursor invalid (%v), falling back to a full round", job.Name, err)
				state.Cursor = ""
				pending = 0
				w.noteCheck(state, pending, "变更令牌失效，已回退完整同步重建")
				if !w.runBatch(ctx, job, false) {
					return
				}
				continue
			}
			w.noteError(state, pending, err)
			if !sleepCtx(ctx, continuousRetryDelay) {
				return
			}
			continue
		}
		if cursor != "" {
			state.Cursor = cursor
		}
		pending += len(changes)
		w.noteCheck(state, pending, "")
		if pending == 0 {
			continue
		}
		// Debounce: keep collecting until quiet, so a burst
		// becomes one incremental round.
		for {
			if !sleepCtx(ctx, continuousDebounce) {
				return
			}
			more, cursor, err := ds.Delta(ctx, state.Cursor)
			if ctx.Err() != nil {
				return
			}
			if err != nil || len(more) == 0 {
				if cursor != "" {
					state.Cursor = cursor
				}
				break
			}
			if cursor != "" {
				state.Cursor = cursor
			}
			pending += len(more)
			w.noteCheck(state, pending, "")
		}
		if !w.runBatch(ctx, job, true) {
			return
		}
		pending = 0
		w.noteCheck(state, pending, "")
	}
}

// runBatch triggers one round, waiting out a round already in
// flight (manual click, schedule, previous batch) instead of
// dropping the batch. Returns false when the watcher stopped.
func (w *ContinuousWatcher) runBatch(ctx context.Context, job *domain.SyncJob, incremental bool) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if w.running == nil || !w.running(job.ID) {
			break
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return false
		}
	}
	// Re-load the job: settings may have changed since the
	// watcher started; the round must run the stored config.
	fresh := job
	if w.app.DB != nil {
		if j, err := w.app.DB.GetSyncJob(job.ID); err == nil && j != nil {
			fresh = j
		}
	}
	if !fresh.Continuous || !fresh.Enabled {
		return true // turned off meanwhile; Reconcile stops us
	}
	if err := w.trigger(fresh, incremental); err != nil {
		// No baseline yet (never completed a round): the
		// incremental trigger refuses — run one full round to
		// build it, continuous takes over from there.
		if incremental && strings.Contains(err.Error(), "增量基线") {
			if err := w.trigger(fresh, false); err != nil {
				w.logf("continuous: job %q full-round fallback: %v", job.Name, err)
			}
			return true
		}
		w.logf("continuous: job %q trigger: %v", job.Name, err)
	}
	return true
}

func (w *ContinuousWatcher) noteCheck(state *cache.SyncWatchState, pending int, note string) {
	now := time.Now().UTC()
	state.Pending = pending
	state.LastCheckAt = &now
	state.LastError = note
	w.saveState(state)
}

func (w *ContinuousWatcher) noteError(state *cache.SyncWatchState, pending int, err error) {
	now := time.Now().UTC()
	state.Pending = pending
	state.LastCheckAt = &now
	state.LastError = err.Error()
	w.saveState(state)
}

// isCursorInvalid recognises the providers' dead-cursor
// answers: Drive 410 / invalid page token, OneDrive delta
// resyncRequired, Dropbox reset / invalid cursor.
func isCursorInvalid(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, marker := range []string{
		"410", "invalidpagetoken", "invalid page token",
		"resyncrequired", "resync required", "delta token",
		"reset", "invalid_cursor", "invalid cursor",
		"cursor expired", "token expired",
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ContinuousStatus fills the panel's continuous-sync fields on
// a progress entry from the persisted watcher state. watching
// is this executor's live watcher presence (the Agent fills it
// from its runner; the desktop from its own watcher for local
// jobs — Agent jobs arrive already filled over the wire).
func (a *App) ContinuousStatus(p *agentapi.JobProgress, job *domain.SyncJob, watching bool) {
	if job == nil || !job.Continuous {
		return
	}
	p.Continuous = true
	p.ContinuousWatching = watching
	if a.DB == nil {
		return
	}
	if s, ok, _ := a.DB.GetSyncWatchState(job.ID); ok {
		p.ContinuousPending = s.Pending
		if s.LastCheckAt != nil {
			p.ContinuousLastCheck = *s.LastCheckAt
		}
		p.ContinuousError = s.LastError
	}
}

// StartContinuousWatchers (desktop) reconciles the local
// watcher set with the stored jobs. Local jobs only — Agent
// jobs are watched by their Agent. Call after startup load
// and after job save/delete; safe to call repeatedly.
func (a *App) StartContinuousWatchers() {
	a.continuousMu.Lock()
	if a.continuous == nil {
		a.continuous = NewContinuousWatcher(a,
			func(job *domain.SyncJob, incremental bool) error {
				if job.RunOn != domain.RunOnLocal {
					return fmt.Errorf("app: job %q runs on an Agent", job.Name)
				}
				// requireDeleteConfirm=false: unattended rounds
				// follow the mode + safety gate exactly like
				// Agent scheduled runs (gate strips deletes).
				return a.StartSyncJobAsyncMode(job, nil, false, incremental)
			},
			func(jobID string) bool { return a.isJobRunning(jobID) })
	}
	w := a.continuous
	a.continuousMu.Unlock()
	var local []*domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.RunOn == domain.RunOnLocal {
			local = append(local, j)
		}
	}
	w.Reconcile(local)
}
