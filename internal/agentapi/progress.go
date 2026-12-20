// SPDX-License-Identifier: MPL-2.0
package agentapi

import "time"

// SpeedSample is one point of a run's recent-speed curve
// (v0.72.37): the transfer rate over the sampling window that
// ended at At. The desktop draws the tail as a sparkline so a
// stalled run is visible at a glance, which the since-start
// average (SpeedBps) hides.
type SpeedSample struct {
	At  time.Time `json:"at"`
	Bps int64     `json:"bps"`
	// DownBps / UpBps split the window rate by side
	// (source download vs destination upload) so the panel
	// can draw both lines and say which end is slow. Zero
	// from older Agents / single-counter feeds.
	DownBps int64 `json:"downBps,omitempty"`
	UpBps   int64 `json:"upBps,omitempty"`
}

// QueueItem is one not-yet-started plan item in the panel's
// upcoming-queue preview (v0.72.37), in execution order
// (copies first, deletes last — the runner's order).
type QueueItem struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	Size   int64  `json:"size,omitempty"`
}

// PrevRunSummary is the previous finished run of the same job
// (v0.72.37), for the panel's "和上次对比" line: how long it
// took and how much it moved. Bytes is the copy items' total
// size and is only set for a completed run — a failed run's
// actual moved bytes are unknown, never guessed.
type PrevRunSummary struct {
	StartedAt    time.Time `json:"startedAt"`
	DurationSecs int64     `json:"durationSecs"`
	Bytes        int64     `json:"bytes,omitempty"`
	Status       string    `json:"status"`
}

// SpeedSampler turns cumulative byte counters into a recent
// speed curve. Record is called on every byte chunk; it emits
// at most one sample per interval and keeps the last cap
// samples — 90 × 2s ≈ the last 3 minutes. Rates are trailing
// averages over up to speedTrailingWindow, not the last 2s
// window: some drivers count a whole part at once (cloud189
// reads a 10 MiB part into memory, then PUTs it for ~20 s with
// no counted bytes), and a per-window rate flapped between a
// multi-MiB/s spike and 0, flipping the panel's bottleneck
// call each poll. The trailing average reads as the true
// throughput during the PUT and decays as it stalls. Not
// goroutine-safe: callers hold their progress lock, the same
// lock that guards bytesDone.
type SpeedSampler struct {
	points       []counterPoint
	lastSampleAt time.Time
	lastChangeAt time.Time
	lastBytes    int64
	lastDown     int64
	lastUp       int64
	samples      []SpeedSample
}

type counterPoint struct {
	at   time.Time
	down int64
	up   int64
}

const (
	speedSampleInterval = 2 * time.Second
	speedSampleCap      = 90
	// speedTrailingWindow is the lookback rates average over.
	speedTrailingWindow = 30 * time.Second
	// speedStaleAfter: no counted byte movement for this long
	// reads as stalled (rates zero), however big the last
	// burst was. Longer than one cloud189 part PUT at the
	// slowest observed cross-border rates.
	speedStaleAfter = 45 * time.Second
)

// Record feeds the cumulative bytesDone at time now.
func (s *SpeedSampler) Record(now time.Time, bytesDone int64) {
	s.RecordPhases(now, bytesDone, bytesDone, bytesDone)
}

// RecordPhases is Record with the cumulative per-side counters
// (downloaded from source / uploaded to destination) so each
// sample also carries the split rates. Down/up are the FRESH
// counters (PhaseCounters.Down/Up, seeds excluded) so a resume
// seed never spikes the curve.
func (s *SpeedSampler) RecordPhases(now time.Time, bytesDone, down, up int64) {
	if len(s.points) == 0 {
		s.points = append(s.points, counterPoint{at: now, down: down, up: up})
		s.lastSampleAt = now
		s.lastChangeAt = now
		s.lastBytes, s.lastDown, s.lastUp = bytesDone, down, up
		return
	}
	if bytesDone != s.lastBytes || down != s.lastDown || up != s.lastUp {
		s.lastChangeAt = now
		s.lastBytes, s.lastDown, s.lastUp = bytesDone, down, up
	}
	if now.Sub(s.points[len(s.points)-1].at) >= time.Second {
		s.points = append(s.points, counterPoint{at: now, down: down, up: up})
		// Prune points too old to serve as a trailing baseline,
		// keeping the newest one at/before the cutoff.
		cutoff := now.Add(-(speedTrailingWindow + speedStaleAfter))
		for len(s.points) > 2 && s.points[1].at.Before(cutoff) {
			s.points = s.points[1:]
		}
	}
	if now.Sub(s.lastSampleAt) < speedSampleInterval {
		return
	}
	s.lastSampleAt = now
	bps, downBps, upBps := s.trailing(now, bytesDone, down, up)
	s.samples = append(s.samples, SpeedSample{At: now, Bps: bps, DownBps: downBps, UpBps: upBps})
	if len(s.samples) > speedSampleCap {
		s.samples = append([]SpeedSample(nil), s.samples[len(s.samples)-speedSampleCap:]...)
	}
}

// trailing averages the counters over the window ending at now:
// from the newest point at/before now-speedTrailingWindow, or
// the earliest point when the run is younger than the window.
func (s *SpeedSampler) trailing(now time.Time, bytesDone, down, up int64) (bps, downBps, upBps int64) {
	if len(s.points) == 0 {
		return 0, 0, 0
	}
	base := s.points[0]
	limit := now.Add(-speedTrailingWindow)
	for _, pt := range s.points {
		if pt.at.After(limit) {
			break
		}
		base = pt
	}
	window := now.Sub(base.at)
	if window <= 0 {
		return 0, 0, 0
	}
	downBps = AverageSpeedBps(down-base.down, window)
	upBps = AverageSpeedBps(up-base.up, window)
	// Combined rate is the faster side, not bytesDone's delta:
	// bytesDone is seeded with resumed bytes in one jump, which
	// spiked the curve (and its peak scale) on every rerun.
	// bytesDone still drives change detection above.
	_ = bytesDone
	bps = downBps
	if upBps > bps {
		bps = upBps
	}
	return bps, downBps, upBps
}

