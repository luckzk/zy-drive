// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/sync"
)

// Scan snapshot reuse (v0.72.39, policy revised v0.72.50):
// stopping a task used to throw the whole scan+compare away —
// restarting a nested tree meant minutes of rescanning before
// the first byte moved. Every PreviewJob persists its
// snapshots+plan with a settings fingerprint. The snapshot is
// this round's fixed work list: while the round is unfinished
// it NEVER expires (a 50-minute scan feeding a 24-hour
// transfer must not be redone because a restart came hours
// later), and source changes mid-round wait for the next
// round. Completing the round invalidates the snapshot
// (deleted, see SetSnapshotOutcome) so the next start rescans;
// changed settings also force a rescan. Every reuse/rescan
// logs why, never silent. For bidirectional jobs the snapshot
// doubles as the round's baseline and is likewise only
// replaced after the round completes.

// jobFingerprint hashes everything that changes what a scan
// would produce: both roots, direction, compare mode, exclude
// rules and the effective delete policy.
func (a *App) jobFingerprint(job *domain.SyncJob) string {
	exclude := append([]string(nil), job.Exclude...)
	sort.Strings(exclude)
	pol := a.DeletePolicyFor(job)
	raw := strings.Join([]string{
		job.SrcMount, job.SrcRef, job.DstMount, EffectiveDstRef(job),
		string(job.Direction), string(job.Compare),
		strings.Join(exclude, "\x00"),
		fmt.Sprintf("delete=%v gate=%d/%d", pol.Enabled, pol.GateMaxCount, pol.GateMaxPercent),
	}, "\x01")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

// saveSnapshotCursor persists a fresh preview's
// snapshots+plan plus the source change
// cursor captured before the source scan (v0.72.73 免重扫增量):
// completing this round binds the cursor to the baseline it
// promotes, so the next incremental replays changes from it
// instead of rescanning the source tree. The cursor must
// predate the scan — changes landing mid-scan are then in
// both the snapshot (maybe) and the change feed (certainly),
// and the baseline diff dedupes the overlap; a cursor taken
// after the scan could skip a mid-scan change the listing
// never saw.
func (a *App) saveSnapshotCursor(job *domain.SyncJob, srcSnap, dstSnap *sync.Snapshot, plan *sync.Plan, deltaCursor string) {
	if a.DB == nil || job.ID == "" || plan == nil {
		return
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return
	}
	srcJSON, _ := json.Marshal(srcSnap)
	dstJSON, _ := json.Marshal(dstSnap)
	_ = a.DB.SaveSyncSnapshot(&cache.SyncSnapshotRow{
		JobID: job.ID, Fingerprint: a.jobFingerprint(job),
		PlanJSON: string(planJSON), SrcJSON: string(srcJSON), DstJSON: string(dstJSON),
		ScannedAt: time.Now().UTC(), Outcome: "", DeltaCursor: deltaCursor,
	})
}

// SetSnapshotOutcome records a run's ending against the stored
// snapshot (Agent runner + local task wrapper). A completed
// round invalidates the snapshot outright (v0.72.50): the row
// and its done-marks are deleted, so the next start rescans
// and sees whatever changed during the transfer.
func (a *App) SetSnapshotOutcome(jobID, outcome string) {
	if a.DB == nil || jobID == "" {
		return
	}
	if outcome == "completed" {
		a.completeSnapshot(jobID, nil, nil)
		return
	}
	_ = a.DB.SetSnapshotOutcome(jobID, outcome)
}

// completeSnapshot finishes a completed round: promote its
// snapshot to the 增量同步 baseline (v0.72.51), then invalidate
// the snapshot. executed is the plan that really ran — it
// differs from the stored snapshot plan when the delete gate
// stripped the deletes (Agent runs, local "只同步非删除部分") —
// and skippedDeletes are the runner's recheck-skipped paths;
// promoteBaseline uses both so held-back deletes stay pending
// in the baseline instead of being forgotten (v0.72.53). A nil
// executed assumes the stored plan ran as-is.
func (a *App) completeSnapshot(jobID string, executed *sync.Plan, skippedDeletes []string) {
	if a.DB == nil || jobID == "" {
		return
	}
	a.promoteBaseline(jobID, executed, skippedDeletes)
	_ = a.DB.DeleteSyncSnapshot(jobID)
}

// PlanForRun returns the plan a run should execute: the stored
// snapshot's plan when settings are identical and the round
// did not complete (however old the snapshot is); otherwise a
// fresh scan+compare.
// logf receives the reuse/rescan reason in human words.
func (a *App) PlanForRun(ctx context.Context, job *domain.SyncJob, progress PreviewProgress, logf func(string)) (*sync.Plan, error) {
	return a.PlanForRunMode(ctx, job, progress, logf, false)
}

// PlanForRunMode is PlanForRun with the 增量同步 switch
// (v0.72.51): incremental resumes an unfinished round's
// snapshot when there is one, otherwise diffs a fresh source
// scan against the last completed round's baseline (error in
// human words when there is none).
func (a *App) PlanForRunMode(ctx context.Context, job *domain.SyncJob, progress PreviewProgress, logf func(string), incremental bool) (*sync.Plan, error) {
	if plan, reason := a.reusablePlan(job); plan != nil {
		if logf != nil {
			logf(reason)
		}
		return plan, nil
	} else if incremental {
		return a.incrementalPlan(ctx, job, progress, logf)
	} else {
		if logf != nil {
			logf(reason)
		}
		plan, err := a.PreviewJobWithProgress(ctx, job, progress)
		if err == nil && plan != nil {
			// Surface the rescan reason on the panel overview,
			// not only in the log (v0.72.49).
			plan.RescanNote = reason
		}
		return plan, err
	}
}

// snapshotCounts counts files/dirs in a stored snapshot JSON.
func snapshotCounts(raw string) (dirs, files int) {
	var snap sync.Snapshot
	if json.Unmarshal([]byte(raw), &snap) != nil {
		return 0, 0
	}
	for _, n := range snap.Nodes {
		if n.IsDir {
			dirs++
		} else {
			files++
		}
	}
	return dirs, files
}

// priorSegmentElapsed sums the durations of this job's
// unfinished segments (interrupted / cancelled / failed runs
// that started around or after the snapshot scan), so a
// resumed panel can show cumulative elapsed including the
// time before the interruption. A completed run is not a
// segment of this sync and never counts.
func (a *App) priorSegmentElapsed(jobID string, scannedAt time.Time) int64 {
	runs, err := a.DB.ListRuns(jobID, 50)
	if err != nil {
		return 0
	}
	var secs int64
	for _, r := range runs {
		switch r.Status {
		case domain.RunInterrupted, domain.RunCancelled, domain.RunFailed:
		default:
			continue
		}
		// Segment membership by END time: a segment starts
		// before its scan finishes (scannedAt is stamped at
		// preview end), so a long scan would push StartedAt
		// well before scannedAt; an unrelated old run ended
		// long before this snapshot existed.
		if r.EndedAt == nil || r.EndedAt.Before(scannedAt.Add(-2*time.Minute)) {
			continue
		}
		if d := int64(r.EndedAt.Sub(r.StartedAt).Seconds()); d > 0 {
			secs += d
		}
	}
	return secs
}

// reusablePlan loads and filters the stored plan, or returns
// nil plus the rescan reason.
func (a *App) reusablePlan(job *domain.SyncJob) (*sync.Plan, string) {
	if a.DB == nil || job.ID == "" {
		return nil, "开始扫描源端和目标端…"
	}
	row, ok, err := a.DB.GetSyncSnapshot(job.ID)
	if err != nil || !ok {
		return nil, "重新扫描源端和目标端…（没有未完成轮次的扫描快照）"
	}
	if row.Fingerprint != a.jobFingerprint(job) {
		return nil, "任务设置已变，重新扫描源端和目标端…"
	}
	age := time.Since(row.ScannedAt)
	// No age limit (v0.72.50): an unfinished round's snapshot
	// stays valid until the round completes or settings
	// change. The completed check below only covers rows
	// written before completion started deleting the snapshot.
	if row.Outcome == "completed" {
		return nil, "上次同步已完成，重新扫描确认有没有新变化…"
	}
	var plan sync.Plan
	if err := json.Unmarshal([]byte(row.PlanJSON), &plan); err != nil {
		return nil, "扫描快照损坏，重新扫描源端和目标端…"
	}
	done, _ := a.DB.ListSnapshotDone(job.ID)
	kept := plan.Items[:0]
	skippedDone := 0
	var priorBytes int64
	for _, it := range plan.Items {
		if done[cache.SnapshotDoneKey{Path: it.Path, Action: string(it.Action), Size: it.Size}] {
			skippedDone++
			if it.Action == domain.ActionUpload || it.Action == domain.ActionUpdate || it.Action == domain.ActionConflict {
				priorBytes += it.Size
			}
			continue
		}
		kept = append(kept, it)
	}
	plan.Items = kept
	// Delete items from snapshots written before v0.72.50
	// carry no target modtime; backfill it from the stored
	// target snapshot so the runner's pre-delete recheck can
	// tell "unchanged since scan" from "edited meanwhile".
	var dstSnap sync.Snapshot
	if json.Unmarshal([]byte(row.DstJSON), &dstSnap) == nil {
		for i := range plan.Items {
			it := &plan.Items[i]
			if it.Action != domain.ActionDelete || it.DstModTime != "" {
				continue
			}
			if n, ok := dstSnap.Nodes[it.Path]; ok && !n.ModTime.IsZero() {
				it.DstModTime = n.ModTime.Format(time.RFC3339)
				it.DstSize = n.Size
			}
		}
	}
	// Already-done items are NOT folded into SameCount any
	// more (v0.72.49): they are prior successes, shown
	// cumulatively by the panel via Resume.PriorDone.
	srcDirs, srcFiles := snapshotCounts(row.SrcJSON)
	dstDirs, dstFiles := snapshotCounts(row.DstJSON)
	plan.Resume = &sync.ResumeInfo{
		SnapshotAgeMinutes: int(age / time.Minute),
		SrcDirs:            srcDirs, SrcFiles: srcFiles,
		DstDirs: dstDirs, DstFiles: dstFiles,
		PriorDone: skippedDone, PriorBytes: priorBytes,
		PriorElapsedSecs: a.priorSegmentElapsed(job.ID, row.ScannedAt),
	}
	// Deletes must be re-confirmed on every run, reused or not.
	plan.ConfirmDeletes = false
	plan.DeleteCount = plan.CountDeletes()
	plan.HasDeletes = plan.DeleteCount > 0
	return &plan, fmt.Sprintf("复用 %s 前的扫描快照，未重新扫描；已完成的 %d 项跳过，剩 %d 项接着同步",
		formatSnapshotAge(age), skippedDone, len(plan.Items))
}

func formatSnapshotAge(age time.Duration) string {
	switch {
	case age < time.Minute:
		return "不到 1 分钟"
	case age < time.Hour:
		return fmt.Sprintf("%d 分钟", int(age/time.Minute))
	case age < 24*time.Hour:
		return fmt.Sprintf("%d 小时", int(age/time.Hour))
	default:
		return fmt.Sprintf("%d 天", int(age/(24*time.Hour)))
	}
}

// ResumeNoteFor renders the panel overview sentence for a
// resumed run (v0.72.49). auto=true is the Agent-restart
// auto-resume; a manual restart reads as a plain 续跑. A
// rescan (settings changed etc.) keeps its reason, prefixed
// so it still reads as a resume.
func ResumeNoteFor(plan *sync.Plan, auto bool) string {
	if plan == nil {
		return ""
	}
	prefix := "续跑："
	if auto {
		prefix = "自动续跑："
	}
	if plan.Resume != nil {
		ageText := formatSnapshotAge(time.Duration(plan.Resume.SnapshotAgeMinutes) * time.Minute)
		return fmt.Sprintf("%s复用 %s 前的扫描快照，未重新扫描，已完成 %d 项跳过，接着同步剩下的 %d 项",
			prefix, ageText, plan.Resume.PriorDone, len(plan.Items))
	}
	if plan.RescanNote != "" && auto {
		return prefix + plan.RescanNote
	}
	return ""
}
