// SPDX-License-Identifier: MPL-2.0
// Package changefeed is the change-distribution layer
// (v0.73.0, architecture §5): one discoverer per mount polls
// the provider's delta feed with its own private cursor and
// appends to a sequenced change log; consumers (File Provider
// domains today, continuous sync in P3) each keep their own
// offset into the log, so no consumer can swallow another's
// changes. The delta cursor itself is never exposed.
package changefeed

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/logredact"
	"github.com/luckzk/zy-drive/internal/storage"
)

// ProviderFor resolves a mount's live provider (app.ProviderFor).
type ProviderFor func(mountID string) (storage.Provider, error)

// OnChanges, when set, is called after new entries land in
// the log (signal coalescing lives with the caller: the FP
// layer debounces enumerator signals, plan §5.3).
type OnChanges func(mountID string, tailSeq int64)

// Poll cadence (2026-12-18, user policy, superseding the
// short-lived 5s adaptive scheme): every mount polls its
// delta feed every PollInterval (30s), phase-staggered by
// mount, incremental rounds capped at MaxConcurrentRounds
// in flight with per-page yielding so one huge drive
// paging for minutes cannot starve the others. Baseline
// rounds (new mount, empty cursor) run in a separate lane
// (MaxBaselineRounds) so adding a mount never blocks
// other mounts' incremental rounds. Freshness while the
// user is actually looking comes from the enumeration
// kick instead: opening a mounted folder immediately
// checks that mount's delta (KickOnEnumerate, async, 2s
// coalesce) — cf. Mountain Duck polling ~1min but checking
// on folder open, Nextcloud push + 60s fallback. After
// DeepIdleAfter without Finder activity a mount drops to
// DeepIdleInterval (60s). Error backoff (429 above all)
// overrides everything: kicks never accelerate a mount
// that is backing off.
var (
	PollInterval     = 30 * time.Second
	DeepIdleInterval = 60 * time.Second
	DeepIdleAfter    = 30 * time.Minute
	// MaxConcurrentRounds caps incremental delta rounds
	// in flight across all mounts; the rest queue.
	MaxConcurrentRounds = 2
	// MaxBaselineRounds caps baseline rounds in their own
	// lane, independent of the incremental cap.
	MaxBaselineRounds = 1
	// YieldSlice bounds how long one mount may page
	// through a burst before yielding its slot to queued
	// mounts (only when someone is waiting).
	YieldSlice = 5 * time.Second
	// PageTimeout caps a single delta page request; a
	// timeout releases the slot and goes through backoff.
	PageTimeout = 30 * time.Second
	// DeltaTimeout caps a whole non-paged Delta call
	// (drivers without DeltaPager).
	DeltaTimeout = 60 * time.Second
	// Backoff bounds for failed rounds: rate-limited
	// rounds start higher, both double per consecutive
	// failure up to BackoffMax.
	BackoffBase     = 30 * time.Second
	BackoffRateBase = 60 * time.Second
	BackoffMax      = 5 * time.Minute
	// LongpollTimeout is one held-open change wait for
	// providers with a push-ish wait (Dropbox
	// list_folder/longpoll, storage.DeltaWaiter): instead
	// of waking every PollInterval, the discoverer holds
	// the wait and rounds immediately when the provider
	// reports changes — seconds, not 30s. The wait does
	// not consume a gate slot (it is not a round), and a
	// kick interrupts it. Wait failure falls back to the
	// normal poll timer for that cycle, never a hot loop.
	LongpollTimeout = 120 * time.Second
)

// intervalFor is the poll delay from the last round start,
// given the last Finder activity and any active backoff.
// Pure for tests.
func intervalFor(now, lastActive, backoffUntil time.Time) time.Duration {
	if backoffUntil.After(now) {
		return backoffUntil.Sub(now)
	}
	if now.Sub(lastActive) >= DeepIdleAfter {
		return DeepIdleInterval
	}
	return PollInterval
}

// phaseFor derives a mount's deterministic phase offset so
// scheduled rounds stagger instead of firing in lockstep
// (same mount, same phase across restarts).
func phaseFor(mountID string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(mountID))
	return time.Duration(h.Sum32()%30000) * time.Millisecond
}

