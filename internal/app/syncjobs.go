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
	"github.com/luckzk/zy-drive/internal/sync"
)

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
func (a *App) PreviewJob(ctx context.Context, job *domain.SyncJob) (*sync.Plan, error) {
	src, err := a.ProviderFor(job.SrcMount)
	if err != nil {
		return nil, err
	}
	dst, err := a.ProviderFor(job.DstMount)
	if err != nil {
		return nil, err
	}
	// Scan-side index population (§21, v0.21.0): on the desktop
	// each List during the scan files its results into the local
	// search index (same table Browse writes) — zero extra
	// traversal. The Agent runs this same code with the wrapper
	// off (SetSearchIndexEnabled is desktop-only), so no index
	// is built on the server.
	src = a.withSearchIndex(job.SrcMount, src)
	dst = a.withSearchIndex(job.DstMount, dst)
	srcSnap, err := sync.Scan(ctx, src, job.SrcRef)
	if err != nil {
		return nil, fmt.Errorf("app: preview scan source: %w", err)
	}
	// Root kinds decide the file-root semantics. A Stat error means
	// "not provably a file": folder behaviour is kept, exactly as
	// Scan does, so a driver that cannot Stat a root changes
	// nothing. The kinds are read BEFORE the target scan: a
	// single-file source only needs one targeted Stat on the
	// target, never a recursive walk of the whole target folder.
	srcRoot, srcErr := src.Stat(ctx, job.SrcRef)
	dstRoot, dstErr := dst.Stat(ctx, job.DstRef)
	srcIsFile := srcErr == nil && !srcRoot.IsDir
	dstIsFile := dstErr == nil && !dstRoot.IsDir
	if len(srcSnap.Nodes) == 0 && srcIsFile {
		// Scan seeds a file root whenever Stat sees it, so an
		// empty snapshot for a file root means the scan itself
		// could not read it — never silently plan zero items.
		return nil, fmt.Errorf("app: preview: source %q is a single file but the scan found nothing under it — it may have been deleted, or the drive could not read it; no plan was built", job.SrcRef)
	}
	if dstIsFile && !srcIsFile {
		// A whole folder cannot sync into one file.
		return nil, fmt.Errorf("app: preview: target %q is a single file but the source is a folder — pick a folder as the target, or a single file as the source", job.DstRef)
	}
	var dstSnap *sync.Snapshot
	if srcIsFile && !dstIsFile {
		// Single file into a folder: the only target path that
		// can ever matter is DstRef/<source file name>. One Stat
		// answers it; the rest of the target folder — however
		// many files it holds — is not the sync target and must
		// not be listed, compared, or (Mirror) proposed for
		// deletion.
		dstSnap, err = sync.ScanTargetForFile(ctx, dst, job.DstRef, singleFileSnapName(srcSnap, job.SrcRef))
		if err != nil {
			return nil, fmt.Errorf("app: preview scan target: %w", err)
		}
	} else {
		dstSnap, err = sync.Scan(ctx, dst, job.DstRef)
		if err != nil {
			return nil, fmt.Errorf("app: preview scan target: %w", err)
		}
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
	switch job.Direction {
	case domain.DirectionBidirectional:
		srcChanges := sync.Compare(srcSnap, dstSnap, job.Compare, job.Exclude)
		dstChanges := sync.Compare(dstSnap, srcSnap, job.Compare, job.Exclude)
		plan := sync.BuildBidirectionalPlanWithLocal(job.ID, srcChanges, dstChanges, a.jobInvolvesLocal(job))
		plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(dstSnap))
		return plan, nil
	default:
		changes := sync.Compare(srcSnap, dstSnap, job.Compare, job.Exclude)
		plan := sync.BuildPlan(job.ID, job.Direction, changes)
		plan.ApplyDeletePolicy(a.DeletePolicyFor(job), countFiles(dstSnap))
		return plan, nil
	}
}

// singleFileSnapName returns the basename of the one file in a
// file-root snapshot — the key Scan seeded it with, "/"+name.
// Falls back to the source ref's basename when the snapshot does
// not carry exactly one key (defensive; Scan guarantees one, and
// the empty-snapshot guard above already rejected a file root
// that scanned to nothing).
func singleFileSnapName(snap *sync.Snapshot, srcRef string) string {
	for k := range snap.Nodes {
		if name := strings.TrimPrefix(k, "/"); name != "" {
			return name
		}
	}
	return path.Base(strings.Trim(srcRef, "/"))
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
	dst = sync.RootedProvider(ctx, dst, job.DstRef)
	runner := sync.NewRunner(a.Queue, conc, lim)
	// The policy is resolved here, at execution time — not taken
	// from the plan — so a plan built before the switch was turned
	// off cannot smuggle deletes past it (see Runner).
	run, err := runner.ExecuteWithPolicy(ctx, plan, a.DeletePolicyFor(job), src, dst, job.SrcMount, job.DstMount)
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
	run.Plan = &summary
	// The deferred-delete count survives in the run record both
	// as Run.DeferredDeletes and inside the plan summary
	// (plan_json), so the history page can show "删除已暂挂".
	run.DeferredDeletes = plan.DeferredDeleteCount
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
	if job.SrcMount == job.DstMount && job.SrcRef == job.DstRef {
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
		if job.DstMount == domain.LocalMountID && !domain.IsLocalRef(job.DstRef) {
			return fmt.Errorf("app: local target ref must start with local://")
		}
	}
	if job.RunOn == domain.RunOnLocal && job.AgentID != "" {
		return fmt.Errorf("app: agentId is set but runOn is local")
	}
	return nil
}

// ListSyncJobs returns saved jobs from SQLite (creation order). Empty
// when nothing was ever saved — never demo jobs.
func (a *App) ListSyncJobs() []*domain.SyncJob {
	if a.DB == nil {
		return []*domain.SyncJob{}
	}
	jobs, err := a.DB.ListSyncJobs()
	if err != nil {
		return []*domain.SyncJob{}
	}
	return jobs
}

// SaveSyncJob validates and persists a job, assigning an ID and
// timestamps when missing. Returns the stored job.
func (a *App) SaveSyncJob(job *domain.SyncJob) (*domain.SyncJob, error) {
	if err := ValidateJob(job); err != nil {
		return nil, err
	}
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
	if job.Compare == "" {
		job.Compare = domain.CompareSizeTime
	}
	if a.DB != nil {
		if err := a.DB.SaveSyncJob(job); err != nil {
			return nil, err
		}
	}
	return job, nil
}

// DeleteSyncJob removes a saved job. It never touches cloud data.
func (a *App) DeleteSyncJob(id string) error {
	if a.DB != nil {
		return a.DB.DeleteSyncJob(id)
	}
	return nil
}
