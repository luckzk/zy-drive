// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/sync"
)

// Async sync tasks (v0.72.33, MultCloud-style): pressing 开始
// creates the task and returns immediately — scan, compare and
// transfer all happen inside the task, and the job card shows
// the phase progress + a timestamped log stream (polled through
// ListJobProgress). The page never sits on 「正在比对并开始」.
//
// A plan the editor just previewed may be handed in for reuse
// (the caller checks freshness/fingerprint); nil means the task
// scans and compares itself. The delete safety gate (§22) — and,
// when requireDeleteConfirm is set, any plan containing deletes
// the user has not confirmed — pauses the task in
// waiting-confirm until ResolveSyncConfirm answers; the
// semantics are the old dialog's, only the waiting moved into
// the task. Agent jobs are not started here: they already run
// asynchronously on the Agent via trigger.

const runLogCap = 1000

// StartSyncJobAsync starts a local job as a background task.
// Returns as soon as the task exists; progress and logs are
// read through ListJobProgress.
func (a *App) StartSyncJobAsync(job *domain.SyncJob, plan *sync.Plan, requireDeleteConfirm bool) error {
	return a.StartSyncJobAsyncMode(job, plan, requireDeleteConfirm, false)
}

// StartSyncJobAsyncMode is StartSyncJobAsync with the 增量同步
// switch (v0.72.51): incremental diffs a fresh source scan
// against the last completed round's baseline instead of
// scanning both sides (plan must be nil).
func (a *App) StartSyncJobAsyncMode(job *domain.SyncJob, plan *sync.Plan, requireDeleteConfirm, incremental bool) error {
	if err := ValidateJob(job); err != nil {
		return err
	}
	if job.RunOn != domain.RunOnLocal {
		return fmt.Errorf("app: job %q runs on an Agent; start it on the Agent", job.Name)
	}
	a.runningMu.Lock()
	if p, ok := a.localProgress[job.ID]; ok && !p.finished {
		a.runningMu.Unlock()
		return fmt.Errorf("app: job %q is already running", job.Name)
	}
	a.localProgress[job.ID] = &localLiveProgress{
		runID:     fmt.Sprintf("run-%d", time.Now().UnixNano()),
		startedAt: time.Now().UTC(),
		phase:     "scanning",
		confirmCh: make(chan string, 1),
		prevRun:   a.prevRunSummary(job.ID),
	}
	a.runningMu.Unlock()
	a.markJobRunning(job.ID, true)
	// Panel pause/cancel control (v0.72.37) for the whole task
	// lifetime — scan, confirm wait and transfer alike.
	ctx, _, cleanup := a.ensureJobControl(context.Background(), job.ID)
	go func() {
		defer cleanup()
		a.runSyncTask(ctx, job, plan, requireDeleteConfirm, incremental)
	}()
	return nil
}

// ResolveSyncConfirm answers a waiting-confirm pause:
// "confirm" (run with deletes), "non-deletes" (strip deletes
// and run the rest), "cancel" (run nothing).
func (a *App) ResolveSyncConfirm(jobID, choice string) error {
	switch choice {
	case "confirm", "non-deletes", "cancel":
	default:
		return fmt.Errorf("app: unknown confirm choice %q", choice)
	}
	a.runningMu.Lock()
	p, ok := a.localProgress[jobID]
	a.runningMu.Unlock()
	if !ok || p.confirmCh == nil {
		return fmt.Errorf("app: job %q is not waiting for confirmation", jobID)
	}
	select {
	case p.confirmCh <- choice:
		return nil
	default:
		return fmt.Errorf("app: job %q already has a confirmation answer", jobID)
	}
}

