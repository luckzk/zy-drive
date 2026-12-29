// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// Runner executes a confirmed Plan by decomposing it into Transfers.
// It never invents work: Execute only runs items that are in the plan.
//
// Delete enforcement (§20/§22) is re-checked here from the plan's
// actual items — the stored HasDeletes flag is NOT trusted: a stale
// plan (built before the switch was turned off) or a hand-built
// plan can carry delete items with HasDeletes=false, and the old
// comment claiming a re-check existed was wrong (there was none).
// The real check now lives in ExecuteWithPolicy: deletes with the
// switch off are refused, and a tripped gate without the user's
// explicit confirmation is refused. Callers that already applied
// the policy at preview time pass it in; Execute keeps the legacy
// signature for direct callers and assumes an already-confirmed
// plan (deletes allowed, default gate thresholds).
type Runner struct {
	// RunID, when set, is the run record's ID (v0.72.39: the
	// task wrapper mints it up front so the persisted panel
	// detail and the run history share one ID).
	RunID     string
	Transfers *transfer.Queue
	// Concurrency is the parallel-copy cap from Settings (V0.9.0:
	// the engine used to copy strictly one file at a time). Deletes
	// are still sequential and last.
	concurrency int
	// downloadConcurrency / uploadConcurrency 是下载/上传
	// 各自的并发上限（任务级分别设置），NewRunner 时两者
	// 默认 = concurrency，SetConcurrencyLimits 可分别改。
	// executeCopies 据此建一对 phase 信号量存下面两字段，
	// copyFile 各路径内获取；nil（直接调 copyFile 的测试
	// 路径）时不限流，保持旧行为。
	downloadConcurrency int
	uploadConcurrency   int
	downloadSem         *transfer.Semaphore
	uploadSem           *transfer.Semaphore
	limiter             *transfer.Limiter
	// OnItemStart / OnItemDone are optional per-file progress
	// hooks (v0.44.0), called with the run ID and the item path:
	// start fires before a copy/delete begins, done after it
	// succeeds. The Agent runner wires them to its live progress
	// map; the desktop leaves them nil. A nil hook is never
	// called, so existing callers pay nothing.
	OnItemStart func(runID, path string)
	OnItemDone  func(runID, path string)
	// OnItemResult (v0.72.33) fires once per finished item —
	// copy, conflict or delete — with its error (nil on
	// success): the run log's per-file lines. Goroutine-safe
	// receiver required, like OnBytesCopied.
	OnItemResult func(runID string, item PlanItem, err error)
	// OnMkdir (v0.72.35) fires once per destination folder the
	// run actually creates (ensureParentDirs), with its error
	// (nil on success): the run log's "创建文件夹" lines.
	// Folders that already exist do not fire. Goroutine-safe
	// receiver required — same-depth creations run in parallel.
	OnMkdir func(dir string, err error)
	// OnLog (v0.72.50) receives human-word run-log lines that
	// are neither an item result nor a mkdir — currently the
	// pre-delete recheck skipping a file the target side
	// changed since the scan. Nil = lines dropped (the skip
	// itself still happens).
	OnLog func(text string)
	// OnBytesCopied is the byte counter (v0.48.0): called from
	// the copy writer goroutine with the bytes just read from
	// the source, chunk by chunk (io.Copy's 32 KiB reads). The
	// receiver must be goroutine-safe — copies run in parallel.
	// A nil hook is never called.
	OnBytesCopied func(runID string, n int64)
	// OnItemBytes (v0.72.37) is OnBytesCopied split by item:
	// the bytes just moved for one file, so the panel can show
	// the current file's own percentage even when copies run
	// in parallel. Same goroutine-safety rule.
	OnItemBytes func(runID, path string, n int64)
	// OnPhaseBytes splits transfer bytes by side so the panel
	// can show download vs upload rates and the backlog
	// between them (which end is the bottleneck was invisible
	// from the single combined counter): phase "download" is
	// bytes read from the source, "upload" bytes the
	// destination driver consumed (pipe) or read from the
	// spool/local file (resumable). Raw counts, not
	// high-water filtered: a retry re-moving bytes is real
	// traffic on that side. Goroutine-safe receiver required.
	OnPhaseBytes func(runID, phase string, n int64)
	// OnPhaseSeed reports resume-seed bytes for the split
	// counters: down = bytes already sitting in a reused
	// spool (or, for a seekable local source, already held
	// by the server), up = bytes the server already holds.
	// Seeds make the backlog truthful on a rerun (spool
	// remainder awaiting upload) without counting as fresh
	// traffic in the rates/average. Delta-only per item: a
	// retry in the same run never seeds twice.
	// Goroutine-safe receiver required.
	OnPhaseSeed func(runID string, down, up int64)
	// Gate (v0.72.37), when set, is the panel's pause switch:
	// checked before each item/delete and inside the counting
	// readers, so pausing holds the run in place mid-file.
	// Nil = never paused (existing callers unchanged).
	Gate *PauseGate
	// OnCopyCompleted is called once per file a copyFile call
	// finishes successfully, with the file's size. The app layer
	// wires it to the daily-stats ledger (see
	// cache.RecordTransferBytes): only completed copies count
	// toward 本日 / 本周 totals — a copy that fails mid-file
	// contributes nothing. It fires for ordinary copies and for
	// conflict copies alike (including reverse copies,
	// target → source); the receiver classifies the direction.
	// A nil hook is never called.
	OnCopyCompleted func(size int64)
	// SkippedDeletePaths (v0.72.53) collects the delete items
	// the pre-delete recheck skipped while the target file is
	// still there (edited since the scan, recheck failed, or a
	// folder gained new files): those deletes did NOT happen,
	// so the caller must keep the files in the incremental
	// baseline's target listing or the pending delete is
	// forgotten. A target already gone is resolved and never
	// lands here. Reset at the start of every Execute.
	SkippedDeletePaths []string
	// SpoolDir is where large sync copies stage the source file
	// before a resumable upload (v0.49.0, see copyFileResumable
	// and spool.go). "" disables spooling: every copy takes the
	// old pipe path exactly as before. The app sets it at runJob
	// time — DefaultSpoolDir (cache dir) on the desktop, a
	// subdirectory of the Agent's config dir on the Agent
	// (v0.72.67: the Agent service user's home may not exist, so
	// ~/.cache spooling silently never worked there); tests that
	// never set it keep the old behaviour.
	SpoolDir string
	// spoolMu guards the once-per-run spool probe (v0.72.67):
	// the first resumable candidate creates SpoolDir and sweeps
	// old spools; if that fails, spooling is disabled for the
	// whole run and the failure is logged once — before, every
	// large file retried MkdirAll and logged its own
	// permission-denied line (15705 of them in three days on
	// the Agent). Reset at the start of every Execute.
	spoolMu      sync.Mutex
	spoolChecked bool
	spoolOK      bool
	// retryWait overrides the per-item transient-error backoff
	// (v0.72.67); nil = itemRetryWait's defaults. Tests set it
	// to keep retry cases fast.
	retryWait func(attempt int, err error) time.Duration
}

