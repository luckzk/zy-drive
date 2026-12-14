// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestPauseGate (v0.72.37): Wait blocks while paused, resume
// releases, and cancel wins over pause.
func TestPauseGate(t *testing.T) {
	g := NewPauseGate()
	if err := g.Wait(context.Background()); err != nil {
		t.Fatalf("unpaused Wait: %v", err)
	}
	g.SetPaused(true)
	done := make(chan error, 1)
	go func() { done <- g.Wait(context.Background()) }()
	select {
	case err := <-done:
		t.Fatalf("paused Wait returned %v, want block", err)
	case <-time.After(100 * time.Millisecond):
	}
	g.SetPaused(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("resumed Wait: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("resume did not release Wait")
	}

	g.SetPaused(true)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- g.Wait(ctx) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Wait = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not release paused Wait")
	}
}
