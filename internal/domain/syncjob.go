// SPDX-License-Identifier: MPL-2.0
package domain

import "time"

// SyncDirection is the semantics of a sync job. They are written down
// and frozen — "mirror" must never silently become "copy".
type SyncDirection string

const (
	// DirectionCopy (Update): copy new/changed files from source to
	// target; extra files on the target are left alone. Never deletes.
	DirectionCopy SyncDirection = "copy"
	// DirectionMirror: target ends up identical to source; extra files
	// on the target are deleted — only after a plan preview with the
	// deletion list confirmed by the user.
	DirectionMirror SyncDirection = "mirror"
	// DirectionBidirectional: both sides are completed from each other
	// using the baseline snapshot from the last sync.
	DirectionBidirectional SyncDirection = "bidirectional"
)

// CompareMode selects how two snapshots are compared.
type CompareMode string

const (
	// CompareSizeTime is the default. Hash is only used when both sides
	// expose a reliable hash with the same algorithm.
	CompareSizeTime CompareMode = "size+time"
	CompareSize     CompareMode = "size"
	CompareChecksum CompareMode = "checksum"
)

// RunOn selects where a job executes. Same sync logic, two executors.
type RunOn string

const (
	RunOnLocal  RunOn = "local"  // desktop itself executes
	RunOnServer RunOn = "server" // Agent executes; desktop only configures (legacy: any Agent)
	// RunOnAgent executes on one specific Agent (SyncJob.AgentID).
	// 2026-11-24 decision: settings hold a list of Agents and a job
	// picks one of them; RunOnServer is kept for stored jobs that
	// predate the list and means "the default Agent".
	RunOnAgent RunOn = "agent"
)

// LocalMountID is the pseudo-mount for a local folder endpoint.
// A SyncJob side with SrcMount/DstMount == LocalMountID uses a
// "local://<absolute path>" ref and the local filesystem driver.
// A local side can only run on the desktop (RunOnLocal); see
// ValidateJob.
const LocalMountID = "local"

// IsLocalRef reports whether a ref points at a local folder.
func IsLocalRef(ref string) bool {
	return len(ref) >= 8 && ref[:8] == "local://"
}

