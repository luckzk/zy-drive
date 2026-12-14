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

// Scan snapshot reuse (v0.72.39): stopping a task used to throw
// the whole scan+compare away — restarting a nested tree meant
// minutes of rescanning before the first byte moved. Every
// PreviewJob now persists its snapshots+plan with a settings
// fingerprint; a run that starts within snapshotReuseWindow,
// with unchanged settings and a previous run that did not
// complete, reuses the stored plan (completed items filtered
// out, resumable uploads continue from their sessions) and
// logs why. A completed previous run, changed settings, or an
// old snapshot forces a rescan — also logged, never silent.

const snapshotReuseWindow = 30 * time.Minute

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

// saveSnapshot persists a fresh preview's snapshots+plan.
// Best-effort: a save failure only loses the reuse shortcut.
func (a *App) saveSnapshot(job *domain.SyncJob, srcSnap, dstSnap *sync.Snapshot, plan *sync.Plan) {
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
		ScannedAt: time.Now().UTC(), Outcome: "",
	})
}

// SetSnapshotOutcome records a run's ending against the stored
// snapshot (Agent runner + local task wrapper).
func (a *App) SetSnapshotOutcome(jobID, outcome string) {
	if a.DB == nil || jobID == "" {
		return
	}
	_ = a.DB.SetSnapshotOutcome(jobID, outcome)
}

// PlanForRun returns the plan a run should execute: the stored
// snapshot's plan when it is fresh, settings-identical and the
// last run did not complete; otherwise a fresh scan+compare.
// logf receives the reuse/rescan reason in human words.
func (a *App) PlanForRun(ctx context.Context, job *domain.SyncJob, progress PreviewProgress, logf func(string)) (*sync.Plan, error) {
	if plan, reason := a.reusablePlan(job); plan != nil {
		if logf != nil {
			logf(reason)
		}
		return plan, nil
	} else if logf != nil {
		logf(reason)
	}
	return a.PreviewJobWithProgress(ctx, job, progress)
}

// reusablePlan loads and filters the stored plan, or returns
// nil plus the rescan reason.
func (a *App) reusablePlan(job *domain.SyncJob) (*sync.Plan, string) {
	if a.DB == nil || job.ID == "" {
		return nil, "开始扫描源端和目标端…"
	}
	row, ok, err := a.DB.GetSyncSnapshot(job.ID)
	if err != nil || !ok {
		return nil, "开始扫描源端和目标端…（没有可复用的扫描快照）"
	}
	if row.Fingerprint != a.jobFingerprint(job) {
		return nil, "任务设置已变，重新扫描源端和目标端…"
	}
	age := time.Since(row.ScannedAt)
	if age > snapshotReuseWindow {
		return nil, fmt.Sprintf("上次扫描快照已过期（%s 前，超过 %d 分钟），重新扫描源端和目标端…",
			formatSnapshotAge(age), int(snapshotReuseWindow/time.Minute))
	}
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
	for _, it := range plan.Items {
		if done[cache.SnapshotDoneKey{Path: it.Path, Action: string(it.Action), Size: it.Size}] {
			skippedDone++
			continue
		}
		kept = append(kept, it)
	}
	plan.Items = kept
	plan.SameCount += skippedDone
	// Deletes must be re-confirmed on every run, reused or not.
	plan.ConfirmDeletes = false
	plan.DeleteCount = plan.CountDeletes()
	plan.HasDeletes = plan.DeleteCount > 0
	return &plan, fmt.Sprintf("复用 %s 前的扫描快照，跳过扫描比对；已完成的 %d 项跳过，剩 %d 项接着同步",
		formatSnapshotAge(age), skippedDone, len(plan.Items))
}

func formatSnapshotAge(age time.Duration) string {
	if age < time.Minute {
		return "不到 1 分钟"
	}
	return fmt.Sprintf("%d 分钟", int(age/time.Minute))
}