// NewRunner returns a Runner backed by the given transfer queue.
// concurrency <= 0 defaults to 2; limiter may be nil (unlimited).
func NewRunner(q *transfer.Queue, concurrency int, limiter *transfer.Limiter) *Runner {
	if concurrency <= 0 {
		concurrency = 2
	}
	return &Runner{
		Transfers: q, concurrency: concurrency, limiter: limiter,
		downloadConcurrency: concurrency, uploadConcurrency: concurrency,
	}
}

// SetConcurrencyLimits sets the download and upload phase
// concurrency separately (同步任务上传/下载并发分别设置).
// A value <= 0 falls back to the runner's base concurrency;
// both are clamped to 1–16.
func (r *Runner) SetConcurrencyLimits(download, upload int) {
	r.downloadConcurrency = clampPhaseConcurrency(download, r.concurrency)
	r.uploadConcurrency = clampPhaseConcurrency(upload, r.concurrency)
}

func clampPhaseConcurrency(v, fallback int) int {
	if v <= 0 {
		v = fallback
	}
	if v < 1 {
		v = 1
	}
	if v > 16 {
		v = 16
	}
	return v
}

// acquirePhase takes one slot from a phase semaphore (nil =
// unlimited, the direct-copyFile test path) and returns its
// release func. Failure returns ctx.Err() — the caller was
// cancelled while waiting, never a slot leak.
func acquirePhase(ctx context.Context, sem *transfer.Semaphore) (func(), error) {
	if sem == nil {
		return func() {}, nil
	}
	if !sem.Acquire(ctx) {
		return nil, ctx.Err()
	}
	return sem.Release, nil
}

func (r *Runner) acquireDownload(ctx context.Context) (func(), error) {
	return acquirePhase(ctx, r.downloadSem)
}

func (r *Runner) acquireUpload(ctx context.Context) (func(), error) {
	return acquirePhase(ctx, r.uploadSem)
}

// ErrDeletesDisabled / ErrDeleteGate are the sentinel errors for
// the two engine-level delete refusals. Callers can match them
// with errors.Is; the message always carries the counts.
var (
	ErrDeletesDisabled = fmt.Errorf("sync: 删除未开启")
	ErrDeleteGate      = fmt.Errorf("sync: 删除安全闸已触发")
)

// Execute runs plan items — see ExecuteWithPolicy. It assumes the
// plan was already confirmed by the caller (deletes allowed, gate
// at the defaults); the app/agent paths use ExecuteWithPolicy with
// the real policy instead.
func (r *Runner) Execute(ctx context.Context, plan *Plan, src, dst storage.Provider, srcMount, dstMount string) (*domain.Run, error) {
	confirmed := DeletePolicy{Enabled: true, GateMaxCount: DefaultDeleteGateMaxCount, GateMaxPercent: DefaultDeleteGateMaxPercent}
	return r.ExecuteWithPolicy(ctx, plan, confirmed, src, dst, srcMount, dstMount)
}

// ExecuteWithPolicy runs plan items under the resolved delete
// policy, streaming file contents through io.Pipe so cross-cloud
// copies never touch local disk. Copies run in parallel up to the
// concurrency cap; deletions are applied last and sequentially so
// a failure mid-run leaves the target recoverable. A single item
// failure no longer cancels the rest (v0.72.67): transient errors
// retry per item, a file that still fails is recorded and the
// remaining items run to completion, and only then does the run
// report failure (with the failure count) so the snapshot keeps
// the failed items for the next round. Only the caller's ctx
// (user cancel) stops the run early. Deletes still run only when
// every copy succeeded — a partially-failed copy phase must not
// delete target files on top of an incomplete sync.
//
// The delete re-check (this is the check run.go used to only claim):
// the delete count is recomputed from the plan items, not read
// from HasDeletes; if the plan contains deletes while the policy
// forbids them, or the gate tripped and the plan carries no user
// confirmation (ConfirmDeletes), the run is refused BEFORE
// anything executes — no file is copied or deleted.
func (r *Runner) ExecuteWithPolicy(ctx context.Context, plan *Plan, policy DeletePolicy, src, dst storage.Provider, srcMount, dstMount string) (*domain.Run, error) {
	policy = policy.Normalize()
	r.SkippedDeletePaths = nil
	r.spoolMu.Lock()
	r.spoolChecked, r.spoolOK = false, false
	r.spoolMu.Unlock()
	runID := r.RunID
	if runID == "" {
		runID = fmt.Sprintf("run-%d", transfer.NowUnixNano())
	}
	run := &domain.Run{
		ID:        runID,
		JobID:     plan.JobID,
		Status:    domain.RunRunning,
		StartedAt: transfer.Now(),
	}
	fail := func(err error) (*domain.Run, error) {
		run.Status = domain.RunFailed
		run.Error = err.Error()
		return run, err
	}
	// Real delete re-check: recount from the items.
	deleteCount := plan.CountDeletes()
	plan.DeleteCount = deleteCount
	plan.HasDeletes = deleteCount > 0
	if deleteCount > 0 && !policy.Enabled {
		return fail(fmt.Errorf("%w：计划含 %d 个删除操作，同步删除默认是关的（设置 → 同步默认，或给这个任务单独开删除开关）", ErrDeletesDisabled, deleteCount))
	}
	if deleteCount > 0 {
		if tripped, reason := policy.GateTripped(deleteCount, plan.TargetFileCount); tripped {
			plan.GateTriggered = true
			plan.GateReason = reason
			if !plan.ConfirmDeletes {
				return fail(fmt.Errorf("%w：%s，请在删除确认里选“确认删除并执行”或“只同步非删除部分”", ErrDeleteGate, reason))
			}
		} else {
			plan.GateTriggered = false
			plan.GateReason = ""
		}
	}
	if err := validateConflictChoices(plan); err != nil {
		return fail(err)
	}
	// Sweep the destination's abandoned multipart uploads
	// (v0.68.0, P1-5): an S3 upload interrupted by a crash or a
	// killed process leaves its parts billing storage until
	// something aborts it, and the resumable path deliberately
	// never aborts (aborting would throw resumable work away).
	// The sweep runs once per run, on the destination only —
	// the Agent runs sync jobs on a schedule, which is the
	// periodic cadence, and desktop runs sweep the same way.
	// Best-effort like sweepOldSpools: a failed sweep is logged
	// and never fails the run.
	sweepIncompleteUploads(ctx, dst)
	// Deletes last.
	var deletes, copies []PlanItem
	for _, item := range plan.Items {
		if item.Action == domain.ActionDelete {
			deletes = append(deletes, item)
			continue
		}
		copies = append(copies, item)
	}
	// Create the destination parent directories before the
	// parallel copies: a fresh destination tree has none of
	// them, and a cloud Upload that resolves its parent fails
	// the whole run on the first nested file without them
	// (v0.42.0: an Agent run on 2026-12-01 failed 39 uploads
	// to an empty /Drime tree on OneDrive this way).
	r.ensureParentDirs(ctx, copies, dst)
	if err := r.executeCopies(ctx, plan, copies, src, dst, srcMount, dstMount, run); err != nil {
		run.Status = domain.RunFailed
		run.Error = err.Error()
		return run, err
	}
	// Deepest first: a directory is deleted only after its
	// contents, so a RemoveAll-style driver never makes a
	// later file delete fail with "not found".
	sort.SliceStable(deletes, func(i, j int) bool {
		return strings.Count(deletes[i].Path, "/") > strings.Count(deletes[j].Path, "/")
	})
	// One failed delete does not stop the rest either
	// (v0.72.67, same rule as copies): record it, keep deleting,
	// report the count at the end. A user cancel still stops
	// immediately via the gate / ctx checks.
	var deleteErrs []error
	for _, item := range deletes {
		if r.Gate != nil {
			if err := r.Gate.Wait(ctx); err != nil {
				run.Status = domain.RunFailed
				run.Error = err.Error()
				return run, err
			}
		}
		if r.OnItemStart != nil {
			r.OnItemStart(run.ID, item.Path)
		}
		// Pre-delete recheck (v0.72.50): a plan resumed from
		// an old snapshot deletes based on a scan that may be
		// hours or days old. If the target file changed since
		// that scan, it is no longer the file the plan meant
		// to delete — skip it and say so in the log; the next
		// round's fresh scan re-decides. Fresh plans skip the
		// recheck (their scan just ran). A skipped delete is
		// neither success nor failure: no OnItemResult, so it
		// is not counted and not marked done.
		if plan.Resume != nil || plan.Incremental {
			if reason, resolved := r.deleteRecheck(ctx, dst, item); reason != "" {
				if !resolved {
					// The file is still on the target: report
					// the held-back delete (count + path) so
					// the run record and the incremental
					// baseline do not pretend it happened
					// (v0.72.53).
					r.SkippedDeletePaths = append(r.SkippedDeletePaths, item.Path)
					run.DeferredDeletes++
				}
				if r.OnLog != nil {
					r.OnLog(fmt.Sprintf("跳过删除 %s：%s", item.Path, reason))
				}
				if r.OnItemDone != nil {
					r.OnItemDone(run.ID, item.Path)
				}
				continue
			}
		}
		if err := dst.Delete(ctx, item.Path); err != nil {
			if ctx.Err() != nil {
				run.Status = domain.RunFailed
				run.Error = ctx.Err().Error()
				return run, ctx.Err()
			}
			if r.OnItemResult != nil {
				r.OnItemResult(run.ID, item, err)
			}
			deleteErrs = append(deleteErrs, fmt.Errorf("sync: delete %s: %w", item.Path, err))
			continue
		}
		if r.OnItemDone != nil {
			r.OnItemDone(run.ID, item.Path)
		}
		if r.OnItemResult != nil {
			r.OnItemResult(run.ID, item, nil)
		}
	}
	if len(deleteErrs) > 0 {
		err := aggregateItemErrors(deleteErrs, "删除")
		run.Status = domain.RunFailed
		run.Error = err.Error()
		return run, err
	}
	run.Status = domain.RunCompleted
	now := transfer.Now()
	run.EndedAt = &now
	return run, nil
}