// staggeredDelay is the wait until the next scheduled
// round: at least interval after the last round start,
// aligned up to the mount's phase grid so mounts sharing
// an interval spread across it. Pure for tests.
func staggeredDelay(now, lastRound time.Time, interval, phase time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	earliest := lastRound.Add(interval)
	// Align earliest up to phase + k*interval (epoch grid).
	rel := earliest.Sub(time.Unix(0, 0)) - phase
	k := rel / interval
	if rel%interval != 0 {
		k++
	}
	aligned := time.Unix(0, 0).Add(phase + k*interval)
	if d := aligned.Sub(now); d > 0 {
		return d
	}
	return 0
}

// backoffFor is the delay after the streak-th consecutive
// failed round (streak ≥ 1). Pure for tests.
func backoffFor(streak int, rateLimited bool) time.Duration {
	base := BackoffBase
	if rateLimited {
		base = BackoffRateBase
	}
	d := base
	for i := 1; i < streak && d < BackoffMax; i++ {
		d *= 2
	}
	if d > BackoffMax {
		d = BackoffMax
	}
	return d
}

// isNotReady recognises "mount not loaded yet" — desktop
// mounts load in the background at startup (a slow MEGA
// login can hold the queue for minutes), and the
// discoverer starts before its mount exists. That is not
// a provider failure: retry shortly without counting
// toward backoff, or recovery waits out minutes of
// exponential delay for no reason (compile Mac,
// 2026-12-18).
func isNotReady(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unknown mount")
}

// isRateLimited recognises provider throttling in error
// text (same shapes fpapi maps to rate_limited).
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "too many") ||
		strings.Contains(msg, "rate limit") ||
		strings.Contains(msg, "ratelimit") ||
		(strings.Contains(msg, "quota") && strings.Contains(msg, "403"))
}

// Feed owns the per-mount discoverers.
type Feed struct {
	DB          *cache.DB
	ProviderFor ProviderFor
	OnChanges   OnChanges
	// NameFor resolves a mount's display name and kind
	// for poll logs (optional).
	NameFor func(mountID string) (name, kind string)
	// OnEntries, when set, receives each batch of change
	// entries as it lands in the log (remote rounds and
	// RecordLocal alike) — the directory-cache invalidation
	// hook. Called synchronously; keep it cheap.
	OnEntries func(mountID string, entries []cache.ChangeEntry)
	// OnCursorInvalid, when set, is called when a delta
	// cursor dies and is cleared for re-baselining — the
	// directory cache uses it to run one full calibration
	// round, since changes in the gap are unknowable.
	OnCursorInvalid func(mountID string)

	statsOnce sync.Once
	statsBook *statsBook

	mu      sync.Mutex
	workers map[string]*worker
	// Two admission lanes: incremental rounds and
	// baseline rounds never block each other.
	incGate  *gate
	baseGate *gate
}

type worker struct {
	cancel context.CancelFunc
	kick   chan struct{}
	done   chan struct{}
	phase  time.Duration

	mu           sync.Mutex
	kickPriority bool
	lastActive   time.Time
	lastRound    time.Time
	lastEnumKick time.Time
	backoffUntil time.Time
	errStreak    int
}

// New builds a Feed. Start mounts explicitly with Start.
func New(db *cache.DB, pf ProviderFor, on OnChanges) *Feed {
	return &Feed{DB: db, ProviderFor: pf, OnChanges: on,
		workers:  map[string]*worker{},
		incGate:  newGate(MaxConcurrentRounds),
		baseGate: newGate(MaxBaselineRounds)}
}

// Start begins (or keeps) the discoverer for a mount. The
// first run with an empty cursor only establishes the delta
// baseline ("from now", no history replay) and initialises
// the FP consumer offset to the log tail.
func (f *Feed) Start(mountID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.workers[mountID]; ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	// Startup counts as activity (keeps the mount out of
	// deep idle for the first window).
	w := &worker{cancel: cancel, kick: make(chan struct{}, 1),
		done: make(chan struct{}), lastActive: time.Now(),
		phase: phaseFor(mountID)}
	f.workers[mountID] = w
	go f.run(ctx, mountID, w)
	f.startSummary()
}

// Stop ends a mount's discoverer (switch off / mount removed).
func (f *Feed) Stop(mountID string) {
	f.mu.Lock()
	w := f.workers[mountID]
	delete(f.workers, mountID)
	f.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
	}
}

