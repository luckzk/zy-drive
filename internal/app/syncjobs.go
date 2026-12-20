// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/sync"
)

// EffectiveDstRef resolves the target folder a job actually
// syncs into (v0.33.0, Copy default target): the picked DstRef
// when set; in Copy mode, the right pane's current folder
// (DstCurrentRef) when nothing was picked; otherwise "" (mount
// root — the pre-v0.33.0 meaning of an empty DstRef, kept for
// Mirror / bidirectional and for jobs saved before this change).
// PreviewJob and runJob both resolve through here, so a preview
// and the run that executes its plan always target the same
// folder — the run never re-derives it from different state.
func EffectiveDstRef(job *domain.SyncJob) string {
	if job == nil {
		return ""
	}
	if strings.TrimSpace(job.DstRef) != "" {
		return job.DstRef
	}
	if job.Direction == domain.DirectionCopy {
		return strings.TrimSpace(job.DstCurrentRef)
	}
	return ""
}

// dstTargetDefaulted reports whether the job's target is the
// PreviewJob scans both sides of a sync job and returns the plan for
// user confirmation. It never deletes or uploads anything.
// Mirror and bidirectional plans may contain deletions; the UI must
// show the deletion list and require explicit confirmation.
//
// A job whose source root is a single file scans the target
// differently: only DstRef/<file name> is Stat'ed, never the whole
// target folder (ScanTargetForFile). The plan — and therefore the
// run, which executes the plan PreviewJob built — sees exactly
// the target file that matters.
//
// A Copy job whose target was never picked scans its default
// target in full, like every other direction (v0.53.0): the
// target is the right pane's current folder (EffectiveDstRef),
// and the whole tree is compared recursively — a source file
// nested under a subfolder now finds its identical target
// counterpart instead of planning as a fresh upload. The old
// shallow scan (v0.33.0, ScanShallow, one level only) traded
// that correctness for speed; the preview text itself was the
// evidence it was wrong. Trade-off, stated plainly: previewing
// a Copy job into a huge browsed folder is now slower, because
// the target tree is walked in full. Correctness of the plan
// wins — Copy never deletes, but a spurious re-upload of every
// nested file is not a plan the user can trust.
// PreviewProgress reports scan/compare phases while a plan is
// built inside a running task (v0.72.33): phase is
// "scanning-src" / "scanning-dst" / "comparing", dirs/files the
// cumulative counts for that side. Folder is set only on the
// once-per-folder event fired just before that folder is listed
// (v0.72.35 — the run log names every folder scanned).
// Nil hook = plain preview.
type PreviewProgress func(phase string, dirs, files int, folder string)

func (a *App) PreviewJob(ctx context.Context, job *domain.SyncJob) (*sync.Plan, error) {
	return a.PreviewJobWithProgress(ctx, job, nil)
}