// deleteRecheck reports why a resumed plan's delete item must
// not execute ("" = safe to delete): the target node is gone
// already, its size/modtime no longer matches the scan, or it
// is a directory that still holds entries the plan did not
// delete (new files arrived since the scan — a recursive
// delete would take them too). A Stat failure other than
// not-found also blocks the delete: when in doubt, keep the
// file and let the next scan decide. The second result is
// true only for the already-gone case: that delete is
// resolved (nothing left to hold back), every other skip
// leaves the file on the target as a pending delete.
func (r *Runner) deleteRecheck(ctx context.Context, dst storage.Provider, item PlanItem) (string, bool) {
	node, err := dst.Stat(ctx, item.Path)
	if err != nil {
		if storage.IsNotFound(err) {
			return "目标端已不存在，无需删除", true
		}
		return fmt.Sprintf("删除前复核失败（%v），先保留，下一轮重新扫描再决定", err), false
	}
	if node.IsDir {
		children, err := dst.List(ctx, item.Path)
		if err != nil {
			return fmt.Sprintf("删除前复核失败（%v），先保留，下一轮重新扫描再决定", err), false
		}
		if len(children) > 0 {
			return "文件夹里有扫描之后新增的文件，先保留，下一轮重新扫描再决定", false
		}
		return "", false
	}
	if node.Size != item.Size {
		return "目标端文件在扫描之后被改过（大小变了），先保留，下一轮重新扫描再决定", false
	}
	if item.DstModTime != "" && !node.ModTime.IsZero() {
		if scanned, err := time.Parse(time.RFC3339, item.DstModTime); err == nil {
			if d := node.ModTime.Sub(scanned); d > time.Second || d < -time.Second {
				return "目标端文件在扫描之后被改过（修改时间变了），先保留，下一轮重新扫描再决定", false
			}
		}
	}
	return "", false
}

// sweepIncompleteUploads aborts the destination's abandoned
// multipart uploads (v0.68.0, P1-5). Only drivers that implement
// storage.IncompleteUploadCleaner are touched — the rest keep
// working exactly as before. The sweep is best-effort: a listing
// failure or a per-upload abort failure is logged with its
// reason and never fails the run. The counts are logged too, so
// the residue is visible instead of silent.
func sweepIncompleteUploads(ctx context.Context, dst storage.Provider) {
	c, ok := dst.(storage.IncompleteUploadCleaner)
	if !ok {
		return
	}
	res, err := c.CleanupIncompleteUploads(ctx, 0)
	if err != nil {
		log.Printf("sync: 清理未完成分片失败：%v", err)
		return
	}
	if res.Found == 0 {
		return
	}
	log.Printf("sync: 清理未完成分片：发现 %d 个，清理 %d 个，跳过 %d 个（太新），失败 %d 个", res.Found, res.Aborted, res.Skipped, len(res.Failed))
	for _, f := range res.Failed {
		log.Printf("sync: 清理未完成分片失败：%s", f)
	}
}

