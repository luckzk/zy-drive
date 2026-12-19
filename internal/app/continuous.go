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

// Continuous sync (v0.72.57 持续同步, user-directed: 先三大盘;
// local-folder sources added later, continuous_local.go).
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
// incremental plan a manual 增量同步 click produces (change
// feed applied to the baseline when a cursor is bound to it —
// v0.72.73 免重扫 — else source rescan vs baseline; target
// per-item check either way), so a change the cursor reports
// outside the job's source folder, or one the job itself
// caused on a bidirectional target, costs one no-op
// incremental check, not a wrong transfer. Once the baseline
// carries a cursor the watcher polls that cursor and never
// advances it: only a completed round does, so watcher and
// planner share one stream and no change is consumed before
// a plan covered it.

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
	// continuousRoundStartGrace bounds how long the watcher
	// waits for a triggered round to register as running (the
	// Agent executor starts rounds on a goroutine) or advance
	// the baseline cursor before judging it finished.
	continuousRoundStartGrace = 10 * time.Second
)

// ContinuousTrigger starts one round for a job: incremental
// for a change batch, full for cursor-invalid fallback. It
// must refuse (error) while a round is already running; the
// watcher then keeps the batch pending and retries.
type ContinuousTrigger func(job *domain.SyncJob, incremental bool) error

// watchEntry is one live watcher goroutine's identity: the
// job plus the source mount it watches. A job whose source
// mount changed is a different watcher — the old drive's
// cursor and pending batch must not carry over.
type watchEntry struct {
	cancel   context.CancelFunc
	srcMount string
	// srcKey identifies the watched source precisely (mount +
	// ref + exclude rules): changing the source folder or the
	// excludes restarts the watcher even on the same mount —
	// for a local source the watched tree itself moved.
	srcKey string
	// active is whether the watcher is actually watching
	// right now (local tree established / delta loop live).
	// A local watcher that failed to establish (folder gone,
	// fd cap) reports inactive so the panel says 未监听 with
	// the error instead of pretending. Guarded by w.mu.
	active bool
}

// watchKeyOf is the watcher identity for a job's source.
func watchKeyOf(job *domain.SyncJob) string {
	return job.SrcMount + "\x00" + job.SrcRef + "\x00" + strings.Join(job.Exclude, "\x00")
}

// ContinuousWatcher owns one watch goroutine per continuous
// job on this executor.
type ContinuousWatcher struct {
	app     *App
	trigger ContinuousTrigger
	running func(jobID string) bool
	logf    func(format string, args ...any)

	mu      sync.Mutex
	watches map[string]*watchEntry
	// wg tracks every watcher goroutine ever started,
	// including ones Reconcile already replaced/removed, so
	// StopAll can wait for all of them to actually exit.
	wg      sync.WaitGroup
	stopped bool
}

// NewContinuousWatcher builds a watcher. trigger/running are
// executor-specific: desktop starts local async tasks, the
// Agent runner starts its own executeJobMode.
func NewContinuousWatcher(a *App, trigger ContinuousTrigger, running func(jobID string) bool) *ContinuousWatcher {
	return &ContinuousWatcher{
		app: a, trigger: trigger, running: running,
		logf:    log.Printf,
		watches: map[string]*watchEntry{},
	}
}