// StopAll ends every discoverer (desktop shutdown).
func (f *Feed) StopAll() {
	f.mu.Lock()
	ids := make([]string, 0, len(f.workers))
	for id := range f.workers {
		ids = append(ids, id)
	}
	f.mu.Unlock()
	for _, id := range ids {
		f.Stop(id)
	}
}

// Signal asks the discoverer to run a round now (POST
// refresh). Rounds coalesce: a kick during a round schedules
// exactly one more. A kick during error backoff is dropped:
// backoff wins over every acceleration path.
func (f *Feed) Signal(mountID string) {
	w := f.workerFor(mountID)
	if w == nil {
		return
	}
	w.mu.Lock()
	backingOff := time.Now().Before(w.backoffUntil)
	if !backingOff {
		w.kickPriority = true
	}
	w.mu.Unlock()
	if backingOff {
		return
	}
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// Touch records Finder activity for a mount (fpapi
// materialisation / writes / changes reads). It only
// keeps the mount out of deep idle; it never kicks a
// round — the immediate check on opening a folder is
// KickOnEnumerate's job, everything else waits for the
// 30s poll.
func (f *Feed) Touch(mountID string) {
	w := f.workerFor(mountID)
	if w == nil {
		return
	}
	w.mu.Lock()
	w.lastActive = time.Now()
	w.mu.Unlock()
}

// EnumKickCoalesce bounds enumeration-triggered delta
// rounds: opening a folder kicks one incremental check,
// but a burst of enumerations (Finder walking a tree, or
// the re-enumeration our own signal causes) coalesces to
// at most one kick per window.
var EnumKickCoalesce = 2 * time.Second

// KickOnEnumerate is called on Finder enumeration
// (fpapi root/children): the user just opened the mounted
// folder, so check for remote changes right now instead
// of waiting for the next poll tick. It records activity
// like Touch, then kicks a delta round asynchronously —
// the enumeration response never waits for it; when the
// round finds changes, OnChanges signals Finder to
// refresh. Coalesced by EnumKickCoalesce and suppressed
// during error backoff.
func (f *Feed) KickOnEnumerate(mountID string) {
	w := f.workerFor(mountID)
	if w == nil {
		return
	}
	now := time.Now()
	w.mu.Lock()
	w.lastActive = now
	due := !now.Before(w.backoffUntil) &&
		now.Sub(w.lastEnumKick) >= EnumKickCoalesce
	if due {
		w.lastEnumKick = now
		w.kickPriority = true
	}
	w.mu.Unlock()
	if !due {
		return
	}
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

func (f *Feed) workerFor(mountID string) *worker {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workers[mountID]
}

// Busy reports whether any delta round (either lane) is
// in flight or queued — background directory prefetch
// yields to it so prefetch never competes with the
// incremental/baseline budget.
func (f *Feed) Busy() bool {
	return (f.incGate != nil && f.incGate.busy()) ||
		(f.baseGate != nil && f.baseGate.busy())
}

// BackingOff reports whether a mount's discoverer is in
// error backoff (429 above all): prefetch for that mount
// pauses too.
func (f *Feed) BackingOff(mountID string) bool {
	w := f.workerFor(mountID)
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Now().Before(w.backoffUntil)
}

// Running reports whether a discoverer is active.
func (f *Feed) Running(mountID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.workers[mountID]
	return ok
}

func (f *Feed) run(ctx context.Context, mountID string, w *worker) {
	defer close(w.done)
	// First round immediately: establish baseline / catch up.
	f.round(ctx, mountID, w, false)
	for {
		priority, proceed := f.waitNext(ctx, mountID, w)
		if ctx.Err() != nil {
			return
		}
		if !proceed {
			continue // kick raced into backoff; re-arm
		}
		f.round(ctx, mountID, w, priority)
	}
}

// waitNext blocks until the next round is due: the poll
// timer, a kick, or — for DeltaWaiter providers (Dropbox
// longpoll) with an established cursor and no backoff —
// the provider reporting changes. proceed=false means
// re-arm without rounding (kick during backoff, or a
// longpoll wait that timed out with no changes: the wait
// itself was the freshness check, so re-wait instead of
// burning a delta round).
func (f *Feed) waitNext(ctx context.Context, mountID string, w *worker) (priority, proceed bool) {
	delay := f.nextDelay(mountID, w, time.Now())
	waiter, cursor := f.longpollFor(mountID, w)
	if waiter == nil {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false, false
		case <-timer.C:
			return false, true
		case <-w.kick:
			return f.kickOutcome(w)
		}
	}
	// Longpoll path: hold the wait; the poll timer stays as
	// an upper bound so a silently-dead wait cannot stall
	// freshness past one longpoll window + one interval.
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	type waitResult struct {
		changed bool
		err     error
	}
	resCh := make(chan waitResult, 1)
	go func() {
		changed, err := waiter.WaitChanges(waitCtx, cursor, LongpollTimeout)
		resCh <- waitResult{changed, err}
	}()
	timer := time.NewTimer(LongpollTimeout + delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-timer.C:
		return false, true
	case <-w.kick:
		return f.kickOutcome(w)
	case res := <-resCh:
		if res.err != nil {
			if ctx.Err() != nil {
				return false, false
			}
			// Wait failed (network/429/cursor reset): fall
			// back to one poll-timer cycle, then round —
			// the round's own error handling owns backoff.
			// Sleeping the delay here keeps a broken wait
			// from hot-looping.
			t := time.NewTimer(delay)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false, false
			case <-t.C:
				return false, true
			case <-w.kick:
				return f.kickOutcome(w)
			}
		}
		if res.changed {
			return false, true
		}
		return false, false // no changes: re-wait
	}
}

