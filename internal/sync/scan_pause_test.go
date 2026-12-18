// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// countingTreeProvider is treeProvider with a List counter, so
// pause tests can prove resume continues the scan in hand
// instead of re-listing folders.
type countingTreeProvider struct {
	treeProvider
	listCalls atomic.Int32
}

func (p *countingTreeProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	p.listCalls.Add(1)
	return p.treeProvider.List(ctx, ref)
}

func flatFiles(start, n int) []domain.Node {
	out := make([]domain.Node, 0, n)
	for i := start; i < start+n; i++ {
		name := fmt.Sprintf("f%d.txt", i)
		out = append(out, domain.Node{Path: "/photos/" + name, Ref: "photos/" + name, Name: name, Size: 1})
	}
	return out
}

type scanOutcome struct {
	snap *Snapshot
	err  error
}

// waitForCount polls until the recorded file count reaches
// want (the pause point), failing the test if it never does.
func waitForCount(t *testing.T, files *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for files.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("file count = %d, never reached pause point %d", files.Load(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// assertFrozen proves the count stays at want and the scan
// does not finish while paused.
func assertFrozen(t *testing.T, files *atomic.Int32, want int32, done chan scanOutcome) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	if got := files.Load(); got != want {
		t.Fatalf("file count moved while paused: %d, want frozen at %d", got, want)
	}
	select {
	case out := <-done:
		t.Fatalf("scan finished while paused: snap=%v err=%v", out.snap, out.err)
	default:
	}
}

func awaitScan(t *testing.T, done chan scanOutcome) scanOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(2 * time.Second):
		t.Fatal("scan did not finish")
		return scanOutcome{}
	}
}

// TestScanWalkPauseFreezesCount: pausing mid-batch (the List
// already returned) freezes the reported count where the
// pause landed; resume drains the rest of the same batch
// without re-listing the folder.
func TestScanWalkPauseFreezesCount(t *testing.T) {
	p := &countingTreeProvider{treeProvider: treeProvider{children: map[string][]domain.Node{
		"photos": flatFiles(0, 5),
	}}}
	gate := NewPauseGate()
	var files atomic.Int32
	progress := func(dirs, n int, folder string) {
		files.Store(int32(n))
		if n == 2 {
			gate.SetPaused(true)
		}
	}
	done := make(chan scanOutcome, 1)
	go func() {
		snap, err := ScanWithProgress(WithPauseGate(context.Background(), gate), p, "photos", progress)
		done <- scanOutcome{snap, err}
	}()
	waitForCount(t, &files, 2)
	assertFrozen(t, &files, 2, done)
	gate.SetPaused(false)
	out := awaitScan(t, done)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.snap.Nodes) != 5 {
		t.Fatalf("nodes = %d, want 5 (%v)", len(out.snap.Nodes), keysOf(out.snap))
	}
	if p.listCalls.Load() != 1 {
		t.Fatalf("List calls = %d, want 1 (resume must not rescan)", p.listCalls.Load())
	}
}

// TestScanWalkCancelWhilePaused: cancel terminates a scan
// held in the counting loop, gate still paused.
func TestScanWalkCancelWhilePaused(t *testing.T) {
	p := &countingTreeProvider{treeProvider: treeProvider{children: map[string][]domain.Node{
		"photos": flatFiles(0, 5),
	}}}
	gate := NewPauseGate()
	ctx, cancel := context.WithCancel(WithPauseGate(context.Background(), gate))
	var files atomic.Int32
	progress := func(dirs, n int, folder string) {
		files.Store(int32(n))
		if n == 2 {
			gate.SetPaused(true)
		}
	}
	done := make(chan scanOutcome, 1)
	go func() {
		snap, err := ScanWithProgress(ctx, p, "photos", progress)
		done <- scanOutcome{snap, err}
	}()
	waitForCount(t, &files, 2)
	assertFrozen(t, &files, 2, done)
	cancel()
	out := awaitScan(t, done)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", out.err)
	}
	if out.snap != nil {
		t.Fatalf("snap = %v, want nil", out.snap)
	}
}

