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
	done       int
	total      int
	current    string
	bytesDone  int64
	totalBytes int64
}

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
	if !job.Enabled || job.Schedule == "" {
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
	r.sched.Remove(jobID)
	r.mu.Lock()
	if t, ok := r.retries[jobID]; ok {
		t.Stop()
		delete(r.retries, jobID)
	}
	r.mu.Unlock()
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
func (r *Runner) RecordSyncProgress(jobID, phase, path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return
	}
	if phase == "start" {
		p.current = path
		return
	}
	p.done++
	p.current = path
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
}

// Progress reports a job's live progress for GET
// /api/jobs/:id/progress (v0.44.0). When nothing is running in
// this process it reports Running=false with everything else
// empty — the desktop reads finished runs from /runs instead.
// A run row left behind by a crashed Agent still says "running"
// in the history (by design — see cache.SaveRun), but it never
// shows up here, so a dead run can never wedge the desktop's
// "立即同步" button into a permanent disabled state.
func (r *Runner) Progress(ctx context.Context, jobID string) (agentapi.JobProgress, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.progress[jobID]
	if !ok {
		return agentapi.JobProgress{JobID: jobID}, nil
	}
	return agentapi.JobProgress{
		JobID: jobID, Running: true, RunID: p.runID, StartedAt: p.startedAt,
		Done: p.done, Total: p.total, Current: p.current,
		BytesDone: p.bytesDone, TotalBytes: p.totalBytes,
		SpeedBps: agentapi.AverageSpeedBps(p.bytesDone, time.Since(p.startedAt)),
	}, nil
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

// executeJob runs one job end to end: preview, delete guard, run,
// record, notify. runID "" means "assign one now" (scheduled runs).
// isRetry suppresses the automatic retry (one retry only).
func (r *Runner) executeJob(ctx context.Context, job domain.SyncJob, runID string, isRetry bool) {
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
	// when Total is still 0. Dropped when the run ends.
	r.mu.Lock()
	r.progress[job.ID] = &liveProgress{runID: runID, startedAt: run.StartedAt}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.progress, job.ID)
		r.mu.Unlock()
	}()
	_ = r.db.SaveRun(run)
	r.emit(job.ID, agentapi.Event{Type: "plan", RunID: runID, Message: "开始执行"})
	fail := func(err error, retryable bool) {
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
		run.Status = domain.RunFailed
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
	plan, err := r.app.PreviewJob(ctx, &job)
	if err != nil {
		fail(fmt.Errorf("生成同步计划失败：%w", err), true)
		return
	}
	summary := plan.Summary()
	run.Plan = &summary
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
	r.mu.Lock()
	if p, ok := r.progress[job.ID]; ok {
		p.total = len(items)
		p.totalBytes = plan.TotalCopyBytes()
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
	executed.Plan = run.Plan
	executed.DeferredDeletes = deferred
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
	job.LastRunAt = &now
	job.LastRunOK = ok
	if next, err := scheduler.NextRun(job.Schedule, now); err == nil && !next.IsZero() {
		job.NextRunAt = &next
	}
	_, _ = r.db.UpdateSyncJobIfExists(&job)
}

func (r *Runner) updateNextRun(jobID string, next *time.Time) {
	jobs, err := r.db.ListSyncJobs()
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.ID == jobID {
			j.NextRunAt = next
			// Conditional update, same reason as markJobRun:
			// a blind upsert here could resurrect a job
			// deleted between the list and the write (B5).
			_, _ = r.db.UpdateSyncJobIfExists(j)
			return
		}
	}
}