// ensureParentDirs creates the destination parent directories of
// every copy item before the parallel copies start (mkdir -p
// semantics). A fresh destination tree has none of them yet, and a
// cloud Upload that resolves its parent (OneDrive, Google Drive,
// Dropbox, Box, pCloud, MEGA) fails the whole run on the first
// nested file without them — v0.42.0: an Agent run on 2026-12-01
// failed 39 uploads to an empty /Drime tree on OneDrive this way.
// Single-level Mkdir is not enough: a driver's Mkdir resolves its
// own parent first, so a three-level-missing chain needs the whole
// chain built top-down.
//
// Best-effort, following the batch-upload precedent in
// internal/app/transfers.go: Stat first (one call per directory in
// the common case where they all exist), Mkdir only what is
// provably missing; any failure is logged and left for Upload to
// surface — the ensure step never fails the run itself. A
// concurrent creator (another run, the user) racing the same new
// folder is harmless: Mkdir is idempotent on every driver
// (already-exists is success), and a stale Stat miss just makes
// Upload find the directory already there.
func (r *Runner) ensureParentDirs(ctx context.Context, copies []PlanItem, dst storage.Provider) {
	// Collect every ancestor directory of every copy item's
	// destination path. Conflict copies land in the same
	// directory as the item (ConflictCopyName only renames the
	// file), so item.Path covers them too.
	dirs := map[string]struct{}{}
	for _, item := range copies {
		for dir := path.Dir(item.Path); dir != "" && dir != "." && dir != "/"; dir = path.Dir(dir) {
			dirs[dir] = struct{}{}
		}
	}
	if len(dirs) == 0 {
		return
	}
	// Shallowest first, so a parent exists before its child is
	// created; lexicographic order keeps the sequence stable.
	ordered := make([]string, 0, len(dirs))
	for dir := range dirs {
		ordered = append(ordered, dir)
	}
	sort.Slice(ordered, func(i, j int) bool {
		di, dj := strings.Count(ordered[i], "/"), strings.Count(ordered[j], "/")
		if di != dj {
			return di < dj
		}
		return ordered[i] < ordered[j]
	})
	// Same-depth directories are independent (their parents are
	// all shallower), so each depth level runs concurrently —
	// bounded like the scan (v0.72.33). Serial Stat+Mkdir per
	// directory made starting a Copy into an EMPTY target crawl:
	// every nested folder paid two sequential round-trips before
	// the first file moved. Levels stay sequential so a parent
	// still exists before its children are created.
	for start := 0; start < len(ordered); {
		depth := strings.Count(ordered[start], "/")
		end := start
		for end < len(ordered) && strings.Count(ordered[end], "/") == depth {
			end++
		}
		sem := make(chan struct{}, ScanConcurrency())
		var wg sync.WaitGroup
		for _, dir := range ordered[start:end] {
			wg.Add(1)
			go func(dir string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if _, err := dst.Stat(ctx, dir); err == nil {
					return
				} else if !storage.IsNotFound(err) {
					log.Printf("sync: parent check %s: %v (continuing; Upload will report)", dir, err)
					if r.OnMkdir != nil {
						r.OnMkdir(dir, err)
					}
					return
				}
				err := dst.Mkdir(ctx, dir)
				if err != nil {
					log.Printf("sync: create parent dir %s: %v (continuing; Upload will report)", dir, err)
				}
				if r.OnMkdir != nil {
					r.OnMkdir(dir, err)
				}
			}(dir)
		}
		wg.Wait()
		start = end
	}
}

// aggregateItemErrors folds per-item failures into the run's
// error: the count first, then the first failure in plan order
// (wrapped, so errors.Is still works). Reporting only the first
// file's error used to read as if that one file was the whole
// run's story (v0.72.67).
func aggregateItemErrors(errs []error, what string) error {
	var first error
	n := 0
	for _, err := range errs {
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		n++
	}
	if n == 0 {
		return nil
	}
	if n == 1 {
		return fmt.Errorf("sync: 1 个文件%s失败：%w", what, first)
	}
	return fmt.Errorf("sync: %d 个文件%s失败，首个错误：%w", n, what, first)
}

// executeCopies runs the copy items in parallel, bounded by
// the download+upload phase semaphores (see below). One item's
// failure is recorded against that
// item only — the rest keep running (v0.72.67; before, the first
// error cancelled the whole context, so one dropped connection
// left 933 files unattempted and the in-flight ones marked
// 已取消). The only early stop is the caller's ctx: a user
// cancel makes pending items return without being recorded as
// failures, and the ctx error is what the run reports.
func (r *Runner) executeCopies(ctx context.Context, plan *Plan, items []PlanItem, src, dst storage.Provider, srcMount, dstMount string, run *domain.Run) error {
	if len(items) == 0 {
		return nil
	}
	// 下载/上传 phase 信号量：copyFile 各路径内获取（重试
	// attempt 间不占槽，每 attempt 重新获取）。外层 active
	// 上限 = 下载+上传，让落盘路径里「下载中」与「上传中」
	// 的文件能并行填满两边，而不是被单一总并发卡住一边。
	down := clampPhaseConcurrency(r.downloadConcurrency, r.concurrency)
	up := clampPhaseConcurrency(r.uploadConcurrency, r.concurrency)
	prevDownSem, prevUpSem := r.downloadSem, r.uploadSem
	r.downloadSem = transfer.NewSemaphore(down)
	r.uploadSem = transfer.NewSemaphore(up)
	defer func() { r.downloadSem, r.uploadSem = prevDownSem, prevUpSem }()
	sem := transfer.NewSemaphore(down + up)
	errs := make([]error, len(items))
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		go func(i int, item PlanItem) {
			defer wg.Done()
			if !sem.Acquire(ctx) {
				return
			}
			defer sem.Release()
			errs[i] = r.executeItem(ctx, plan, item, src, dst, srcMount, dstMount, run)
		}(i, item)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return aggregateItemErrors(errs, "同步")
}

// maxItemAttempts caps the per-item transient-error retry
// (v0.72.67): the first try plus two retries. A file that keeps
// dropping is recorded as failed and left for the next round's
// snapshot resume instead of holding a concurrency slot.
const maxItemAttempts = 3

func (r *Runner) executeItem(ctx context.Context, plan *Plan, item PlanItem, src, dst storage.Provider, srcMount, dstMount string, run *domain.Run) error {
	if r.Gate != nil {
		if err := r.Gate.Wait(ctx); err != nil {
			return err
		}
	}
	if r.OnItemStart != nil {
		r.OnItemStart(run.ID, item.Path)
	}
	// Byte progress is tracked per item across attempts
	// (itemByteTracker): a retry re-reads the file from the
	// start (pipe) or re-seeds the already-uploaded bytes
	// (resumable), and without the high-water mark the panel
	// counters would count those bytes twice and overshoot
	// the total.
	tracker := &itemByteTracker{}
	ctx = withItemByteTracker(ctx, tracker)
	var err error
	for attempt := 1; ; attempt++ {
		tracker.beginAttempt()
		switch item.Action {
		case domain.ActionUpload, domain.ActionUpdate:
			err = r.copyFile(withItemModTime(ctx, item.SrcModTime), item.Path, item.Path, item.Size, src, dst, run)
		case domain.ActionConflict:
			err = r.executeConflict(ctx, plan, item, src, dst, run)
		default:
			err = fmt.Errorf("sync: unknown plan action %q for %s", item.Action, item.Path)
		}
		if err == nil || attempt >= maxItemAttempts || ctx.Err() != nil || !isTransientSyncError(err) {
			break
		}
		wait := r.itemRetryWait(attempt, err)
		log.Printf("sync: %s 第 %d 次尝试失败（%v），%s 后重试", item.Path, attempt, err, wait)
		if werr := r.waitItemRetry(ctx, wait); werr != nil {
			err = werr
			break
		}
	}
	if err == nil && r.OnItemDone != nil {
		r.OnItemDone(run.ID, item.Path)
	}
	if r.OnItemResult != nil {
		r.OnItemResult(run.ID, item, err)
	}
	return err
}

