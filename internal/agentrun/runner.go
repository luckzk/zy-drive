// SPDX-License-Identifier: MPL-2.0
// Package agentrun is the Agent-side job runner: it turns stored
// sync jobs into executions on a schedule, records every run, and
// reports back to the desktop. It is deliberately separate from
// internal/app (the desktop's App) and internal/agentapi (the HTTP
// server): the runner owns the schedule, the run records and the
// retry discipline, and nothing else.
//
// Self-hosted model (docs/monetization.md): the Agent runs on the
// customer's own server. There is no central scheduler, no account
// system, no push channel — the desktop pushes job configs, the
// user imports credentials via an encrypted bundle, and the Agent
// runs on its own clock. "通知" in this version means the run
// record itself: the desktop reads it back over /api/jobs/:id/runs
// (and live over SSE), so a failed scheduled run is visible there,
// never silently dropped.
package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/storage"
	syncengine "github.com/luckzk/zy-drive/internal/sync"
)

// retryDelay is the single retry after a failed scheduled run:
// transient errors (network blip, cloud 5xx) often clear on their
// own. Exactly one retry, then the failure stands in the run record
// until a human looks at it.
const retryDelay = 10 * time.Minute

// shouldRetry decides whether a failed run earns the single
// 10-minute retry (plan §3.5 G12, scheme (a)): never for a retry
// itself, never for a non-retryable error — a quota-exhausted
// upload, for example, can only fail again 10 minutes later
// (the quota resets tomorrow), and retrying would burn the same
// quota a second time. Everything else retries once.
func shouldRetry(err error, retryable bool, isRetry bool) bool {
	return retryable && !isRetry && !storage.IsNonRetryable(err)
}

// deleteWaitTimeout bounds how long DeleteJob waits for a running
// instance to finish before giving up and deleting around it
// (mounts are then kept — see DeleteJob). A big library's Preview
// alone can take minutes, so this is generous on purpose. A var,
// not a const, so tests can shorten it.
var deleteWaitTimeout = 10 * time.Minute

// Runner executes jobs stored in the Agent's database.
type Runner struct {
	app     *app.App
	db      *cache.DB
	sched   *scheduler.Scheduler
	publish func(jobID string, ev agentapi.Event)
	logf    func(format string, args ...any)

	// configDir is the Agent's config directory; bundles archive
	// under <configDir>/bundles/ (v0.24.0). Empty means "no
	// archiving" (tests / in-process use).
	configDir string

	mu      sync.Mutex
	running map[string]bool
	retries map[string]*time.Timer
	// deleting marks jobs whose DeleteJob is in progress (set
	// before the scheduler is touched, cleared when the delete
	// returns). A run that fails while its job is being deleted
	// must not write a run record, mark the job, or arm a retry
	// for a job that no longer exists (#9).
	deleting map[string]bool
	// progress holds one live entry per running job (v0.44.0),
	// guarded by mu; entries are created when executeJob starts
	// and dropped when it ends. Keyed by job ID: the sync
	// runner's hooks report by job (runJob creates its own run
	// internally, so the Agent runner never learns that run ID),
	// and two runs of one job cannot overlap (see running).
	progress map[string]*liveProgress
	// continuous is the Agent's 持续同步 watcher set (v0.72.57),
	// created lazily on first reconcile.
	continuous *app.ContinuousWatcher
}

// liveProgress is one run's in-memory progress (v0.44.0). Done
// counts finished plan items; Total is the plan size (0 while
// the plan is still being generated); Current is the most
// recently started file. Bytes (v0.48.0): bytesDone is the bytes
// read from the source so far, totalBytes the planned transfer
// volume (0 while the plan is still being generated).
type liveProgress struct {
	runID      string
	startedAt  time.Time
	endedAt    time.Time
	done       int
	total      int
	current    string
	bytesDone  int64
	totalBytes int64
	// v0.72.35 task detail, mirroring the desktop's
	// localLiveProgress: phase + scan/compare counts +
	// per-item outcomes + the timestamped log stream (tail
	// runLogCap lines). finished keeps the entry readable
	// after the run ends until the next run replaces it;
	// Progress reports Running = !finished.
	phase       string
	finished    bool
	srcDirs     int
	srcFiles    int
	dstDirs     int
	dstFiles    int
	toUpload    int
	toUpdate    int
	toDelete    int
	sameCount   int
	filteredOut int
	succeeded   int
	// Per-action successes (v0.72.64), mirroring
	// JobProgress.Upload/Update/DeleteSucceeded.
	uploadSucceeded int
	updateSucceeded int
	deleteSucceeded int
	// Deferred deletes / conflicts (v0.72.65), mirroring
	// JobProgress.DeferredDeletes / Conflicts.
	deferredDeletes int
	conflicts       int
	failed          int
	lastError       string
	currentSize     int64
	hasDeletes      bool
	gateTriggered   bool
	gateReason      string
	log             []agentapi.RunLogEntry
	logTruncated    int
	// v0.72.37 panel extras, mirroring localLiveProgress.
	currentBytes int64
	failedItems  []agentapi.FailedItem
	lastPersist  time.Time
	itemBytes    map[string]int64
	sampler      agentapi.SpeedSampler
	phases       agentapi.PhaseCounters
	queue        agentapi.QueueTracker
	prevRun      *agentapi.PrevRunSummary
	// v0.72.49 resume accounting, mirroring JobProgress.
	resumed            bool
	resumeNote         string
	snapshotAgeMinutes int
	priorSucceeded     int
	priorBytesDone     int64
	priorElapsedSecs   int64
	gate               *syncengine.PauseGate
	cancel             context.CancelFunc
}

