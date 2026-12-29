// SPDX-License-Identifier: MPL-2.0
package transfer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

func schedTransfer(id string, kind domain.TransferKind, dst string, size int64, status domain.TransferStatus) *domain.Transfer {
	return &domain.Transfer{ID: id, Kind: kind, DstMount: dst, Size: size, Status: status}
}

// TestPickNextSmallFirstWithLargeGuarantee: small uploads jump
// a queue of large ones, but after smallBurst of them the
// oldest large gets a slot — neither side starves.
func TestPickNextSmallFirstWithLargeGuarantee(t *testing.T) {
	w := &Worker{}
	items := []*domain.Transfer{
		schedTransfer("large1", domain.TransferUpload, "m1", 100<<20, domain.TransferQueued),
	}
	for i := 1; i <= 6; i++ {
		items = append(items, schedTransfer(fmt.Sprintf("small%d", i), domain.TransferUpload, "m1", 1024, domain.TransferQueued))
	}
	items = append(items, schedTransfer("large2", domain.TransferUpload, "m1", 100<<20, domain.TransferQueued))

	var order []string
	for len(items) > 0 {
		next := w.pickNext(items)
		if next == nil {
			t.Fatalf("pickNext nil with %d queued", len(items))
		}
		order = append(order, next.ID)
		// Simulate dispatch: mark running, then it leaves the
		// queued set (running count stays under the mount cap
		// because we drop it entirely, like a fast finish).
		for i, it := range items {
			if it.ID == next.ID {
				items = append(items[:i], items[i+1:]...)
				break
			}
		}
	}
	want := []string{"small1", "small2", "small3", "large1", "small4", "small5", "small6", "large2"}
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("dispatch order = %v, want %v", order, want)
	}
}

// TestPickNextPerMountUploadCap: a mount at its upload cap is
// skipped, other mounts and other kinds still dispatch; when
// only capped uploads wait, nothing dispatches.
func TestPickNextPerMountUploadCap(t *testing.T) {
	w := &Worker{}
	var items []*domain.Transfer
	for i := 0; i < maxUploadsPerMount; i++ {
		items = append(items, schedTransfer(fmt.Sprintf("run%d", i), domain.TransferUpload, "busy", 1024, domain.TransferRunning))
	}
	items = append(items,
		schedTransfer("busy-small", domain.TransferUpload, "busy", 1024, domain.TransferQueued),
		schedTransfer("free-small", domain.TransferUpload, "free", 1024, domain.TransferQueued),
	)
	if got := w.pickNext(items); got == nil || got.ID != "free-small" {
		t.Fatalf("pickNext = %+v, want free-small (busy mount at cap)", got)
	}
	// Only the capped upload left: no dispatch.
	items = items[:len(items)-1]
	if got := w.pickNext(items); got != nil {
		t.Fatalf("pickNext = %+v, want nil (only capped mount queued)", got)
	}
	// A download from the busy mount is not an upload: it goes.
	items = append(items, schedTransfer("dl", domain.TransferDownload, "busy", 1024, domain.TransferQueued))
	if got := w.pickNext(items); got == nil || got.ID != "dl" {
		t.Fatalf("pickNext = %+v, want dl", got)
	}
}

// TestWorkerPerMountCapAndFailureIsolation runs the real
// worker at global concurrency 8: uploads to one mount never
// exceed maxUploadsPerMount at once, and one file failing
// leaves the rest of the batch to complete.
func TestWorkerPerMountCapAndFailureIsolation(t *testing.T) {
	q := NewQueue(nil)
	var mu sync.Mutex
	current, maxSeen := 0, 0
	exec := func(ctx context.Context, tr *domain.Transfer, report func(done, speedBps int64)) error {
		mu.Lock()
		current++
		if current > maxSeen {
			maxSeen = current
		}
		mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		current--
		mu.Unlock()
		if tr.ID == "bad" {
			return errors.New("这一个失败")
		}
		return nil
	}
	w := NewWorker(q, exec, 8, nil)
	for i := 0; i < 9; i++ {
		id := fmt.Sprintf("s%d", i)
		if i == 4 {
			id = "bad"
		}
		if err := q.Enqueue(&domain.Transfer{
			ID: id, Kind: domain.TransferUpload, SrcMount: domain.LocalMountID,
			DstMount: "m1", DstRef: id, Size: 1024,
		}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Start(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		terminal := 0
		for _, tr := range q.List() {
			if tr.Status == domain.TransferCompleted || tr.Status == domain.TransferFailed {
				terminal++
			}
		}
		if terminal == 9 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	gotMax := maxSeen
	mu.Unlock()
	if gotMax > maxUploadsPerMount {
		t.Fatalf("max concurrent uploads to one mount = %d, want <= %d", gotMax, maxUploadsPerMount)
	}
	if gotMax < 2 {
		t.Fatalf("max concurrent = %d, want real parallelism (>=2)", gotMax)
	}
	completed, failed := 0, 0
	for _, tr := range q.List() {
		switch tr.Status {
		case domain.TransferCompleted:
			completed++
		case domain.TransferFailed:
			failed++
			if tr.ID != "bad" {
				t.Fatalf("unexpected failed transfer %s", tr.ID)
			}
		default:
			t.Fatalf("transfer %s stuck in %s", tr.ID, tr.Status)
		}
	}
	if completed != 8 || failed != 1 {
		t.Fatalf("completed=%d failed=%d, want 8/1 (one failure must not drag the batch)", completed, failed)
	}
}

// TestWorkerInstantSkipsStatsHook: a 秒传 completion does not
// fire OnCompleted (no bytes crossed the wire to count), a
// real one does.
func TestWorkerInstantSkipsStatsHook(t *testing.T) {
	q := NewQueue(nil)
	exec := func(ctx context.Context, tr *domain.Transfer, report func(done, speedBps int64)) error {
		if tr.ID == "instant" {
			tr.Instant = true
			q.RecordInstant(tr.ID)
		}
		return nil
	}
	w := NewWorker(q, exec, 2, nil)
	var mu sync.Mutex
	var counted []string
	w.OnCompleted = func(tr domain.Transfer) {
		mu.Lock()
		counted = append(counted, tr.ID)
		mu.Unlock()
	}
	for _, id := range []string{"instant", "real"} {
		if err := q.Enqueue(&domain.Transfer{
			ID: id, Kind: domain.TransferUpload, SrcMount: domain.LocalMountID,
			DstMount: "m1", DstRef: id, Size: 10,
		}); err != nil {
			t.Fatal(err)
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
			}
		}
		if done {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(counted) != 1 || counted[0] != "real" {
		t.Fatalf("OnCompleted counted %v, want [real] only", counted)
	}
	if tr, _ := q.Get("instant"); !tr.Instant {
		t.Fatal("instant flag lost from queue row")
	}
	// Requeue clears the instant verdict (a retry re-checks).
	if err := q.SetStatus("instant", domain.TransferFailed, "x"); err != nil {
		t.Fatal(err)
	}
	got, err := q.Requeue("instant")
	if err != nil {
		t.Fatal(err)
	}
	if got.Instant {
		t.Fatal("Requeue kept Instant, want cleared")
	}
}
