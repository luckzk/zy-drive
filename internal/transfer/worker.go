// SPDX-License-Identifier: MPL-2.0
package transfer

import (
	"context"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// Worker executes queued transfers with a bounded concurrency and an
// optional per-transfer speed limit. It knows nothing about sync — it
// only moves bytes. The actual move is done by Executor, injected by
// the app layer (which knows the providers involved).
//
// Concurrency and the limiter are live settings (V0.9.0): the
// Settings page changes them and ApplyTransferSettings pushes the
// new values here — in-flight transfers keep running, the next
// acquire honours the new cap, and the limiter paces the next read
// (the executor reads it via Limiter()).
type Executor func(ctx context.Context, t *domain.Transfer, report func(done, speedBps int64)) error

// Worker runs the queue.
type Worker struct {
	queue    *Queue
	executor Executor
	sem      *Semaphore

	// OnCompleted is called once per transfer that finishes
	// successfully, with a copy of the finished transfer (nil =
	// no hook). The app layer wires it to the daily-stats ledger
	// (see cache.RecordTransferBytes): only completed transfers
	// count toward 本日 / 本周 totals, so failed attempts — and
	// their partial bytes — never reach the stats.
	OnCompleted func(t domain.Transfer)

	mu      sync.Mutex
	limiter *Limiter
	running map[string]context.CancelFunc
	// smallStreak counts consecutive small uploads dispatched
	// while a non-small transfer was also waiting; at
	// smallBurst it resets and the oldest non-small goes next,
	// so a long tail of small files can delay a large file by
	// at most smallBurst dispatches — and a queue of large
	// files can never bury the small ones behind all of them.
	// Only the Start loop touches it.
	smallStreak int
}

// Upload scheduling defaults （多小文件并行， 2026-12-29):
//
//   - smallUploadBytes: an upload at or under this size is
//     "small" and may jump ahead of older large transfers.
//     8 MiB covers photos / documents / short clips — the
//     files users drop by the dozen and expect to land now.
//   - maxUploadsPerMount: at most this many uploads run
//     against one destination mount at once, whatever the
//     global concurrency setting says. 4 matches the default
//     global concurrency; raising the setting to 16 spreads
//     across mounts instead of hammering one account into a
//     429 (Drime's penalty ban is the cautionary tale — the
//     drivers' own 429 backoffs stay as they are, this cap
//     just stops us volunteering for one). Downloads/copies
//     are not capped here: the global semaphore still bounds
//     everything.
//   - smallBurst: small uploads dispatched in a row before
//     the oldest waiting non-small transfer gets a slot.
const (
	smallUploadBytes   = 8 << 20
	maxUploadsPerMount = 4
	smallBurst         = 3
)

func isSmallUpload(t *domain.Transfer) bool {
	return t.Kind == domain.TransferUpload && t.Size <= smallUploadBytes
}

// NewWorker returns a Worker. concurrency defaults to 2 (conservative,
// matching Air Explorer's free-tier behaviour); limiter may be nil.
func NewWorker(q *Queue, exec Executor, concurrency int, limiter *Limiter) *Worker {
	if concurrency <= 0 {
		concurrency = 2
	}
	return &Worker{queue: q, executor: exec, sem: NewSemaphore(concurrency),
		limiter: limiter, running: map[string]context.CancelFunc{}}
}

// SetConcurrency changes the parallel-transfer cap live (clamped
// 1..16). Already-running transfers are not interrupted.
func (w *Worker) SetConcurrency(n int) {
	if n < 1 {
		n = 1
	}
	if n > 16 {
		n = 16
	}
	w.sem.SetLimit(n)
}

// Concurrency returns the current cap.
func (w *Worker) Concurrency() int { return w.sem.Limit() }

// SetLimiter swaps the rate limiter live (nil = unlimited).
func (w *Worker) SetLimiter(l *Limiter) {
	w.mu.Lock()
	w.limiter = l
	w.mu.Unlock()
}

// Limiter returns the current rate limiter (may be nil).
func (w *Worker) Limiter() *Limiter {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.limiter
}

// Start launches the worker loop until ctx is cancelled.
func (w *Worker) Start(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		next := w.pickNext(w.queue.List())
		if next == nil {
			// Nothing queued, or everything queued is an
			// upload to a mount already at its per-mount cap.
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if !w.sem.Acquire(ctx) {
			return
		}
		// The pick may have waited on the semaphore: re-check
		// it is still queued (a cancel while waiting must not
		// resurrect it). Running counts only shrink while we
		// wait — this loop is the only dispatcher — so the
		// per-mount cap verdict cannot go stale the other way.
		if cur, ok := w.queue.Get(next.ID); !ok || cur.Status != domain.TransferQueued {
			w.sem.Release()
			continue
		}
		// Claim it synchronously, before the goroutine starts:
		// the status flip inside runOne happens in that goroutine,
		// and without this the loop above would pick the same
		// still-Queued transfer again and dispatch it twice
		// (spotted by the v0.12.0 Copier test: a same-mount copy
		// ran its server-side Copy twice). runOne sets Running
		// again on entry; the duplicate set is harmless.
		_ = w.queue.SetStatus(next.ID, domain.TransferRunning, "")
		go func(t *domain.Transfer) {
			defer w.sem.Release()
			w.runOne(ctx, t)
		}(next)
	}
}

// pickNext chooses the next transfer to dispatch from a queue
// snapshot in enqueue order (Queue.List). Rules, in order:
//
//   - An upload whose destination mount already has
//     maxUploadsPerMount uploads running is not eligible
//     (other mounts / kinds still are — one busy account
//     never blocks the rest).
//   - Small uploads go first, oldest first, up to smallBurst
//     in a row while a non-small transfer is also waiting;
//     then the oldest non-small goes, and the streak resets.
//     With nothing non-small waiting, smalls dispatch without
//     limit (the semaphore is the bound).
//   - Otherwise strict FIFO.
//
// One transfer failing never affects the pick: failures are
// terminal rows the loop simply never selects again until
// requeued.
func (w *Worker) pickNext(items []*domain.Transfer) *domain.Transfer {
	runningUploads := map[string]int{}
	for _, t := range items {
		if t.Status == domain.TransferRunning && t.Kind == domain.TransferUpload {
			runningUploads[t.DstMount]++
		}
	}
	var firstSmall, firstOther *domain.Transfer
	for _, t := range items {
		if t.Status != domain.TransferQueued {
			continue
		}
		if t.Kind == domain.TransferUpload && runningUploads[t.DstMount] >= maxUploadsPerMount {
			continue
		}
		if isSmallUpload(t) {
			if firstSmall == nil {
				firstSmall = t
			}
		} else if firstOther == nil {
			firstOther = t
		}
		if firstSmall != nil && firstOther != nil {
			break
		}
	}
	switch {
	case firstSmall != nil && firstOther != nil:
		if w.smallStreak >= smallBurst {
			w.smallStreak = 0
			return firstOther
		}
		w.smallStreak++
		return firstSmall
	case firstSmall != nil:
		w.smallStreak = 0
		return firstSmall
	default:
		w.smallStreak = 0
		return firstOther
	}
}

func (w *Worker) runOne(ctx context.Context, t *domain.Transfer) {
	tctx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	w.running[t.ID] = cancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		delete(w.running, t.ID)
		w.mu.Unlock()
	}()
	_ = w.queue.SetStatus(t.ID, domain.TransferRunning, "")
	start := time.Now()
	err := w.executor(tctx, t, func(done, speedBps int64) {
		w.queue.RecordProgress(t.ID, done, speedBps)
	})
	_ = start
	if err != nil {
		if ctx.Err() != nil || tctx.Err() != nil {
			_ = w.queue.SetStatus(t.ID, domain.TransferCancelled, "已取消")
			return
		}
		_ = w.queue.SetStatus(t.ID, domain.TransferFailed, err.Error())
		return
	}
	_ = w.queue.SetStatus(t.ID, domain.TransferCompleted, "")
	// 秒传 completions moved no bytes: the stats ledger
	// (OnCompleted's only consumer) must not count them as
	// uploaded volume.
	if w.OnCompleted != nil && !t.Instant {
		cp := *t
		cp.Status = domain.TransferCompleted
		w.OnCompleted(cp)
	}
}

// Cancel cancels a running transfer by ID.
func (w *Worker) Cancel(id string) {
	w.mu.Lock()
	cancel, ok := w.running[id]
	w.mu.Unlock()
	if ok {
		cancel()
	}
}