func (a *App) PreviewJobWithProgress(ctx context.Context, job *domain.SyncJob, progress PreviewProgress) (*sync.Plan, error) {
	src, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(job.DstMount)
	if err != nil {
		return nil, err
	}
	// The target folder for every check below: the picked folder,
	// or the Copy-mode default (the right pane's current folder).
	dstRef := EffectiveDstRef(job)
	// Panel pause gate for a controlled task (nil on a plain
	// preview): resolved before the cursor capture so a
	// preview that starts while paused holds before its
	// first provider call, cursor capture included.
	gate := a.jobGate(job.ID)
	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return nil, err
		}
		ctx = sync.WithPauseGate(ctx, gate)
	}
	// Capture the source change cursor BEFORE the scan
	// (v0.72.73 免重扫增量): completing this round binds it to
	// the baseline, and the next incremental replays changes
	// from it instead of rescanning the source tree. Taken
	// from the raw provider — the wrappers below hide the
	// DeltaSource interface. Best-effort: no cursor just means
	// the next incremental rescans the source (and captures
	// one then).
	deltaCursor := captureDeltaCursor(ctx, src)
	// Scan-side index population (§21, v0.21.0): on the desktop
	// each List during the scan files its results into the local
	// search index (same table Browse writes) — zero extra
	// traversal. The Agent runs this same code with the wrapper
	// off (SetSearchIndexEnabled is desktop-only), so no index
	// is built on the server.
	src = a.withSearchIndex(job.SrcMount, src)
	dst = a.withSearchIndex(job.DstMount, dst)
	// Panel pause (v0.72.37): when this preview runs inside a
	// controlled task, holding pause also holds the scan.
	// The gate rides in ctx as well as in gatedProvider: the
	// scan's counting loops and recursive page hook check
	// the ctx gate, so counts freeze where the pause landed
	// and a Drive/Dropbox pagination holds between pages.
	if gate != nil {
		src = gatedProvider{Provider: src, gate: gate}
		dst = gatedProvider{Provider: dst, gate: gate}
	}
	// Root kinds decide the file-root semantics. A Stat error means
	// "not provably a file": folder behaviour is kept, exactly as
	// Scan does, so a driver that cannot Stat a root changes
	// nothing. The kinds are read BEFORE the scans: a single-file
	// source only needs one targeted Stat on the target, never a
	// recursive walk of the whole target folder.
	srcRoot, srcErr := src.Stat(ctx, job.SrcRef)
	dstRoot, dstErr := dst.Stat(ctx, dstRef)
	srcIsFile := srcErr == nil && !srcRoot.IsDir
	dstIsFile := dstErr == nil && !dstRoot.IsDir
	if dstIsFile && !srcIsFile {
		// A whole folder cannot sync into one file.
		return nil, fmt.Errorf("app: preview: target %q is a single file but the source is a folder — pick a folder as the target, or a single file as the source", dstRef)
	}
	// Both sides scan concurrently (v0.72.33): the serial
	// source-then-target walk doubled the preview wait on
	// nested trees, and an empty target still waited for the
	// whole source tree before its single List even started.
	// The two sides share one List limiter (v0.72.34), so the
	// total in flight stays at the scan bound even on
	// same-drive jobs — 8 per side risked provider 429s.
	if st, err := a.GetSettings(); err == nil {
		sync.SetScanConcurrency(st.SyncScanConcurrency)
	}
	limiter := sync.NewScanLimiter()
	type scanResult struct {
		snap *sync.Snapshot
		err  error
	}
	srcCh := make(chan scanResult, 1)
	dstCh := make(chan scanResult, 1)
	go func() {
		var hook sync.ScanProgress
		if progress != nil {
			hook = func(dirs, files int, folder string) { progress("scanning-src", dirs, files, folder) }
		}
		snap, err := sync.ScanWithSharedLimiter(ctx, src, job.SrcRef, hook, limiter)
		srcCh <- scanResult{snap, err}
	}()
	go func() {
		var snap *sync.Snapshot
		var err error
		if srcIsFile && !dstIsFile {
			// Single file into a folder: the only target path
			// that can ever matter is DstRef/<source file
			// name>. One Stat answers it; the rest of the
			// target folder — however many files it holds —
			// is not the sync target and must not be listed,
			// compared, or (Mirror) proposed for deletion.
			// The name comes from the source root Stat (the
			// same name Scan seeds the file snapshot with),
			// so this no longer waits for the source scan.
			name := path.Base(srcRoot.Name)
			if name == "" || name == "." || name == "/" {
				name = path.Base(strings.Trim(job.SrcRef, "/"))
			}
			snap, err = sync.ScanTargetForFile(ctx, dst, dstRef, name)
		} else {
			var hook sync.ScanProgress
			if progress != nil {
				hook = func(dirs, files int, folder string) { progress("scanning-dst", dirs, files, folder) }
			}
			snap, err = sync.ScanWithSharedLimiter(ctx, dst, dstRef, hook, limiter)
		}
		dstCh <- scanResult{snap, err}
	}()
	srcRes, dstRes := <-srcCh, <-dstCh
	srcSnap, dstSnap := srcRes.snap, dstRes.snap
	if srcRes.err != nil {
		return nil, fmt.Errorf("app: preview scan source: %w", srcRes.err)
	}
	if dstRes.err != nil {
		return nil, fmt.Errorf("app: preview scan target: %w", dstRes.err)
	}
	if len(srcSnap.Nodes) == 0 && srcIsFile {
		// Scan seeds a file root whenever Stat sees it, so an
		// empty snapshot for a file root means the scan itself
		// could not read it — never silently plan zero items.
		return nil, fmt.Errorf("app: preview: source %q is a single file but the scan found nothing under it — it may have been deleted, or the drive could not read it; no plan was built", job.SrcRef)
	}
	if srcIsFile && dstIsFile {
		// File-to-file: the target file receives the source file's
		// content, whatever the two files are named. Re-key the
		// target snapshot's single entry to the source file's name
		// so Compare sees one path instead of a spurious
		// upload-plus-delete pair.
		var srcKey string
		for k := range srcSnap.Nodes {
			srcKey = k
		}
		if srcKey != "" {
			for _, dn := range dstSnap.Nodes {
				nd := dn
				nd.Path = srcKey
				dstSnap.Nodes = map[string]domain.Node{srcKey: nd}
				break
			}
		}
	}
	// Pause holds before comparing too: a pause landing as
	// the scans finish must not let the compare/plan (and
	// its snapshot save) run through while paused. Cancel
	// while paused aborts with no plan built.
	if gate != nil {
		if err := gate.Wait(ctx); err != nil {
			return nil, err
		}
	}
	if progress != nil {
		progress("comparing", 0, 0, "")
	}
	switch job.Direction {
	case domain.DirectionBidirectional:
		srcChanges := sync.Compare(srcSnap, dstSnap, job.Compare, job.Exclude)
		dstChanges := sync.Compare(dstSnap, srcSnap, job.Compare, job.Exclude)
		plan := sync.BuildBidirectionalPlanWithLocal(job.ID, srcChanges, dstChanges, a.jobInvolvesLocal(job))
		plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(dstSnap))
		a.saveSnapshotCursor(job, srcSnap, dstSnap, plan, deltaCursor)
		return plan, nil
	default:
		changes := sync.Compare(srcSnap, dstSnap, job.Compare, job.Exclude)
		plan := sync.BuildPlan(job.ID, job.Direction, changes)
		plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(dstSnap))
		a.saveSnapshotCursor(job, srcSnap, dstSnap, plan, deltaCursor)
		return plan, nil
	}
}