// RecentBps returns the current split rates (trailing average
// ending now, from the live counters), or zeros when no byte
// has moved for speedStaleAfter — paused is handled by the
// caller (PhaseCounters.Fill), a stall decays to zero here
// instead of freezing at the last burst.
func (s *SpeedSampler) RecentBps(now time.Time, down, up int64) (int64, int64) {
	if len(s.points) == 0 || now.Sub(s.lastChangeAt) > speedStaleAfter {
		return 0, 0
	}
	_, downBps, upBps := s.trailing(now, s.lastBytes, down, up)
	return downBps, upBps
}

// Samples returns a copy of the curve so far.
func (s *SpeedSampler) Samples() []SpeedSample {
	if len(s.samples) == 0 {
		return nil
	}
	out := make([]SpeedSample, len(s.samples))
	copy(out, s.samples)
	return out
}

// QueueTracker tracks which plan items have started so the
// panel can preview the next ones (v0.72.37). Items are stored
// in execution order; MarkStarted is called from the per-item
// start hook. Not goroutine-safe: callers hold their progress
// lock.
type QueueTracker struct {
	items   []QueueItem
	started map[string]bool
}

// Set installs the plan's items (execution order). Called once
// when the plan is known; a later Set (delete-stripped plan)
// keeps the started marks.
func (q *QueueTracker) Set(items []QueueItem) {
	q.items = items
	if q.started == nil {
		q.started = map[string]bool{}
	}
}

// MarkStarted records that the item at path began executing.
func (q *QueueTracker) MarkStarted(path string) {
	if q.started == nil {
		q.started = map[string]bool{}
	}
	q.started[path] = true
}

// Upcoming returns the next n not-yet-started items and the
// total count still waiting.
func (q *QueueTracker) Upcoming(n int) ([]QueueItem, int) {
	var out []QueueItem
	remaining := 0
	for _, it := range q.items {
		if q.started[it.Path] {
			continue
		}
		remaining++
		if len(out) < n {
			out = append(out, it)
		}
	}
	return out, remaining
}

// PhaseCounters is the per-side byte accounting both progress
// layers (desktop local, Agent) embed: raw cumulative FRESH
// download / upload bytes (this segment's traffic, what the
// sampler rates), resume seeds kept apart (SeedDown/SeedUp:
// bytes already downloaded into a reused spool / already held
// by the server before this segment), plus when the first byte
// moved (transfer-phase start for the average). Seeds count
// toward the cumulative totals and the backlog — a reused
// spool's remainder is real backlog — but never toward rates
// or the transfer average, which would otherwise divide a
// previous segment's bytes by this segment's seconds. Not
// goroutine-safe: callers hold their progress lock, same as
// SpeedSampler.
type PhaseCounters struct {
	Down          int64
	Up            int64
	SeedDown      int64
	SeedUp        int64
	TransferStart time.Time
}

// Add records n fresh bytes on one side ("download" / "upload").
func (c *PhaseCounters) Add(phase string, n int64, now time.Time) {
	if n <= 0 {
		return
	}
	if c.TransferStart.IsZero() {
		c.TransferStart = now
	}
	switch phase {
	case "download":
		c.Down += n
	case "upload":
		c.Up += n
	}
}

// AddSeed records resume-seed bytes (see PhaseCounters). The
// runner reports each item's seed as a delta only, so a retry
// of the same item never seeds twice.
func (c *PhaseCounters) AddSeed(down, up int64, now time.Time) {
	if down <= 0 && up <= 0 {
		return
	}
	if c.TransferStart.IsZero() {
		c.TransferStart = now
	}
	if down > 0 {
		c.SeedDown += down
	}
	if up > 0 {
		c.SeedUp += up
	}
}

// Fill stamps the split-rate fields onto a progress snapshot.
// Finished runs report no live rates and no backlog (a spool
// left by a failed upload is resume state, not live backlog);
// paused runs report zero live rates immediately (the backlog
// is still real and stays).
func (c *PhaseCounters) Fill(p *JobProgress, sampler *SpeedSampler, finished bool, now time.Time) {
	p.DownloadBytes = c.Down + c.SeedDown
	p.UploadBytes = c.Up + c.SeedUp
	if !c.TransferStart.IsZero() && p.BytesDone > 0 {
		end := now
		if finished && !p.EndedAt.IsZero() {
			end = p.EndedAt
		}
		// Numerator is this segment's fresh uploaded bytes,
		// capped by BytesDone: BytesDone is seeded with the
		// resumed files' already-held bytes (a 90 MiB seed
		// over 2 s read as 450 MiB/s), while fresh Up counts
		// only what this segment moved — except raw pipe
		// retries recount, which the cap absorbs. During a
		// spool download Up is still 0 and the average is
		// absent (omitempty), same as BytesDone was.
		fresh := c.Up
		if fresh > p.BytesDone {
			fresh = p.BytesDone
		}
		p.TransferAvgBps = AverageSpeedBps(fresh, end.Sub(c.TransferStart))
	}
	if finished {
		return
	}
	if !p.Paused {
		p.DownloadBps, p.UploadBps = sampler.RecentBps(now, c.Down, c.Up)
	}
	if backlog := p.DownloadBytes - p.UploadBytes; backlog > 0 {
		p.BacklogBytes = backlog
	}
}