// waitItemRetry sleeps out a retry backoff, honouring user
// cancel (ctx) and the pause gate: a paused run holds the retry
// in place instead of firing it under the pause.
func (r *Runner) waitItemRetry(ctx context.Context, wait time.Duration) error {
	if wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if r.Gate != nil {
		return r.Gate.Wait(ctx)
	}
	return ctx.Err()
}

// itemRetryWait is the backoff before the next attempt: a few
// seconds for ordinary transient drops, longer for rate limits
// (the drivers' HTTP layer already waited out its own 429
// backoff before surfacing the error — piling straight back in
// only extends the penalty).
func (r *Runner) itemRetryWait(attempt int, err error) time.Duration {
	if r.retryWait != nil {
		return r.retryWait(attempt, err)
	}
	if isRateLimitError(err) {
		return time.Duration(15<<uint(attempt-1)) * time.Second
	}
	if attempt <= 1 {
		return 2 * time.Second
	}
	return 6 * time.Second
}

// transientStatusRE matches the HTTP statuses worth a per-item
// retry. Word boundaries keep a path like /4299/ep.mp4 from
// matching; a directory literally named 503 still can, which
// only costs a harmless retry of a non-transient error.
var transientStatusRE = regexp.MustCompile(`\b(429|500|502|503|504)\b`)

// isTransientSyncError reports whether a failed item is worth
// retrying in place (v0.72.67): dropped/reset connections,
// truncated streams (unexpected EOF — the Agent's Aigo→OneDrive
// run died on exactly this), timeouts, and 429/5xx responses.
// The drivers surface most of these as wrapped fmt errors, so
// string matching backs up the typed checks. Permanent errors
// (permission, not-found, 409 nameAlreadyExists, quota) return
// false — retrying them in place only delays the rest of the
// run. The caller checks the parent ctx first, so a
// DeadlineExceeded here is a per-request timeout, not a user
// cancel.
func isTransientSyncError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	for _, errno := range []syscall.Errno{
		syscall.ECONNRESET, syscall.ECONNABORTED, syscall.ECONNREFUSED,
		syscall.EPIPE, syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	s := strings.ToLower(err.Error())
	for _, hint := range []string{
		"connection reset", "connection aborted", "connection refused",
		"broken pipe", "unexpected eof", "i/o timeout", "timed out",
		"timeout", "too many requests", "rate limit", "ratelimit",
		"internal server error", "bad gateway", "service unavailable",
		"gateway timeout", "temporary failure", "try again",
		"server closed", "connection closed", "reset by peer",
	} {
		if strings.Contains(s, hint) {
			return true
		}
	}
	return transientStatusRE.MatchString(s)
}

// itemByteTracker is the per-item byte-progress high-water mark
// across retry attempts (v0.72.67). cum is what the current
// attempt has reported so far; high is the furthest any attempt
// got. Only bytes past high are forwarded to the progress hooks,
// so a retry re-reading from zero (or a resumable upload
// re-seeding its already-confirmed bytes) never double-counts
// and the counters never overshoot or go backwards. This
// mirrors countingSeekableSource's within-attempt rule, one
// level up.
type itemByteTracker struct {
	mu   sync.Mutex
	high int64
	cum  int64
	// phaseDown/phaseUp are the per-side bytes already
	// accounted for this item across attempts (fresh reports
	// + seeds), so a resume seed is reported as a delta only
	// and a retry never double-seeds the split counters.
	phaseDown int64
	phaseUp   int64
}

func (t *itemByteTracker) beginAttempt() {
	t.mu.Lock()
	t.cum = 0
	t.mu.Unlock()
}

// add records n newly-reported bytes for the current attempt and
// returns how many of them are past the high-water mark (the
// part the progress hooks have not seen yet).
func (t *itemByteTracker) add(n int64) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cum += n
	if t.cum <= t.high {
		return 0
	}
	fresh := t.cum - t.high
	t.high = t.cum
	return fresh
}

// addPhase records fresh per-side bytes for seed accounting.
func (t *itemByteTracker) addPhase(phase string, n int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch phase {
	case "download":
		t.phaseDown += n
	case "upload":
		t.phaseUp += n
	}
}

// seedPhase returns how much of the (downTarget, upTarget)
// resume seed is not yet accounted for this item, and accounts
// it. Targets are cumulative for the item (whole spool size /
// server-held bytes), so a retry whose fresh traffic already
// covered them seeds zero.
func (t *itemByteTracker) seedPhase(downTarget, upTarget int64) (int64, int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var down, up int64
	if downTarget > t.phaseDown {
		down = downTarget - t.phaseDown
		t.phaseDown = downTarget
	}
	if upTarget > t.phaseUp {
		up = upTarget - t.phaseUp
		t.phaseUp = upTarget
	}
	return down, up
}

type itemByteTrackerKey struct{}

func withItemByteTracker(ctx context.Context, t *itemByteTracker) context.Context {
	return context.WithValue(ctx, itemByteTrackerKey{}, t)
}

// reportBytes forwards copy progress to the byte hooks through
// the item's high-water tracker when one is in ctx (executeItem
// installs it; direct copyFile callers keep the raw behaviour).
func (r *Runner) reportBytes(ctx context.Context, runID, path string, n int64) {
	// A cancelled context means this run is over: a detached
	// pipe writer unblocking afterwards must not land its
	// bytes in the next run's counters (hooks are keyed by
	// job, not run, and the user may already have rerun).
	if n <= 0 || ctx.Err() != nil {
		return
	}
	if t, ok := ctx.Value(itemByteTrackerKey{}).(*itemByteTracker); ok && t != nil {
		n = t.add(n)
		if n <= 0 {
			return
		}
	}
	if r.OnBytesCopied != nil {
		r.OnBytesCopied(runID, n)
	}
	if r.OnItemBytes != nil {
		r.OnItemBytes(runID, path, n)
	}
}

// reportPhase forwards raw per-side bytes to OnPhaseBytes.
// Same cancelled-context drop as reportBytes.
func (r *Runner) reportPhase(ctx context.Context, runID, phase string, n int64) {
	if n <= 0 || ctx.Err() != nil {
		return
	}
	if t, ok := ctx.Value(itemByteTrackerKey{}).(*itemByteTracker); ok && t != nil {
		t.addPhase(phase, n)
	}
	if r.OnPhaseBytes != nil {
		r.OnPhaseBytes(runID, phase, n)
	}
}

// reportPhaseSeed forwards the not-yet-accounted part of an
// item's resume seed to OnPhaseSeed (see the hook comment).
func (r *Runner) reportPhaseSeed(ctx context.Context, runID string, downTarget, upTarget int64) {
	if ctx.Err() != nil || r.OnPhaseSeed == nil {
		return
	}
	down, up := downTarget, upTarget
	if t, ok := ctx.Value(itemByteTrackerKey{}).(*itemByteTracker); ok && t != nil {
		down, up = t.seedPhase(downTarget, upTarget)
	}
	if down > 0 || up > 0 {
		r.OnPhaseSeed(runID, down, up)
	}
}