const runLogCap = 1000

// New returns a Runner. The scheduler must already be started by
// the caller (cmd/agent); RegisterJobs wires the stored jobs into it.
func New(a *app.App, db *cache.DB, sched *scheduler.Scheduler) *Runner {
	return &Runner{
		app: a, db: db, sched: sched,
		running:  map[string]bool{},
		retries:  map[string]*time.Timer{},
		deleting: map[string]bool{},
		progress: map[string]*liveProgress{},
		logf:     log.Printf,
	}
}

// SetPublish installs the SSE broadcaster (usually Server.Publish).
func (r *Runner) SetPublish(fn func(jobID string, ev agentapi.Event)) {
	r.publish = fn
}

// SetLogger replaces the default log.Printf (tests).
func (r *Runner) SetLogger(fn func(format string, args ...any)) {
	if fn != nil {
		r.logf = fn
	}
}

func (r *Runner) emit(jobID string, ev agentapi.Event) {
	if r.publish != nil {
		r.publish(jobID, ev)
	}
}

// RegisterJobs loads the stored jobs and registers every enabled,
// scheduled one with the scheduler. Call once at startup, after
// the scheduler starts. Jobs with an invalid schedule are skipped
// with a log line (they stay stored; fixing the schedule via the
// desktop re-registers them).
func (r *Runner) RegisterJobs() error {
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		r.JobUpserted(*j)
	}
	return nil
}

// JobUpserted (re)registers one job: enabled + scheduled jobs get
// a scheduler entry; manual or disabled jobs are removed from it.
// It also refreshes the stored NextRunAt.
func (r *Runner) JobUpserted(job domain.SyncJob) {
	r.reconcileContinuous()
	// 持续同步与定时互斥（v0.72.59）：持续开着时不注册定时
	// 调度（已存 schedule 保留，关掉持续同步后重新注册恢复）。
	if !job.Enabled || job.Schedule == "" || job.Continuous {
		r.sched.Remove(job.ID)
		r.updateNextRun(job.ID, nil)
		return
	}
	if err := scheduler.ValidateSchedule(job.Schedule); err != nil {
		r.logf("agentrun: job %q (%s) has an invalid schedule, not registered: %v", job.Name, job.ID, err)
		r.sched.Remove(job.ID)
		return
	}
	next, err := scheduler.NextRun(job.Schedule, time.Now())
	if err != nil {
		r.logf("agentrun: job %q: %v", job.Name, err)
		return
	}
	r.updateNextRun(job.ID, &next)
	j := job
	r.sched.Add(&scheduler.Job{
		ID:       j.ID,
		Schedule: j.Schedule,
		Run: func(ctx context.Context) {
			r.executeJob(ctx, j, "", false)
		},
	})
}

// JobDeleted removes a job from the scheduler and cancels any
// pending retry timer for it.
func (r *Runner) JobDeleted(jobID string) {
	defer r.reconcileContinuous()
	r.sched.Remove(jobID)
	r.mu.Lock()
	if t, ok := r.retries[jobID]; ok {
		t.Stop()
		delete(r.retries, jobID)
	}
	r.mu.Unlock()
}

// reconcileContinuous (v0.72.57) matches the Agent's 持续同步
// watchers to the stored jobs: continuous jobs whose source
// exposes a change cursor get a watcher that auto-runs
// incremental rounds in batches; turning the switch off (or
// pausing/deleting the job) stops it — the manual stop.
func (r *Runner) reconcileContinuous() {
	r.mu.Lock()
	if r.continuous == nil {
		r.continuous = app.NewContinuousWatcher(r.app,
			func(job *domain.SyncJob, incremental bool) error {
				if r.isRunning(job.ID) {
					return fmt.Errorf("agentrun: 任务 %q 正在运行", job.Name)
				}
				go r.executeJobMode(context.Background(), *job, "", false, false, incremental)
				return nil
			},
			func(jobID string) bool { return r.isRunning(jobID) })
	}
	w := r.continuous
	r.mu.Unlock()
	if r.db == nil {
		return
	}
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return
	}
	w.Reconcile(jobs)
}

// markDeleting records that a DeleteJob is in progress for jobID;
// unmarkDeleting clears it (DeleteJob defers the clear). While
// the flag is set, a failing or finishing run writes nothing for
// the job (#9) and no new retry is armed.
func (r *Runner) markDeleting(jobID string) {
	r.mu.Lock()
	r.deleting[jobID] = true
	r.mu.Unlock()
}

func (r *Runner) unmarkDeleting(jobID string) {
	r.mu.Lock()
	delete(r.deleting, jobID)
	r.mu.Unlock()
}

func (r *Runner) isDeleting(jobID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deleting[jobID]
}

// RunningJobCount / IsJobRunning implement
// agentapi.JobStateReporter (v0.72.70 Dashboard + update guard).
func (r *Runner) RunningJobCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, running := range r.running {
		if running {
			n++
		}
	}
	return n
}

func (r *Runner) IsJobRunning(jobID string) bool { return r.isRunning(jobID) }

func (r *Runner) isRunning(jobID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[jobID]
}