// countFiles counts the files (not directories) in a snapshot —
// the §22 gate's percentage rule is measured against the target's
// file count.
func countFiles(snap *sync.Snapshot) int {
	n := 0
	for _, node := range snap.Nodes {
		if !node.IsDir {
			n++
		}
	}
	return n
}

// jobInvolvesLocal reports whether either side of the job is a
// local folder — the pseudo-mount "local" or a mount whose
// provider is local. §7: a local side's OS mtime cannot be
// compared with cloud server time, so its conflicts never offer
// "keep newer".
func (a *App) jobInvolvesLocal(job *domain.SyncJob) bool {
	return a.mountIsLocal(job.SrcMount) || a.mountIsLocal(job.DstMount)
}

func (a *App) mountIsLocal(mountID string) bool {
	if mountID == domain.LocalMountID {
		return true
	}
	for _, m := range a.ListMounts() {
		if m.ID == mountID {
			return m.Provider == domain.ProviderLocal
		}
	}
	return false
}

// RunJob executes a previously confirmed plan. The caller is
// responsible for having shown the plan to the user when the plan
// contains deletions.
//
// A job whose RunOn is not local is rejected here instead of
// silently running on the desktop, because the files would then
// move through the wrong machine. The Agent process runs such jobs
// through RunJobAsAgent instead.
func (a *App) RunJob(ctx context.Context, job *domain.SyncJob, plan *sync.Plan) (*domain.Run, error) {
	if err := ValidateJob(job); err != nil {
		return nil, err
	}
	if job.RunOn != domain.RunOnLocal {
		return nil, fmt.Errorf("app: job %q runs on an Agent; run it from the Agent (or push it there first)", job.Name)
	}
	return a.runJob(ctx, job, plan, true)
}