// kickOutcome resolves a queued kick: priority round
// unless backoff started after the kick was queued.
func (f *Feed) kickOutcome(w *worker) (priority, proceed bool) {
	w.mu.Lock()
	backingOff := time.Now().Before(w.backoffUntil)
	priority = w.kickPriority
	w.kickPriority = false
	w.mu.Unlock()
	if backingOff {
		return false, false
	}
	return priority, true
}

// longpollFor returns the provider's DeltaWaiter and the
// current cursor when a held wait is appropriate: cursor
// established (baseline done) and not backing off.
func (f *Feed) longpollFor(mountID string, w *worker) (storage.DeltaWaiter, string) {
	w.mu.Lock()
	backingOff := time.Now().Before(w.backoffUntil)
	w.mu.Unlock()
	if backingOff {
		return nil, ""
	}
	cursor, err := f.DB.FeedCursor(mountID)
	if err != nil || cursor == "" {
		return nil, ""
	}
	p, err := f.ProviderFor(mountID)
	if err != nil {
		return nil, ""
	}
	waiter, ok := p.(storage.DeltaWaiter)
	if !ok {
		return nil, ""
	}
	return waiter, cursor
}

// nextDelay is the wait until the next scheduled round:
// the poll interval (30s, 60s deep idle) phase-staggered,
// or remaining backoff.
func (f *Feed) nextDelay(mountID string, w *worker, now time.Time) time.Duration {
	w.mu.Lock()
	backoffUntil, lastActive, lastRound := w.backoffUntil, w.lastActive, w.lastRound
	w.mu.Unlock()
	if backoffUntil.After(now) {
		return backoffUntil.Sub(now)
	}
	interval := intervalFor(now, lastActive, backoffUntil)
	return staggeredDelay(now, lastRound, interval, w.phase)
}

// round runs one delta poll in its admission lane
// (baseline vs incremental) and updates backoff state.
// priority is the enumeration-kick fast lane inside the
// incremental gate. The cursor advances per page, so a
// failed or yielded burst resumes where it stopped.
func (f *Feed) round(ctx context.Context, mountID string, w *worker, priority bool) {
	// Lane choice: an empty cursor means this mount has
	// no baseline yet. Baseline rounds never consume
	// incremental slots.
	lane := f.incGate
	laneName := "incremental"
	if cursor, err := f.DB.FeedCursor(mountID); err == nil && cursor == "" {
		lane = f.baseGate
		laneName = "baseline"
	}
	var ls *lease
	queueStart := time.Now()
	if lane != nil {
		var ok bool
		ls, ok = lane.acquire(ctx, priority)
		if !ok {
			return // stopped while queued
		}
		defer ls.release()
	}
	queue := time.Since(queueStart)
	w.mu.Lock()
	w.lastRound = time.Now()
	w.mu.Unlock()
	roundStart := time.Now()
	st, err := f.roundPaged(ctx, mountID, ls)
	dur := time.Since(roundStart)
	defer func() {
		// Backoff state is final by the time this runs
		// (deferred after the state update below).
		w.mu.Lock()
		var backoff time.Duration
		if w.backoffUntil.After(time.Now()) {
			backoff = time.Until(w.backoffUntil)
		}
		w.mu.Unlock()
		f.record(mountID, laneName, priority, queue, dur, st, err, backoff)
	}()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		w.errStreak = 0
		w.backoffUntil = time.Time{}
		return
	}
	if ctx.Err() != nil {
		return
	}
	if isNotReady(err) {
		w.backoffUntil = time.Now().Add(5 * time.Second) // not-ready retry
		return
	}
	if isCursorInvalid(err) {
		// Cursor already cleared by noteRoundError; the
		// next round re-baselines. No failure streak:
		// this is recovery, not a provider outage.
		w.errStreak = 0
		w.backoffUntil = time.Now().Add(time.Second)
		return
	}
	w.errStreak++
	w.backoffUntil = time.Now().Add(backoffFor(w.errStreak, isRateLimited(err)))
	log.Printf("changefeed: mount %s: %v (retry in %s)",
		mountID, err, time.Until(w.backoffUntil).Round(time.Second))
}

