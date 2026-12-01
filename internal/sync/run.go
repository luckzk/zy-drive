// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"sort"
	"strings"
	"sync"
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
	Transfers *transfer.Queue
	// Concurrency is the parallel-copy cap from Settings (V0.9.0:
	// the engine used to copy strictly one file at a time). Deletes
	// are still sequential and last.
	concurrency int
	limiter     *transfer.Limiter
	// OnItemStart / OnItemDone are optional per-file progress
	// hooks (v0.44.0), called with the run ID and the item path:
	// start fires before a copy/delete begins, done after it
	// succeeds. The Agent runner wires them to its live progress
	// map; the desktop leaves them nil. A nil hook is never
	// called, so existing callers pay nothing.
	OnItemStart func(runID, path string)
	OnItemDone  func(runID, path string)
	// OnBytesCopied is the byte counter (v0.48.0): called from
	// the copy writer goroutine with the bytes just read from
	// the source, chunk by chunk (io.Copy's 32 KiB reads). The
	// receiver must be goroutine-safe — copies run in parallel.
	// A nil hook is never called.
	OnBytesCopied func(runID string, n int64)
}

// NewRunner returns a Runner backed by the given transfer queue.
// concurrency <= 0 defaults to 2; limiter may be nil (unlimited).
func NewRunner(q *transfer.Queue, concurrency int, limiter *transfer.Limiter) *Runner {
	if concurrency <= 0 {
		concurrency = 2
	}
	return &Runner{Transfers: q, concurrency: concurrency, limiter: limiter}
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
// a failure mid-run leaves the target recoverable. The first copy
// error cancels the remaining copies and fails the run; items
// already finished stay finished (copies are idempotent).
//
// The delete re-check (this is the check run.go used to only claim):
// the delete count is recomputed from the plan items, not read
// from HasDeletes; if the plan contains deletes while the policy
// forbids them, or the gate tripped and the plan carries no user
// confirmation (ConfirmDeletes), the run is refused BEFORE
// anything executes — no file is copied or deleted.
func (r *Runner) ExecuteWithPolicy(ctx context.Context, plan *Plan, policy DeletePolicy, src, dst storage.Provider, srcMount, dstMount string) (*domain.Run, error) {
	policy = policy.Normalize()
	run := &domain.Run{
		ID:        fmt.Sprintf("run-%d", transfer.NowUnixNano()),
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
	for _, item := range deletes {
		if r.OnItemStart != nil {
			r.OnItemStart(run.ID, item.Path)
		}
		if err := dst.Delete(ctx, item.Path); err != nil {
			run.Status = domain.RunFailed
			run.Error = err.Error()
			return run, fmt.Errorf("sync: delete %s: %w", item.Path, err)
		}
		if r.OnItemDone != nil {
			r.OnItemDone(run.ID, item.Path)
		}
	}
	run.Status = domain.RunCompleted
	now := transfer.Now()
	run.EndedAt = &now
	return run, nil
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
	for _, dir := range ordered {
		if _, err := dst.Stat(ctx, dir); err == nil {
			continue
		} else if !storage.IsNotFound(err) {
			log.Printf("sync: parent check %s: %v (continuing; Upload will report)", dir, err)
			continue
		}
		if err := dst.Mkdir(ctx, dir); err != nil {
			log.Printf("sync: create parent dir %s: %v (continuing; Upload will report)", dir, err)
		}
	}
}

// executeCopies runs the copy items in parallel up to the
// concurrency cap and returns the first error, if any.
func (r *Runner) executeCopies(ctx context.Context, plan *Plan, items []PlanItem, src, dst storage.Provider, srcMount, dstMount string, run *domain.Run) error {
	if len(items) == 0 {
		return nil
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := transfer.NewSemaphore(r.concurrency)
	var wg sync.WaitGroup
	errCh := make(chan error, len(items))
	for _, item := range items {
		item := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !sem.Acquire(cctx) {
				return
			}
			defer sem.Release()
			if err := r.executeItem(cctx, plan, item, src, dst, srcMount, dstMount, run); err != nil {
				errCh <- err
				cancel()
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		return err
	}
	return nil
}

func (r *Runner) executeItem(ctx context.Context, plan *Plan, item PlanItem, src, dst storage.Provider, srcMount, dstMount string, run *domain.Run) error {
	if r.OnItemStart != nil {
		r.OnItemStart(run.ID, item.Path)
	}
	var err error
	switch item.Action {
	case domain.ActionUpload, domain.ActionUpdate:
		err = r.copyFile(ctx, item.Path, item.Path, item.Size, src, dst, run)
	case domain.ActionConflict:
		err = r.executeConflict(ctx, plan, item, src, dst, run)
	default:
		err = fmt.Errorf("sync: unknown plan action %q for %s", item.Action, item.Path)
	}
	if err == nil && r.OnItemDone != nil {
		r.OnItemDone(run.ID, item.Path)
	}
	return err
}

// countingReader reports every Read's byte count to onRead.
// It adds no buffering and no error of its own — the wrapped
// reader's behaviour is unchanged.
type countingReader struct {
	r      io.Reader
	onRead func(n int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(int64(n))
	}
	return n, err
}

// copyFile streams one file from src to dst under dstPath (same
// content, possibly a different name — the conflict-copy case).
func (r *Runner) copyFile(ctx context.Context, srcPath, dstPath string, size int64, src, dst storage.Provider, run *domain.Run) error {
	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		rc, err := src.OpenRead(ctx, srcPath)
		if err != nil {
			_ = pw.CloseWithError(err)
			errCh <- err
			return
		}
		defer rc.Close()
		// The limiter paces the source read, so the copy
		// throughput follows the Settings speed limit. The
		// counting reader reports every chunk to OnBytesCopied
		// (v0.48.0) so live progress can show bytes and speed;
		// it sits inside the limiter so throttled reads are
		// what gets counted, not the raw source rate.
		_, err = io.Copy(pw, transfer.NewLimitedReader(&countingReader{r: rc, onRead: func(n int64) {
			if r.OnBytesCopied != nil {
				r.OnBytesCopied(run.ID, n)
			}
		}}, r.limiter))
		_ = pw.CloseWithError(err)
		errCh <- err
	}()
	if _, err := dst.Upload(ctx, dstPath, pr, size); err != nil {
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

// executeConflict applies the user's per-item choice (§7). The
// runner only ever moves bytes source → target (the copy
// direction Execute supports); the target side's own version is
// already in place, so:
//   - keep-both (default): the target version keeps the original
//     name; the source version is uploaded as a conflict copy
//     ("name (conflict copy from left <date>).ext"). Nothing is
//     overwritten, nothing is deleted, no timestamp decides.
//   - keep-left: the source version overwrites the target copy
//     under the original name (explicit user choice).
//   - keep-right: nothing to do — the target already holds it.
//   - keep-newer: only when both sides are cloud drives; the
//     newer ModTime wins the name (source-newer = keep-left,
//     target-newer = keep-right). Local-involved plans are
//     rejected earlier by validateConflictChoices.
func (r *Runner) executeConflict(ctx context.Context, plan *Plan, item PlanItem, src, dst storage.Provider, run *domain.Run) error {
	d := plan.ConflictFor(item.Path)
	choice := d.ChoiceOrDefault()
	switch choice {
	case ConflictKeepRight:
		return nil
	case ConflictKeepLeft:
		size := item.Size
		if d != nil && d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(ctx, item.Path, item.Path, size, src, dst, run)
	case ConflictKeepNewer:
		if d == nil {
			return fmt.Errorf("sync: conflict %s: no conflict detail, cannot pick newer", item.Path)
		}
		leftMod, _ := time.Parse(time.RFC3339, d.LeftModTime)
		rightMod, _ := time.Parse(time.RFC3339, d.RightModTime)
		if !leftMod.IsZero() && !rightMod.IsZero() && rightMod.After(leftMod) {
			return nil // target (right) is newer: keep it, do nothing
		}
		size := item.Size
		if d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(ctx, item.Path, item.Path, size, src, dst, run)
	case ConflictKeepBoth:
		fallthrough
	default:
		var mod time.Time
		if d != nil {
			mod, _ = time.Parse(time.RFC3339, d.LeftModTime)
		}
		copyName := ConflictCopyName(item.Path, "left", mod)
		size := item.Size
		if d != nil && d.LeftSize > 0 {
			size = d.LeftSize
		}
		return r.copyFile(ctx, item.Path, copyName, size, src, dst, run)
	}
}