// RunJobAsAgent is the Agent process's entry point for a job stored
// in the Agent's own database. It is the same execution as RunJob
// except it accepts agent/server jobs and refuses local ones (a
// local-folder job can never run on a server: ValidateJob rejects
// it, and the Agent has no access to the desktop's disk anyway).
// The runner (internal/agentrun) persists the run record itself,
// so persist=false here — one writer per run, no duplicate rows.
// syncSpoolDir resolves where this process stages large sync
// copies for resumable upload (v0.72.67). The Agent sets
// SyncSpoolDir to a subdirectory of its config dir at startup —
// the one place it is guaranteed to be able to write. The
// desktop leaves it empty and gets the cache-dir default, as
// before. ok=false means no spool dir could be determined;
// runJob then leaves spooling off and copies take the pipe path.
// spoolDirForJob resolves the spool dir for one job
// (v0.72.68 不落盘流式传输): a NoSpool job gets "" — the
// runner's pipe path,边下边传不落盘、无断点续传。Every
// other job gets syncSpoolDir as before.
func (a *App) spoolDirForJob(job *domain.SyncJob) string {
	if job != nil && job.NoSpool {
		return ""
	}
	if dir, ok := a.syncSpoolDir(); ok {
		return dir
	}
	return ""
}

func (a *App) syncSpoolDir() (string, bool) {
	if a.SyncSpoolDir != "" {
		return a.SyncSpoolDir, true
	}
	dir, err := sync.DefaultSpoolDir()
	if err != nil || dir == "" {
		return "", false
	}
	return dir, true
}

func (a *App) RunJobAsAgent(ctx context.Context, job *domain.SyncJob, plan *sync.Plan) (*domain.Run, error) {
	if err := ValidateJob(job); err != nil {
		return nil, err
	}
	if job.RunOn == domain.RunOnLocal {
		return nil, fmt.Errorf("app: job %q runs locally; it cannot run on this Agent", job.Name)
	}
	return a.runJob(ctx, job, plan, false)
}