// RoundOnce is one discoverer round without admission
// control, exported for tests and the refresh endpoint's
// synchronous path.
func (f *Feed) RoundOnce(ctx context.Context, mountID string) error {
	_, err := f.roundPaged(ctx, mountID, nil)
	return err
}

// roundPaged drains one delta burst page by page (drivers
// with DeltaPager), persisting the intermediate cursor
// after every page and yielding the gate slot between
// pages once YieldSlice elapsed and other mounts wait.
// Each page request is capped at PageTimeout; a timeout
// surfaces as an error and the caller backs off, with the
// cursor already advanced past completed pages.
func (f *Feed) roundPaged(ctx context.Context, mountID string, ls *lease) (roundStats, error) {
	p, err := f.ProviderFor(mountID)
	if err != nil {
		return roundStats{}, err
	}
	ds, ok := p.(storage.DeltaSource)
	if !ok {
		return roundStats{}, fmt.Errorf("changefeed: mount %s has no delta feed", mountID)
	}
	cursor, err := f.DB.FeedCursor(mountID)
	if err != nil {
		return roundStats{}, err
	}
	pager, paged := p.(storage.DeltaPager)
	var st roundStats
	sliceStart := time.Now()
	for {
		var changes []domain.Node
		var next string
		done := true
		if paged {
			pageCtx, cancel := context.WithTimeout(ctx, PageTimeout)
			var err error
			changes, next, done, err = pager.DeltaPage(pageCtx, cursor)
			cancel()
			if err != nil {
				f.noteRoundError(mountID, cursor, err)
				return st, err
			}
		} else {
			callCtx, cancel := context.WithTimeout(ctx, DeltaTimeout)
			var err error
			changes, next, err = ds.Delta(callCtx, cursor)
			cancel()
			if err != nil {
				f.noteRoundError(mountID, cursor, err)
				return st, err
			}
		}
		st.pages++
		st.changes += len(changes)
		if len(changes) > 0 {
			entries := make([]cache.ChangeEntry, 0, len(changes))
			for _, n := range changes {
				entries = append(entries, EntryFromNode(n, "remote"))
			}
			tail, err := f.DB.AppendChanges(mountID, entries)
			if err != nil {
				return st, err
			}
			if f.OnEntries != nil {
				f.OnEntries(mountID, entries)
			}
			if f.OnChanges != nil {
				f.OnChanges(mountID, tail)
			}
		}
		if err := f.DB.SetFeedState(mountID, next, ""); err != nil {
			return st, err
		}
		cursor = next
		if done {
			break
		}
		if time.Since(sliceStart) >= YieldSlice {
			if ls != nil && !ls.yield(ctx) {
				return st, ctx.Err()
			}
			sliceStart = time.Now()
		}
	}
	// Opportunistic prune (plan §3.1): cheap, keeps the log
	// bounded without a separate daily job in v1.
	_, _ = f.DB.PruneChangeLog(mountID)
	return st, nil
}

