// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// Audit (v0.73.3 split rates): resuming from a complete spool
// must seed the phase counters — download = whole file (it is
// sitting in the spool), upload = bytes the server already
// holds — or the backlog reads 0 while megabytes still await
// upload and the panel calls it a source bottleneck. A retry
// of the same item in the same run must not seed twice.
func TestPhaseSeedOnSpoolResume(t *testing.T) {
	srcData := []byte("0123456789")
	src := newMockProvider(map[string][]byte{"/big.bin": srcData}, 0)
	dst := newFakeResumable(4)
	dst.failAfterParts = 1
	spoolDir := t.TempDir()
	plan := resumePlan("j-seed", "/big.bin", int64(len(srcData)))

	// Run 1: spool downloads (download counted fresh), part 1
	// uploads, then the attempt fails.
	var mu sync.Mutex
	phase1 := map[string]int64{}
	var seed1Down, seed1Up int64
	r1 := NewRunner(nil, 1, nil)
	r1.SpoolDir = spoolDir
	r1.OnPhaseBytes = func(runID, phase string, n int64) { mu.Lock(); phase1[phase] += n; mu.Unlock() }
	r1.OnPhaseSeed = func(runID string, down, up int64) { mu.Lock(); seed1Down += down; seed1Up += up; mu.Unlock() }
	if _, err := r1.Execute(context.Background(), plan, src, dst, "src", "dst"); err == nil {
		t.Fatal("run 1 should fail mid-upload")
	}
	if phase1["download"] != 10 || phase1["upload"] != 4 {
		t.Fatalf("run1 phase = %v, want download=10 upload=4", phase1)
	}
	if seed1Down != 0 || seed1Up != 0 {
		t.Fatalf("run1 seed down=%d up=%d, want 0/0 (fresh spool, nothing resumed)", seed1Down, seed1Up)
	}

	// Run 2 (the rerun): spool reused, server holds part 1.
	// Seed download=10 (spool), upload=4 (already held); fresh
	// upload is parts 2+3 = 6. Backlog starts at 6, ends at 0.
	dst.failAfterParts = -1
	phase2 := map[string]int64{}
	var seed2Down, seed2Up int64
	r2 := NewRunner(nil, 1, nil)
	r2.SpoolDir = spoolDir
	r2.OnPhaseBytes = func(runID, phase string, n int64) { mu.Lock(); phase2[phase] += n; mu.Unlock() }
	r2.OnPhaseSeed = func(runID string, down, up int64) { mu.Lock(); seed2Down += down; seed2Up += up; mu.Unlock() }
	if _, err := r2.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if seed2Down != 10 || seed2Up != 4 {
		t.Fatalf("run2 seed down=%d up=%d, want 10/4", seed2Down, seed2Up)
	}
	if phase2["download"] != 0 || phase2["upload"] != 6 {
		t.Fatalf("run2 fresh phase = %v, want download=0 upload=6", phase2)
	}
	if backlog := (seed2Down + phase2["download"]) - (seed2Up + phase2["upload"]); backlog != 0 {
		t.Fatalf("run2 end backlog = %d, want 0", backlog)
	}
}

// A transient failure retried in place re-enters uploadSeekable
// with the spool already counted: the seed must be delta-only,
// or download/upload cumulative double-counts and the backlog
// never returns to zero.
func TestPhaseSeedRetryNoDoubleCount(t *testing.T) {
	srcData := []byte("0123456789")
	src := newMockProvider(map[string][]byte{"/big.bin": srcData}, 0)
	dst := newFakeResumable(4)
	// Part 2 fails with a transient-looking error once: use the
	// fake's failAfterParts for attempt 1, then clear it via a
	// wrapper is complex — instead fail the whole first
	// UploadResumable call transiently through failAfterParts
	// and rely on the retry loop seeing a transient error.
	// The fake's error is not transient, so drive two attempts
	// through one Execute by making the error transient:
	dst.failAfterParts = 1
	plan := resumePlan("j-seed-retry", "/big.bin", int64(len(srcData)))
	// Patch: first call fails after part 1 with a 503-flavoured
	// error by swapping in a transient wrapper.
	tdst := &transientOnceResumable{fakeResumableProvider: dst}
	r := NewRunner(nil, 1, nil)
	r.SpoolDir = t.TempDir()
	r.retryWait = func(attempt int, err error) time.Duration { return 0 }
	var mu sync.Mutex
	phase := map[string]int64{}
	var seedDown, seedUp int64
	r.OnPhaseBytes = func(runID, ph string, n int64) { mu.Lock(); phase[ph] += n; mu.Unlock() }
	r.OnPhaseSeed = func(runID string, down, up int64) { mu.Lock(); seedDown += down; seedUp += up; mu.Unlock() }
	if _, err := r.Execute(context.Background(), plan, src, tdst, "src", "dst"); err != nil {
		t.Fatalf("Execute with in-place retry: %v", err)
	}
	down := seedDown + phase["download"]
	up := seedUp + phase["upload"]
	if down != 10 || up != 10 {
		t.Fatalf("cumulative down=%d up=%d (seed %d/%d fresh %v), want 10/10, backlog 0", down, up, seedDown, seedUp, phase)
	}
}

// transientOnceResumable makes the fake's first mid-upload
// failure look transient (503) so executeItem retries in place.
type transientOnceResumable struct {
	*fakeResumableProvider
	calls int
}

func (m *transientOnceResumable) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	m.calls++
	if m.calls == 1 {
		_, err := m.fakeResumableProvider.UploadResumable(ctx, ref, rs, size)
		if err != nil {
			return domain.Node{}, errors.New("503 service unavailable")
		}
		return domain.Node{}, nil
	}
	m.failAfterParts = -1
	return m.fakeResumableProvider.UploadResumable(ctx, ref, rs, size)
}

// Bytes reported after the run context is cancelled (a pipe
// writer goroutine outliving its copy, unblocked after the
// user already reran the job) must not land in the next run's
// counters: the hooks are keyed by job, not run.
func TestReportBytesDroppedAfterCancel(t *testing.T) {
	r := NewRunner(nil, 1, nil)
	var bytesN, phaseN int64
	r.OnBytesCopied = func(runID string, n int64) { bytesN += n }
	r.OnPhaseBytes = func(runID, phase string, n int64) { phaseN += n }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.reportBytes(ctx, "run-1", "/big.bin", 100)
	r.reportPhase(ctx, "run-1", "download", 100)
	if bytesN != 0 || phaseN != 0 {
		t.Fatalf("cancelled reports landed: bytes=%d phase=%d, want 0/0", bytesN, phaseN)
	}
	// Live context still reports.
	r.reportBytes(context.Background(), "run-1", "/big.bin", 100)
	r.reportPhase(context.Background(), "run-1", "download", 100)
	if bytesN != 100 || phaseN != 100 {
		t.Fatalf("live reports = %d/%d, want 100/100", bytesN, phaseN)
	}
	_ = domain.ActionUpload
}
