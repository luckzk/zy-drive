// SPDX-License-Identifier: MPL-2.0
// Package agentapi is the desktop ↔ Agent protocol. Types are defined
// once here and shared by both ends (desktop client and Agent server),
// so the two sides cannot drift apart. The Agent API has six core
// endpoints plus SSE progress (see server.go).
package agentapi

import (
	"math"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// ProtocolVersion is negotiated at startup: desktop calls /api/health
// first and refuses to push jobs when the protocol is incompatible.
const ProtocolVersion = "1"

// EngineVersion identifies the sync/transfer engine build.
const EngineVersion = "0.1.0"

// HealthResponse is GET /api/health.
type HealthResponse struct {
	Online          bool      `json:"online"`
	AgentVersion    string    `json:"agentVersion"`
	ProtocolVersion string    `json:"protocolVersion"`
	EngineVersion   string    `json:"engineVersion"`
	Time            time.Time `json:"time"`
}

// JobRequest is POST /api/jobs and PUT /api/jobs/:id. Credentials are
// referenced, never sent in plaintext: EncryptedToken is ciphertext
// encrypted with the Agent's transport key.
type JobRequest struct {
	Job            domain.SyncJob `json:"job"`
	EncryptedToken string         `json:"encryptedToken,omitempty"`
}

// JobResponse is the stored job as the Agent sees it.
type JobResponse struct {
	Job       domain.SyncJob `json:"job"`
	LastRunAt *time.Time     `json:"lastRunAt,omitempty"`
	NextRunAt *time.Time     `json:"nextRunAt,omitempty"`
}

// BundlePushResponse is POST /api/bundles: the task the push
// installed (task-scoped bundles carry exactly one job), plus
// how many mounts came with it.
type BundlePushResponse struct {
	JobName    string `json:"jobName"`
	JobID      string `json:"jobId"`
	MountCount int    `json:"mountCount"`
}

// RunResponse is one entry of GET /api/jobs/:id/runs.
type RunResponse struct {
	Run   domain.Run       `json:"run"`
	Items []domain.RunItem `json:"items,omitempty"`
}

// JobProgress is GET /api/jobs/:id/progress: the live state of a
// job's current run, if any (v0.44.0). It is the in-memory progress
// the runner tracks while a run executes — Done counts finished plan
// items, Total is the plan size (0 while the plan is still being
// generated), Current is the most recently started file. When
// nothing is running, Running is false; a just-finished run's
// entry (phase/log/counts, v0.72.35) stays readable until the
// next run replaces it, and durable history is /runs. A run row left
// behind by a crashed Agent still says "running" in the history
// (by design — see cache.SaveRun), but it never shows up here,
// because this endpoint only reports runs live in this process.
//
// Bytes (v0.48.0): BytesDone is the bytes read from the source so
// far, TotalBytes the planned transfer volume (sum of copy-item
// sizes; 0 while the plan is still being generated), SpeedBps the
// average speed since StartedAt (bytes / elapsed, not a sliding
// window — the desktop polls every 10s, so an instantaneous
// sample would jitter; the average is stable and matches the
// history card's total-bytes / total-time). Agents older than
// v0.48.0 leave the three byte fields zero, and the desktop hides
// the speed line instead of showing 0 B/s.
// RunLogEntry is one timestamped line of a run's log stream
// (v0.72.33, MultCloud-style task detail): phase starts/finishes,
// per-file results, errors. The desktop keeps the tail of the
// stream in memory for the live card; the finished run record
// stays the durable history.
type RunLogEntry struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// FailedItem is one failed plan item of a run (v0.72.39), for
// the finished panel's failure list with retry.
type FailedItem struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	Error  string `json:"error"`
}