// ContinuousEligible reports whether a job can continuous-sync:
// enabled, switch on, and either the source is a local folder
// (fsnotify tree watch, desktop-only — a local source can only
// run on this machine) or the source mount's provider exposes
// a change cursor (Caps.SupportsDelta — the three big drives).
func (a *App) ContinuousEligible(job *domain.SyncJob) bool {
	if job == nil || !job.Continuous || !job.Enabled {
		return false
	}
	if a.mountIsLocal(job.SrcMount) {
		return job.RunOn == domain.RunOnLocal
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
	if w.stopped {
		w.mu.Unlock()
		return
	}
	for id, e := range w.watches {
		// Stop watchers for jobs no longer eligible, and for
		// jobs whose source mount changed: the running
		// goroutine watches the old drive, and its persisted
		// cursor belongs to that drive. The replacement
		// watcher sees the src_mount mismatch on load,
		// discards cursor/pending, and runs a first round
		// (full, via the baseline pre-check) on the new drive.
		if job, ok := want[id]; !ok || watchKeyOf(job) != e.srcKey {
			e.cancel()
			delete(w.watches, id)
		}
	}
	for id, job := range want {
		if _, ok := w.watches[id]; ok {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		e := &watchEntry{cancel: cancel, srcMount: job.SrcMount, srcKey: watchKeyOf(job), active: !w.app.mountIsLocal(job.SrcMount)}
		w.watches[id] = e
		j := *job
		w.wg.Add(1)
		go w.watch(ctx, &j, e)
	}
	w.mu.Unlock()
}

// StopAll ends every watcher and waits for the goroutines
// to exit (process shutdown / tests), so no watcher writes
// state after StopAll returns.
func (w *ContinuousWatcher) StopAll() {
	w.mu.Lock()
	w.stopped = true
	for id, e := range w.watches {
		e.cancel()
		delete(w.watches, id)
	}
	w.mu.Unlock()
	w.wg.Wait()
}

// Watching reports whether a job currently has a live watcher
// on this executor (panel status).
func (w *ContinuousWatcher) Watching(jobID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.watches[jobID]
	return ok && e.active
}

// setWatchActive flips a watcher's actually-watching flag
// (local tree established/broken), identity-checked like
// saveState so a replaced watcher's late flip cannot mark
// its successor.
func (w *ContinuousWatcher) setWatchActive(e *watchEntry, active bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cur := range w.watches {
		if cur == e {
			e.active = active
			return
		}
	}
}

// saveState persists watcher state, but only from the
// goroutine that is still the job's current watcher: after a
// source-mount change replaces a watcher, the old goroutine
// may still be unwinding, and its late write must not
// resurrect the old drive's cursor over the new watcher's
// state. The identity check and the write hold w.mu together
// so Reconcile's swap cannot interleave between them.
func (w *ContinuousWatcher) saveState(s *cache.SyncWatchState, e *watchEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.watches[s.JobID] != e {
		return
	}
	if w.app.DB != nil {
		_ = w.app.DB.SaveSyncWatchState(s)
	}
}

func (w *ContinuousWatcher) watch(ctx context.Context, job *domain.SyncJob, e *watchEntry) {
	defer w.wg.Done()
	state := &cache.SyncWatchState{JobID: job.ID, SrcMount: job.SrcMount}
	runFirst := false
	if w.app.DB != nil {
		if s, ok, _ := w.app.DB.GetSyncWatchState(job.ID); ok {
			if s.SrcMount == job.SrcMount {
				state = s
			} else {
				// The persisted cursor/pending belong to a
				// different source drive (or to an unknown one:
				// rows written before src_mount existed).
				// Feeding that cursor to this drive would
				// watch the wrong thing, so discard both and
				// run one round now — the settings fingerprint
				// changed with the source, so the baseline
				// pre-check turns it into a full round that
				// covers whatever the discarded batch held.
				runFirst = s.SrcMount != "" || s.Cursor != "" || s.Pending > 0
				w.logf("continuous: job %q source mount changed (%q -> %q), discarding old cursor/pending", job.Name, s.SrcMount, job.SrcMount)
			}
		}
	}
	pending := state.Pending
	// failedCursor remembers a change batch whose round did
	// not complete (baseline cursor unmoved): the same batch
	// must not retrigger in a loop — it retries when newer
	// changes arrive (the retry resumes the round's snapshot)
	// or the user runs the job manually, exactly the old
	// behaviour where the watcher cursor had already advanced
	// past a failed batch.
	failedCursor := ""
	// A batch persisted before a restart (or left by a source
	// change) runs now, before waiting on the cursor: the
	// cursor has already advanced past those changes, so
	// waiting for the next change (Dropbox long-poll may wait
	// indefinitely) would strand them. With a baseline cursor
	// bound (v0.72.73) the batch is still readable from the
	// feed, so the loop below rediscovers it — no blind
	// trigger needed.
	if _, hasBaselineCursor := w.app.baselineDeltaCursor(job); hasBaselineCursor {
		runFirst = false
		pending = 0
	}
	if w.app.mountIsLocal(job.SrcMount) {
		// Local source: fsnotify tree watch (continuous_local.go).
		// A persisted state owned by another mount/path is
		// discarded the same way; the catch-up round on
		// establish covers whatever it held.
		if state.SrcMount != job.SrcMount {
			state = &cache.SyncWatchState{JobID: job.ID, SrcMount: job.SrcMount}
			pending = 1
		}
		w.watchLocal(ctx, job, e, state, pending)
		return
	}
	if runFirst || pending > 0 {
		batch := pending
		if batch < 1 {
			batch = 1
		}
		// Establish a fresh cursor before triggering when
		// there is none (source change discarded the old one):
		// the round rescans the source as of its start, the
		// cursor catches everything after this moment, so no
		// change can fall between the two. Best-effort — if
		// the drive is unreachable the batch still runs and
		// the loop below retries establishment.
		if state.Cursor == "" {
			if p, err := w.app.ProviderFor(job.SrcMount); err == nil {
				if ds, ok := p.(storage.DeltaSource); ok {
					if _, cursor, err := ds.Delta(ctx, ""); err == nil {
						state.Cursor = cursor
						w.noteCheck(state, e, batch, "")
					}
				}
			}
		}
		if !w.runBatch(ctx, job, e, state, batch, true) {
			return
		}
		pending = 0
		w.noteCheck(state, e, pending, "")
	}
	for {
		if ctx.Err() != nil {
			return
		}
		p, err := w.app.ProviderFor(job.SrcMount)
		if err != nil {
			w.noteError(state, e, pending, err)
			if !sleepCtx(ctx, continuousRetryDelay) {
				return
			}
			continue
		}
		ds, ok := p.(storage.DeltaSource)
		if !ok {
			return // source lost its cursor support; stop quietly
		}
		// One cursor stream (v0.72.73): once the baseline
		// carries a cursor, the watcher polls THAT cursor and
		// never advances it — only a completed round does, via
		// the snapshot it promotes. The watch-state cursor is
		// only the pre-baseline bootstrap (and legacy rows).
		// Re-read the stored job so a settings change that
		// invalidates the baseline fingerprint drops us back
		// to bootstrap instead of feeding a foreign cursor.
		fresh := job
		if w.app.DB != nil {
			if j, err := w.app.DB.GetSyncJob(job.ID); err == nil && j != nil {
				fresh = j
			}
		}
		baselineCursor, baselineMode := w.app.baselineDeltaCursor(fresh)
		cursor := state.Cursor
		if baselineMode {
			cursor = baselineCursor
			state.Cursor = cursor
		}
		// Establish the bootstrap cursor first: empty means
		// "from now", no history replay — the baseline already
		// covers the past, the cursor only has to catch the
		// future.
		if cursor == "" {
			_, established, err := ds.Delta(ctx, "")
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				w.noteError(state, e, pending, err)
				if !sleepCtx(ctx, continuousRetryDelay) {
					return
				}
				continue
			}
			state.Cursor = established
			cursor = established
			w.noteCheck(state, e, pending, "")
		}
		// Wait for changes: Dropbox long-polls, the other two
		// are polled on an interval.
		if waiter, ok := p.(storage.DeltaWaiter); ok {
			changed, err := waiter.WaitChanges(ctx, cursor, continuousLongpollTimeout)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				// A rejected cursor surfaces here too (reset):
				// fall through to Delta, which errors the same
				// way and takes the invalid-cursor path below.
				if !isCursorInvalid(err) {
					w.noteError(state, e, pending, err)
					if !sleepCtx(ctx, continuousRetryDelay) {
						return
					}
					continue
				}
			} else if !changed {
				w.noteCheck(state, e, pending, "")
				continue
			}
		} else {
			if !sleepCtx(ctx, continuousPollInterval) {
				return
			}
		}
		changes, newCursor, err := ds.Delta(ctx, cursor)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if isCursorInvalid(err) {
				// Token expired / reset: the cursor can no
				// longer prove what changed. Fall back to one
				// full round (both sides rescanned, baseline
				// rebuilt) and a fresh cursor — never keep
				// watching from a dead token. In baseline mode
				// the dead cursor is the baseline's; if the
				// full round does not complete, do not loop
				// retriggering it — a manual run or a settings
				// change re-arms the watcher.
				if baselineMode && failedCursor == "invalid:"+cursor {
					if !sleepCtx(ctx, continuousPollInterval) {
						return
					}
					continue
				}
				w.logf("continuous: job %q change cursor invalid (%v), falling back to a full round", job.Name, err)
				if !baselineMode {
					state.Cursor = ""
				}
				if pending < 1 {
					pending = 1 // the fallback round itself is the batch; keep it pending until triggered
				}
				w.noteCheck(state, e, pending, "变更令牌失效，已回退完整同步重建")
				if !w.runBatch(ctx, job, e, state, pending, false) {
					return
				}
				if baselineMode {
					if !w.waitRoundDone(ctx, fresh, cursor) {
						return
					}
					if now, ok := w.app.baselineDeltaCursor(fresh); !ok || now == cursor {
						failedCursor = "invalid:" + cursor
						w.noteError(state, e, pending, fmt.Errorf("变更令牌失效的完整同步未完成，等待手动重试"))
						continue
					}
					failedCursor = ""
				}
				pending = 0
				w.noteCheck(state, e, pending, "变更令牌失效，已回退完整同步重建")
				continue
			}
			w.noteError(state, e, pending, err)
			if !sleepCtx(ctx, continuousRetryDelay) {
				return
			}
			continue
		}
		if baselineMode {
			// The feed is re-readable from the baseline cursor
			// until a round completes, so pending is this
			// batch's size, never a running total.
			pending = len(changes)
		} else {
			if newCursor != "" {
				state.Cursor = newCursor
			}
			pending += len(changes)
		}
		// A failed batch keeps its error on the panel across
		// polls until newer changes re-arm the watcher.
		failNote := ""
		if baselineMode && failedCursor != "" && failedCursor == batchMark(cursor, newCursor) && pending > 0 {
			failNote = "增量轮次未完成，等待新变更或手动重试"
		}
		w.noteCheck(state, e, pending, failNote)
		if pending == 0 {
			continue
		}
		// Debounce: keep collecting until quiet, so a burst
		// becomes one incremental round. In baseline mode
		// quiet means the feed's head cursor stopped moving;
		// the batch itself is re-read from the baseline cursor
		// each time (the planner will read it again — the
		// watcher only decides when).
		for {
			if !sleepCtx(ctx, continuousDebounce) {
				return
			}
			if baselineMode {
				more, head, err := ds.Delta(ctx, cursor)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					break
				}
				pending = len(more)
				w.noteCheck(state, e, pending, failNote)
				if head == newCursor {
					break
				}
				newCursor = head
				continue
			}
			more, next, err := ds.Delta(ctx, state.Cursor)
			if ctx.Err() != nil {
				return
			}
			if err != nil || len(more) == 0 {
				if next != "" {
					state.Cursor = next
				}
				break
			}
			if next != "" {
				state.Cursor = next
			}
			pending += len(more)
			w.noteCheck(state, e, pending, "")
		}
		if pending == 0 {
			continue
		}
		if baselineMode && failedCursor != "" && failedCursor == batchMark(cursor, newCursor) {
			// This exact batch already failed to complete;
			// wait for newer changes instead of spinning.
			if !sleepCtx(ctx, continuousPollInterval) {
				return
			}
			continue
		}
		if !w.runBatch(ctx, job, e, state, pending, true) {
			return
		}
		if baselineMode {
			if !w.waitRoundDone(ctx, fresh, cursor) {
				return
			}
			if now, ok := w.app.baselineDeltaCursor(fresh); ok && now != cursor {
				failedCursor = ""
				pending = 0
				w.noteCheck(state, e, pending, "")
			} else {
				failedCursor = batchMark(cursor, newCursor)
				w.noteError(state, e, pending, fmt.Errorf("增量轮次未完成，等待新变更或手动重试"))
			}
			continue
		}
		pending = 0
		w.noteCheck(state, e, pending, "")
	}
}