func (a *App) runJob(ctx context.Context, job *domain.SyncJob, plan *sync.Plan, persist bool) (*domain.Run, error) {
	// Panel pause/cancel (v0.72.37): reuse the task wrapper's
	// control when there is one, otherwise register our own so
	// even a direct run can be held/stopped from the panel.
	ctx, gate, cleanupControl := a.ensureJobControl(ctx, job.ID)
	defer cleanupControl()
	a.markJobRunning(job.ID, true)
	defer a.markJobRunning(job.ID, false)
	src, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(job.DstMount)
	if err != nil {
		return nil, err
	}
	conc, lim := a.transferEngineSettings()
	// Plan item paths are relative to each side's sync root (see
	// sync.Scan); re-attach the roots so execution touches the
	// right nodes — a job syncing /photos -> /backup reads
	// "/photos/a.txt" and writes "/backup/a.txt", while a job whose
	// root is a single file reads/writes that file itself
	// (sync.RootedProvider picks the wrapper by Stat).
	src = sync.RootedProvider(ctx, src, job.SrcRef)
	// The run targets the same folder the preview resolved
	// (EffectiveDstRef) — a Copy job whose target was never
	// picked executes into the current folder its preview used,
	// never the mount root the empty DstRef alone would mean.
	dst = sync.RootedProvider(ctx, dst, EffectiveDstRef(job))
	runner := sync.NewRunner(a.Queue, conc, lim)
	// 上传/下载并发分别设置：任务级 >0 用任务级，否则跟随
	// 全局设置默认并发（conc）。
	downConc, upConc := jobConcurrency(job, conc)
	runner.SetConcurrencyLimits(downConc, upConc)
	runner.Gate = gate
	// Daily-stats ledger (see transfer_stats.go): every sync copy
	// that completes records its bytes, classified by the job's
	// sides. One wiring point covers desktop local runs and
	// Agent runs alike — both go through runJob.
	copyKind := a.syncCopyKind(job)
	runner.OnCopyCompleted = func(size int64) { a.RecordTransferBytes(copyKind, size) }
	// Resumable sync copies (v0.49.0): large files spool to a
	// local dir so the destination driver can resume them part
	// by part across restarts. A missing/unusable spool dir only
	// disables spooling for the run — the pipe path still runs.
	// One wiring point covers desktop local runs and Agent runs
	// alike: both go through runJob; syncSpoolDir picks the
	// Agent's config-dir spool vs the desktop cache default.
	// A NoSpool job (v0.72.68) leaves SpoolDir empty on
	// purpose: pipe streaming, no disk staging, no resume.
	runner.SpoolDir = a.spoolDirForJob(job)
	// Per-file progress (v0.44.0): the Agent process installs
	// SyncProgressHook at startup so its runner can track a live
	// run; the desktop leaves it nil (local progress already
	// shows in the transfer queue). The hook is keyed by job ID,
	// not run ID: runJob creates its own run internally, so the
	// runner's run ID is not the one the Agent runner knows.
	// Per-step run log (v0.72.33 local, v0.72.35 Agent too):
	// every item start/result and every folder created lands in
	// the task card's log stream — on the Agent via SyncLogHook,
	// on the desktop into localProgress. One wiring point, so
	// the two can never drift into different detail levels.
	logLine := func(text string) {
		if a.SyncLogHook != nil {
			a.SyncLogHook(job.ID, text)
		} else {
			a.appendRunLog(job.ID, text)
		}
	}
	if job.NoSpool {
		logLine("本任务不落盘流式传输：边下边传不占磁盘，无断点续传，失败的文件从头重传")
	}
	runner.OnItemResult = func(runID string, item sync.PlanItem, err error) {
		action := map[domain.RunItemAction]string{
			domain.ActionUpload: "上传", domain.ActionUpdate: "更新",
			domain.ActionDelete: "删除", domain.ActionConflict: "冲突处理",
		}[item.Action]
		if action == "" {
			action = string(item.Action)
		}
		if err == nil && a.DB != nil {
			_ = a.DB.MarkSnapshotItemDone(job.ID, item.Path, string(item.Action), item.Size)
		}
		if a.SyncResultHook != nil {
			a.SyncResultHook(job.ID, item, err)
		} else {
			a.recordLocalResult(job.ID, item, err)
		}
		if err != nil {
			logLine(fmt.Sprintf("%s失败 %s：%v", action, item.Path, err))
		} else {
			logLine(fmt.Sprintf("%s完成 %s", action, item.Path))
		}
	}
	runner.OnLog = logLine
	runner.OnMkdir = func(dir string, err error) {
		if err != nil {
			logLine(fmt.Sprintf("创建文件夹失败 %s：%v（继续，上传时再报）", dir, err))
		} else {
			logLine(fmt.Sprintf("创建文件夹 %s", dir))
		}
	}
	itemSize := make(map[string]int64, len(plan.Items))
	for _, it := range plan.Items {
		itemSize[it.Path] = it.Size
	}
	if a.SyncProgressHook != nil {
		hook := a.SyncProgressHook
		runner.OnItemStart = func(runID, path string) {
			logLine(fmt.Sprintf("开始处理 %s", path))
			hook(job.ID, "start", path, itemSize[path])
		}
		runner.OnItemDone = func(runID, path string) { hook(job.ID, "done", path, itemSize[path]) }
		if a.SyncItemBytesHook != nil {
			ihook := a.SyncItemBytesHook
			runner.OnItemBytes = func(runID, path string, n int64) { ihook(job.ID, path, n) }
		}
		if a.SyncBytesHook != nil {
			bhook := a.SyncBytesHook
			runner.OnBytesCopied = func(runID string, n int64) { bhook(job.ID, n) }
		}
		if a.SyncPhaseBytesHook != nil {
			phook := a.SyncPhaseBytesHook
			runner.OnPhaseBytes = func(runID, phase string, n int64) { phook(job.ID, phase, n) }
		}
		if a.SyncPhaseSeedHook != nil {
			shook := a.SyncPhaseSeedHook
			runner.OnPhaseSeed = func(runID string, down, up int64) { shook(job.ID, down, up) }
		}
	} else {
		// Desktop local run (v0.48.0): track the same live
		// progress in-process so the sync page's poll shows
		// the same bytes/speed line as Agent jobs. Total is
		// known up front (the plan is already built); the
		// entry is dropped when the run ends and the finished
		// record takes over in /runs.
		a.initLocalProgress(job.ID, len(plan.Items), plan.TotalCopyBytes())
		a.runningMu.Lock()
		if e, ok := a.localProgress[job.ID]; ok {
			sum := plan.Summary()
			e.toUpload, e.toUpdate, e.toDelete = sum.ToUpload, sum.ToUpdate, sum.ToDelete
			e.deferredDeletes, e.conflicts = sum.DeferredDeletes, sum.Conflicts
			e.sameCount, e.filteredOut = plan.SameCount, plan.FilteredOut
			e.hasDeletes = plan.HasDeletes
			e.queue.Set(queueItemsFromPlan(plan))
			if e.prevRun == nil {
				e.prevRun = a.prevRunSummary(job.ID)
			}
		}
		a.runningMu.Unlock()
		defer a.clearLocalProgress(job.ID)
		runner.OnItemStart = func(runID, path string) {
			logLine(fmt.Sprintf("开始处理 %s", path))
			a.recordLocalProgress(job.ID, runID, "start", path, itemSize[path])
		}
		runner.OnItemDone = func(runID, path string) { a.recordLocalProgress(job.ID, runID, "done", path, itemSize[path]) }
		runner.OnBytesCopied = func(runID string, n int64) { a.recordLocalBytes(job.ID, n) }
		runner.OnPhaseBytes = func(runID, phase string, n int64) { a.recordLocalPhaseBytes(job.ID, phase, n) }
		runner.OnPhaseSeed = func(runID string, down, up int64) { a.recordLocalPhaseSeed(job.ID, down, up) }
		runner.OnItemBytes = func(runID, path string, n int64) { a.recordLocalItemBytes(job.ID, path, n) }
	}
	// The policy is resolved here, at execution time — not taken
	// from the plan — so a plan built before the switch was turned
	// off cannot smuggle deletes past it (see Runner).
	a.runningMu.Lock()
	if e, ok := a.localProgress[job.ID]; ok && e.runID != "" {
		runner.RunID = e.runID
	}
	a.runningMu.Unlock()
	run, err := runner.ExecuteWithPolicy(ctx, plan, a.DeletePolicyFor(job), src, dst, job.SrcMount, job.DstMount)
	switch {
	case err == nil:
		// plan is what really ran (gate-stripped copy included);
		// the recheck-skipped deletes ride along so the
		// baseline keeps those files pending (v0.72.53).
		a.completeSnapshot(job.ID, plan, runner.SkippedDeletePaths)
	case ctx.Err() != nil:
		a.SetSnapshotOutcome(job.ID, "cancelled")
	default:
		a.SetSnapshotOutcome(job.ID, "failed")
	}
	if persist {
		a.recordRun(job, plan, run)
	}
	if err != nil {
		a.Events().Publish(Event{Type: EventJobFailed, JobID: job.ID, Message: err.Error()})
		return run, err
	}
	a.Events().Publish(Event{Type: EventJobDone, JobID: job.ID})
	return run, nil
}

