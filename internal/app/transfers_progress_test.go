// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// Sent-progress: a chunk body consumed slowly must report many
// small absolute steps, not one jump per 5 MiB fragment — that
// jump-then-stall was the SharePoint upload progress complaint.
func TestSentProgressReaderReportsIncrementally(t *testing.T) {
	var got []int64
	ctx := storage.WithSentProgress(context.Background(), func(done int64) { got = append(got, done) })
	r := storage.NewSentProgressReader(ctx, bytes.NewReader(make([]byte, 1000)), 5000)
	buf := make([]byte, 100)
	for {
		_, err := r.Read(buf)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 10 || got[0] != 5100 || got[9] != 6000 {
		t.Fatalf("reports = %v, want 10 steps 5100..6000", got)
	}
	// No callback in ctx: reader passes through unwrapped.
	plain := bytes.NewReader(nil)
	if storage.NewSentProgressReader(context.Background(), plain, 0) != io.Reader(plain) {
		t.Fatal("without callback the reader must be returned unchanged")
	}
}

// Tracker: monotonic under chunk retries, 200ms report throttle,
// sliding-window speed (not since-start average).
func TestProgressTrackerMonotonicThrottleSpeed(t *testing.T) {
	var reports []int64
	var speeds []int64
	tr := newProgressTracker(func(done, speed int64) {
		reports = append(reports, done)
		speeds = append(speeds, speed)
	}, 0)
	// Immediate adds are throttled away (last=creation time).
	tr.add(100)
	tr.add(50) // retry re-report: must not move backwards
	if len(reports) != 0 {
		t.Fatalf("reports within 200ms = %v, want none", reports)
	}
	// Backdate so the next add reports; seed sample 1s ago at 0.
	tr.mu.Lock()
	tr.last = time.Now().Add(-time.Second)
	tr.samples = []progressSample{{at: time.Now().Add(-time.Second), done: 0}}
	tr.mu.Unlock()
	tr.add(1000)
	if len(reports) != 1 || reports[0] != 1000 {
		t.Fatalf("reports = %v, want [1000]", reports)
	}
	if speeds[0] < 900 || speeds[0] > 1100 {
		t.Fatalf("speed = %d, want ~1000 B/s over the window", speeds[0])
	}
	// addDelta accumulates on top of the absolute value.
	tr.mu.Lock()
	tr.last = time.Now().Add(-time.Second)
	tr.mu.Unlock()
	tr.addDelta(500)
	if len(reports) != 2 || reports[1] != 1500 {
		t.Fatalf("reports = %v, want [1000 1500]", reports)
	}
}
