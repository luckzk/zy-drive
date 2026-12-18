// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/sync"
)

// gateStubProvider is a minimal storage.Provider; the
// recursive variant adds ListRecursive.
type gateStubProvider struct{}

func (gateStubProvider) List(context.Context, string) ([]domain.Node, error) { return nil, nil }
func (gateStubProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, nil
}
func (gateStubProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (gateStubProvider) Upload(context.Context, string, io.Reader, int64) (domain.Node, error) {
	return domain.Node{}, nil
}
func (gateStubProvider) Mkdir(context.Context, string) error          { return nil }
func (gateStubProvider) Rename(context.Context, string, string) error { return nil }
func (gateStubProvider) Delete(context.Context, string) error         { return nil }
func (gateStubProvider) Caps() domain.Caps                            { return domain.Caps{} }

type gateRecursiveProvider struct{ gateStubProvider }

func (gateRecursiveProvider) ListRecursive(context.Context, string) ([]domain.Node, error) {
	return []domain.Node{{Path: "/a.txt", Name: "a.txt", Size: 1}}, nil
}

// TestGatedProviderForwardsRecursiveList (v0.72.62): the scan
// only ever sees the gated wrapper, so it must forward
// RecursiveLister — hiding it would silently keep every scan
// on the per-folder walk. A non-recursive inner driver
// reports ErrNotImplemented, which the scan treats as
// "fall back to the walk".
func TestGatedProviderForwardsRecursiveList(t *testing.T) {
	g := gatedProvider{Provider: gateRecursiveProvider{}, gate: sync.NewPauseGate()}
	nodes, err := g.ListRecursive(context.Background(), "photos")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Path != "/a.txt" {
		t.Fatalf("nodes = %v, want the inner listing", nodes)
	}

	g2 := gatedProvider{Provider: gateStubProvider{}, gate: sync.NewPauseGate()}
	if _, err := g2.ListRecursive(context.Background(), "photos"); !errors.Is(err, storage.ErrNotImplemented) {
		t.Fatalf("err = %v, want ErrNotImplemented", err)
	}
}

// gatePagedProvider is gateStubProvider plus a paged
// recursive listing: two pages, hook between them.
// afterFirstPage runs after page 1 is served and before the
// hook — the stand-in for the user pressing pause while
// page 1 was in flight.
type gatePagedProvider struct {
	gateStubProvider
	afterFirstPage func()
	pagesServed    atomic.Int32
}

func (p *gatePagedProvider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	p.pagesServed.Add(1)
	out := []domain.Node{{Path: "/a.txt", Name: "a.txt", Size: 1}}
	if p.afterFirstPage != nil {
		p.afterFirstPage()
	}
	if page != nil {
		if err := page(ctx); err != nil {
			return nil, err
		}
	}
	p.pagesServed.Add(1)
	return append(out, domain.Node{Path: "/b.txt", Name: "b.txt", Size: 2}), nil
}

// TestGatedProviderPagedPauseBetweenPages: pausing during
// page 1 holds the gated listing at the page boundary (page
// 2 is not fetched), the caller's page hook still runs, and
// resume completes the listing. The desktop chain
// gatedProvider(indexingProvider(driver)) forwards the
// paged form too, or the pause would never reach the driver.
func TestGatedProviderPagedPauseBetweenPages(t *testing.T) {
	gate := sync.NewPauseGate()
	inner := &gatePagedProvider{afterFirstPage: func() { gate.SetPaused(true) }}
	// indexingProvider with no DB: forwarding only, no index
	// writes — the shape the desktop scan chain builds.
	g := gatedProvider{Provider: indexingProvider{Provider: inner}, gate: gate}
	var callerHookCalls atomic.Int32
	type outcome struct {
		nodes []domain.Node
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		nodes, err := g.ListRecursivePaged(context.Background(), "photos", func(ctx context.Context) error {
			callerHookCalls.Add(1)
			return nil
		})
		done <- outcome{nodes, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for inner.pagesServed.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("first page never served")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if got := inner.pagesServed.Load(); got != 1 {
		t.Fatalf("pages served while paused = %d, want 1 (held between pages)", got)
	}
	select {
	case out := <-done:
		t.Fatalf("listing finished while paused: nodes=%v err=%v", out.nodes, out.err)
	default:
	}
	gate.SetPaused(false)
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatal(out.err)
		}
		if len(out.nodes) != 2 {
			t.Fatalf("nodes = %v, want both pages", out.nodes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("listing did not finish after resume")
	}
	if callerHookCalls.Load() != 1 {
		t.Fatalf("caller page hook calls = %d, want 1", callerHookCalls.Load())
	}

	// A plain-recursive inner driver still serves the paged
	// call (hook never fires), and a non-recursive one
	// reports ErrNotImplemented for the walk fallback.
	g2 := gatedProvider{Provider: gateRecursiveProvider{}, gate: sync.NewPauseGate()}
	nodes, err := g2.ListRecursivePaged(context.Background(), "photos", nil)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("plain-recursive inner via paged: nodes=%v err=%v", nodes, err)
	}
	g3 := gatedProvider{Provider: gateStubProvider{}, gate: sync.NewPauseGate()}
	if _, err := g3.ListRecursivePaged(context.Background(), "photos", nil); !errors.Is(err, storage.ErrNotImplemented) {
		t.Fatalf("err = %v, want ErrNotImplemented", err)
	}
}