// recordRun persists a finished desktop run (run row + plan items)
// and updates the job's LastRunAt/LastRunOK, so the run history the
// UI shows is real data, not a live-only event. A run that is still
// executing has no row yet — the transfer queue shows its progress
// until it finishes.
func (a *App) recordRun(job *domain.SyncJob, plan *sync.Plan, run *domain.Run) {
	if a.DB == nil || run == nil {
		return
	}
	summary := plan.Summary()
	// The deferred-delete count survives in the run record both
	// as Run.DeferredDeletes and inside the plan summary
	// (plan_json), so the history page can show "删除已暂挂".
	// The engine already counted its recheck-skipped deletes
	// into run.DeferredDeletes (v0.72.53); the plan's stripped
	// deletes are disjoint from those, so add, never overwrite.
	run.DeferredDeletes += plan.DeferredDeleteCount
	summary.DeferredDeletes = run.DeferredDeletes
	run.Plan = &summary
	_ = a.DB.SaveRun(run)
	items := make([]domain.RunItem, 0, len(plan.Items))
	for _, it := range plan.Items {
		items = append(items, domain.RunItem{
			RunID: run.ID, Path: it.Path, Action: it.Action,
			Size: it.Size, Note: it.Note, Done: run.Status == domain.RunCompleted,
		})
	}
	_ = a.DB.SaveRunItems(run.ID, items)
	now := time.Now().UTC()
	job.LastRunAt = &now
	job.LastRunOK = run.Status == domain.RunCompleted
	if job.LastRunOK {
		job.LastSuccessAt = &now
	}
	_ = a.DB.SaveSyncJob(job)
}

