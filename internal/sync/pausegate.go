// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"sync"
)

// PauseGate holds a running sync in place (v0.72.37, panel
// 暂停/恢复): while paused, Wait blocks — the runner checks it
// before each item and inside the byte-counting readers, so a
// pause lands mid-file without tearing the upload down (the
// pipe simply stops being fed; resumable sessions stay open).
// Cancelling the context always wins over the pause, so 取消
// works while paused. One gate per run; the app/agent layer
// owns it and flips it from the control endpoint.
type PauseGate struct {
	mu     sync.Mutex
	paused bool
	// ch is closed to broadcast a resume; recreated on the
	// next pause.
	ch chan struct{}
}

func NewPauseGate() *PauseGate {
	return &PauseGate{ch: make(chan struct{})}
}

// SetPaused flips the gate. Resuming wakes every waiter.
func (g *PauseGate) SetPaused(paused bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.paused == paused {
		return
	}
	g.paused = paused
	if !paused {
		close(g.ch)
		g.ch = make(chan struct{})
	}
}

// Paused reports the current state.
func (g *PauseGate) Paused() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paused
}

// pauseGateKey carries the run's PauseGate in the context so
// the scan (counting loops, recursive pagination hook) can
// hold at the same gate the app layer flips from the panel,
// without every scan signature growing a gate parameter.
type pauseGateKey struct{}

// WithPauseGate returns ctx carrying gate; a nil gate leaves
// ctx unchanged (plain preview, no panel control).
func WithPauseGate(ctx context.Context, gate *PauseGate) context.Context {
	if gate == nil {
		return ctx
	}
	return context.WithValue(ctx, pauseGateKey{}, gate)
}

// GateFromContext returns the gate WithPauseGate put in ctx,
// or nil when there is none.
func GateFromContext(ctx context.Context) *PauseGate {
	gate, _ := ctx.Value(pauseGateKey{}).(*PauseGate)
	return gate
}

// waitGate holds at ctx's pause gate, if any. With no gate it
// still reports a cancelled ctx, so scan loops can use it as
// their single pause+cancel check.
func waitGate(ctx context.Context) error {
	if gate := GateFromContext(ctx); gate != nil {
		return gate.Wait(ctx)
	}
	return ctx.Err()
}

// Wait blocks while paused; returns ctx.Err() if the run is
// cancelled first, nil when running (or resumed).
func (g *PauseGate) Wait(ctx context.Context) error {
	if g == nil {
		return ctx.Err()
	}
	for {
		g.mu.Lock()
		if !g.paused {
			g.mu.Unlock()
			return ctx.Err()
		}
		ch := g.ch
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