// RecordSyncProgress is the App.SyncProgressHook (wired in
// cmd/agent): per-file progress from the sync runner, called
// with the job ID, the phase ("start"/"done") and the item path.
// A job with no live progress entry (its run already ended) is
// ignored.
func (r *Runner) RecordSyncProgress(jobID, phase, path string, size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	if phase == "start" {
		p.current = path
		p.currentSize = size
		p.queue.MarkStarted(path)
		if p.itemBytes == nil {
			p.itemBytes = map[string]int64{}
		}
		p.itemBytes[path] = 0
		p.currentBytes = 0
		return
	}
	p.done++
	p.current = path
	p.currentSize = size
	p.currentBytes = p.itemBytes[path]
}

// RecordSyncItemBytes is the App.SyncItemBytesHook (v0.72.37):
// per-file moved bytes for the current file's percentage.
func (r *Runner) RecordSyncItemBytes(jobID, path string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	if p.itemBytes == nil {
		p.itemBytes = map[string]int64{}
	}
	p.itemBytes[path] += n
	if p.current == path {
		p.currentBytes = p.itemBytes[path]
	}
}

// ControlJob applies a panel control action (pause/resume/
// cancel, v0.72.37) to a running Agent job.
func (r *Runner) ControlJob(jobID, action string) error {
	r.mu.Lock()
	p, ok := r.progress[jobID]
	var gate *syncengine.PauseGate
	var cancel context.CancelFunc
	if ok && !p.finished {
		gate, cancel = p.gate, p.cancel
	}
	r.mu.Unlock()
	if gate == nil {
		return fmt.Errorf("agentrun: 任务没有在运行，无法%s", map[string]string{"pause": "暂停", "resume": "恢复", "cancel": "取消"}[action])
	}
	switch action {
	case "pause":
		gate.SetPaused(true)
		r.appendLog(jobID, "已暂停（点恢复继续）")
	case "resume":
		gate.SetPaused(false)
		r.appendLog(jobID, "已恢复运行")
	case "cancel":
		if cancel != nil {
			cancel()
		}
		gate.SetPaused(false)
		r.appendLog(jobID, "正在取消…")
	default:
		return fmt.Errorf("agentrun: unknown control action %q", action)
	}
	return nil
}

// RecordSyncLog is the App.SyncLogHook (wired in cmd/agent,
// v0.72.35): one per-step log line from runJob (item
// start/result, folder creation). Same ignore rule as
// RecordSyncProgress.
func (r *Runner) RecordSyncLog(jobID, text string) {
	r.appendLog(jobID, text)
}

// RecordSyncResult is the App.SyncResultHook (v0.72.35): counts
// succeeded/failed items and keeps the most recent error.
func (r *Runner) RecordSyncResult(jobID string, item syncengine.PlanItem, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	if err != nil {
		p.failed++
		p.lastError = err.Error()
		p.failedItems = append(p.failedItems, agentapi.FailedItem{Path: item.Path, Action: string(item.Action), Error: err.Error()})
		if len(p.failedItems) > 200 {
			p.failedItems = append([]agentapi.FailedItem(nil), p.failedItems[len(p.failedItems)-200:]...)
		}
	} else {
		p.succeeded++
		switch item.Action {
		case domain.ActionUpload:
			p.uploadSucceeded++
		case domain.ActionUpdate:
			p.updateSucceeded++
		case domain.ActionDelete:
			p.deleteSucceeded++
		}
	}
}

// appendLog adds one timestamped line, keeping the tail
// runLogCap lines; the dropped count is reported, not hidden.
func (r *Runner) appendLog(jobID, text string) {
	r.mu.Lock()
	p, ok := r.progress[jobID]
	if !ok {
		r.mu.Unlock()
		return
	}
	p.log = append(p.log, agentapi.RunLogEntry{At: time.Now().UTC(), Text: text})
	if len(p.log) > runLogCap {
		drop := len(p.log) - runLogCap
		p.log = append([]agentapi.RunLogEntry(nil), p.log[drop:]...)
		p.logTruncated += drop
	}
	r.mu.Unlock()
	r.persistDetail(jobID, false)
}

// persistDetail writes the run's panel detail to the Agent DB
// (v0.72.39), throttled unless force — same rule as desktop.
func (r *Runner) persistDetail(jobID string, force bool) {
	if r.db == nil {
		return
	}
	r.mu.Lock()
	p, ok := r.progress[jobID]
	if !ok || p.runID == "" {
		r.mu.Unlock()
		return
	}
	if !force && time.Since(p.lastPersist) < 2*time.Second {
		r.mu.Unlock()
		return
	}
	p.lastPersist = time.Now()
	snap, _ := r.progressSnapshotLocked(jobID)
	r.mu.Unlock()
	if b, err := json.Marshal(snap); err == nil {
		_ = r.db.SaveRunDetail(snap.RunID, jobID, string(b))
	}
}

func (r *Runner) setPhase(jobID, phase string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.progress[jobID]; ok {
		p.phase = phase
	}
}

// RecordSyncBytes is the App.SyncBytesHook (wired in cmd/agent):
// bytes read from the source by the sync runner's copy pipe,
// chunk by chunk (v0.48.0). Same ignore rule as
// RecordSyncProgress: no live entry, no accounting.
func (r *Runner) RecordSyncBytes(jobID string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	p.bytesDone += n
	if p.phases.TransferStart.IsZero() {
		p.phases.TransferStart = time.Now()
	}
	p.sampler.RecordPhases(time.Now(), p.bytesDone, p.phases.Down, p.phases.Up)
}