// TestScanRecursiveCountPauseFreezes: the recursive listing
// returns in full, but pausing during its counting loop
// freezes the count; resume finishes the same listing
// (ListRecursive runs once).
func TestScanRecursiveCountPauseFreezes(t *testing.T) {
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		nodes:        flatFiles(0, 5),
	}
	gate := NewPauseGate()
	var files atomic.Int32
	progress := func(dirs, n int, folder string) {
		if folder == "" {
			files.Store(int32(n))
		}
		if n == 2 {
			gate.SetPaused(true)
		}
	}
	done := make(chan scanOutcome, 1)
	go func() {
		snap, err := ScanWithProgress(WithPauseGate(context.Background(), gate), p, "photos", progress)
		done <- scanOutcome{snap, err}
	}()
	waitForCount(t, &files, 2)
	assertFrozen(t, &files, 2, done)
	gate.SetPaused(false)
	out := awaitScan(t, done)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if len(out.snap.Nodes) != 5 {
		t.Fatalf("nodes = %d, want 5 (%v)", len(out.snap.Nodes), keysOf(out.snap))
	}
	if p.recurCalls.Load() != 1 {
		t.Fatalf("ListRecursive calls = %d, want 1 (resume must not rescan)", p.recurCalls.Load())
	}
}

// pagedProvider is a PagedRecursiveLister mock: it serves
// pages one by one, calling the page hook between them.
// afterPage, when set, runs after each page is fetched and
// before the hook — the deterministic stand-in for the user
// pressing pause while that page was in flight.
type pagedProvider struct {
	treeProvider
	pages       [][]domain.Node
	afterPage   func(page int)
	pagesServed atomic.Int32
	hookCalls   atomic.Int32
	listCalls   atomic.Int32
}

func (p *pagedProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	p.listCalls.Add(1)
	return p.treeProvider.List(ctx, ref)
}

func (p *pagedProvider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	var out []domain.Node
	for i, pg := range p.pages {
		p.pagesServed.Add(1)
		out = append(out, pg...)
		if i == len(p.pages)-1 {
			break
		}
		if p.afterPage != nil {
			p.afterPage(i)
		}
		if page != nil {
			p.hookCalls.Add(1)
			if err := page(ctx); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// TestScanPagedRecursivePauseBetweenPages: pausing during
// page 1 holds the listing at the page boundary — page 2 is
// not fetched while paused — and resume completes it.
func TestScanPagedRecursivePauseBetweenPages(t *testing.T) {
	gate := NewPauseGate()
	p := &pagedProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		pages:        [][]domain.Node{flatFiles(0, 2), flatFiles(2, 2), flatFiles(4, 1)},
		afterPage: func(page int) {
			if page == 0 {
				gate.SetPaused(true)
			}
		},
	}
	done := make(chan scanOutcome, 1)
	go func() {
		snap, err := Scan(WithPauseGate(context.Background(), gate), p, "photos")
		done <- scanOutcome{snap, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for p.pagesServed.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("first page never served")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if got := p.pagesServed.Load(); got != 1 {
		t.Fatalf("pages served while paused = %d, want 1 (held between pages)", got)
	}
	select {
	case out := <-done:
		t.Fatalf("scan finished while paused: snap=%v err=%v", out.snap, out.err)
	default:
	}
	gate.SetPaused(false)
	out := awaitScan(t, done)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if p.pagesServed.Load() != 3 {
		t.Fatalf("pages served = %d, want 3", p.pagesServed.Load())
	}
	if p.hookCalls.Load() != 2 {
		t.Fatalf("page hook calls = %d, want 2 (between 3 pages)", p.hookCalls.Load())
	}
	if p.listCalls.Load() != 0 {
		t.Fatalf("List calls = %d, want 0 (walk must not run)", p.listCalls.Load())
	}
}

// TestScanPagedRecursiveCancelWhilePaused: cancel at a page
// boundary aborts the listing and does not fall back to the
// per-folder walk.
func TestScanPagedRecursiveCancelWhilePaused(t *testing.T) {
	gate := NewPauseGate()
	ctx, cancel := context.WithCancel(WithPauseGate(context.Background(), gate))
	p := &pagedProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		pages:        [][]domain.Node{flatFiles(0, 2), flatFiles(2, 2)},
		afterPage: func(page int) {
			if page == 0 {
				gate.SetPaused(true)
			}
		},
	}
	done := make(chan scanOutcome, 1)
	go func() {
		snap, err := Scan(ctx, p, "photos")
		done <- scanOutcome{snap, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for p.pagesServed.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("first page never served")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	out := awaitScan(t, done)
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", out.err)
	}
	if p.pagesServed.Load() != 1 {
		t.Fatalf("pages served = %d, want 1", p.pagesServed.Load())
	}
	if p.listCalls.Load() != 0 {
		t.Fatalf("List calls = %d, want 0 after cancel (no walk fallback)", p.listCalls.Load())
	}
}