// countingReader reports every Read's byte count to onRead.
// It adds no buffering and no error of its own — the wrapped
// reader's behaviour is unchanged.
type countingReader struct {
	r      io.Reader
	onRead func(n int64)
	// ctx/gate (v0.72.37): pause holds the read in place;
	// cancel fails it. Nil gate = plain counting.
	ctx  context.Context
	gate *PauseGate
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.gate != nil && c.ctx != nil {
		if err := c.gate.Wait(c.ctx); err != nil {
			return 0, err
		}
	}
	n, err := c.r.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(int64(n))
	}
	return n, err
}

// copyFile copies one file from src to dst under dstPath (same
// content, possibly a different name — the conflict-copy case).
// Large files to a resumable destination go through
// copyFileResumable; everything else keeps the pipe path.
func (r *Runner) copyFile(ctx context.Context, srcPath, dstPath string, size int64, src, dst storage.Provider, run *domain.Run) error {
	var err error
	if r.useResumable(dst, size) {
		err = r.copyFileResumable(ctx, srcPath, dstPath, size, src, dst, run)
	} else {
		err = r.copyFilePipe(ctx, srcPath, dstPath, size, src, dst, run)
	}
	if err == nil && r.OnCopyCompleted != nil {
		r.OnCopyCompleted(size)
	}
	return err
}

// useResumable reports whether this copy should go through the
// resumable-upload path: the destination driver supports it and
// the file is bigger than one part (a single-part file has
// nothing to resume — a failed part is re-sent whole either
// way). Caps is the gate, not just the type assertion: the
// RootedProvider wrappers always implement ResumableUploader
// (forwarding to plain Upload when the inner driver has none),
// so the assertion alone cannot tell a resumable destination
// from a plain one. The spool directory is deliberately not
// probed here (v0.72.67): a seekable local source needs no
// spool at all, and copyFileResumable probes once per run only
// when a cloud source actually has to be staged.
func (r *Runner) useResumable(dst storage.Provider, size int64) bool {
	if size <= 0 {
		return false
	}
	caps := dst.Caps()
	if !caps.SupportsResumableUpload || caps.MinPartSize <= 0 || size <= caps.MinPartSize {
		return false
	}
	_, ok := dst.(storage.ResumableUploader)
	return ok
}

// prepareSpool probes the spool directory once per run
// (v0.72.67): the first cloud source that needs staging creates
// it and sweeps spools older than 7 days; a failure disables
// spooling for the whole run (every copy takes the pipe path)
// and is logged exactly once, instead of once per large file.
// The probe is lazy — a run with nothing to stage never touches
// the directory. Safe for concurrent copies.
func (r *Runner) prepareSpool() bool {
	if r.SpoolDir == "" {
		return false
	}
	r.spoolMu.Lock()
	defer r.spoolMu.Unlock()
	if r.spoolChecked {
		return r.spoolOK
	}
	r.spoolChecked = true
	if err := os.MkdirAll(r.SpoolDir, 0o755); err != nil {
		log.Printf("sync: spool dir %s: %v（本轮禁用断点续传落盘，改普通复制）", r.SpoolDir, err)
		return false
	}
	sweepOldSpools(r.SpoolDir, 7*24*time.Hour)
	r.spoolOK = true
	return true
}

// copyFilePipe streams one file from src to dst through io.Pipe,
// so cross-cloud copies never touch local disk.
//
// Phase slots (下载/上传并发分别限流): the upload slot is taken
// first and held for the whole Upload; the writer goroutine
// takes a download slot before OpenRead and holds it while
// streaming. The order is fixed upload→download: a download
// holder already holds an upload slot and can always make
// progress, so no deadlock. When upload slots outnumber
// download slots, the extra Uploads start their sessions and
// wait on the pipe for data — session pre-warming, not waste.
func (r *Runner) copyFilePipe(ctx context.Context, srcPath, dstPath string, size int64, src, dst storage.Provider, run *domain.Run) error {
	releaseUpload, err := r.acquireUpload(ctx)
	if err != nil {
		return err
	}
	defer releaseUpload()
	// writerCtx lets a returning copyFilePipe unblock a writer
	// still waiting for a download slot (Upload failed before
	// any data flowed): without it the goroutine would linger
	// until a slot freed, then OpenRead a file nobody wants.
	writerCtx, cancelWriter := context.WithCancel(ctx)
	defer cancelWriter()
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		releaseDownload, err := r.acquireDownload(writerCtx)
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		rc, err := src.OpenRead(writerCtx, srcPath)
		if err != nil {
			releaseDownload()
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		// The limiter paces the source read, so the copy
		// throughput follows the Settings speed limit. The
		// counting reader reports every chunk to OnBytesCopied
		// (v0.48.0) so live progress can show bytes and speed;
		// it sits inside the limiter so throttled reads are
		// what gets counted, not the raw source rate.
		_, err = io.Copy(pw, transfer.NewLimitedReader(&countingReader{r: rc, ctx: writerCtx, gate: r.Gate, onRead: func(n int64) {
			r.reportBytes(writerCtx, run.ID, srcPath, n)
			r.reportPhase(writerCtx, run.ID, "download", n)
		}}, r.limiter))
		_ = rc.Close()
		releaseDownload()
		_ = pw.CloseWithError(err)
		errCh <- err
	}()
	// Upload-side counting: bytes the destination driver
	// actually pulls out of the pipe. Download minus upload
	// is what sits in driver buffers — the backlog that says
	// the target end is the bottleneck.
	upReader := &countingReader{r: pr, onRead: func(n int64) { r.reportPhase(ctx, run.ID, "upload", n) }}
	if _, err := dst.Upload(ctx, dstPath, upReader, size); err != nil {
		// The upload may have failed only because the source read
		// failed: a pipe read error surfaces inside Upload as the
		// destination's own error (v0.46.0: a Drime download
		// timeout was reported as onedrive.Upload, and the first
		// step of that investigation chased the wrong side).
		// Prefer the source error when there is one.
		// Closing pr lets the writer goroutine finish instead of
		// leaking on the pipe; its own error then arrives on
		// errCh (ErrClosedPipe means we closed it ourselves, not
		// a source failure). The 2s grace covers goroutine
		// scheduling slop — if the writer is still busy (e.g.
		// still resolving the source) the run is failing either
		// way, so report the upload error.
		_ = pr.Close()
		select {
		case srcErr := <-errCh:
			if srcErr != nil && !errors.Is(srcErr, io.ErrClosedPipe) {
				return fmt.Errorf("sync: read %s: %w", srcPath, srcErr)
			}
		case <-time.After(2 * time.Second):
		}
		return fmt.Errorf("sync: copy %s: %w", srcPath, err)
	}
	if err := <-errCh; err != nil {
		return fmt.Errorf("sync: read %s: %w", srcPath, err)
	}
	if r.Transfers != nil {
		r.Transfers.RecordCompleted(run.ID, dstPath, size)
	}
	return nil
}