// RecordSyncPhaseBytes is the App.SyncPhaseBytesHook: per-side
// download/upload bytes for the split rates + backlog.
func (r *Runner) RecordSyncPhaseBytes(jobID, phase string, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	p.phases.Add(phase, n, time.Now())
	p.sampler.RecordPhases(time.Now(), p.bytesDone, p.phases.Down, p.phases.Up)
}

// RecordSyncPhaseSeed is the App.SyncPhaseSeedHook: resume
// seed bytes for the split counters.
func (r *Runner) RecordSyncPhaseSeed(jobID string, down, up int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	p.phases.AddSeed(down, up, time.Now())
}

// Progress reports a job's live progress for GET
// /api/jobs/:id/progress (v0.44.0). With no entry it reports
// Running=false and everything else empty; a just-finished
// run's entry stays (Running=false, phase/log/counts intact,
// v0.72.35) until the next run replaces it — durable history
// is /runs.
// A run row left behind by a crashed Agent still says "running"
// in the history (by design — see cache.SaveRun), but it never
// shows up here, so a dead run can never wedge the desktop's
// "立即同步" button into a permanent disabled state.
// fillRunStamps stamps last-run / last-success from the run
// records (v0.72.61), the truth behind the desktop list's
// 上次成功 line.
func (r *Runner) fillRunStamps(p *agentapi.JobProgress, jobID string) {
	if r.db == nil {
		return
	}
	last, ok, success, err := r.db.RunStamps(jobID)
	if err != nil {
		return
	}
	p.LastRunAt, p.LastRunOK, p.LastSuccessAt = last, ok, success
}

func (r *Runner) Progress(ctx context.Context, jobID string) (agentapi.JobProgress, error) {
	r.mu.Lock()
	if p, ok := r.progressSnapshotLocked(jobID); ok {
		r.mu.Unlock()
		r.fillContinuous(&p, jobID)
		r.fillRunStamps(&p, jobID)
		return p, nil
	}
	r.mu.Unlock()
	// No live entry (Agent restarted / never ran this life):
	// serve the persisted last-run detail so the resident
	// panel still shows it (v0.72.39).
	if r.db != nil {
		if raw, found, err := r.db.LatestRunDetail(jobID); err == nil && found {
			var p agentapi.JobProgress
			if json.Unmarshal([]byte(raw), &p) == nil {
				p.Running = false
				// The detail was persisted mid-run; if that run
				// has since ended (Agent restart → interrupted),
				// the run record wins over the stale live phase
				// and zero EndedAt (v0.72.42).
				if run, ok, err := r.db.GetRun(p.RunID); err == nil && ok {
					p.ReconcileWithRun(run)
				}
				r.fillContinuous(&p, jobID)
				r.fillRunStamps(&p, jobID)
				return p, nil
			}
		}
	}
	p := agentapi.JobProgress{JobID: jobID}
	r.fillContinuous(&p, jobID)
	r.fillRunStamps(&p, jobID)
	return p, nil
}

// fillContinuous stamps the 持续同步 panel fields from the
// stored job + watcher state (v0.72.57).
func (r *Runner) fillContinuous(p *agentapi.JobProgress, jobID string) {
	if r.db == nil {
		return
	}
	job, err := r.db.GetSyncJob(jobID)
	if err != nil || job == nil {
		return
	}
	r.mu.Lock()
	w := r.continuous
	r.mu.Unlock()
	r.app.ContinuousStatus(p, job, w != nil && w.Watching(jobID))
}

func (r *Runner) progressSnapshotLocked(jobID string) (agentapi.JobProgress, bool) {
	p, ok := r.progress[jobID]
	if !ok {
		return agentapi.JobProgress{}, false
	}
	logCopy := make([]agentapi.RunLogEntry, len(p.log))
	copy(logCopy, p.log)
	queue, queueRemaining := p.queue.Upcoming(5)
	paused := p.gate != nil && p.gate.Paused() && !p.finished
	prog := agentapi.JobProgress{
		JobID: jobID, Running: !p.finished, RunID: p.runID, StartedAt: p.startedAt, EndedAt: p.endedAt,
		Done: p.done, Total: p.total, Current: p.current,
		BytesDone: p.bytesDone, TotalBytes: p.totalBytes,
		SpeedBps: agentapi.AverageSpeedBps(p.bytesDone, func() time.Duration {
			if !p.endedAt.IsZero() {
				return p.endedAt.Sub(p.startedAt)
			}
			return time.Since(p.startedAt)
		}()),
		Phase:           p.phase,
		SrcDirs:         p.srcDirs,
		SrcFiles:        p.srcFiles,
		DstDirs:         p.dstDirs,
		DstFiles:        p.dstFiles,
		ToUpload:        p.toUpload,
		ToUpdate:        p.toUpdate,
		ToDelete:        p.toDelete,
		UploadSucceeded: p.uploadSucceeded,
		UpdateSucceeded: p.updateSucceeded,
		DeleteSucceeded: p.deleteSucceeded,
		DeferredDeletes: p.deferredDeletes,
		Conflicts:       p.conflicts,
		SameCount:       p.sameCount,
		FilteredOut:     p.filteredOut,
		Succeeded:       p.succeeded,
		Failed:          p.failed,
		LastError:       p.lastError,
		CurrentSize:     p.currentSize,
		HasDeletes:      p.hasDeletes,
		GateTriggered:   p.gateTriggered,
		GateReason:      p.gateReason,
		Log:             logCopy,
		LogTruncated:    p.logTruncated,
		Paused:          paused,
		CurrentBytes:    p.currentBytes,
		SpeedSamples:    p.sampler.Samples(),
		Queue:           queue,
		QueueRemaining:  queueRemaining,
		PrevRun:         p.prevRun,
		FailedItems:     append([]agentapi.FailedItem(nil), p.failedItems...),
		Skipped:         p.sameCount + p.filteredOut + p.deferredDeletes, // v0.72.66: deferred deletes are skipped items too
		Resumed:         p.resumed, ResumeNote: p.resumeNote,
		SnapshotAgeMinutes: p.snapshotAgeMinutes,
		PriorSucceeded:     p.priorSucceeded, PriorBytesDone: p.priorBytesDone,
		PriorElapsedSecs: p.priorElapsedSecs,
	}
	p.phases.Fill(&prog, &p.sampler, p.finished, time.Now())
	return prog, true
}