// waitRoundDone blocks until no round is running for the job
// (the watcher triggered one asynchronously and must see it
// finish before judging whether the baseline cursor moved).
// Returns false when the watcher stopped.
// batchMark identifies one change batch for failed-batch
// suppression; a provider returning an empty head cursor
// still gets a stable mark from the cursor it was read at.
func batchMark(cursor, newCursor string) string {
	if newCursor != "" {
		return newCursor
	}
	return "batch:" + cursor
}

// waitRoundDone waits for a triggered round to finish. The
// desktop executor registers the round synchronously, the
// Agent's on a goroutine — so first wait (bounded) for the
// round to appear as running or for the baseline cursor to
// advance (a fast no-op round may complete before it is ever
// observed running), then wait for it to stop.
func (w *ContinuousWatcher) waitRoundDone(ctx context.Context, job *domain.SyncJob, cursorBefore string) bool {
	deadline := time.Now().Add(continuousRoundStartGrace)
	for {
		if now, ok := w.app.baselineDeltaCursor(job); ok && now != cursorBefore {
			return true
		}
		if w.running != nil && w.running(job.ID) {
			break
		}
		if time.Now().After(deadline) {
			return ctx.Err() == nil
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			return false
		}
	}
	for w.running(job.ID) {
		if !sleepCtx(ctx, 500*time.Millisecond) {
			return false
		}
	}
	return ctx.Err() == nil
}

