// SPDX-License-Identifier: MPL-2.0
// Package transfer implements the transfer engine: one queue for every
// move in the system (upload, download, cross-cloud copy). Sync jobs
// decompose their plans into Transfers, so pause, speed limit, retry and
// progress exist in exactly one implementation. The engine knows nothing
// about sync semantics — it only sees a list of files to move.
package transfer

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// Now returns the current time (indirection point for tests).
func Now() time.Time { return time.Now().UTC() }

// NowUnixNano returns the current time as Unix nanoseconds.
func NowUnixNano() int64 { return time.Now().UnixNano() }

// Store persists transfer state. The SQLite implementation lives in
// internal/cache; the queue works against this interface so it can be
// tested without a database.
type Store interface {
	SaveTransfer(t *domain.Transfer) error
	LoadTransfers(status domain.TransferStatus) ([]*domain.Transfer, error)
	LoadInterrupted() ([]*domain.Transfer, error)
}

// Queue is the in-memory transfer queue backed by a persistent Store.
// State is written to the store on every transition, so a killed
// process restarts with interrupted transfers marked as such.
type Queue struct {
	mu    sync.Mutex
	store Store
	items map[string]*domain.Transfer
	// Progress callbacks, called with a copy of the transfer.
	hooks []func(domain.Transfer)
}

// NewQueue returns a Queue backed by store. store may be nil for
// in-memory-only use (tests); production always passes the SQLite store.
func NewQueue(store Store) *Queue {
	return &Queue{store: store, items: map[string]*domain.Transfer{}}
}

// OnProgress registers a progress hook (e.g. the app event bus).
func (q *Queue) OnProgress(fn func(domain.Transfer)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.hooks = append(q.hooks, fn)
}

// Enqueue adds a transfer in queued state and persists it.
func (q *Queue) Enqueue(t *domain.Transfer) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if t.ID == "" {
		t.ID = "tr-" + time.Now().Format("20060102150405.000000000")
	}
	t.Status = domain.TransferQueued
	t.CreatedAt = Now()
	t.UpdatedAt = t.CreatedAt
	q.items[t.ID] = t
	return q.persistLocked(t)
}

// Requeue moves a failed, cancelled or interrupted transfer back to
// queued, so the worker picks it up again. Completed transfers are
// never re-queued (a batch retry only re-runs what did not finish —
// "断网重传后不从头传" at batch level). Done is KEPT, not reset to
// 0: for a resumable upload the bar must not jump back to zero
// while the driver re-checks ResumeState — the confirmed bytes
// are still on the server. The kept value is display-only: the
// next execution overwrites it with its first progress report
// (a resumable upload seeds the report at the confirmed bytes,
// a plain upload/download starts its reader at 0), so a stale
// Done can never survive past the first 200ms of the retry.
// Only Error is cleared; Retries counts the attempts so the UI
// can show "第 N 次重试".
func (q *Queue) Requeue(id string) (*domain.Transfer, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.items[id]
	if !ok {
		return nil, fmt.Errorf("transfer: 找不到这个传输，它可能已被清理")
	}
	switch t.Status {
	case domain.TransferFailed, domain.TransferCancelled, domain.TransferInterrupted:
	default:
		return nil, fmt.Errorf("transfer: 只有失败、已取消或被中断的传输才能重试")
	}
	t.Status = domain.TransferQueued
	t.Error = ""
	// A retry re-checks the destination: last attempt's
	// 秒传 verdict must not ride along (the file may have
	// been deleted or changed on the target since).
	t.Instant = false
	t.Retries++
	t.UpdatedAt = Now()
	if err := q.persistLocked(t); err != nil {
		return nil, err
	}
	cp := *t
	return &cp, nil
}

// Get returns a copy of a transfer by ID.
func (q *Queue) Get(id string) (*domain.Transfer, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.items[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}

// List returns copies of all transfers in enqueue order
// (CreatedAt, then ID as the tiebreak — IDs embed a nanosecond
// timestamp, so same-instant enqueues keep their order). The
// worker's scheduling and the dock both read this order; map
// iteration order used to make "next queued" effectively
// random, which starved nothing deterministically and helped
// nothing either.
func (q *Queue) List() []*domain.Transfer {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*domain.Transfer, 0, len(q.items))
	for _, t := range q.items {
		cp := *t
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// RecordInstant marks a transfer as 秒传 (destination already
// held the same content; no bytes moved) and persists it, so
// the finished row and the capsule counts survive a restart.
// Unknown IDs are a silent no-op, like RecordProgress.
func (q *Queue) RecordInstant(id string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.items[id]
	if !ok || t.Instant {
		return
	}
	t.Instant = true
	t.UpdatedAt = Now()
	_ = q.persistLocked(t)
}

// SetStatus transitions a transfer and persists the new state.
func (q *Queue) SetStatus(id string, status domain.TransferStatus, errMsg string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.items[id]
	if !ok {
		return nil
	}
	t.Status = status
	t.Error = errMsg
	t.UpdatedAt = Now()
	return q.persistLocked(t)
}

// RecordProgress updates bytes done and notifies hooks (throttled by
// the caller — the queue itself does not rate-limit callbacks).
func (q *Queue) RecordProgress(id string, done, speedBps int64) {
	q.mu.Lock()
	t, ok := q.items[id]
	if !ok {
		q.mu.Unlock()
		return
	}
	t.Done = done
	t.SpeedBps = speedBps
	t.UpdatedAt = Now()
	cp := *t
	hooks := append([]func(domain.Transfer){}, q.hooks...)
	q.mu.Unlock()
	for _, h := range hooks {
		h(cp)
	}
}

// RecordResume records a resumable-upload snapshot on a transfer
// and persists it, so the dock's resume fields (session, part
// counts, confirmed bytes) survive a restart mid-upload. Unlike
// RecordProgress, which is memory-only by design (progress is
// re-reported within 200ms of the next attempt), a resume snapshot
// is only recomputed at the start of an attempt — if it were not
// persisted here, a kill before the first progress report would
// lose it. Unknown IDs are a silent no-op, like RecordProgress.
func (q *Queue) RecordResume(id, sessionID string, doneParts, totalParts int, partSize, resumedBytes int64, resumed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.items[id]
	if !ok {
		return
	}
	t.SessionID = sessionID
	t.DoneParts = doneParts
	t.TotalParts = totalParts
	t.PartSize = partSize
	t.ResumedBytes = resumedBytes
	t.Resumed = resumed
	t.UpdatedAt = Now()
	_ = q.persistLocked(t)
}

// RecordCompleted marks a transfer done. Used by the sync runner,
// which streams through its own pipe and reports completion per item.
func (q *Queue) RecordCompleted(runID, path string, size int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.items {
		if t.RunID == runID && t.SrcRef == path && t.Status == domain.TransferRunning {
			t.Done = size
			t.Status = domain.TransferCompleted
			t.UpdatedAt = Now()
			_ = q.persistLocked(t)
			return
		}
	}
}

func (q *Queue) persistLocked(t *domain.Transfer) error {
	if q.store == nil {
		return nil
	}
	return q.store.SaveTransfer(t)
}

// RestoreInterrupted loads transfers that were running when the process
// died and marks them interrupted for the user to resume or cancel.
func (q *Queue) RestoreInterrupted() ([]*domain.Transfer, error) {
	if q.store == nil {
		return nil, nil
	}
	items, err := q.store.LoadInterrupted()
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range items {
		t.Status = domain.TransferInterrupted
		q.items[t.ID] = t
		_ = q.persistLocked(t)
	}
	return items, nil
}