func (a *App) runSyncTask(ctx context.Context, job *domain.SyncJob, plan *sync.Plan, requireDeleteConfirm, incremental bool) {
	defer a.markJobRunning(job.ID, false)
	if incremental {
		a.appendRunLog(job.ID, fmt.Sprintf("增量同步开始：%s（只同步上一轮完成之后源端的新变化）", job.Name))
	} else {
		a.appendRunLog(job.ID, fmt.Sprintf("任务开始：%s", job.Name))
	}

	if plan != nil {
		a.appendRunLog(job.ID, "复用刚预览的差异结果，跳过扫描比对")
	} else {
		comparingLogged := false
		p, err := a.PlanForRunMode(ctx, job, func(phase string, dirs, files int, folder string) {
			a.runningMu.Lock()
			if e, ok := a.localProgress[job.ID]; ok {
				switch phase {
				case "scanning-src":
					e.phase = "scanning"
					e.srcDirs, e.srcFiles = dirs, files
				case "scanning-dst":
					e.phase = "scanning"
					e.dstDirs, e.dstFiles = dirs, files
				case "comparing":
					e.phase = "comparing"
				}
			}
			a.runningMu.Unlock()
			if folder != "" {
				side := "源端"
				if phase == "scanning-dst" {
					side = "目标端"
				}
				a.appendRunLog(job.ID, fmt.Sprintf("扫描%s文件夹 %s", side, folder))
			}
			if phase == "comparing" && !comparingLogged {
				comparingLogged = true
				a.runningMu.Lock()
				var sd, sf, dd, df int
				if e, ok := a.localProgress[job.ID]; ok {
					sd, sf, dd, df = e.srcDirs, e.srcFiles, e.dstDirs, e.dstFiles
				}
				a.runningMu.Unlock()
				a.appendRunLog(job.ID, fmt.Sprintf("扫描完成：源端 %d 个文件夹 / %d 个文件 · 目标端 %d 个文件夹 / %d 个文件，开始比对…", sd, sf, dd, df))
			}
		}, func(text string) { a.appendRunLog(job.ID, text) }, incremental)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				a.appendRunLog(job.ID, "已取消")
				a.finishRunTask(job.ID, "cancelled")
				return
			}
			a.setRunLastError(job.ID, err)
			a.appendRunLog(job.ID, fmt.Sprintf("扫描/比对失败：%v", err))
			a.finishRunTask(job.ID, "failed")
			a.Events().Publish(Event{Type: EventJobFailed, JobID: job.ID, Message: err.Error()})
			return
		}
		plan = p
	}

	sum := plan.Summary()
	a.runningMu.Lock()
	if e, ok := a.localProgress[job.ID]; ok {
		e.toUpload, e.toUpdate, e.toDelete = sum.ToUpload, sum.ToUpdate, sum.ToDelete
		e.deferredDeletes, e.conflicts = sum.DeferredDeletes, sum.Conflicts
		e.sameCount, e.filteredOut = plan.SameCount, plan.FilteredOut
		e.hasDeletes = plan.HasDeletes
		e.gateTriggered = plan.GateTriggered
		e.gateReason = plan.GateReason
		e.total = len(plan.Items)
		e.totalBytes = plan.TotalCopyBytes()
		e.queue.Set(queueItemsFromPlan(plan))
		// Resume accounting (v0.72.49), same as the Agent's.
		if plan.Resume != nil {
			e.resumed = true
			e.srcDirs, e.srcFiles = plan.Resume.SrcDirs, plan.Resume.SrcFiles
			e.dstDirs, e.dstFiles = plan.Resume.DstDirs, plan.Resume.DstFiles
			e.snapshotAgeMinutes = plan.Resume.SnapshotAgeMinutes
			e.priorSucceeded = plan.Resume.PriorDone
			e.priorBytesDone = plan.Resume.PriorBytes
			e.priorElapsedSecs = plan.Resume.PriorElapsedSecs
		}
		e.resumeNote = ResumeNoteFor(plan, false)
		if plan.IncrementalNote != "" {
			e.resumeNote = plan.IncrementalNote
		}
	}
	a.runningMu.Unlock()
	a.appendRunLog(job.ID, fmt.Sprintf("比对完成：待上传 %d · 待更新 %d · 待删除 %d · 冲突 %d · 相同 %d · 已排除 %d · 暂挂删除 %d",
		sum.ToUpload, sum.ToUpdate, sum.ToDelete, sum.Conflicts, plan.SameCount, plan.FilteredOut, plan.DeferredDeleteCount))

	if len(plan.Items) == 0 {
		a.appendRunLog(job.ID, "两边已经一致，没有要同步的内容")
		a.finishRunTaskExecuted(job.ID, "done", plan)
		a.Events().Publish(Event{Type: EventJobDone, JobID: job.ID})
		return
	}

	needsConfirm := plan.GateTriggered || (requireDeleteConfirm && plan.HasDeletes && !plan.ConfirmDeletes)
	if needsConfirm {
		a.setRunPhase(job.ID, "waiting-confirm")
		if plan.GateTriggered {
			a.appendRunLog(job.ID, fmt.Sprintf("删除安全闸触发（%s），等待确认…", plan.GateReason))
		} else {
			a.appendRunLog(job.ID, fmt.Sprintf("计划包含 %d 个删除，等待确认…", sum.ToDelete))
		}
		a.runningMu.Lock()
		ch := a.localProgress[job.ID].confirmCh
		a.runningMu.Unlock()
		choice := ""
		select {
		case choice = <-ch:
		case <-ctx.Done():
			choice = "cancel"
		}
		switch choice {
		case "cancel":
			a.appendRunLog(job.ID, "已取消，什么都没有执行")
			a.finishRunTask(job.ID, "cancelled")
			return
		case "non-deletes":
			plan = plan.WithoutDeletes()
			a.runningMu.Lock()
			if e, ok := a.localProgress[job.ID]; ok {
				e.queue.Set(queueItemsFromPlan(plan))
				// Held deletes are 暂挂, not 待删除 (v0.72.65):
				// without this an all-deletes plan finished
				// still showing 待删除 N.
				e.toDelete = 0
				e.deferredDeletes = plan.DeferredDeleteCount
				e.hasDeletes = false
				e.total = len(plan.Items)
				e.totalBytes = plan.TotalCopyBytes()
			}
			a.runningMu.Unlock()
			a.appendRunLog(job.ID, fmt.Sprintf("只同步非删除部分（%d 个删除暂挂）", plan.DeferredDeleteCount))
			if len(plan.Items) == 0 {
				// No runJob on this path: hand the stripped
				// plan to the baseline promotion directly,
				// or the stored plan's deletes would be
				// applied as if they ran (v0.72.53).
				a.finishRunTaskExecuted(job.ID, "done", plan)
				a.Events().Publish(Event{Type: EventJobDone, JobID: job.ID})
				return
			}
		case "confirm":
			plan.ConfirmDeletes = true
			a.appendRunLog(job.ID, "已确认删除，继续执行")
		}
	}

	a.setRunPhase(job.ID, "transferring")
	a.appendRunLog(job.ID, fmt.Sprintf("开始传输：共 %d 项", len(plan.Items)))
	run, err := a.runJob(ctx, job, plan, true)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			a.appendRunLog(job.ID, "已取消（已传完的文件保留，下次同步接着来）")
			a.finishRunTask(job.ID, "cancelled")
			return
		}
		a.setRunLastError(job.ID, err)
		a.appendRunLog(job.ID, fmt.Sprintf("同步失败：%v", err))
		a.finishRunTask(job.ID, "failed")
		return
	}
	// Panel deferred count follows the run record (v0.72.66):
	// recheck-skipped deletes are in run.DeferredDeletes only.
	if run != nil {
		a.runningMu.Lock()
		if e, ok := a.localProgress[job.ID]; ok {
			e.deferredDeletes = run.DeferredDeletes
		}
		a.runningMu.Unlock()
	}
	a.appendRunLog(job.ID, "同步完成")
	a.finishRunTask(job.ID, "done")
}