// ValidateJob checks a job configuration before it is saved. In
// particular: a bidirectional job needs a baseline (first run must be a
// Resync), and source and target must be different mounts/paths.
// Local-folder sides (mount "local", refs "local://...") may only run
// on the desktop: a server Agent has no access to this machine's disk.
func ValidateJob(job *domain.SyncJob) error {
	if job.SrcMount == "" || job.DstMount == "" {
		return fmt.Errorf("app: sync job needs source and target mounts")
	}
	// The checks below read the effective target: a Copy job
	// whose target was never picked resolves to the current
	// folder (DstCurrentRef), so the same-folder and local-ref
	// rules judge the folder that will actually be written.
	dstRef := EffectiveDstRef(job)
	if job.SrcMount == job.DstMount && job.SrcRef == dstRef {
		return fmt.Errorf("app: sync source and target are the same folder")
	}
	switch job.Direction {
	case domain.DirectionCopy, domain.DirectionMirror, domain.DirectionBidirectional:
	default:
		return fmt.Errorf("app: unknown sync direction %q", job.Direction)
	}
	switch job.RunOn {
	case domain.RunOnLocal, domain.RunOnServer, domain.RunOnAgent:
	default:
		return fmt.Errorf("app: unknown runOn %q", job.RunOn)
	}
	if job.SrcMount == domain.LocalMountID || job.DstMount == domain.LocalMountID {
		if job.RunOn != domain.RunOnLocal {
			return fmt.Errorf("app: a job with a local folder can only run on this machine (runOn=local), not on an Agent")
		}
		if job.SrcMount == domain.LocalMountID && !domain.IsLocalRef(job.SrcRef) {
			return fmt.Errorf("app: local source ref must start with local://")
		}
		if job.DstMount == domain.LocalMountID && !domain.IsLocalRef(dstRef) {
			return fmt.Errorf("app: local target ref must start with local://")
		}
	}
	if job.RunOn == domain.RunOnLocal && job.AgentID != "" {
		return fmt.Errorf("app: agentId is set but runOn is local")
	}
	if job.UploadConcurrency < 0 || job.UploadConcurrency > 16 {
		return fmt.Errorf("上传并发须为 0（跟随全局设置）或 1–16，当前填的是 %d", job.UploadConcurrency)
	}
	if job.DownloadConcurrency < 0 || job.DownloadConcurrency > 16 {
		return fmt.Errorf("下载并发须为 0（跟随全局设置）或 1–16，当前填的是 %d", job.DownloadConcurrency)
	}
	return nil
}

// jobConcurrency resolves a job's effective download/upload
// concurrency: a per-job value >0 wins, 0 (or unset) follows
// the global Settings concurrency.
func jobConcurrency(job *domain.SyncJob, global int) (down, up int) {
	down, up = global, global
	if job == nil {
		return down, up
	}
	if job.DownloadConcurrency > 0 {
		down = job.DownloadConcurrency
	}
	if job.UploadConcurrency > 0 {
		up = job.UploadConcurrency
	}
	return down, up
}

// ListSyncJobs returns saved jobs from SQLite (newest first). Empty
// when nothing was ever saved — never demo jobs.
func (a *App) ListSyncJobs() []*domain.SyncJob {
	if a.DB == nil {
		return []*domain.SyncJob{}
	}
	jobs, err := a.DB.ListSyncJobs()
	if err != nil {
		return []*domain.SyncJob{}
	}
	// v0.72.10: NextRunAt is computed fresh for display — the
	// stored value is only refreshed by the Agent runner, so a
	// desktop-local job's stored value is nil or stale. Enabled
	// + scheduled jobs get the real next run; manual/disabled
	// jobs get nil (the card hides the row, never invents one).
	now := time.Now()
	for _, j := range jobs {
		// v0.72.61: local jobs derive 上次成功 from their run
		// records (covers runs from before last_success_at
		// existed); Agent jobs carry the stamp corrected from
		// the Agent on every progress poll.
		if j.RunOn == domain.RunOnLocal {
			if last, ok, success, err := a.DB.RunStamps(j.ID); err == nil {
				if last != nil {
					j.LastRunAt, j.LastRunOK = last, ok
				}
				if success != nil {
					j.LastSuccessAt = success
				}
			}
		}
		j.NextRunAt = nil
		if j.Enabled && j.Schedule != "" && !j.Continuous {
			if next, err := scheduler.NextRun(j.Schedule, now); err == nil && !next.IsZero() {
				j.NextRunAt = &next
			}
		}
	}
	return jobs
}