// EntryFromNode converts a delta node into a log entry.
// Removed/trashed nodes (Extra["removed"]) become delete
// tombstones matched by stable ID; pathUnknown live items
// (and live items with no Path at all) are recorded with
// the cache.ParentRefUnknown sentinel — the FP layer keeps
// the item's known parent/ref instead of guessing the root
// (plan §8.1; the sentinel keeps "unknown" distinct from
// "" = mount root, 2026-12-25 audit).
func EntryFromNode(n domain.Node, origin string) cache.ChangeEntry {
	e := cache.ChangeEntry{
		Ref: n.Ref, StableID: n.StableID, Kind: "upsert",
		Name: n.Name, IsDir: n.IsDir, Size: n.Size,
		Hash: n.Hash, HashKind: n.HashKind, Mime: n.Mime,
		Version: n.Version, Origin: origin,
	}
	if !n.ModTime.IsZero() {
		e.ModTime = n.ModTime.UTC().Format(time.RFC3339)
	}
	if n.Extra["removed"] == "true" {
		e.Kind = "delete"
	}
	if n.Extra["pathUnknown"] == "true" ||
		(n.Path == "" && e.Kind != "delete") {
		e.ParentRef = cache.ParentRefUnknown
	} else {
		e.ParentRef = ParentRefOf(n.Path)
	}
	return e
}

// ParentRefOf derives the parent display path from a node
// path ("/a/b.txt" → "a", "/b.txt" → "").
func ParentRefOf(path string) string {
	p := strings.Trim(path, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[:i]
	}
	return ""
}

// ErrAnchorExpired: the consumer's anchor fell behind the
// retained log window; it must re-enumerate in full.
var ErrAnchorExpired = errors.New("changefeed: anchor expired")

// Changes reads log entries after afterSeq for a consumer,
// refusing (ErrAnchorExpired) when the anchor is below the
// retained floor — silently skipping pruned changes would
// lose deletions.
func (f *Feed) Changes(mountID string, afterSeq int64, limit int) ([]cache.ChangeEntry, int64, error) {
	floor, err := f.DB.ChangeLogFloor(mountID)
	if err != nil {
		return nil, 0, err
	}
	if floor > 0 && afterSeq < floor-1 {
		return nil, 0, ErrAnchorExpired
	}
	return f.DB.ChangesAfter(mountID, afterSeq, limit)
}

// Ack persists a consumer's offset (monotonic).
func (f *Feed) Ack(mountID, consumerID string, seq int64) error {
	return f.DB.SetConsumerOffset(mountID, consumerID, seq)
}

// RecordLocal appends a self-produced change (FP upload /
// rename / delete) so other consumers see it through the
// same log (architecture §6.3 step 5).
func (f *Feed) RecordLocal(mountID string, e cache.ChangeEntry) (int64, error) {
	if e.Origin == "" {
		e.Origin = "fp"
	}
	tail, err := f.DB.AppendChanges(mountID, []cache.ChangeEntry{e})
	if err == nil && f.OnEntries != nil {
		f.OnEntries(mountID, []cache.ChangeEntry{e})
	}
	if err == nil && f.OnChanges != nil {
		f.OnChanges(mountID, tail)
	}
	return tail, err
}

// noteRoundError persists the round error, and on a dead
// cursor (Dropbox reset, Drive invalid page token,
// OneDrive resyncRequired) clears the cursor so the next
// round re-baselines instead of backing off forever on a
// token that can never succeed again. Changes between
// the dead cursor and the new baseline are unknowable;
// signalling consumers makes Finder re-check, and folder
// enumeration (kick + listing) heals known scope.
func (f *Feed) noteRoundError(mountID, cursor string, err error) {
	if cursor != "" && isCursorInvalid(err) {
		_ = f.DB.SetFeedState(mountID, "", "cursor invalid, re-baselining: "+logredact.Redact(err.Error()))
		log.Printf("changefeed: mount %s: delta cursor invalid, re-baselining next round", mountID)
		if f.OnChanges != nil {
			if tail, terr := f.DB.ChangeLogTail(mountID); terr == nil {
				f.OnChanges(mountID, tail)
			}
		}
		if f.OnCursorInvalid != nil {
			f.OnCursorInvalid(mountID)
		}
		return
	}
	_ = f.DB.SetFeedState(mountID, cursor, logredact.Redact(err.Error()))
}

// isCursorInvalid recognises dead delta cursors by the
// shapes the three delta drivers surface. Deliberately
// narrower than a bare "reset" (connection reset is a
// transient network error, not a dead cursor).
func isCursorInvalid(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"410", "resyncrequired", "resync required",
		"invalidpagetoken", "invalid page token",
		"invalid_cursor", "invalid cursor",
		"cursor expired", "token expired", "reset/",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}
