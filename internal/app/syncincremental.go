// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// Incremental sync (v0.72.51, user-directed): after a round
// completes, 增量同步 catches what changed on the source
// DURING/AFTER that round without rescanning the target.
// Completing a round promotes its scan snapshot to a baseline
// (source listing + post-round target listing, kept apart from
// the unfinished-round snapshot so previews never advance
// it). An incremental run rescans only the source, diffs it
// against the baseline, and checks each planned item against
// the live target with one Stat — the target tree is never
// walked. Deletes follow the mode: copy never deletes;
// mirror/bidirectional delete what the baseline had and the
// source no longer has, rechecked before execution (runner)
// and at plan time here. No baseline (never completed a round
// with this build, or settings changed since) is a human-word
// error telling the user to run a full sync first.

// promoteBaseline turns a completed round's snapshot into the
// incremental baseline. The stored target listing predates the
// round, so plan items are applied to it first (uploads/updates
// land, deletes vanish) — the baseline target is the target as
// the round left it, which the next incremental delete check
// compares against. A round that deferred deletes does NOT
// promote: those files are still on the target, and advancing
// the baseline would forget they were meant to go.
func (a *App) promoteBaseline(jobID string) {
	if a.DB == nil || jobID == "" {
		return
	}
	row, ok, err := a.DB.GetSyncSnapshot(jobID)
	if err != nil || !ok || row.SrcJSON == "" {
		return
	}
	var plan sync.Plan
	if json.Unmarshal([]byte(row.PlanJSON), &plan) == nil && plan.DeferredDeleteCount > 0 {
		return
	}
	var srcSnap, dstSnap sync.Snapshot
	if json.Unmarshal([]byte(row.SrcJSON), &srcSnap) != nil {
		return
	}
	_ = json.Unmarshal([]byte(row.DstJSON), &dstSnap)
	if dstSnap.Nodes == nil {
		dstSnap.Nodes = map[string]domain.Node{}
	}
	for _, it := range plan.Items {
		switch it.Action {
		case domain.ActionUpload, domain.ActionUpdate, domain.ActionConflict:
			if n, ok := srcSnap.Nodes[it.Path]; ok {
				dstSnap.Nodes[it.Path] = n
			}
		case domain.ActionDelete:
			delete(dstSnap.Nodes, it.Path)
		}
	}
	dstJSON, err := json.Marshal(&dstSnap)
	if err != nil {
		return
	}
	_ = a.DB.SaveSyncBaseline(&cache.SyncBaselineRow{
		JobID: jobID, Fingerprint: row.Fingerprint,
		SrcJSON: row.SrcJSON, DstJSON: string(dstJSON),
		ScannedAt: row.ScannedAt,
	})
}

// HasIncrementalBaseline reports whether 增量同步 can run for
// the job right now (a completed-round baseline exists under
// the current settings). The panel uses it only for wording;
// the run itself re-checks and errors in human words.
func (a *App) HasIncrementalBaseline(job *domain.SyncJob) bool {
	if a.DB == nil || job == nil || job.ID == "" {
		return false
	}
	row, ok, err := a.DB.GetSyncBaseline(job.ID)
	return err == nil && ok && row.Fingerprint == a.jobFingerprint(job)
}

var errNoBaseline = fmt.Errorf("还没有增量基线：先完整同步一次（点“立即同步”跑完一轮），之后就能用增量同步只传新变化")

