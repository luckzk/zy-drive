// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"testing"
	"time"
)

// TestSpeedSampler (v0.72.37): samples land at most once per
// 2s window with the window's rate, and the curve is capped.
func TestSpeedSampler(t *testing.T) {
	var s SpeedSampler
	t0 := time.Unix(1000, 0)
	s.Record(t0, 0)
	s.Record(t0.Add(time.Second), 100) // inside window: no sample
	if n := len(s.Samples()); n != 0 {
		t.Fatalf("samples = %d, want 0 inside first window", n)
	}
	s.Record(t0.Add(2*time.Second), 2048)
	got := s.Samples()
	if len(got) != 1 || got[0].Bps != 1024 {
		t.Fatalf("samples = %+v, want one 1024 B/s point", got)
	}
	// Cap: 200 more windows keep only the last 90.
	for i := 1; i <= 200; i++ {
		s.Record(t0.Add(time.Duration(2+i*2)*time.Second), int64(2048+i*2048))
	}
	if n := len(s.Samples()); n != speedSampleCap {
		t.Fatalf("samples = %d, want cap %d", n, speedSampleCap)
	}
}

// TestQueueTracker (v0.72.37): upcoming previews skip started
// items and count the rest.
func TestQueueTracker(t *testing.T) {
	var q QueueTracker
	q.Set([]QueueItem{{Path: "/a"}, {Path: "/b"}, {Path: "/c"}, {Path: "/d"}})
	q.MarkStarted("/a")
	up, remaining := q.Upcoming(2)
	if remaining != 3 || len(up) != 2 || up[0].Path != "/b" || up[1].Path != "/c" {
		t.Fatalf("upcoming = %+v remaining=%d, want /b,/c of 3", up, remaining)
	}
	q.MarkStarted("/b")
	q.MarkStarted("/c")
	q.MarkStarted("/d")
	up, remaining = q.Upcoming(5)
	if remaining != 0 || len(up) != 0 {
		t.Fatalf("upcoming = %+v remaining=%d, want empty", up, remaining)
	}
}
