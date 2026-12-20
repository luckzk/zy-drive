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
	// Running / LastRunOK (v0.72.70 Dashboard): live running
	// state from the executor and the last run's outcome, so
	// the Dashboard job list needs no per-job progress calls.
	Running   bool `json:"running,omitempty"`
	LastRunOK bool `json:"lastRunOk,omitempty"`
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
	// Split rates / backlog: DownloadBps is the recent
	// source-side rate, UploadBps the destination-side rate
	// (same sampling window as SpeedSamples), BacklogBytes
	// downloaded-but-not-yet-uploaded bytes (pipe driver
	// buffers, or spool files awaiting upload) — together
	// they say which end is the bottleneck. DownloadBytes /
	// UploadBytes are the raw cumulative per-side counters.
	// TransferAvgBps is BytesDone over the transfer phase
	// only (first byte → now, pause time included), unlike
	// SpeedBps which averages over scan+compare+pause too
	// and reads absurdly low after a long scan. Older
	// Agents leave all zero; the panel hides the split line.
	DownloadBps    int64 `json:"downloadBps,omitempty"`
	UploadBps      int64 `json:"uploadBps,omitempty"`
	BacklogBytes   int64 `json:"backlogBytes,omitempty"`
	DownloadBytes  int64 `json:"downloadBytes,omitempty"`
	UploadBytes    int64 `json:"uploadBytes,omitempty"`
	TransferAvgBps int64 `json:"transferAvgBps,omitempty"`
	// Phase / counts / log (v0.72.33): the run is a task that
	// contains scan → compare → transfer, and the card shows
	// where it is. Phase is one of scanning / comparing /
	// waiting-confirm / transferring / done / failed /
	// cancelled / interrupted ("" from older Agents). Src/Dst counts fill in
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
	// Upload/Update/DeleteSucceeded (v0.72.64): per-action
	// successes THIS segment, so the panel's 待上传/待更新/待删除
	// cards read as remaining (plan total − succeeded) instead
	// of the plan total forever — a run 2283/10362 done still
	// showed 待上传 10362. To* stay plan totals: the finished
	// summary's 比对 line, the delete-confirm prompt and run
	// history all want the total. On a resumed run the plan
	// already excludes prior segments' done items, so
	// total − this segment's successes is the true remaining
	// and lines up with the cumulative 成功 figure. Failed /
	// deferred / recheck-skipped items are not successes, so
	// they stay counted as 待处理. Older Agents leave these
	// empty; the panel then only derives remaining when the
	// plan has a single action category (unambiguous).
	UploadSucceeded int `json:"uploadSucceeded,omitempty"`
	UpdateSucceeded int `json:"updateSucceeded,omitempty"`
	DeleteSucceeded int `json:"deleteSucceeded,omitempty"`
	// DeferredDeletes / Conflicts (v0.72.65): deletes held back
	// this run (delete switch off, gate tripped unattended, or
	// the user chose 只同步非删除部分) and bidirectional
	// conflict items. ToDelete counts only deletes that will
	// actually run, so without DeferredDeletes the panel read
	// 待删除 0 with no hint anything was held — or, on the
	// Agent gate path, kept showing the held deletes as 待删除
	// through a finished run. Conflicts ride along so the
	// summary's 比对 line sums with the plan total (history
	// already showed both). Older Agents leave them empty.
	DeferredDeletes int `json:"deferredDeletes,omitempty"`
	Conflicts       int `json:"conflicts,omitempty"`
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
	// Unavailable / ObservedAt (v0.72.43): desktop-side fetch
	// metadata for Agent jobs. The Agent is the source of truth
	// for execution state; when it cannot be reached the desktop
	// must say so instead of replaying its last copy as live.
	// Unavailable=true marks "this entry is NOT live": either no
	// state could be fetched at all, or the fields are the last
	// state this desktop session successfully observed at
	// ObservedAt. A successful fetch stamps ObservedAt=now and
	// leaves Unavailable false. The Agent itself never sets
	// these — only the desktop client wrapper does.
	// Resume accounting (v0.72.49): when a run reuses the
	// stored scan snapshot (Agent-restart auto-resume or a
	// manual restart inside the reuse window), the scan
	// counts above come from that snapshot and Succeeded /
	// BytesDone / elapsed count only THIS segment. The
	// Prior* fields carry what earlier segments finished so
	// the panel can show cumulative figures with the split,
	// instead of "已扫描 0 · 成功 0 · 已用时从头算" reading as
	// a restart from zero. ResumeNote is the human sentence
	// for the overview （自动续跑，复用 X 分钟前扫描，未重新
	// 扫描，已完成 N 项跳过 / 快照过期已重新扫描…); it is
	// also set on a rescan-after-interruption so the reason
	// is visible outside the log. Older Agents leave these
	// empty and the panel shows segment-only figures.
	Resumed            bool   `json:"resumed,omitempty"`
	ResumeNote         string `json:"resumeNote,omitempty"`
	SnapshotAgeMinutes int    `json:"snapshotAgeMinutes,omitempty"`
	PriorSucceeded     int    `json:"priorSucceeded,omitempty"`
	PriorBytesDone     int64  `json:"priorBytesDone,omitempty"`
	PriorElapsedSecs   int64  `json:"priorElapsedSecs,omitempty"`
	// Continuous* (v0.72.57 持续同步): the job watches its
	// source (Google Drive/OneDrive/Dropbox change cursor) and
	// auto-runs incremental rounds. ContinuousWatching is the
	// executor's live watcher; Pending is batched changes not
	// yet synced; LastCheck/Error from the persisted watcher
	// state. Older Agents leave these empty.
	Continuous          bool      `json:"continuous,omitempty"`
	ContinuousWatching  bool      `json:"continuousWatching,omitempty"`
	ContinuousPending   int       `json:"continuousPending,omitempty"`
	ContinuousLastCheck time.Time `json:"continuousLastCheck,omitempty"`
	ContinuousError     string    `json:"continuousError,omitempty"`
	// LastRun*/LastSuccessAt (v0.72.61): run stamps derived
	// from the executor's run records, so the desktop list can
	// show 上次成功 even though its own job row never saw the
	// Agent-side run finish. Older Agents leave them empty.
	LastRunAt         *time.Time `json:"lastRunAt,omitempty"`
	LastRunOK         bool       `json:"lastRunOk,omitempty"`
	LastSuccessAt     *time.Time `json:"lastSuccessAt,omitempty"`
	Unavailable       bool       `json:"unavailable,omitempty"`
	UnavailableReason string     `json:"unavailableReason,omitempty"`
	ObservedAt        time.Time  `json:"observedAt,omitempty"`
}

