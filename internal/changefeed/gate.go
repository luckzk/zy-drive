// SPDX-License-Identifier: MPL-2.0
package changefeed

import (
	"context"
	"sync"
)

// gate is a priority-aware concurrency cap for delta
// rounds. Two lanes exist (2026-12-18 user policy):
// baseline rounds (new mount, empty cursor) run in their
// own lane with MaxBaselineRounds slots so adding a mount
// never blocks other mounts' incremental rounds, and
// incremental rounds share MaxConcurrentRounds slots.
// Inside a lane, enumeration kicks are priority waiters:
// they jump ahead of queued scheduled rounds (backoff is
// enforced before a kick is ever queued). A round paging
// through a huge burst yields its slot between pages when
// others are waiting, requeueing at normal priority.
type gate struct {
	mu       sync.Mutex
	capacity int
	inFlight int
	waiters  []*waiter
}

type waiter struct {
	ch       chan struct{}
	priority bool
	granted  bool
}

func newGate(capacity int) *gate {
	if capacity < 1 {
		capacity = 1
	}
	return &gate{capacity: capacity}
}

// lease is a held gate slot.
type lease struct {
	g    *gate
	held bool
}

// acquire takes a slot, queueing behind existing waiters
// (priority waiters ahead of normal ones, FIFO within a
// class). Returns ok=false when ctx ends while queued.
func (g *gate) acquire(ctx context.Context, priority bool) (*lease, bool) {
	g.mu.Lock()
	if g.inFlight < g.capacity && len(g.waiters) == 0 {
		g.inFlight++
		g.mu.Unlock()
		return &lease{g: g, held: true}, true
	}
	// A priority waiter may still take a free slot ahead of
	// queued normal waiters (slot freed but not yet granted
	// cannot happen — release grants synchronously — so a
	// free slot here means capacity grew; keep it simple
	// and queue).
	w := &waiter{ch: make(chan struct{}), priority: priority}
	g.waiters = append(g.waiters, w)
	g.mu.Unlock()
	select {
	case <-w.ch:
		return &lease{g: g, held: true}, true
	case <-ctx.Done():
		g.mu.Lock()
		if w.granted {
			// Granted concurrently with cancellation:
			// hand the slot on.
			g.mu.Unlock()
			(&lease{g: g, held: true}).release()
			return nil, false
		}
		for i, ow := range g.waiters {
			if ow == w {
				g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
				break
			}
		}
		g.mu.Unlock()
		return nil, false
	}
}

// release returns the slot and grants queued waiters,
// priority first.
func (l *lease) release() {
	if l == nil || !l.held {
		return
	}
	l.held = false
	g := l.g
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inFlight--
	for g.inFlight < g.capacity && len(g.waiters) > 0 {
		idx := 0
		for i, w := range g.waiters {
			if w.priority {
				idx = i
				break
			}
		}
		w := g.waiters[idx]
		g.waiters = append(g.waiters[:idx], g.waiters[idx+1:]...)
		w.granted = true
		g.inFlight++
		close(w.ch)
	}
}

// waiting reports queued waiters in this lane.
func (g *gate) waiting() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.waiters)
}

// busy reports rounds in flight or queued in this lane.
func (g *gate) busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inFlight > 0 || len(g.waiters) > 0
}

// yield releases the slot to queued waiters and requeues
// at normal priority, so a long paging burst interleaves
// with other mounts instead of starving them. With nobody
// waiting it is a no-op. Returns false when ctx ends
// while requeueing (slot already handed on).
func (l *lease) yield(ctx context.Context) bool {
	if l == nil || !l.held || l.g.waiting() == 0 {
		return true
	}
	g := l.g
	l.release()
	nl, ok := g.acquire(ctx, false)
	if !ok {
		return false
	}
	*l = *nl
	return true
}