// copyFileResumable copies one file through the destination
// driver's resumable upload (v0.49.0). The driver's
// UploadResumable needs a seekable source — it re-reads parts
// with Seek/ReadAt — so the source is staged first: a source
// stream that is already seekable (a local file) is handed to
// the driver directly, and a cloud stream is downloaded once
// into a spool file (spool.go) and uploaded from there. The
// upload session (server upload id + finished part numbers)
// lives in SQLite and survives Agent restarts; a run that fails
// mid-file resumes from the last confirmed part on the next run
// instead of restarting from zero.
//
// There is no in-attempt fallback to plain Upload once the
// resumable upload has started: the session persists, and the
// next attempt (the Agent's auto-retry, or the user's re-run)
// resumes it. Falling back would upload from zero anyway and
// leave a stale session behind. Spooling itself is best-effort,
// though: when the spool cannot be set up at all (no directory,
// unwritable disk), the copy falls back to the pipe path before
// anything has been uploaded.
func (r *Runner) copyFileResumable(ctx context.Context, srcPath, dstPath string, size int64, src, dst storage.Provider, run *domain.Run) error {
	ru, ok := dst.(storage.ResumableUploader)
	if !ok {
		// The gate checked this already; the pipe path is
		// always safe if the world changed under us.
		return r.copyFilePipe(ctx, srcPath, dstPath, size, src, dst, run)
	}
	// The source mtime feeds the spool name and the resume
	// fingerprint (via the counting source's Stat): a source
	// that changed between attempts must not reuse the old
	// spool or the old session. Best-effort — a Stat failure
	// falls back to the zero time, which the drivers accept
	// (head hash + per-part MD5 still guard the content).
	var srcModTime time.Time
	if node, err := src.Stat(ctx, srcPath); err == nil {
		srcModTime = node.ModTime
	}
	// Phase slots (下载/上传并发分别限流): the download slot
	// covers OpenRead + the spool download and is released
	// before uploadSeekable takes an upload slot, so a file
	// being uploaded never blocks a download slot (and vice
	// versa). Every fallback to the pipe path releases the
	// download slot first — pipe takes upload→download, so
	// holding download while waiting for upload could cycle.
	//
	// A complete spool from an earlier attempt is reused
	// without a download slot (or even an OpenRead): nothing
	// is downloaded. The 7-day age check mirrors
	// prepareSpool's sweep, so a spool the sweep would have
	// deleted is still re-downloaded, exactly as before.
	// Checking the file directly (not via prepareSpool) keeps
	// the probe lazy for seekable local sources.
	if r.SpoolDir != "" {
		spoolPath := filepath.Join(r.SpoolDir, spoolName(run.JobID, srcPath, size, srcModTime))
		if fi, err := os.Stat(spoolPath); err == nil && fi.Size() == size &&
			!fi.ModTime().Before(time.Now().Add(-7*24*time.Hour)) {
			f, err := os.Open(spoolPath)
			if err != nil {
				log.Printf("sync: open spool %s: %v (falling back to plain copy)", spoolPath, err)
				return r.copyFilePipe(ctx, srcPath, dstPath, size, src, dst, run)
			}
			return r.uploadSeekable(ctx, srcPath, dstPath, size, ru, f, srcModTime, run, spoolPath, true)
		}
	}
	releaseDownload, err := r.acquireDownload(ctx)
	if err != nil {
		return err
	}
	rc, err := src.OpenRead(ctx, srcPath)
	if err != nil {
		releaseDownload()
		return fmt.Errorf("sync: read %s: %w", srcPath, err)
	}
	// Already seekable (a local file): no spool, no extra
	// disk. Release the download slot first — from here it
	// only occupies an upload slot.
	if rs, ok := rc.(storage.SeekableSource); ok {
		releaseDownload()
		return r.uploadSeekable(ctx, srcPath, dstPath, size, ru, rs, srcModTime, run, "", false)
	}
	// Cloud source: spool it, then upload from the spool. The
	// directory is probed once for the whole run in
	// prepareSpool; re-checking here is free and covers
	// direct copyFileResumable callers.
	if !r.prepareSpool() {
		_ = rc.Close()
		releaseDownload()
		return r.copyFilePipe(ctx, srcPath, dstPath, size, src, dst, run)
	}
	spoolPath := filepath.Join(r.SpoolDir, spoolName(run.JobID, srcPath, size, srcModTime))
	reuse := false
	if fi, err := os.Stat(spoolPath); err == nil && fi.Size() == size {
		// Complete spool appeared since the check above (a
		// concurrent attempt of the same file): reuse it, no
		// re-download. A partial spool (interrupted download)
		// is discarded below and downloaded again.
		reuse = true
	}
	if !reuse {
		_ = os.Remove(spoolPath)
		if err := r.downloadSpool(ctx, rc, spoolPath, size, run.ID); err != nil {
			_ = rc.Close()
			releaseDownload()
			_ = os.Remove(spoolPath)
			return fmt.Errorf("sync: read %s: %w", srcPath, err)
		}
	}
	_ = rc.Close()
	releaseDownload()
	f, err := os.Open(spoolPath)
	if err != nil {
		log.Printf("sync: open spool %s: %v (falling back to plain copy)", spoolPath, err)
		return r.copyFilePipe(ctx, srcPath, dstPath, size, src, dst, run)
	}
	return r.uploadSeekable(ctx, srcPath, dstPath, size, ru, f, srcModTime, run, spoolPath, reuse)
}

