// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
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

// TestReconcileWithRun (v0.72.42): a detail persisted mid-scan
// (phase scanning, Running, zero EndedAt) reconciled against an
// interrupted run record must read as ended — the panel showed
// 正在扫描 / 已用时 0 秒 / 结束 1-01-01 after an Agent restart.
func TestReconcileWithRun(t *testing.T) {
	started := time.Date(2026, 12, 14, 14, 59, 0, 0, time.UTC)
	ended := started.Add(18 * time.Minute)
	p := JobProgress{Running: true, Phase: "scanning", StartedAt: started, Paused: true, GateTriggered: true}
	p.ReconcileWithRun(&domain.Run{Status: domain.RunInterrupted, StartedAt: started, EndedAt: &ended, Error: "Agent 重启中断"})
	if p.Running || p.Paused || p.GateTriggered {
		t.Fatalf("live flags still on: %+v", p)
	}
	if p.Phase != "interrupted" {
		t.Fatalf("phase = %q, want interrupted", p.Phase)
	}
	if !p.EndedAt.Equal(ended) {
		t.Fatalf("endedAt = %v, want %v", p.EndedAt, ended)
	}
	if p.LastError == "" {
		t.Fatal("lastError should fill from the run record")
	}
	// A still-running record leaves the live detail alone.
	live := JobProgress{Running: true, Phase: "transferring", StartedAt: started}
	live.ReconcileWithRun(&domain.Run{Status: domain.RunRunning, StartedAt: started})
	if !live.Running || live.Phase != "transferring" {
		t.Fatalf("live detail changed: %+v", live)
	}
	// Just-started run (v0.72.72): detail callers force
	// Running=false before reconciling; a running record must
	// restore it, or the panel reads running=false + scanning
	// and shows 已中断 until the next live poll.
	justStarted := JobProgress{Running: false, Phase: "scanning", StartedAt: started}
	justStarted.ReconcileWithRun(&domain.Run{Status: domain.RunRunning, StartedAt: started})
	if !justStarted.Running || justStarted.Phase != "scanning" {
		t.Fatalf("just-started detail = %+v, want running scanning", justStarted)
	}
	// Pending with no live phase yet reads as scanning, and
	// StartedAt fills from the record.
	pending := JobProgress{Running: false}
	pending.ReconcileWithRun(&domain.Run{Status: domain.RunPending, StartedAt: started})
	if !pending.Running || pending.Phase != "scanning" || !pending.StartedAt.Equal(started) {
		t.Fatalf("pending detail = %+v, want running scanning from record start", pending)
	}
}

// TestPhaseCountersSplitRates: download faster than upload
// leaves a backlog; recent rates come from the last sample and
// go stale to zero; transfer average ignores pre-transfer time.
func TestPhaseCountersSplitRates(t *testing.T) {
	var s SpeedSampler
	var c PhaseCounters
	t0 := time.Unix(2000, 0)
	c.Add("download", 4096, t0)
	c.Add("upload", 1024, t0)
	s.RecordPhases(t0, 1024, c.Down, c.Up)
	c.Add("download", 8192, t0.Add(2*time.Second))
	c.Add("upload", 2048, t0.Add(2*time.Second))
	s.RecordPhases(t0.Add(2*time.Second), 3072, c.Down, c.Up)
	p := JobProgress{BytesDone: 3072}
	c.Fill(&p, &s, false, t0.Add(2*time.Second))
	if p.DownloadBps != 4096 || p.UploadBps != 1024 {
		t.Fatalf("rates down=%d up=%d, want 4096/1024", p.DownloadBps, p.UploadBps)
	}
	if p.BacklogBytes != 12288-3072 {
		t.Fatalf("backlog = %d, want %d", p.BacklogBytes, 12288-3072)
	}
	if p.TransferAvgBps != 1536 {
		t.Fatalf("transfer avg = %d, want 1536", p.TransferAvgBps)
	}
	// Stale sample (paused/stalled): rates drop to zero.
	p2 := JobProgress{BytesDone: 3072}
	c.Fill(&p2, &s, false, t0.Add(time.Minute))
	if p2.DownloadBps != 0 || p2.UploadBps != 0 {
		t.Fatalf("stale rates down=%d up=%d, want 0/0", p2.DownloadBps, p2.UploadBps)
	}
	// Finished: no live rates/backlog, average frozen at end.
	p3 := JobProgress{BytesDone: 3072, EndedAt: t0.Add(4 * time.Second)}
	c.Fill(&p3, &s, true, t0.Add(time.Hour))
	if p3.DownloadBps != 0 || p3.BacklogBytes != 0 || p3.TransferAvgBps != 768 {
		t.Fatalf("finished fill = %+v", p3)
	}
}