// normalizeLocalJob is the backend backstop for local-folder
// jobs (pseudo-mount "local" or a provider=local mount, which
// ValidateJob cannot see): they can only run on this machine —
// an Agent runOn is rejected here rather than silently moved —
// and NoSpool is meaningless for a local side, so a stale value
// is cleared on save. Continuous is NOT cleared: a local source
// continuous-syncs via the fsnotify tree watch
// (continuous_local.go), and a cloud source with a local target
// keeps its change-cursor watch. The editor hides the
// meaningless settings and switches stock Agent jobs back to
// local with a Toast before saving; this guards other callers.
func (a *App) normalizeLocalJob(job *domain.SyncJob) error {
	if !a.jobInvolvesLocal(job) {
		return nil
	}
	if job.RunOn != domain.RunOnLocal {
		return fmt.Errorf("app: a job with a local folder can only run on this machine (runOn=local), not on an Agent")
	}
	job.NoSpool = false
	return nil
}

// SaveSyncJob validates and persists a job, assigning an ID and
// timestamps when missing. Returns the stored job.
//
// A Copy job saved with no picked target stores the folder that
// was current when it was saved (DstCurrentRef materialized into
// DstRef): the stored job is self-contained, so a later run —
// from the list, on a schedule, or from an Agent bundle —
// targets that same folder instead of silently falling back to
// the mount root once the transient DstCurrentRef is gone. The
// transient field itself is cleared on the returned job.
func (a *App) SaveSyncJob(job *domain.SyncJob) (*domain.SyncJob, error) {
	if err := a.normalizeLocalJob(job); err != nil {
		return nil, err
	}
	if err := ValidateJob(job); err != nil {
		return nil, err
	}
	if job.Direction == domain.DirectionCopy && strings.TrimSpace(job.DstRef) == "" && strings.TrimSpace(job.DstCurrentRef) != "" {
		job.DstRef = strings.TrimSpace(job.DstCurrentRef)
	}
	job.DstCurrentRef = ""
	now := time.Now().UTC()
	if job.ID == "" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, fmt.Errorf("app: save sync job: %w", err)
		}
		job.ID = "job-" + hex.EncodeToString(b[:])
		job.CreatedAt = now
	}
	job.UpdatedAt = now
	// v0.72.40: 保存不许把已有任务名/上次运行抹掉——编辑器
	// 或旧客户端带着空名/未命名/空 lastRun 保存时，保留库里
	// 的原值（用户实测 AiGo2OD 变「未命名同步任务」）。
	if a.DB != nil && job.ID != "" {
		if existing, err := a.DB.GetSyncJob(job.ID); err == nil && existing != nil {
			if (strings.TrimSpace(job.Name) == "" || job.Name == "未命名同步任务") && existing.Name != "" && existing.Name != "未命名同步任务" {
				job.Name = existing.Name
			}
			if job.LastRunAt == nil && existing.LastRunAt != nil {
				job.LastRunAt = existing.LastRunAt
				job.LastRunOK = existing.LastRunOK
			}
			if job.LastSuccessAt == nil && existing.LastSuccessAt != nil {
				job.LastSuccessAt = existing.LastSuccessAt
			}
			if job.CreatedAt.IsZero() {
				job.CreatedAt = existing.CreatedAt
			}
		}
	}
	if job.Compare == "" {
		job.Compare = domain.CompareSizeTime
	}
	if a.DB != nil {
		if err := a.DB.SaveSyncJob(job); err != nil {
			return nil, err
		}
	}
	// 持续同步 watcher follows the saved switch (v0.72.57):
	// turning it on starts watching, off/paused stops it.
	a.StartContinuousWatchers()
	return job, nil
}

// DeleteSyncJob removes a saved job. It never touches cloud data.
func (a *App) DeleteSyncJob(id string) error {
	if a.DB != nil {
		if err := a.DB.DeleteSyncJob(id); err != nil {
			return err
		}
		_ = a.DB.DeleteSyncWatchState(id)
	}
	a.StartContinuousWatchers()
	return nil
}
