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
// it). An incremental run diffs source-now against the
// baseline and checks each planned item against the live
// target with one Stat — the target tree is never walked.
// Source-now comes from the change feed when the source is a
// Delta drive (Drive / OneDrive / Dropbox) with a cursor
// bound to the baseline (v0.72.73 免重扫增量, syncdelta.go),
// otherwise from rescanning only the source. Deletes follow
// the mode: copy never deletes;
// mirror/bidirectional delete what the baseline had and the
// source no longer has — plus pending deletes an earlier round
// held back (gate / switch off / recheck skip), which stay in
// the baseline target listing and are proposed again here —
// rechecked before execution (runner) and at plan time here.
// No baseline (never completed a round
// with this build, or settings changed since) is a human-word
// error telling the user to run a full sync first.

// promoteBaseline turns a completed round's snapshot into the
// incremental baseline. The stored target listing predates the
// round, so plan items are applied to it first (uploads/updates
// land, deletes vanish) — the baseline target is the target as
// the round left it, which the next incremental delete check
// compares against.
//
// Deletes that did not actually execute must stay in the
// baseline target listing, or the pending delete is forgotten
// (v0.72.53): the stored snapshot plan still carries delete
// items the safety gate stripped at run time (Agent runs and
// the local "只同步非删除部分" choice execute a WithoutDeletes
// copy), and the runner's pre-delete recheck can skip a delete
// whose target changed. executed is the plan that really ran
// (nil = assume the stored plan ran as-is); skippedDeletes are
// the recheck-skipped paths the engine reported. A stored
// delete absent from executed and not done-marked from an
// earlier segment was held back — keep its file. When the
// delete switch was off the stored plan has no delete items at
// all (DeferredDeleteCount > 0): the target listing already
// holds those files, so promoting as-is keeps them pending
// instead of refusing to advance the baseline.
func (a *App) promoteBaseline(jobID string, executed *sync.Plan, skippedDeletes []string) {
	if a.DB == nil || jobID == "" {
		return
	}
	row, ok, err := a.DB.GetSyncSnapshot(jobID)
	if err != nil || !ok || row.SrcJSON == "" {
		return
	}
	var plan sync.Plan
	_ = json.Unmarshal([]byte(row.PlanJSON), &plan)
	keptDeletes := map[string]bool{}
	for _, p := range skippedDeletes {
		keptDeletes[p] = true
	}
	if executed != nil {
		ranDeletes := map[string]bool{}
		for _, it := range executed.Items {
			if it.Action == domain.ActionDelete {
				ranDeletes[it.Path] = true
			}
		}
		done, _ := a.DB.ListSnapshotDone(jobID)
		for _, it := range plan.Items {
			if it.Action != domain.ActionDelete || ranDeletes[it.Path] {
				continue
			}
			if done[cache.SnapshotDoneKey{Path: it.Path, Action: string(it.Action), Size: it.Size}] {
				continue // deleted in an earlier segment
			}
			keptDeletes[it.Path] = true
		}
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
			if !keptDeletes[it.Path] {
				delete(dstSnap.Nodes, it.Path)
			}
		}
	}
	dstJSON, err := json.Marshal(&dstSnap)
	if err != nil {
		return
	}
	// Bind the change cursor captured before this round's scan
	// (v0.72.73). A snapshot without one (legacy round, capture
	// failed) keeps the previous baseline's cursor when the
	// settings fingerprint is unchanged: that cursor predates
	// this scan, so replaying from it re-reports changes the
	// new baseline already contains — the diff dedupes them —
	// while dropping it would force a rescan incremental.
	cursor := row.DeltaCursor
	if cursor == "" {
		if old, ok, err := a.DB.GetSyncBaseline(jobID); err == nil && ok &&
			old.Fingerprint == row.Fingerprint {
			cursor = old.DeltaCursor
		}
	}
	_ = a.DB.SaveSyncBaseline(&cache.SyncBaselineRow{
		JobID: jobID, Fingerprint: row.Fingerprint,
		SrcJSON: row.SrcJSON, DstJSON: string(dstJSON),
		ScannedAt: row.ScannedAt, DeltaCursor: cursor,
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

	srcRaw, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(job.DstMount)
	if err != nil {
		return nil, err
	}
	src := a.withSearchIndex(job.SrcMount, srcRaw)
	// Panel pause: gate in ctx (scan counting loops + page
	// hook) as well as in gatedProvider (List/Stat), same
	// as PreviewJobWithProgress.
	gate := a.jobGate(job.ID)
	if gate != nil {
		ctx = sync.WithPauseGate(ctx, gate)
		src = gatedProvider{Provider: src, gate: gate}
		dst = gatedProvider{Provider: dst, gate: gate}
	}
	if st, err := a.GetSettings(); err == nil {
		sync.SetScanConcurrency(st.SyncScanConcurrency)
	}
	age := time.Since(base.ScannedAt)

	// 免重扫增量 (v0.72.73): a Delta source (Drive / OneDrive /
	// Dropbox) with a cursor bound to the baseline replays the
	// change feed onto the baseline listing instead of
	// rescanning the source tree. handled=false means the
	// Delta path declined for a stated reason (logged inside)
	// and the rescan below is the safe way to not miss
	// anything; a dead cursor is handled inside by falling
	// back to a full round that rebuilds the baseline.
	if ds, ok := deltaSourceOf(srcRaw); ok && base.DeltaCursor != "" {
		plan, handled, err := a.deltaIncrementalPlan(ctx, job, ds, src, dst, base, &baseSrc, &baseDst, age, progress, logf)
		if handled {
			return plan, err
		}
	}

	// Rescan flavour: legacy baseline without a cursor, a
	// non-Delta source, or the Delta path declined. Capture a
	// fresh cursor BEFORE the scan so completing this round
	// binds it and the next incremental can skip the rescan.
	cursorToSave := captureDeltaCursor(ctx, srcRaw)
	if logf != nil {
		if cursorToSave != "" && base.DeltaCursor == "" {
			logf(fmt.Sprintf("增量同步（重扫源端）：基线还没有变更游标，这次只重新扫描源端和 %s 前完成那轮的基线比对，并捕获游标，下次增量免重扫；目标端不全扫、逐项核对", formatSnapshotAge(age)))
		} else {
			logf(fmt.Sprintf("增量同步（重扫源端）：只重新扫描源端，和 %s 前完成那轮的基线比对，目标端不全扫、逐项核对", formatSnapshotAge(age)))
		}
	}
	var hook sync.ScanProgress
	if progress != nil {
		hook = func(dirs, files int, folder string) { progress("scanning-src", dirs, files, folder) }
	}
	srcSnap, err := sync.ScanWithSharedLimiter(ctx, src, job.SrcRef, hook, sync.NewScanLimiter())
	if err != nil {
		return nil, fmt.Errorf("app: incremental scan source: %w", err)
	}
	// Pause holds before comparing / plan generation.
	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return nil, err
		}
	}
	if progress != nil {
		progress("comparing", 0, 0, "")
	}
	return a.buildIncrementalPlan(ctx, job, srcSnap, &baseSrc, &baseDst, dst, age, logf,
		"增量同步（重扫源端）", cursorToSave)
}