type JobProgress struct {
	JobID      string    `json:"jobId"`
	Running    bool      `json:"running"`
	RunID      string    `json:"runId,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitempty"`
	EndedAt    time.Time `json:"endedAt,omitempty"` // v0.72.35: set when the run finishes, freezes 已用时
	Done       int       `json:"done"`
	Total      int       `json:"total"`
	Current    string    `json:"current,omitempty"`
	BytesDone  int64     `json:"bytesDone,omitempty"`
	TotalBytes int64     `json:"totalBytes,omitempty"`
	SpeedBps   int64     `json:"speedBps,omitempty"`
	// Phase / counts / log (v0.72.33): the run is a task that
	// contains scan → compare → transfer, and the card shows
	// where it is. Phase is one of scanning / comparing /
	// waiting-confirm / transferring / done / failed /
	// cancelled ("" from older Agents). Src/Dst counts fill in
	// during the scan; To* counts land when the compare
	// finishes. GateTriggered/GateReason/HasDeletes describe a
	// waiting-confirm pause the UI must resolve.
	Phase    string `json:"phase,omitempty"`
	SrcDirs  int    `json:"srcDirs,omitempty"`
	SrcFiles int    `json:"srcFiles,omitempty"`
	DstDirs  int    `json:"dstDirs,omitempty"`
	DstFiles int    `json:"dstFiles,omitempty"`
	ToUpload int    `json:"toUpload,omitempty"`
	ToUpdate int    `json:"toUpdate,omitempty"`
	ToDelete int    `json:"toDelete,omitempty"`
	// SameCount / FilteredOut (v0.72.35): compare outcome beyond
	// the actionable items — identical files and rule-excluded
	// files, for the card's full compare line.
	SameCount   int `json:"sameCount,omitempty"`
	FilteredOut int `json:"filteredOut,omitempty"`
	// Succeeded / Failed / LastError / CurrentSize (v0.72.35):
	// per-item outcomes so far, the most recent failure in
	// human-readable form, and the size of the file currently
	// transferring (0 when none / a delete).
	Succeeded     int           `json:"succeeded,omitempty"`
	Failed        int           `json:"failed,omitempty"`
	LastError     string        `json:"lastError,omitempty"`
	CurrentSize   int64         `json:"currentSize,omitempty"`
	HasDeletes    bool          `json:"hasDeletes,omitempty"`
	GateTriggered bool          `json:"gateTriggered,omitempty"`
	GateReason    string        `json:"gateReason,omitempty"`
	Log           []RunLogEntry `json:"log,omitempty"`
	LogTruncated  int           `json:"logTruncated,omitempty"`
	// Panel extras (v0.72.37): Paused is the user-held pause
	// (the run waits in place, resumable — distinct from the
	// waiting-confirm delete pause); CurrentBytes is how much
	// of Current has moved, for its own percentage;
	// SpeedSamples is the recent-speed curve; Queue previews
	// the next not-yet-started items (QueueRemaining counts
	// all of them); PrevRun is the previous finished run for
	// comparison. Older Agents leave all of these empty and
	// the panel hides those blocks.
	Paused         bool            `json:"paused,omitempty"`
	CurrentBytes   int64           `json:"currentBytes,omitempty"`
	SpeedSamples   []SpeedSample   `json:"speedSamples,omitempty"`
	Queue          []QueueItem     `json:"queue,omitempty"`
	QueueRemaining int             `json:"queueRemaining,omitempty"`
	PrevRun        *PrevRunSummary `json:"prevRun,omitempty"`
	// FailedItems / Skipped (v0.72.39): the finished summary's
	// failure list (capped, tail kept) and how many items were
	// skipped as already-identical / excluded / deferred.
	FailedItems []FailedItem `json:"failedItems,omitempty"`
	Skipped     int          `json:"skipped,omitempty"`
}

// AverageSpeedBps is the average transfer speed over an elapsed
// window: bytesDone / elapsed, in bytes per second. Zero bytes or
// a non-positive window is 0 — a run that has not moved any bytes
// yet has no speed to show, not a division by zero. Integer math
// (bytes * 1e9 / nanoseconds) keeps sub-second windows exact;
// the overflow guard only matters past ~9 exabytes, which no
// sync will ever move.
func AverageSpeedBps(bytesDone int64, elapsed time.Duration) int64 {
	if bytesDone <= 0 || elapsed <= 0 {
		return 0
	}
	if bytesDone > math.MaxInt64/int64(time.Second) {
		return bytesDone / max(1, int64(elapsed/time.Second))
	}
	return bytesDone * int64(time.Second) / elapsed.Nanoseconds()
}

// Event is one SSE message on GET /api/jobs/:id/events.
type Event struct {
	Type    string `json:"type"` // "progress" | "plan" | "done" | "error"
	RunID   string `json:"runId"`
	Message string `json:"message,omitempty"`
	Done    int64  `json:"done,omitempty"`
	Total   int64  `json:"total,omitempty"`
}