// jobGone reports whether the job row is already gone from the
// database (or the job is being deleted): a run that ends after
// its job was deleted must not write run records, mark the job,
// or arm a retry for a job that no longer exists (#9). A database
// error is treated as "gone" — a write would fail anyway, and
// writing a record for a deleted job is the worse outcome.
func (r *Runner) jobGone(jobID string) bool {
	if r.isDeleting(jobID) {
		return true
	}
	_, err := r.db.GetSyncJob(jobID)
	return err != nil
}

// waitForJobIdle waits for a running instance of jobID to finish,
// polling the running flag. It reports whether the job became
// idle within deleteWaitTimeout; a timed-out wait means the caller
// must delete around the run (keeping the mounts it uses) instead
// of interrupting it (#9).
func (r *Runner) waitForJobIdle(jobID string) bool {
	deadline := time.Now().Add(deleteWaitTimeout)
	for {
		if !r.isRunning(jobID) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// RunNow starts an immediate run (async) and returns its run id.
// A second run while one is already executing is refused: two
// runners on the same job would copy the same files twice.
func (r *Runner) RunNow(ctx context.Context, jobID string) (string, error) {
	job, err := r.loadJob(jobID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	if r.running[jobID] {
		r.mu.Unlock()
		return "", fmt.Errorf("agentrun: 任务 %q 正在运行，请等它跑完", job.Name)
	}
	r.mu.Unlock()
	runID := fmt.Sprintf("run-%d", time.Now().UnixNano())
	go r.executeJob(context.Background(), job, runID, false)
	return runID, nil
}

func (r *Runner) loadJob(jobID string) (domain.SyncJob, error) {
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return domain.SyncJob{}, err
	}
	for _, j := range jobs {
		if j.ID == jobID {
			return *j, nil
		}
	}
	return domain.SyncJob{}, fmt.Errorf("agentrun: unknown job %q", jobID)
}

func (r *Runner) executeJob(ctx context.Context, job domain.SyncJob, runID string, isRetry bool) {
	r.executeJobMode(ctx, job, runID, isRetry, false, false)
}

// RunNowIncremental starts 增量同步 (v0.72.51): only what
// changed on the source since the last completed round.
func (r *Runner) RunNowIncremental(ctx context.Context, jobID string) (string, error) {
	job, err := r.loadJob(jobID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	if r.running[jobID] {
		r.mu.Unlock()
		return "", fmt.Errorf("agentrun: 任务 %q 正在运行，请等它跑完", job.Name)
	}
	r.mu.Unlock()
	runID := fmt.Sprintf("run-%d", time.Now().UnixNano())
	go r.executeJobMode(context.Background(), job, runID, false, false, true)
	return runID, nil
}

// ResumeInterruptedJobs auto-resumes, once at Agent startup,
// every enabled job in onlyJobIDs — the jobs THIS restart
// interrupted, as reported by MarkInterruptedRuns (v0.72.42,
// scoped v0.72.46): the user no longer has to notice and click
// 立即同步 after an Agent update, and a job interrupted long ago
// and left alone since is never surprise-started by a later
// restart that interrupted nothing.
// The resumed run goes through PlanForRun like any start, so a
// fresh scan snapshot is reused and completed items are skipped.
// A manually cancelled run is RunCancelled, not interrupted, and
// is never resumed; a paused (disabled) job is left alone too.
// Returns how many jobs were resumed.
func (r *Runner) ResumeInterruptedJobs(onlyJobIDs []string) int {
	if len(onlyJobIDs) == 0 {
		return 0
	}
	only := make(map[string]bool, len(onlyJobIDs))
	for _, id := range onlyJobIDs {
		only[id] = true
	}
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		r.logf("agentrun: resume interrupted: %v", err)
		return 0
	}
	resumed := 0
	for _, j := range jobs {
		if !j.Enabled || !only[j.ID] {
			continue
		}
		runs, err := r.db.ListRuns(j.ID, 1)
		if err != nil || len(runs) == 0 || runs[0].Status != domain.RunInterrupted {
			continue
		}
		if r.isRunning(j.ID) || r.isDeleting(j.ID) {
			continue
		}
		r.logf("agentrun: job %q was interrupted by the Agent restart, resuming automatically", j.Name)
		resumed++
		job := *j
		go r.executeJobMode(context.Background(), job, "", false, true, false)
	}
	return resumed
}

// executeJobMode runs one job end to end: preview, delete guard,
// run, record, notify. runID "" means "assign one now"
// (scheduled runs). isRetry suppresses the automatic retry (one
// retry only). resumed marks an auto-resume after an Agent
// restart (log line only; execution is identical).
func (r *Runner) executeJobMode(ctx context.Context, job domain.SyncJob, runID string, isRetry, resumed, incremental bool) {
	// Re-load: the stored job may have changed since scheduling.
	fresh, err := r.loadJob(job.ID)
	if err != nil {
		r.logf("agentrun: job %s vanished before its run: %v", job.ID, err)
		return
	}
	job = fresh
	r.mu.Lock()
	if r.running[job.ID] {
		r.mu.Unlock()
		r.logf("agentrun: job %q is already running, skipping this trigger", job.Name)
		return
	}
	r.running[job.ID] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, job.ID)
		r.mu.Unlock()
	}()

	// Panel pause/cancel (v0.72.37): the task context + gate
	// are registered with the App so scan gating and the
	// engine share the switch the control endpoint flips.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	gate := syncengine.NewPauseGate()
	unregister := r.app.RegisterJobControl(ctx, job.ID, gate, cancel)
	defer unregister()

	if runID == "" {
		runID = fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	run := &domain.Run{
		ID: runID, JobID: job.ID, Status: domain.RunRunning,
		StartedAt: time.Now().UTC(),
	}
	// Live progress (v0.44.0): created before the run row is
	// saved, so the desktop's progress poll sees the run from
	// the very start — including the plan-generation window,
	// when Total is still 0. Since v0.72.35 the entry carries
	// the phase/counts/log detail and is kept (finished) after
	// the run ends until the next run replaces it, like the
	// desktop's local entry.
	r.mu.Lock()
	r.progress[job.ID] = &liveProgress{runID: runID, startedAt: run.StartedAt, phase: "scanning", prevRun: r.app.PrevRunSummary(job.ID), gate: gate, cancel: cancel, resumed: resumed}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if p, ok := r.progress[job.ID]; ok && p.runID == runID {
			p.finished = true
			if p.endedAt.IsZero() {
				p.endedAt = time.Now().UTC()
			}
			p.gateTriggered = false
		}
		r.mu.Unlock()
		r.persistDetail(job.ID, true)
	}()
	if incremental {
		r.appendLog(job.ID, fmt.Sprintf("增量同步开始：%s（只同步上一轮完成之后源端的新变化）", job.Name))
	} else if resumed {
		r.appendLog(job.ID, fmt.Sprintf("任务开始：%s（Agent 重启后自动恢复上次中断的同步）", job.Name))
	} else {
		r.appendLog(job.ID, fmt.Sprintf("任务开始：%s（Agent）", job.Name))
	}
	_ = r.db.SaveRun(run)
	r.emit(job.ID, agentapi.Event{Type: "plan", RunID: runID, Message: "开始执行"})
	fail := func(err error, retryable bool) {
		cancelled := errors.Is(err, context.Canceled) || ctx.Err() != nil
		r.mu.Lock()
		if p, ok := r.progress[job.ID]; ok {
			if cancelled {
				p.phase = "cancelled"
			} else {
				p.phase = "failed"
				p.lastError = err.Error()
			}
		}
		r.mu.Unlock()
		if cancelled {
			r.appendLog(job.ID, "已取消（已传完的文件保留，下次同步接着来）")
			r.app.SetSnapshotOutcome(job.ID, "cancelled")
			retryable = false
		} else {
			r.appendLog(job.ID, fmt.Sprintf("同步失败：%v", err))
			r.app.SetSnapshotOutcome(job.ID, "failed")
		}
		// The job was deleted while this run was in flight (#9):
		// DeleteJob already removed (or is about to remove) the
		// run records, so writing a failure record here would
		// leave an orphan row — and arming a retry for a deleted
		// job would resurrect its schedule. Write nothing.
		if r.jobGone(job.ID) {
			r.logf("agentrun: job %q failed after it was deleted, not recording: %v", job.Name, err)
			return
		}
		now := time.Now().UTC()
		if cancelled {
			// Manual cancel is its own terminal state — never
			// auto-resumed after a restart (v0.72.42).
			run.Status = domain.RunCancelled
		} else {
			run.Status = domain.RunFailed
		}
		run.Error = err.Error()
		run.EndedAt = &now
		_ = r.db.SaveRun(run)
		r.markJobRun(job, false)
		r.emit(job.ID, agentapi.Event{Type: "error", RunID: runID, Message: err.Error()})
		r.logf("agentrun: job %q failed: %v", job.Name, err)
		if shouldRetry(err, retryable, isRetry) {
			r.scheduleRetry(job)
		}
	}
	comparingLogged := false
	plan, err := r.app.PlanForRunMode(ctx, &job, func(phase string, dirs, files int, folder string) {
		r.mu.Lock()
		if p, ok := r.progress[job.ID]; ok {
			switch phase {
			case "scanning-src":
				p.phase = "scanning"
				p.srcDirs, p.srcFiles = dirs, files
			case "scanning-dst":
				p.phase = "scanning"
				p.dstDirs, p.dstFiles = dirs, files
			case "comparing":
				p.phase = "comparing"
			}
		}
		r.mu.Unlock()
		if folder != "" {
			side := "源端"
			if phase == "scanning-dst" {
				side = "目标端"
			}
			r.appendLog(job.ID, fmt.Sprintf("扫描%s文件夹 %s", side, folder))
		}
		if phase == "comparing" && !comparingLogged {
			comparingLogged = true
			r.mu.Lock()
			var sd, sf, dd, df int
			if p, ok := r.progress[job.ID]; ok {
				sd, sf, dd, df = p.srcDirs, p.srcFiles, p.dstDirs, p.dstFiles
			}
			r.mu.Unlock()
			r.appendLog(job.ID, fmt.Sprintf("扫描完成：源端 %d 个文件夹 / %d 个文件 · 目标端 %d 个文件夹 / %d 个文件，开始比对…", sd, sf, dd, df))
		}
	}, func(text string) { r.appendLog(job.ID, text) }, incremental)
	if err != nil {
		fail(fmt.Errorf("生成同步计划失败：%w", err), true)
		return
	}
	summary := plan.Summary()
	run.Plan = &summary
	r.mu.Lock()
	if p, ok := r.progress[job.ID]; ok {
		p.toUpload, p.toUpdate, p.toDelete = summary.ToUpload, summary.ToUpdate, summary.ToDelete
		p.deferredDeletes, p.conflicts = summary.DeferredDeletes, summary.Conflicts
		p.sameCount, p.filteredOut = plan.SameCount, plan.FilteredOut
		p.hasDeletes = plan.HasDeletes
		p.gateTriggered = plan.GateTriggered
		p.gateReason = plan.GateReason
		// Resume accounting (v0.72.49): scan counts come from
		// the reused snapshot (no rescan ran, so the scan
		// callbacks never fired and the counts would read 0),
		// and prior segments' successes/bytes/elapsed ride
		// along for the panel's cumulative figures.
		if plan.Resume != nil {
			p.srcDirs, p.srcFiles = plan.Resume.SrcDirs, plan.Resume.SrcFiles
			p.dstDirs, p.dstFiles = plan.Resume.DstDirs, plan.Resume.DstFiles
			p.snapshotAgeMinutes = plan.Resume.SnapshotAgeMinutes
			p.priorSucceeded = plan.Resume.PriorDone
			p.priorBytesDone = plan.Resume.PriorBytes
			p.priorElapsedSecs = plan.Resume.PriorElapsedSecs
		}
		p.resumeNote = app.ResumeNoteFor(plan, resumed)
		if plan.IncrementalNote != "" {
			p.resumeNote = plan.IncrementalNote
		}
	}
	r.mu.Unlock()
	r.appendLog(job.ID, fmt.Sprintf("比对完成：待上传 %d · 待更新 %d · 待删除 %d · 冲突 %d · 相同 %d · 已排除 %d · 暂挂删除 %d",
		summary.ToUpload, summary.ToUpdate, summary.ToDelete, summary.Conflicts, plan.SameCount, plan.FilteredOut, plan.DeferredDeleteCount))
	// Delete handling for unattended runs (§20/§22, changed in
	// v0.20.0 — the old code failed the whole run here):
	//   - Switch off: PreviewJob already stripped the deletes
	//     (plan.DeletesDeferred, DeferredDeleteCount) — the run
	//     below executes the non-delete part and completes.
	//   - Switch on + gate NOT tripped: the deletes are small
	//     enough to flow; the whole plan runs, deletes included.
	//   - Switch on + gate tripped: strip the deletes, run only
	//     the non-delete part, and record the deletes as
	//     "已暂挂，等确认" — never fail the run, never delete
	//     unattended, never silently drop the deletes either.
	// Either way the run record carries DeferredDeletes so the
	// desktop history shows what was held back.
	deferred := plan.DeferredDeleteCount
	// Recompute the gate here from the live policy — the plan
	// was previewed moments ago, but the thresholds could have
	// changed since; the runner never trusts a stored flag.
	if plan.HasDeletes {
		pol := r.app.DeletePolicyFor(&job)
		if tripped, reason := pol.GateTripped(plan.CountDeletes(), plan.TargetFileCount); tripped {
			plan.GateTriggered = true
			plan.GateReason = reason
		}
	}
	if plan.HasDeletes && plan.GateTriggered {
		deferred += plan.DeleteCount
		plan = plan.WithoutDeletes()
		// Held deletes are 暂挂, not 待删除 (v0.72.65): the
		// panel kept counting them as pending through the
		// finished run because toDelete was set pre-strip.
		r.mu.Lock()
		if p, ok := r.progress[job.ID]; ok {
			p.toDelete = 0
			p.deferredDeletes = plan.DeferredDeleteCount
			p.hasDeletes = false
		}
		r.mu.Unlock()
		r.appendLog(job.ID, fmt.Sprintf("删除安全闸触发（%s），%d 个删除已暂挂等确认，本次只同步非删除部分", plan.GateReason, plan.DeferredDeleteCount))
		r.logf("agentrun: job %q: %s — 删除已暂挂，等确认，本次只同步非删除部分", job.Name, plan.GateReason)
		r.emit(job.ID, agentapi.Event{Type: "plan", RunID: runID, Message: fmt.Sprintf("删除安全闸已触发（%s），删除已暂挂，等确认", plan.GateReason)})
	}
	run.DeferredDeletes = deferred
	if deferred > 0 {
		summary.DeferredDeletes = deferred
		run.Plan = &summary
	}
	items := planItems(runID, plan)
	// The plan is ready: the total is now known.
	r.setPhase(job.ID, "transferring")
	if len(items) == 0 {
		r.appendLog(job.ID, "两边已经一致，没有要同步的内容")
	} else {
		r.appendLog(job.ID, fmt.Sprintf("开始传输：共 %d 项", len(items)))
	}
	r.mu.Lock()
	if p, ok := r.progress[job.ID]; ok {
		p.total = len(items)
		p.totalBytes = plan.TotalCopyBytes()
		p.queue.Set(app.QueueItemsFromPlan(plan))
	}
	r.mu.Unlock()
	_ = r.db.SaveRunItems(runID, items)
	executed, err := r.app.RunJobAsAgent(ctx, &job, plan)
	if err != nil {
		fail(fmt.Errorf("执行同步失败：%w", err), true)
		return
	}
	// The job was deleted while this run was in flight (#9, the
	// wait timed out in DeleteJob): the run's rows are already
	// gone with the job, so do not write them back.
	if r.jobGone(job.ID) {
		r.logf("agentrun: job %q completed after it was deleted, not recording", job.Name)
		return
	}
	now := time.Now().UTC()
	executed.ID = runID
	executed.Status = domain.RunCompleted
	executed.EndedAt = &now
	// The engine counted its recheck-skipped deletes into
	// executed.DeferredDeletes (v0.72.53); the gate/switch
	// deferrals counted here are disjoint from those, so add
	// instead of overwriting the engine's number away.
	deferred += executed.DeferredDeletes
	executed.DeferredDeletes = deferred
	// Panel deferred count follows the run record (v0.72.66):
	// recheck-skipped deletes only existed in the record, so the
	// finished panel under-reported 暂挂 vs history.
	r.mu.Lock()
	if p, ok := r.progress[job.ID]; ok {
		p.deferredDeletes = deferred
	}
	r.mu.Unlock()
	if deferred > 0 {
		summary.DeferredDeletes = deferred
		run.Plan = &summary
	}
	executed.Plan = run.Plan
	// Mark the items done BEFORE the run is saved as completed:
	// a reader that sees "completed" must never still read
	// Done=false items (TestRunnerImmediateRun flaked on exactly
	// this ordering under load).
	for i := range items {
		items[i].Done = true
	}
	_ = r.db.SaveRunItems(runID, items)
	_ = r.db.SaveRun(executed)
	r.markJobRun(job, true)
	doneMsg := "已完成"
	if deferred > 0 {
		doneMsg = fmt.Sprintf("已完成（%d 个删除已暂挂，等确认）", deferred)
	}
	r.setPhase(job.ID, "done")
	r.appendLog(job.ID, "同步"+doneMsg)
	r.emit(job.ID, agentapi.Event{Type: "done", RunID: runID, Message: doneMsg, Total: int64(len(items))})
	r.logf("agentrun: job %q completed (%d items, %d deletes deferred)", job.Name, len(items), deferred)
}

