// SPDX-License-Identifier: MPL-2.0
package transfer

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// testQueueDB opens a throwaway SQLite DB for queue tests.
func testQueueDB(t *testing.T) *cache.DB {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestSemaphoreLimitChangeAppliesLive(t *testing.T) {
	s := NewSemaphore(1)
	if !s.Acquire(context.Background()) {
		t.Fatal("first acquire should succeed")
	}
	// Second acquire blocks at limit 1; raising the limit unblocks it.
	done := make(chan bool, 1)
	go func() { done <- s.Acquire(context.Background()) }()
	select {
	case <-done:
		t.Fatal("second acquire succeeded while limit is 1")
	case <-time.After(150 * time.Millisecond):
	}
	s.SetLimit(2)
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("second acquire failed after raising the limit")
		}
	case <-time.After(time.Second):
		t.Fatal("second acquire still blocked after SetLimit(2)")
	}
	if got := s.InUse(); got != 2 {
		t.Fatalf("InUse = %d, want 2", got)
	}
	s.Release()
	s.Release()
	if got := s.Limit(); got != 2 {
		t.Fatalf("Limit = %d, want 2", got)
	}
}

func TestLimiterSetRateCapsThroughput(t *testing.T) {
	// 100 KB/s: copying 200 KB must take ~2s, not ~0s.
	l := NewLimiter(100 * 1024)
	data := make([]byte, 200*1024)
	start := time.Now()
	r := NewLimitedReader(bytes.NewReader(data), l)
	buf := make([]byte, 32*1024)
	for {
		_, err := r.Read(buf)
		if err != nil {
			break
		}
	}
	elapsed := time.Since(start)
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("200 KB at 100 KB/s took %v, want >= 1.5s", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("200 KB at 100 KB/s took %v, want < 5s", elapsed)
	}
	// Raising the rate live makes the next copy fast.
	l.SetRate(0) // unlimited
	start = time.Now()
	r = NewLimitedReader(bytes.NewReader(data), l)
	for {
		_, err := r.Read(buf)
		if err != nil {
			break
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("unlimited copy took %v, want < 500ms", elapsed)
	}
}

func TestWorkerHonoursConcurrencySetting(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	var mu sync.Mutex
	current, maxSeen := 0, 0
	exec := func(ctx context.Context, tr *domain.Transfer, report func(done, speedBps int64)) error {
		mu.Lock()
		current++
		if current > maxSeen {
			maxSeen = current
		}
		mu.Unlock()
		time.Sleep(120 * time.Millisecond)
		mu.Lock()
		current--
		mu.Unlock()
		return nil
	}
	w := NewWorker(q, exec, 2, nil)
	for i := 0; i < 6; i++ {
		if err := q.Enqueue(&domain.Transfer{ID: "t" + strconv.Itoa(i), Kind: domain.TransferUpload, Status: domain.TransferQueued}); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		done := true
		for _, tr := range q.List() {
			if tr.Status != domain.TransferCompleted {
				done = false
				break
			}
		}
		if done {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if maxSeen != 2 {
		t.Fatalf("max concurrent = %d, want exactly 2 (setting)", maxSeen)
	}
	// Raising the cap live is honoured for the next batch.
	w.SetConcurrency(4)
	if got := w.Concurrency(); got != 4 {
		t.Fatalf("Concurrency = %d, want 4", got)
	}
}

// TestRequeueKeepsDone covers the v0.23.0 Requeue change: a
// failed transfer keeps its last confirmed Done when it goes
// back to queued (so a resumable upload's bar does not jump to
// zero while the driver re-checks ResumeState), clears Error,
// and bumps Retries. The kept Done is display-only — the next
// execution overwrites it with its first progress report.
func TestRequeueKeepsDone(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	tr := &domain.Transfer{
		Kind:     domain.TransferUpload,
		SrcMount: domain.LocalMountID, SrcRef: "/tmp/big.bin",
		DstMount: "mnt-drime", DstRef: "big.bin", Size: 12_000_000,
	}
	if err := q.Enqueue(tr); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	q.RecordProgress(tr.ID, 5_000_000, 1000)
	if err := q.SetStatus(tr.ID, domain.TransferFailed, "boom"); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	got, err := q.Requeue(tr.ID)
	if err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	if got.Status != domain.TransferQueued {
		t.Fatalf("status = %q, want queued", got.Status)
	}
	if got.Done != 5_000_000 {
		t.Fatalf("Done = %d, want 5000000 (kept, not reset to 0)", got.Done)
	}
	if got.Error != "" {
		t.Fatalf("Error = %q, want empty", got.Error)
	}
	if got.Retries != 1 {
		t.Fatalf("Retries = %d, want 1", got.Retries)
	}
	// The kept Done survives the persist round-trip too.
	stored, ok := q.Get(tr.ID)
	if !ok || stored.Done != 5_000_000 {
		t.Fatalf("Get after Requeue: ok=%v Done=%d, want 5000000", ok, stored.Done)
	}
}

// TestWorkerCancelReportsHumanError: a cancelled transfer's Error
// must be plain language ("已取消"), never the bare English
// "cancelled" — Transfer.Error is the one field the UI shows.
func TestWorkerCancelReportsHumanError(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	started := make(chan struct{})
	exec := func(ctx context.Context, tr *domain.Transfer, report func(done, speedBps int64)) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	w := NewWorker(q, exec, 1, nil)
	if err := q.Enqueue(&domain.Transfer{ID: "t-cancel", Kind: domain.TransferUpload, Status: domain.TransferQueued}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("executor never started")
	}
	w.Cancel("t-cancel")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, tr := range q.List() {
			if tr.ID == "t-cancel" && tr.Status == domain.TransferCancelled {
				if tr.Error != "已取消" {
					t.Fatalf("cancelled transfer Error = %q, want %q", tr.Error, "已取消")
				}
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("transfer was not marked cancelled within 5s")
}

// TestWorkerOnCompleted: OnCompleted fires exactly once per
// successful transfer, with its kind and size — and never for a
// failed one. The app layer wires it to the daily-stats ledger,
// so this hook is what makes 本日 / 本周 totals move.
func TestWorkerOnCompleted(t *testing.T) {
	q := NewQueue(testQueueDB(t))
	var mu sync.Mutex
	var completed []domain.Transfer
	exec := func(ctx context.Context, tr *domain.Transfer, report func(done, speedBps int64)) error {
		if tr.ID == "t-fail" {
			return errors.New("boom")
		}
		return nil
	}
	w := NewWorker(q, exec, 2, nil)
	w.OnCompleted = func(tr domain.Transfer) {
		mu.Lock()
		defer mu.Unlock()
		completed = append(completed, tr)
	}
	for _, tr := range []*domain.Transfer{
		{ID: "t-ok", Kind: domain.TransferDownload, Size: 1234},
		{ID: "t-fail", Kind: domain.TransferUpload, Size: 9999},
	} {
		if err := q.Enqueue(tr); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		allDone := true
		for _, tr := range q.List() {
			if tr.Status == domain.TransferQueued || tr.Status == domain.TransferRunning {
				allDone = false
			}
		}
		if allDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(completed) != 1 {
		t.Fatalf("OnCompleted fired %d times, want 1 (only the success)", len(completed))
	}
	if completed[0].ID != "t-ok" || completed[0].Kind != domain.TransferDownload || completed[0].Size != 1234 {
		t.Fatalf("OnCompleted = %+v, want t-ok/download/1234", completed[0])
	}
	if completed[0].Status != domain.TransferCompleted {
		t.Fatalf("OnCompleted status = %q, want completed", completed[0].Status)
	}
}