// downloadSpool streams the source into a temp file and renames
// it into place, so a partial download never looks like a
// complete spool. The download is paced by the limiter like the
// pipe path paces its source read, but its bytes are not
// reported to OnBytesCopied — only uploaded bytes count toward
// progress (see countingSeekableSource). A size mismatch fails
// the download instead of handing a truncated spool to the
// driver: the driver would fail on part reads with EOF, and a
// clear error here says what actually happened.
func (r *Runner) downloadSpool(ctx context.Context, rc io.Reader, spoolPath string, size int64, runID string) (err error) {
	// Spool download counts on the download side only;
	// OnBytesCopied stays upload-fed (countingSeekableSource)
	// so progress/ETA keep their meaning. Downloaded minus
	// uploaded is then the spool backlog awaiting upload.
	rc = &countingReader{r: rc, ctx: ctx, gate: r.Gate, onRead: func(n int64) { r.reportPhase(ctx, runID, "download", n) }}
	tmp, err := os.CreateTemp(filepath.Dir(spoolPath), ".spool-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err = io.Copy(tmp, transfer.NewLimitedReader(ctxReader{ctx: ctx, r: rc}, r.limiter)); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	fi, err := os.Stat(tmpName)
	if err != nil {
		return err
	}
	if fi.Size() != size {
		_ = os.Remove(tmpName)
		return fmt.Errorf("downloaded %d bytes, want %d", fi.Size(), size)
	}
	return os.Rename(tmpName, spoolPath)
}

// uploadSeekable runs one resumable upload from a seekable source
// and owns closing it. spoolPath, when set, is the spool file to
// delete on success (a failed upload keeps it for the next run).
func (r *Runner) uploadSeekable(ctx context.Context, srcPath, dstPath string, size int64, ru storage.ResumableUploader, rs storage.SeekableSource, srcModTime time.Time, run *domain.Run, spoolPath string, spoolReused bool) error {
	if c, ok := rs.(io.Closer); ok {
		defer c.Close()
	}
	// Upload phase slot (下载/上传并发分别限流): held for the
	// whole resumable upload; the download slot was already
	// released by the caller.
	releaseUpload, err := r.acquireUpload(ctx)
	if err != nil {
		return err
	}
	defer releaseUpload()
	// Seed the progress bar with the bytes the server already
	// holds (ResumeState reads the persisted local row): a
	// retry continues the bar instead of jumping back to 0, the
	// same rule the transfer queue uses. The counting source
	// starts its high-water mark at the same value, so bytes
	// re-read after a session rebuild are not counted twice.
	// Best-effort: a ResumeState failure just seeds zero.
	done, _ := ru.ResumeState(ctx, dstPath, size)
	if done > 0 && done <= size {
		r.reportBytes(ctx, run.ID, srcPath, done)
	}
	// Split-counter seed: the backlog must start at what
	// still awaits upload. A reused spool holds the whole
	// file on the download side; a spool downloaded this
	// attempt already counted its download fresh; a seekable
	// local source counts download in lockstep with upload,
	// so its seed is the server-held bytes on both sides.
	seedDone := done
	if seedDone < 0 {
		seedDone = 0
	}
	if seedDone > size {
		seedDone = size
	}
	downTarget := int64(0)
	switch {
	case spoolPath != "" && spoolReused:
		downTarget = size
	case spoolPath == "":
		downTarget = seedDone
	}
	r.reportPhaseSeed(ctx, run.ID, downTarget, seedDone)
	cs := &countingSeekableSource{
		rs:      rs,
		counted: done,
		limiter: r.limiter,
		modTime: srcModTime,
		ctx:     ctx,
		gate:    r.Gate,
		onRead: func(n int64) {
			r.reportBytes(ctx, run.ID, srcPath, n)
			r.reportPhase(ctx, run.ID, "upload", n)
			if spoolPath == "" {
				// Seekable local source: reading the file IS
				// the download side, in lockstep with upload
				// (no spool backlog). Counting only upload
				// would read as a source bottleneck.
				r.reportPhase(ctx, run.ID, "download", n)
			}
		},
	}
	if _, err := ru.UploadResumable(ctx, dstPath, cs, size); err != nil {
		return fmt.Errorf("sync: copy %s: %w", srcPath, err)
	}
	if spoolPath != "" {
		_ = os.Remove(spoolPath)
	}
	if r.Transfers != nil {
		r.Transfers.RecordCompleted(run.ID, dstPath, size)
	}
	return nil
}

// executeConflict applies the user's per-item choice (§7). The
// runner only ever moves bytes source → target for ordinary items;
// conflicts are the exception — a winner has to propagate to the
// losing side, or the two sides never converge and the conflict
// comes back on the next preview (that was the old keep-right
// no-op: the target already held its version, the runner did
// nothing, and the source still held its own):
//   - keep-both (default): the target version keeps the original
//     name; the source version is uploaded as a conflict copy
//     ("name (conflict copy from left <date> <time>).ext",
//     sequence-numbered when taken). Nothing is
//     overwritten, nothing is deleted, no timestamp decides.
//   - keep-left: the source version overwrites the target copy
//     under the original name (explicit user choice).
//   - keep-right: the target version overwrites the source copy
//     under the original name (explicit user choice) — a reverse
//     copy, target → source, so both sides end up holding the
//     right version and the conflict does not reappear.
//   - keep-newer: only when both sides are cloud drives; the
//     newer ModTime wins the name (source-newer = keep-left,
//     target-newer = keep-right, i.e. the same reverse copy).
//     Local-involved plans are rejected earlier by
//     validateConflictChoices.
func (r *Runner) executeConflict(ctx context.Context, plan *Plan, item PlanItem, src, dst storage.Provider, run *domain.Run) error {
	d := plan.ConflictFor(item.Path)
	choice := d.ChoiceOrDefault()
	switch choice {
	case ConflictKeepRight:
		// The target already holds the winning version; the
		// losing source copy must be overwritten with it, or
		// the next preview still sees two different versions
		// and reports the same conflict again.
		return r.copyFile(withItemModTime(ctx, rightModTime(d)), item.Path, item.Path, rightSize(d, item.Size), dst, src, run)
	case ConflictKeepLeft:
		size := item.Size
		if d != nil && d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(withItemModTime(ctx, leftModTime(d)), item.Path, item.Path, size, src, dst, run)
	case ConflictKeepNewer:
		if d == nil {
			return fmt.Errorf("sync: conflict %s: no conflict detail, cannot pick newer", item.Path)
		}
		leftMod, _ := time.Parse(time.RFC3339, d.LeftModTime)
		rightMod, _ := time.Parse(time.RFC3339, d.RightModTime)
		if !leftMod.IsZero() && !rightMod.IsZero() && rightMod.After(leftMod) {
			// Target (right) is newer: same reverse copy as
			// keep-right — the winner must reach the source.
			return r.copyFile(withItemModTime(ctx, rightModTime(d)), item.Path, item.Path, rightSize(d, item.Size), dst, src, run)
		}
		size := item.Size
		if d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(withItemModTime(ctx, leftModTime(d)), item.Path, item.Path, size, src, dst, run)
	case ConflictKeepBoth:
		fallthrough
	default:
		var mod time.Time
		if d != nil {
			mod, _ = time.Parse(time.RFC3339, d.LeftModTime)
		}
		copyName, err := freeConflictCopyName(ctx, dst, item.Path, "left", mod)
		if err != nil {
			return err
		}
		size := item.Size
		if d != nil && d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(withItemModTime(ctx, leftModTime(d)), item.Path, copyName, size, src, dst, run)
	}
}

// withItemModTime carries the flowing side's mtime into the
// upload (v0.72.56) so destinations that preserve it stamp
// the source time, not the upload time.
func withItemModTime(ctx context.Context, rfc3339 string) context.Context {
	if rfc3339 == "" {
		return ctx
	}
	if t, err := time.Parse(time.RFC3339, rfc3339); err == nil {
		return storage.WithUploadModTime(ctx, t)
	}
	return ctx
}

func leftModTime(d *ConflictDetail) string {
	if d == nil {
		return ""
	}
	return d.LeftModTime
}

func rightModTime(d *ConflictDetail) string {
	if d == nil {
		return ""
	}
	return d.RightModTime
}

// rightSize is the byte count a reverse copy (target → source)
// moves: the winning right version's size when known, otherwise
// the plan item's size (the left version's size — the best
// available estimate; the copy itself streams whatever the
// target actually holds).
func rightSize(d *ConflictDetail, itemSize int64) int64 {
	if d != nil && d.RightSize > 0 {
		return d.RightSize
	}
	return itemSize
}