// SyncJob is a persistent sync configuration. Triggering it produces a
// Run; it is not itself an execution.
type SyncJob struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	SrcMount string `json:"srcMount"`
	SrcRef   string `json:"srcRef"`
	DstMount string `json:"dstMount"`
	DstRef   string `json:"dstRef"`
	// DstCurrentRef is the target pane's current folder at
	// preview/run time (v0.33.0): when DstRef is empty and
	// Direction is Copy, the job copies into this folder instead
	// of the mount root — the folder the user is browsing on the
	// right, which they never explicitly picked. It is transient:
	// the editor sends it per call, SaveSyncJob materializes it
	// into DstRef, and it is never persisted (the sync_jobs table
	// has no column for it). Mirror / bidirectional ignore it —
	// an empty DstRef there still means the mount root.
	DstCurrentRef string        `json:"dstCurrentRef,omitempty"`
	Direction     SyncDirection `json:"direction"`
	Compare       CompareMode   `json:"compare"`
	Exclude       []string      `json:"exclude,omitempty"`  // patterns, applied after scan, before compare
	Schedule      string        `json:"schedule,omitempty"` // cron expression, empty = manual only
	RunOn         RunOn         `json:"runOn"`
	// DeleteEnabled is the per-job delete switch (roadmap §20): nil
	// means "follow the global sync.delete_default setting"
	// (default off); true/false override it for this job alone.
	// Deletes only ever flow when the effective value is true.
	DeleteEnabled *bool `json:"deleteEnabled,omitempty"`
	// AgentID names the specific Agent when RunOn is RunOnAgent (or
	// RunOnServer with an explicit choice). Empty means the default
	// Agent. Ignored when RunOn is RunOnLocal.
	AgentID string `json:"agentId,omitempty"`
	// Continuous (v0.72.57 持续同步): watch the source for
	// changes (Google Drive changes / OneDrive delta /
	// Dropbox longpoll / a local folder's fsnotify tree
	// watch) and auto-run incremental rounds in batches.
	// Only meaningful when the source implements
	// storage.DeltaSource or is a local folder; the executor
	// (desktop for local jobs, Agent otherwise) owns the
	// watcher.
	Continuous bool `json:"continuous,omitempty"`
	// NoSpool (v0.72.68 不落盘流式传输): true 时本任务复制走
	// 管道流式（边下边传），不先 spool 落盘再上传，因此没有
	// 断点续传——失败的文件从头重传。适合执行机磁盘慢/小的
	// 场景（如 s22871 磁盘写 ~14MB/s 会把同步压到约
	// 140Mbps）。默认 false 保持落盘续传的现行为。只影响
	// 传输方式不影响扫描计划，故不进快照指纹，改它不作废
	// 已扫快照。
	NoSpool bool `json:"noSpool,omitempty"`
	// UploadConcurrency / DownloadConcurrency 是本任务上传/
	// 下载各自的并发上限（1–16）；0 = 跟随全局设置默认并发
	// （Settings 同步并发）。只影响传输并行度不影响扫描
	// 计划，故不进快照指纹，改它不作废已扫快照。
	UploadConcurrency   int        `json:"uploadConcurrency,omitempty"`
	DownloadConcurrency int        `json:"downloadConcurrency,omitempty"`
	Enabled             bool       `json:"enabled"`
	LastRunAt           *time.Time `json:"lastRunAt,omitempty"`
	LastRunOK           bool       `json:"lastRunOk"`
	// LastSuccessAt (v0.72.61): end time of the most recent
	// completed run, for the list/detail "上次成功" stamp. The
	// executor's run records are the truth; the desktop copy is
	// corrected from the Agent on every progress poll.
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	NextRunAt     *time.Time `json:"nextRunAt,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

// DeletesAllowed resolves the effective delete switch for this job:
// the per-job override wins when set, otherwise the global default.
func (j *SyncJob) DeletesAllowed(globalDefault bool) bool {
	if j == nil {
		return globalDefault
	}
	if j.DeleteEnabled != nil {
		return *j.DeleteEnabled
	}
	return globalDefault
}

// BoolPtr is a helper for building a per-job delete override.
func BoolPtr(b bool) *bool { return &b }

// RunStatus classifies one execution of a SyncJob.
type RunStatus string

const (
	RunPending   RunStatus = "pending"
	RunRunning   RunStatus = "running"
	RunCompleted RunStatus = "completed"
	RunFailed    RunStatus = "failed"
	RunCancelled RunStatus = "cancelled"
	// RunInterrupted is a run that never finished because the
	// process died or restarted under it (v0.72.38). Startup
	// cleanup (cache.MarkInterruptedRuns) rewrites leftover
	// running/pending rows to this — a crashed run must not
	// read "运行中" forever.
	RunInterrupted RunStatus = "interrupted"
)

// Run is one actual execution of a SyncJob: plan, progress, result.
// Every Run has a unique ID tying together plan, transfer batch and errors.
type Run struct {
	ID        string       `json:"id"`
	JobID     string       `json:"jobId"`
	Status    RunStatus    `json:"status"`
	Plan      *PlanSummary `json:"plan,omitempty"`
	StartedAt time.Time    `json:"startedAt"`
	EndedAt   *time.Time   `json:"endedAt,omitempty"`
	Error     string       `json:"error,omitempty"`
	// DeferredDeletes is how many delete operations this run held
	// back instead of executing — either because the delete
	// switch was off (§20) or because the safety gate tripped
	// (§22, Agent runs: "删除已暂挂，等确认"). The files are
	// untouched; the count is also mirrored into Plan so it
	// survives the runs-table round trip (plan_json).
	DeferredDeletes int `json:"deferredDeletes,omitempty"`
}

// PlanSummary is the user-visible summary of a plan. The full item list
// lives in sync.Plan; this is what the history page reads.
type PlanSummary struct {
	ToUpload        int `json:"toUpload"`
	ToUpdate        int `json:"toUpdate"`
	ToDelete        int `json:"toDelete"`
	Conflicts       int `json:"conflicts"`
	FilteredOut     int `json:"filteredOut"`
	SameCount       int `json:"sameCount,omitempty"`       // identical files (v0.72.66: history synthesis read 相同 0 without it)
	DeferredDeletes int `json:"deferredDeletes,omitempty"` // deletes held back in this plan/run (§20/§22)
}

// RunItemAction is what the plan does with one file.
type RunItemAction string

const (
	ActionUpload   RunItemAction = "upload"
	ActionUpdate   RunItemAction = "update"
	ActionDelete   RunItemAction = "delete"
	ActionConflict RunItemAction = "conflict"
	ActionSkip     RunItemAction = "skip"
)

// RunItem is one line of a run's plan/result, kept forever so a mistaken
// delete can at least be traced to what was deleted and when.
type RunItem struct {
	RunID  string        `json:"runId"`
	Path   string        `json:"path"`
	Action RunItemAction `json:"action"`
	Size   int64         `json:"size"`
	Note   string        `json:"note,omitempty"`
	Done   bool          `json:"done"`
	Error  string        `json:"error,omitempty"`
}