// planItems converts a sync plan into persisted run items.
func planItems(runID string, plan *syncengine.Plan) []domain.RunItem {
	out := make([]domain.RunItem, 0, len(plan.Items))
	for _, it := range plan.Items {
		out = append(out, domain.RunItem{
			RunID: runID, Path: it.Path, Action: it.Action,
			Size: it.Size, Note: it.Note,
		})
	}
	return out
}

func (r *Runner) scheduleRetry(job domain.SyncJob) {
	// Never arm a retry for a job that is being deleted or is
	// already gone (#9): JobDeleted cancels the timer, but fail()
	// can run after that cancellation, when the run it belongs to
	// is still winding down.
	if r.jobGone(job.ID) {
		return
	}
	r.mu.Lock()
	if t, ok := r.retries[job.ID]; ok {
		t.Stop()
	}
	j := job
	r.retries[job.ID] = time.AfterFunc(retryDelay, func() {
		r.mu.Lock()
		delete(r.retries, j.ID)
		r.mu.Unlock()
		// The job may have been deleted during the 10-minute
		// wait: check again before running, so a deleted job
		// never fires its retry.
		if r.jobGone(j.ID) {
			r.logf("agentrun: job %q was deleted, skipping its scheduled retry", j.Name)
			return
		}
		r.logf("agentrun: job %q: retrying after failure (10 min later)", j.Name)
		r.executeJob(context.Background(), j, "", true)
	})
	r.mu.Unlock()
	r.logf("agentrun: job %q will retry once in 10 minutes", job.Name)
}