// ReconcileWithRun makes a persisted progress detail agree with
// its run record (v0.72.42). Detail JSON is written while a run
// is in flight (phase "scanning", Running=true, EndedAt zero);
// when the process dies mid-run, startup cleanup marks the run
// interrupted but the stored detail still reads as a live scan
// with a zero end time — the panel showed 正在扫描 / 已用时 0 秒 /
// 结束 1-01-01 for a run that had already ended. The run record
// is the source of truth for how a run ended: a terminal status
// forces Running/Paused/gate off, maps Phase to the terminal
// phase, and fills EndedAt (and LastError) from the record.
// A pending/running record means the run is genuinely live:
// startup cleanup (MarkInterruptedRuns) rewrites leftover
// running rows to interrupted before either process serves, so
// a running row cannot be a crash leftover. Callers force
// Running=false on a persisted detail before reconciling (they
// cannot tell live from stale on their own), so reconcile must
// restore it — otherwise a just-started run's detail reads
// running=false + phase "scanning" and the panel shows 已中断
// until the next live-progress poll lands (v0.72.72).
func (p *JobProgress) ReconcileWithRun(run *domain.Run) {
	if p == nil || run == nil {
		return
	}
	if run.Status == domain.RunPending || run.Status == domain.RunRunning {
		p.Running = true
		switch p.Phase {
		case "scanning", "comparing", "transferring", "waiting-confirm":
			// Live phase stands.
		default:
			p.Phase = "scanning"
		}
		if p.StartedAt.IsZero() {
			p.StartedAt = run.StartedAt
		}
		return
	}
	var phase string
	switch run.Status {
	case domain.RunCompleted:
		phase = "done"
	case domain.RunFailed:
		phase = "failed"
	case domain.RunCancelled:
		phase = "cancelled"
	case domain.RunInterrupted:
		phase = "interrupted"
	default:
		return
	}
	p.Running = false
	p.Paused = false
	p.GateTriggered = false
	// Live split rates/backlog persisted mid-run must not
	// resurrect as current after a restart: the run is over.
	// Cumulative download/upload bytes and the frozen
	// transfer average stay as history.
	p.DownloadBps = 0
	p.UploadBps = 0
	p.BacklogBytes = 0
	p.Phase = phase
	if p.StartedAt.IsZero() {
		p.StartedAt = run.StartedAt
	}
	if run.EndedAt != nil && !run.EndedAt.IsZero() {
		p.EndedAt = *run.EndedAt
	}
	if p.LastError == "" && run.Error != "" {
		p.LastError = run.Error
	}
	if p.SpeedBps == 0 && p.BytesDone > 0 && !p.EndedAt.IsZero() {
		p.SpeedBps = AverageSpeedBps(p.BytesDone, p.EndedAt.Sub(p.StartedAt))
	}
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

// SystemInfo is GET /api/system (v0.72.70 Dashboard): one
// snapshot of the Agent host for the desktop Dashboard.
// Memory/disk fields are 0 (with the matching *Known flag
// false) when the platform cannot report them — the UI shows
// 未知 instead of a fabricated number.
type SystemInfo struct {
	AgentVersion    string `json:"agentVersion"`
	ProtocolVersion string `json:"protocolVersion"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
	Hostname        string `json:"hostname"`
	UptimeSecs      int64  `json:"uptimeSecs"` // this Agent process, not the host
	CPUCores        int    `json:"cpuCores"`
	MemTotalBytes   int64  `json:"memTotalBytes"`
	MemUsedBytes    int64  `json:"memUsedBytes"`
	MemKnown        bool   `json:"memKnown"`
	DiskTotalBytes  int64  `json:"diskTotalBytes"` // filesystem holding the config dir
	DiskFreeBytes   int64  `json:"diskFreeBytes"`
	DiskKnown       bool   `json:"diskKnown"`
	SpoolBytes      int64  `json:"spoolBytes"`
	JobCount        int    `json:"jobCount"`
	RunningCount    int    `json:"runningCount"`
	// Update state (v0.72.70): version of the binary the
	// updates/current pointer names ("" = running the base
	// install), and the rollback target version ("" = none).
	UpdateVersion   string `json:"updateVersion,omitempty"`
	RollbackVersion string `json:"rollbackVersion,omitempty"`
}

// SpeedTestResult is one measured leg of a speed test
// (v0.72.70): POST /api/speedtest/upload and
// POST /api/speedtest/internet return it; the desktop computes
// the download leg itself from GET /api/speedtest/download.
type SpeedTestResult struct {
	Bytes  int64   `json:"bytes"`
	Millis int64   `json:"millis"`
	Mbps   float64 `json:"mbps"`
	Source string  `json:"source,omitempty"` // internet leg: where the bytes came from
}

// UpdateResponse is POST /api/update and /api/update/rollback:
// the version the Agent is switching to. The switch itself is
// a process exec right after the response flushes, so the
// desktop re-polls /api/health to confirm the new version.
type UpdateResponse struct {
	Version string `json:"version"`
	Message string `json:"message"`
}