// buildIncrementalPlan is the shared tail of both incremental
// flavours (v0.72.73): diff source-now against the baseline
// source, Stat-check each planned item on the target (never a
// target walk), propose deletes with recheck + safety gate,
// re-propose held-back deletes, and persist this round's
// snapshot with the cursor to bind on completion. The rescan
// flavour passes a freshly scanned srcSnap; the Delta flavour
// passes the baseline with the change feed applied — the plan
// semantics from here on are identical, which is the point:
// 免重扫 must never mean a different (weaker) plan.
func (a *App) buildIncrementalPlan(ctx context.Context, job *domain.SyncJob, srcSnap, baseSrc, baseDst *sync.Snapshot, dst storage.Provider, age time.Duration, logf func(string), modeLabel, cursorToSave string) (*sync.Plan, error) {
	// Pause holds before plan generation (both incremental
	// flavours land here), and waitGate below re-checks it
	// per item: the per-item target Stats already wait via
	// gatedProvider, but a cancel while paused surfaces
	// there as a Stat error the plan logic would otherwise
	// absorb (skipped delete / kept upload) and still
	// return a plan. The gate check turns it back into an
	// abort, and no snapshot is saved for a cancelled plan.
	gate := sync.GateFromContext(ctx)
	waitGate := func() error {
		if gate != nil {
			return gate.Wait(ctx)
		}
		return ctx.Err()
	}
	if err := waitGate(); err != nil {
		return nil, err
	}
	changes := sync.Compare(srcSnap, baseSrc, domain.CompareChecksum, job.Exclude)
	dstRooted := sync.RootedProvider(ctx, dst, EffectiveDstRef(job))
	plan := &sync.Plan{JobID: job.ID, Direction: job.Direction, Incremental: true}
	skippedSame, skippedDelete := 0, 0
	// proposeDelete Stat-rechecks one delete candidate against
	// the live target (the runner rechecks again before
	// deleting): gone already, or changed since the baseline
	// round left it there → keep it, next full sync re-decides.
	// attempted dedupes the two candidate sources below.
	attemptedDelete := map[string]bool{}
	proposeDelete := func(path, note string) {
		if attemptedDelete[path] {
			return
		}
		attemptedDelete[path] = true
		want, hasWant := baseDst.Nodes[path]
		node, serr := dstRooted.Stat(ctx, path)
		if serr != nil {
			skippedDelete++
			return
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
				logf(fmt.Sprintf("增量删除跳过 %s：目标端在上次完成之后被改过，先保留，完整同步时再决定", path))
			}
			return
		}
		item := sync.PlanItem{Path: path, Action: domain.ActionDelete,
			Size: node.Size, DstSize: node.Size, Side: sync.PlanItemTarget,
			Note: note}
		if !node.ModTime.IsZero() {
			item.DstModTime = node.ModTime.Format(time.RFC3339)
		}
		plan.Items = append(plan.Items, item)
		plan.HasDeletes = true
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	for _, ch := range changes {
		if err := waitGate(); err != nil {
			return nil, err
		}
		switch ch.Kind {
		case sync.ChangeSame:
			if ch.Src != nil && !ch.Src.IsDir {
				plan.SameCount++
			}
		case sync.ChangeNew, sync.ChangeModified:
			item := sync.PlanItem{Path: ch.Path, Size: ch.Src.Size, Side: sync.PlanItemSource,
				Note: "增量：源端在上次完成之后新增/改动"}
			if !ch.Src.ModTime.IsZero() {
				item.SrcModTime = ch.Src.ModTime.Format(time.RFC3339)
			}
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
			case node.Size == ch.Src.Size && ((node.Hash != "" && ch.Src.Hash != "" && node.HashKind != "" && node.HashKind == ch.Src.HashKind && node.Hash == ch.Src.Hash) || node.ModTime.Equal(ch.Src.ModTime)):
				// Already identical on the target — proven by a
				// comparable hash or exact size+mtime. Size alone
				// (or a later target mtime, which cross-disk is
				// just the old version's upload stamp) does NOT
				// prove it for an item the baseline diff already
				// flagged as changed: skipping on that basis
				// would drop a same-size edit and the promoted
				// baseline would forget it.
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
			proposeDelete(ch.Path, "增量：源端在上次完成之后已删除")
		}
	}
	// Pending deletes from earlier rounds (v0.72.53): a file the
	// baseline target listing holds but the source no longer
	// has — held back by the safety gate, the delete switch, or
	// a pre-delete recheck skip — is proposed again here, or
	// incremental sync would forget it forever (only a full
	// rescan would notice). Files added to the target after the
	// baseline are not in the baseline listing, so they are
	// never proposed; excluded paths keep their full-sync
	// protection. Copy never deletes.
	if job.Direction != domain.DirectionCopy {
		var pending []string
		for path, node := range baseDst.Nodes {
			if node.IsDir || attemptedDelete[path] || sync.Matches(path, job.Exclude) {
				continue
			}
			if _, onSrc := srcSnap.Nodes[path]; onSrc {
				continue
			}
			pending = append(pending, path)
		}
		sort.Strings(pending)
		for _, path := range pending {
			if err := waitGate(); err != nil {
				return nil, err
			}
			proposeDelete(path, "增量：上一轮暂挂/跳过的删除，目标端仍有、源端没有")
		}
	}
	if err := waitGate(); err != nil {
		return nil, err
	}
	plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(baseDst))
	sum := plan.Summary()
	plan.IncrementalNote = fmt.Sprintf("%s：源端新增/改动 %d 项、待删除 %d 项，未变化 %d 项（基线为 %s 前完成的那轮）",
		modeLabel, sum.ToUpload+sum.ToUpdate, sum.ToDelete, plan.SameCount, formatSnapshotAge(age))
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
	// promotion on completion applies the plan items to it),
	// plus the change cursor this round consumed/captured so
	// completion binds it to the new baseline.
	a.saveSnapshotCursor(job, srcSnap, baseDst, plan, cursorToSave)
	return plan, nil
}