// markJobRun records the outcome on the stored job row. If the
// job was deleted mid-run, the row is gone and the write is
// skipped — SaveSyncJob is an upsert, so writing blindly would
// resurrect a deleted job. The check and the write are one
// conditional UPDATE (B5), so a DELETE landing between them
// cannot resurrect the row either.
func (r *Runner) markJobRun(job domain.SyncJob, ok bool) {
	now := time.Now().UTC()
	// Next run follows the schedule as stored NOW, not the
	// run-start snapshot: the schedule may have been edited and
	// pushed mid-run (v0.72.48).
	schedule := job.Schedule
	continuous := job.Continuous
	if cur, err := r.db.GetSyncJob(job.ID); err == nil && cur != nil {
		schedule = cur.Schedule
		continuous = cur.Continuous
	}
	if continuous {
		schedule = "" // 持续同步与定时互斥，不报下次定时运行
	}
	var nextRun *time.Time
	if next, err := scheduler.NextRun(schedule, now); err == nil && !next.IsZero() {
		nextRun = &next
	}
	// Stamp only the outcome columns. Writing the whole
	// run-start snapshot back reverted mid-run changes: a rename
	// pushed during the run went back to the old name, and a
	// pause flipped back to enabled (v0.72.48).
	_, _ = r.db.MarkSyncJobRun(job.ID, ok, nextRun)
}

func (r *Runner) updateNextRun(jobID string, next *time.Time) {
	// Column-only conditional update, same reason as markJobRun:
	// a whole-row write-back can revert a rename or pause that
	// landed after the row was read, and a blind upsert could
	// resurrect a deleted job (B5).
	_, _ = r.db.SetSyncJobNextRun(jobID, next)
}
