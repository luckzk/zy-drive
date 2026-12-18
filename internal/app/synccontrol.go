// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// Panel pause/resume/cancel (v0.72.37): every running sync task
// registers a control — a PauseGate the engine checks and the
// cancel func of the task's context — so the panel buttons can
// hold or stop the run wherever it is (scan, compare wait,
// transfer). Local tasks register here directly; Agent tasks
// register through RegisterJobControl from the Agent runner,
// and the desktop reaches them over the Agent API instead.

type jobControl struct {
	gate   *sync.PauseGate
	ctx    context.Context
	cancel context.CancelFunc
}

// ensureJobControl returns a cancellable context and the gate
// for a run, registering them under jobID when nobody has yet
// (direct RunSync path). When a control already exists (async
// task wrapper / Agent runner registered it), the caller's ctx
// is returned unchanged and cleanup is a no-op — the registrar
// owns the lifecycle.
func (a *App) ensureJobControl(ctx context.Context, jobID string) (context.Context, *sync.PauseGate, func()) {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	if a.controls == nil {
		a.controls = map[string]*jobControl{}
	}
	if c, ok := a.controls[jobID]; ok {
		// The registered context is the cancellable one —
		// returning the caller's fresh ctx here would make
		// 取消 a no-op for whoever registered first.
		return c.ctx, c.gate, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	gate := sync.NewPauseGate()
	a.controls[jobID] = &jobControl{gate: gate, ctx: ctx, cancel: cancel}
	return ctx, gate, func() {
		cancel()
		a.controlMu.Lock()
		delete(a.controls, jobID)
		a.controlMu.Unlock()
	}
}

// RegisterJobControl installs an externally-owned control (the
// Agent runner creates the task context + gate so its own
// progress entry and the engine share one switch). The returned
// func unregisters.
func (a *App) RegisterJobControl(ctx context.Context, jobID string, gate *sync.PauseGate, cancel context.CancelFunc) func() {
	a.controlMu.Lock()
	if a.controls == nil {
		a.controls = map[string]*jobControl{}
	}
	a.controls[jobID] = &jobControl{gate: gate, ctx: ctx, cancel: cancel}
	a.controlMu.Unlock()
	return func() {
		a.controlMu.Lock()
		delete(a.controls, jobID)
		a.controlMu.Unlock()
	}
}

func (a *App) jobControlFor(jobID string) *jobControl {
	a.controlMu.Lock()
	defer a.controlMu.Unlock()
	return a.controls[jobID]
}

// jobGate is the pause gate for a job's live run, nil when the
// job is not running under a control (plain preview).
func (a *App) jobGate(jobID string) *sync.PauseGate {
	if c := a.jobControlFor(jobID); c != nil {
		return c.gate
	}
	return nil
}

// ControlLocalJob applies a panel control action to a local
// run: "pause" holds it in place, "resume" lets it continue,
// "cancel" stops it (already-finished items stay finished —
// copies are idempotent, the next run picks up the rest).
func (a *App) ControlLocalJob(jobID, action string) error {
	c := a.jobControlFor(jobID)
	if c == nil {
		return fmt.Errorf("app: 任务没有在运行，无法%s", map[string]string{"pause": "暂停", "resume": "恢复", "cancel": "取消"}[action])
	}
	switch action {
	case "pause":
		c.gate.SetPaused(true)
		a.appendRunLog(jobID, "已暂停（点恢复继续）")
	case "resume":
		c.gate.SetPaused(false)
		a.appendRunLog(jobID, "已恢复运行")
	case "cancel":
		// Cancel first, then release the gate: waiters wake
		// into an already-cancelled context and stop, instead
		// of racing ahead with the scan/transfer.
		c.cancel()
		c.gate.SetPaused(false)
		a.appendRunLog(jobID, "正在取消…")
	default:
		return fmt.Errorf("app: unknown control action %q", action)
	}
	return nil
}

// gatedProvider pauses scan-side List/Stat while the gate is
// held (v0.72.37), so 暂停 also holds the scanning phase, not
// just transfers. Preview-only: the transfer path gates inside
// the engine's counting readers instead, and wrapping there
// would hide the optional driver interfaces (resumable etc.).
type gatedProvider struct {
	storage.Provider
	gate *sync.PauseGate
}

func (g gatedProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	if err := g.gate.Wait(ctx); err != nil {
		return nil, err
	}
	return g.Provider.List(ctx, ref)
}

// ListRecursive forwards the recursive-listing interface
// (v0.72.62) through the gate: without it the wrapper would
// hide the inner driver's RecursiveLister from the scan's
// type assertion and every scan would silently keep walking
// folder by folder.
func (g gatedProvider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	return g.ListRecursivePaged(ctx, ref, nil)
}

// ListRecursivePaged forwards the paged recursive listing
// through the gate: the gate is waited on before the call
// and again between pages, composed with the caller's page
// hook (the scan passes its ctx gate — same gate, waiting
// twice is a no-op), so pausing mid-pagination holds the
// listing at the next page boundary instead of letting it
// run to completion. An inner driver with only the plain
// recursive form still serves the call; its pages are not
// exposed, so the pause then lands in the scan's counting
// loop instead.
func (g gatedProvider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	if err := g.gate.Wait(ctx); err != nil {
		return nil, err
	}
	hook := func(ctx context.Context) error {
		if err := g.gate.Wait(ctx); err != nil {
			return err
		}
		if page != nil {
			return page(ctx)
		}
		return nil
	}
	if pl, ok := g.Provider.(storage.PagedRecursiveLister); ok {
		return pl.ListRecursivePaged(ctx, ref, hook)
	}
	if rl, ok := g.Provider.(storage.RecursiveLister); ok {
		return rl.ListRecursive(ctx, ref)
	}
	return nil, storage.ErrNotImplemented
}

func (g gatedProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if err := g.gate.Wait(ctx); err != nil {
		return domain.Node{}, err
	}
	return g.Provider.Stat(ctx, ref)
}

// queueItemsFromPlan renders a plan as the panel's upcoming
// queue in execution order: copies/conflicts first (plan
// order), deletes last — the runner's order.
// QueueItemsFromPlan is queueItemsFromPlan for the Agent runner.
func QueueItemsFromPlan(plan *sync.Plan) []agentapi.QueueItem {
	return queueItemsFromPlan(plan)
}

func queueItemsFromPlan(plan *sync.Plan) []agentapi.QueueItem {
	out := make([]agentapi.QueueItem, 0, len(plan.Items))
	for _, pass := range []bool{false, true} {
		for _, it := range plan.Items {
			if (it.Action == domain.ActionDelete) != pass {
				continue
			}
			out = append(out, agentapi.QueueItem{Path: it.Path, Action: string(it.Action), Size: it.Size})
		}
	}
	return out
}

// prevRunSummary reads the job's most recent finished run for
// the panel's 和上次对比 line (v0.72.37). Nil when there is no
// finished run yet. Bytes sums the copy items and is only
// reported for a completed run.
// PrevRunSummary is prevRunSummary for the Agent runner,
// which fills its own progress entry.
func (a *App) PrevRunSummary(jobID string) *agentapi.PrevRunSummary {
	return a.prevRunSummary(jobID)
}

func (a *App) prevRunSummary(jobID string) *agentapi.PrevRunSummary {
	if a.DB == nil {
		return nil
	}
	runs, err := a.DB.ListRuns(jobID, 10)
	if err != nil {
		return nil
	}
	for _, r := range runs {
		if r.EndedAt == nil || r.Status == domain.RunRunning {
			continue
		}
		sum := &agentapi.PrevRunSummary{
			StartedAt:    r.StartedAt,
			DurationSecs: int64(r.EndedAt.Sub(r.StartedAt).Seconds()),
			Status:       string(r.Status),
		}
		if r.Status == domain.RunCompleted {
			if items, err := a.DB.ListRunItems(r.ID); err == nil {
				for _, it := range items {
					if it.Action == domain.ActionUpload || it.Action == domain.ActionUpdate || it.Action == domain.ActionConflict {
						sum.Bytes += it.Size
					}
				}
			}
		}
		return sum
	}
	return nil
}