// runBatch triggers one round for a pending batch, waiting
// out a round already in flight (manual click, schedule,
// previous batch) instead of dropping the batch. A trigger
// error keeps the batch: the cursor has already advanced
// past these changes, so returning and letting the caller
// clear pending would lose them — instead the error is
// recorded where the panel shows it and the trigger retries
// after continuousRetryDelay until it succeeds or the watcher
// stops (switch off / source change cancels ctx via
// Reconcile). Returns false when the watcher stopped.
func (w *ContinuousWatcher) runBatch(ctx context.Context, job *domain.SyncJob, e *watchEntry, state *cache.SyncWatchState, pending int, incremental bool) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if w.running != nil && w.running(job.ID) {
			if !sleepCtx(ctx, 2*time.Second) {
				return false
			}
			continue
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
		if fresh.SrcMount != job.SrcMount || fresh.SrcRef != job.SrcRef {
			// Source changed under us: Reconcile replaces this
			// watcher with one on the new drive, which runs its
			// own first round. Triggering here would run the
			// new config under the old watcher's identity.
			return true
		}
		// No usable baseline (never completed a round, or
		// settings changed since): run a full round to build
		// it. This must be decided BEFORE triggering — both
		// executors start rounds asynchronously, so an
		// incremental round's missing-baseline error surfaces
		// inside the task, never back here, and the batch
		// would fail with the cursor already advanced.
		mode := incremental
		if mode && !w.app.HasIncrementalBaseline(fresh) {
			w.logf("continuous: job %q has no usable incremental baseline, running a full round first", job.Name)
			mode = false
		}
		if ctx.Err() != nil {
			return false
		}
		err := w.trigger(fresh, mode)
		if err == nil {
			return true
		}
		w.logf("continuous: job %q trigger: %v (batch kept pending, retrying)", job.Name, err)
		w.noteError(state, e, pending, err)
		if !sleepCtx(ctx, continuousRetryDelay) {
			return false
		}
	}
}

func (w *ContinuousWatcher) noteCheck(state *cache.SyncWatchState, e *watchEntry, pending int, note string) {
	now := time.Now().UTC()
	state.Pending = pending
	state.LastCheckAt = &now
	state.LastError = note
	w.saveState(state, e)
}

func (w *ContinuousWatcher) noteError(state *cache.SyncWatchState, e *watchEntry, pending int, err error) {
	now := time.Now().UTC()
	state.Pending = pending
	state.LastCheckAt = &now
	state.LastError = err.Error()
	w.saveState(state, e)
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
