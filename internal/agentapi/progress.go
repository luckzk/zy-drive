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
	samples   []SpeedSample
}

const (
	speedSampleInterval = 2 * time.Second
	speedSampleCap      = 90
)

// Record feeds the cumulative bytesDone at time now.
func (s *SpeedSampler) Record(now time.Time, bytesDone int64) {
	if s.lastAt.IsZero() {
		s.lastAt, s.lastBytes = now, bytesDone
		return
	}
	elapsed := now.Sub(s.lastAt)
	if elapsed < speedSampleInterval {
		return
	}
	bps := AverageSpeedBps(bytesDone-s.lastBytes, elapsed)
	s.samples = append(s.samples, SpeedSample{At: now, Bps: bps})
	if len(s.samples) > speedSampleCap {
		s.samples = append([]SpeedSample(nil), s.samples[len(s.samples)-speedSampleCap:]...)
	}
	s.lastAt, s.lastBytes = now, bytesDone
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