func (a *App) setRunLastError(jobID string, err error) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	if e, ok := a.localProgress[jobID]; ok && err != nil {
		e.lastError = err.Error()
	}
}

func (a *App) setRunPhase(jobID, phase string) {
	a.runningMu.Lock()
	defer a.runningMu.Unlock()
	if e, ok := a.localProgress[jobID]; ok {
		e.phase = phase
	}
}

func (a *App) finishRunTask(jobID, phase string) {
	a.finishRunTaskExecuted(jobID, phase, nil)
}

// finishRunTaskExecuted is finishRunTask with the plan that
// really ran, for done paths that never reach runJob (empty
// plan, gate stripped to nothing): the baseline promotion
// needs it to tell held-back deletes from executed ones
// (v0.72.53). After a successful runJob the snapshot is
// already promoted and deleted, so nil there is a no-op.
func (a *App) finishRunTaskExecuted(jobID, phase string, executed *sync.Plan) {
	a.runningMu.Lock()
	if e, ok := a.localProgress[jobID]; ok {
		e.phase = phase
		e.finished = true
		e.endedAt = time.Now().UTC()
		e.gateTriggered = false
	}
	a.runningMu.Unlock()
	// Persist the final detail + snapshot outcome (v0.72.39):
	// the resident panel reads this after restarts, and a
	// completed outcome blocks snapshot reuse next start.
	a.persistLocalDetail(jobID, true)
	switch phase {
	case "done":
		a.completeSnapshot(jobID, executed, nil)
	case "cancelled":
		a.SetSnapshotOutcome(jobID, "cancelled")
	case "failed":
		a.SetSnapshotOutcome(jobID, "failed")
	}
}

// appendRunLog adds one timestamped line, keeping the tail
// runLogCap lines (per-file lines on a huge job would otherwise
// grow without bound; the dropped count is reported, not hidden).
func (a *App) appendRunLog(jobID, text string) {
	a.runningMu.Lock()
	e, ok := a.localProgress[jobID]
	if !ok {
		a.runningMu.Unlock()
		return
	}
	e.log = append(e.log, agentapi.RunLogEntry{At: time.Now().UTC(), Text: text})
	if len(e.log) > runLogCap {
		drop := len(e.log) - runLogCap
		e.log = append([]agentapi.RunLogEntry(nil), e.log[drop:]...)
		e.logTruncated += drop
	}
	a.runningMu.Unlock()
	a.persistLocalDetail(jobID, false)
}
