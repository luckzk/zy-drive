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
// at most one sample per interval (the rate over that window)
// and keeps the last cap samples — 90 × 2s ≈ the last
// 3 minutes. Not goroutine-safe: callers hold their progress
// lock, the same lock that guards bytesDone.
type SpeedSampler struct {
	lastAt    time.Time
	lastBytes int64
	lastDown  int64
	lastUp    int64
	samples   []SpeedSample
}

const (
	speedSampleInterval = 2 * time.Second
	speedSampleCap      = 90
)

// Record feeds the cumulative bytesDone at time now.
func (s *SpeedSampler) Record(now time.Time, bytesDone int64) {
	s.RecordPhases(now, bytesDone, bytesDone, bytesDone)
}

// RecordPhases is Record with the cumulative per-side counters
// (downloaded from source / uploaded to destination) so each
// sample also carries the split rates.
func (s *SpeedSampler) RecordPhases(now time.Time, bytesDone, down, up int64) {
	if s.lastAt.IsZero() {
		s.lastAt, s.lastBytes, s.lastDown, s.lastUp = now, bytesDone, down, up
		return
	}
	elapsed := now.Sub(s.lastAt)
	if elapsed < speedSampleInterval {
		return
	}
	s.samples = append(s.samples, SpeedSample{
		At:      now,
		Bps:     AverageSpeedBps(bytesDone-s.lastBytes, elapsed),
		DownBps: AverageSpeedBps(down-s.lastDown, elapsed),
		UpBps:   AverageSpeedBps(up-s.lastUp, elapsed),
	})
	if len(s.samples) > speedSampleCap {
		s.samples = append([]SpeedSample(nil), s.samples[len(s.samples)-speedSampleCap:]...)
	}
	s.lastAt, s.lastBytes, s.lastDown, s.lastUp = now, bytesDone, down, up
}

// RecentBps returns the newest sample's split rates, or zeros
// when the newest sample is stale (no bytes moved for a few
// windows — paused or stalled): a frozen last rate would read
// as still transferring.
func (s *SpeedSampler) RecentBps(now time.Time) (down, up int64) {
	if len(s.samples) == 0 {
		return 0, 0
	}
	last := s.samples[len(s.samples)-1]
	if now.Sub(last.At) > 3*speedSampleInterval {
		return 0, 0
	}
	return last.DownBps, last.UpBps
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
// layers (desktop local, Agent) embed: raw cumulative download
// / upload bytes plus when the first byte moved (transfer-phase
// start for the average). Not goroutine-safe: callers hold
// their progress lock, same as SpeedSampler.
type PhaseCounters struct {
	Down          int64
	Up            int64
	TransferStart time.Time
}

// Add records n bytes on one side ("download" / "upload").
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

// Fill stamps the split-rate fields onto a progress snapshot.
// Finished runs report no live rates and no backlog (a spool
// left by a failed upload is resume state, not live backlog).
func (c *PhaseCounters) Fill(p *JobProgress, sampler *SpeedSampler, finished bool, now time.Time) {
	p.DownloadBytes = c.Down
	p.UploadBytes = c.Up
	if !c.TransferStart.IsZero() && p.BytesDone > 0 {
		end := now
		if finished && !p.EndedAt.IsZero() {
			end = p.EndedAt
		}
		p.TransferAvgBps = AverageSpeedBps(p.BytesDone, end.Sub(c.TransferStart))
	}
	if finished {
		return
	}
	p.DownloadBps, p.UploadBps = sampler.RecentBps(now)
	if c.Down > c.Up {
		p.BacklogBytes = c.Down - c.Up
	}
}