// incrementalPlan builds the 增量同步 plan: rescan the source,
// diff against the completed-round baseline, Stat-check each
// planned item on the target. The plan is saved as this
// round's snapshot, so an interrupted incremental resumes like
// any round and completing it promotes the new baseline.
func (a *App) incrementalPlan(ctx context.Context, job *domain.SyncJob, progress PreviewProgress, logf func(string)) (*sync.Plan, error) {
	if a.DB == nil || job.ID == "" {
		return nil, errNoBaseline
	}
	base, ok, err := a.DB.GetSyncBaseline(job.ID)
	if err != nil || !ok {
		return nil, errNoBaseline
	}
	if base.Fingerprint != a.jobFingerprint(job) {
		return nil, fmt.Errorf("任务设置在上次完成之后改过，增量基线对不上了：先完整同步一次，之后就能用增量同步")
	}
	var baseSrc, baseDst sync.Snapshot
	if json.Unmarshal([]byte(base.SrcJSON), &baseSrc) != nil || baseSrc.Nodes == nil {
		return nil, errNoBaseline
	}
	_ = json.Unmarshal([]byte(base.DstJSON), &baseDst)
	if baseDst.Nodes == nil {
		baseDst.Nodes = map[string]domain.Node{}
	}

	src, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(job.DstMount)
	if err != nil {
		return nil, err
	}
	src = a.withSearchIndex(job.SrcMount, src)
	if gate := a.jobGate(job.ID); gate != nil {
		src = gatedProvider{Provider: src, gate: gate}
		dst = gatedProvider{Provider: dst, gate: gate}
	}
	if st, err := a.GetSettings(); err == nil {
		sync.SetScanConcurrency(st.SyncScanConcurrency)
	}
	age := time.Since(base.ScannedAt)
	if logf != nil {
		logf(fmt.Sprintf("增量同步：只重新扫描源端，和 %s 前完成那轮的基线比对，目标端不全扫、逐项核对", formatSnapshotAge(age)))
	}
	var hook sync.ScanProgress
	if progress != nil {
		hook = func(dirs, files int, folder string) { progress("scanning-src", dirs, files, folder) }
	}
	srcSnap, err := sync.ScanWithSharedLimiter(ctx, src, job.SrcRef, hook, sync.NewScanLimiter())
	if err != nil {
		return nil, fmt.Errorf("app: incremental scan source: %w", err)
	}
	if progress != nil {
		progress("comparing", 0, 0, "")
	}

	// Diff source-now against source-baseline. Compare's kinds
	// read exactly right here: new = appeared since the round,
	// modified = changed since, deleted = baseline had it and
	// the source no longer does.
	changes := sync.Compare(srcSnap, &baseSrc, job.Compare, job.Exclude)
	dstRooted := sync.RootedProvider(ctx, dst, EffectiveDstRef(job))
	plan := &sync.Plan{JobID: job.ID, Direction: job.Direction, Incremental: true}
	skippedSame, skippedDelete := 0, 0
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	for _, ch := range changes {
		switch ch.Kind {
		case sync.ChangeSame:
			if ch.Src != nil && !ch.Src.IsDir {
				plan.SameCount++
			}
		case sync.ChangeNew, sync.ChangeModified:
			item := sync.PlanItem{Path: ch.Path, Size: ch.Src.Size, Side: sync.PlanItemSource,
				Note: "增量：源端在上次完成之后新增/改动"}
			// Per-item target check (no target scan): already
			// identical there → nothing to move; missing →
			// upload; present but different → update.
			node, serr := dstRooted.Stat(ctx, ch.Path)
			switch {
			case serr != nil && storage.IsNotFound(serr):
				item.Action = domain.ActionUpload
			case serr != nil:
				// Cannot prove the target state; keep the item
				// (the transfer itself surfaces real errors).
				if ch.Kind == sync.ChangeNew {
					item.Action = domain.ActionUpload
				} else {
					item.Action = domain.ActionUpdate
				}
			case node.IsDir:
				item.Action = domain.ActionUpdate
			case node.Size == ch.Src.Size && (job.Compare == domain.CompareSize || node.ModTime.Equal(ch.Src.ModTime) || node.ModTime.After(ch.Src.ModTime)):
				skippedSame++
				plan.SameCount++
				continue
			default:
				item.Action = domain.ActionUpdate
				item.DstSize = node.Size
				if !node.ModTime.IsZero() {
					item.DstModTime = node.ModTime.Format(time.RFC3339)
				}
			}
			plan.Items = append(plan.Items, item)
		case sync.ChangeDeleted:
			// Copy never deletes. Mirror/bidirectional delete
			// what vanished from the source since the baseline.
			if job.Direction == domain.DirectionCopy || ch.Dst.IsDir {
				continue
			}
			// Recheck against the live target now (and again in
			// the runner before deleting): gone already, or
			// changed since the baseline round left it there →
			// keep it, next full sync re-decides.
			want, hasWant := baseDst.Nodes[ch.Path]
			node, serr := dstRooted.Stat(ctx, ch.Path)
			if serr != nil {
				skippedDelete++
				continue
			}
			// Size only: the baseline target listing is
			// synthesised from the source nodes, and a cloud
			// upload stamps its own mtime — exact modtime
			// equality would protect every file. The runner's
			// pre-delete recheck compares against the live
			// modtime captured in the item below.
			if hasWant && node.Size != want.Size {
				skippedDelete++
				if logf != nil {
					logf(fmt.Sprintf("增量删除跳过 %s：目标端在上次完成之后被改过，先保留，完整同步时再决定", ch.Path))
				}
				continue
			}
			item := sync.PlanItem{Path: ch.Path, Action: domain.ActionDelete,
				Size: node.Size, DstSize: node.Size, Side: sync.PlanItemTarget,
				Note: "增量：源端在上次完成之后已删除"}
			if !node.ModTime.IsZero() {
				item.DstModTime = node.ModTime.Format(time.RFC3339)
			}
			plan.Items = append(plan.Items, item)
			plan.HasDeletes = true
		}
	}
	plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(&baseDst))
	sum := plan.Summary()
	plan.IncrementalNote = fmt.Sprintf("增量同步：源端新增/改动 %d 项、源端已删 %d 项，未变化 %d 项（基线为 %s 前完成的那轮）",
		sum.ToUpload+sum.ToUpdate, sum.ToDelete, plan.SameCount, formatSnapshotAge(age))
	if logf != nil {
		logf(plan.IncrementalNote)
		if skippedSame > 0 {
			logf(fmt.Sprintf("增量核对：%d 项目标端已经是最新，跳过", skippedSame))
		}
		if skippedDelete > 0 {
			logf(fmt.Sprintf("增量核对：%d 个删除目标端已不存在或被改过，跳过", skippedDelete))
		}
	}
	// This round's snapshot: source-now + baseline target (the
	// promotion on completion applies the plan items to it).
	a.saveSnapshot(job, srcSnap, &baseDst, plan)
	return plan, nil
}
