// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// Audit (v0.73.3 split rates, rerun after a cancelled
// OneDrive→cloud189 job): a resumed file seeds BytesDone with
// the bytes the server already holds. The transfer average
// must not divide that seed by this segment's elapsed time
// (900 MiB seeded + 2 s = a fantasy 450 MiB/s), and the
// backlog must count the spool bytes still awaiting upload.
func TestPhaseCountersResumeSeedAndAvg(t *testing.T) {
	var s SpeedSampler
	var c PhaseCounters
	t0 := time.Unix(3000, 0)
	const size = 100 << 20
	const done = 90 << 20
	// Spool reused from the cancelled run: whole file already
	// downloaded, 90 MiB already on the server.
	c.AddSeed(size, done, t0)
	// 2 s later, 2 MiB of fresh upload.
	c.Add("upload", 2<<20, t0.Add(2*time.Second))
	s.RecordPhases(t0, done, 0, 0)
	s.RecordPhases(t0.Add(2*time.Second), done+2<<20, c.Down, c.Up)
	p := JobProgress{BytesDone: done + 2<<20}
	c.Fill(&p, &s, false, t0.Add(2*time.Second))
	if p.DownloadBytes != size || p.UploadBytes != done+2<<20 {
		t.Fatalf("cumulative down=%d up=%d, want %d/%d", p.DownloadBytes, p.UploadBytes, size, done+2<<20)
	}
	if want := int64(size - done - 2<<20); p.BacklogBytes != want {
		t.Fatalf("backlog = %d, want %d (spool remainder)", p.BacklogBytes, want)
	}
	if want := int64(1 << 20); p.TransferAvgBps != want {
		t.Fatalf("transfer avg = %d, want %d (fresh bytes only, seed excluded)", p.TransferAvgBps, want)
	}
	if p.UploadBps != 1<<20 || p.DownloadBps != 0 {
		t.Fatalf("rates down=%d up=%d, want 0/%d (seed must not spike rates)", p.DownloadBps, p.UploadBps, 1<<20)
	}
}

// Paused: live split rates read zero immediately, not the
// frozen last sample for up to the staleness window. The
// backlog is still real and stays.
func TestPhaseCountersPausedRatesZero(t *testing.T) {
	var s SpeedSampler
	var c PhaseCounters
	t0 := time.Unix(4000, 0)
	c.Add("download", 8192, t0)
	s.RecordPhases(t0, 0, c.Down, c.Up)
	c.Add("download", 8192, t0.Add(2*time.Second))
	c.Add("upload", 2048, t0.Add(2*time.Second))
	s.RecordPhases(t0.Add(2*time.Second), 2048, c.Down, c.Up)
	p := JobProgress{BytesDone: 2048, Paused: true}
	c.Fill(&p, &s, false, t0.Add(3*time.Second))
	if p.DownloadBps != 0 || p.UploadBps != 0 {
		t.Fatalf("paused rates down=%d up=%d, want 0/0", p.DownloadBps, p.UploadBps)
	}
	if p.BacklogBytes != 16384-2048 {
		t.Fatalf("paused backlog = %d, want %d", p.BacklogBytes, 16384-2048)
	}
}

// A persisted mid-run detail reconciled against a terminal run
// record (Agent/desktop restart) must not resurrect the live
// split rates / backlog it was persisted with.
func TestReconcileTerminalZeroesLiveSplit(t *testing.T) {
	started := time.Date(2026, 12, 19, 22, 0, 0, 0, time.UTC)
	ended := started.Add(10 * time.Hour)
	p := JobProgress{
		Running: true, Phase: "transferring", StartedAt: started,
		DownloadBps: 50 << 20, UploadBps: 5 << 20, BacklogBytes: 800 << 20,
		DownloadBytes: 900 << 20, UploadBytes: 100 << 20, TransferAvgBps: 6 << 20,
	}
	p.ReconcileWithRun(&domain.Run{Status: domain.RunFailed, StartedAt: started, EndedAt: &ended, Error: "context canceled"})
	if p.DownloadBps != 0 || p.UploadBps != 0 || p.BacklogBytes != 0 {
		t.Fatalf("terminal detail kept live split: down=%d up=%d backlog=%d", p.DownloadBps, p.UploadBps, p.BacklogBytes)
	}
	// Cumulative counters and the frozen average are history.
	if p.DownloadBytes != 900<<20 || p.TransferAvgBps != 6<<20 {
		t.Fatalf("history lost: %+v", p)
	}
}

// cloud189 reads a whole 10 MiB part into memory (counted as
// upload at ReadAt time), then PUTs it over ~20 s with no
// counted bytes. The recent upload rate must read as the
// trailing average (~0.5 MiB/s) during the PUT, not a
// 5 MiB/s spike followed by 0 — the panel's bottleneck call
// flapped between 源端/目标端 on exactly this.
func TestSpeedSamplerBurstTrailingRate(t *testing.T) {
	var s SpeedSampler
	t0 := time.Unix(5000, 0)
	s.RecordPhases(t0, 0, 0, 0)
	// Burst: one 10 MiB part read at t0+2s.
	s.RecordPhases(t0.Add(2*time.Second), 10<<20, 0, 10<<20)
	down, up := s.RecentBps(t0.Add(22*time.Second), 0, 10<<20)
	if down != 0 {
		t.Fatalf("down = %d, want 0", down)
	}
	// 10 MiB over the 22 s since the baseline ≈ 476 KiB/s.
	if up < 400<<10 || up > 600<<10 {
		t.Fatalf("up during PUT = %d, want trailing ~476 KiB/s", up)
	}
	// Long after the last counted byte it is a stall: zero.
	if _, up := s.RecentBps(t0.Add(2*time.Minute), 0, 10<<20); up != 0 {
		t.Fatalf("up after stall = %d, want 0", up)
	}
}
