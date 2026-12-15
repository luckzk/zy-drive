// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// recursiveProvider is a treeProvider that also implements
// storage.RecursiveLister (v0.72.62), with counters so tests
// can prove which path the scan took.
type recursiveProvider struct {
	treeProvider
	nodes       []domain.Node
	err         error
	failTimes   int32 // rate-limit failures before succeeding
	statNode    *domain.Node
	listCalls   atomic.Int32
	recurCalls  atomic.Int32
	cancelOnRec context.CancelFunc
}

func (p *recursiveProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	p.listCalls.Add(1)
	return p.treeProvider.List(ctx, ref)
}

func (p *recursiveProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if p.statNode != nil {
		return *p.statNode, nil
	}
	return domain.Node{}, nil
}

func (p *recursiveProvider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	p.recurCalls.Add(1)
	if p.cancelOnRec != nil {
		p.cancelOnRec()
		return nil, ctx.Err()
	}
	if p.recurCalls.Load() <= p.failTimes {
		return nil, errors.New("http: rate limited (429)")
	}
	if p.err != nil {
		return nil, p.err
	}
	return p.nodes, nil
}

func recursiveTree() map[string][]domain.Node {
	return map[string][]domain.Node{
		"photos": {
			{Path: "/photos/a.txt", Ref: "photos/a.txt", Name: "a.txt", Size: 1},
			{Path: "/photos/sub", Ref: "photos/sub", Name: "sub", IsDir: true, Size: -1},
		},
		"photos/sub": {
			{Path: "/photos/sub/b.txt", Ref: "photos/sub/b.txt", Name: "b.txt", Size: 2},
		},
	}
}

// TestScanRecursivePreferred: a RecursiveLister scan takes the
// paginated listing, keys stay relative to the scan root, and
// the per-folder List walk never runs.
func TestScanRecursivePreferred(t *testing.T) {
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		nodes: []domain.Node{
			{Path: "/photos/a.txt", Ref: "id-a", Name: "a.txt", Size: 1},
			{Path: "/photos/sub", Ref: "id-sub", Name: "sub", IsDir: true, Size: -1},
			{Path: "/photos/sub/b.txt", Ref: "id-b", Name: "b.txt", Size: 2},
		},
	}
	snap, err := Scan(context.Background(), p, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if p.recurCalls.Load() != 1 {
		t.Fatalf("ListRecursive calls = %d, want 1", p.recurCalls.Load())
	}
	if p.listCalls.Load() != 0 {
		t.Fatalf("List calls = %d, want 0 (walk must not run)", p.listCalls.Load())
	}
	for _, key := range []string{"/a.txt", "/sub", "/sub/b.txt"} {
		if _, ok := snap.Nodes[key]; !ok {
			t.Fatalf("snapshot missing %q (keys %v)", key, keysOf(snap))
		}
	}
	if len(snap.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3 (%v)", len(snap.Nodes), keysOf(snap))
	}
}

// TestScanRecursiveFallback: a recursive-listing error falls
// back to the per-folder walk and still returns the full tree.
func TestScanRecursiveFallback(t *testing.T) {
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		err:          errors.New("global listing missed child"),
	}
	snap, err := Scan(context.Background(), p, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if p.listCalls.Load() == 0 {
		t.Fatal("List never called; fallback walk did not run")
	}
	if len(snap.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3 (%v)", len(snap.Nodes), keysOf(snap))
	}
}

// TestScanRecursiveRateLimitRetry: 429s retry with backoff
// before any fallback — falling back into per-folder listings
// while throttled would make the throttling worse.
func TestScanRecursiveRateLimitRetry(t *testing.T) {
	old := scanRetryBackoff
	scanRetryBackoff = time.Millisecond
	defer func() { scanRetryBackoff = old }()
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		failTimes:    2,
		nodes:        []domain.Node{{Path: "/photos/a.txt", Ref: "id-a", Name: "a.txt", Size: 1}},
	}
	snap, err := Scan(context.Background(), p, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if p.recurCalls.Load() != 3 {
		t.Fatalf("ListRecursive calls = %d, want 3 (2 throttled + 1 ok)", p.recurCalls.Load())
	}
	if p.listCalls.Load() != 0 {
		t.Fatalf("List calls = %d, want 0", p.listCalls.Load())
	}
	if len(snap.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(snap.Nodes))
	}
}

// TestScanRecursiveCancelNoFallback: caller cancellation during
// the recursive listing surfaces as the scan error; the walk
// must not re-run against a cancelled context.
func TestScanRecursiveCancelNoFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		cancelOnRec:  cancel,
	}
	snap, err := Scan(ctx, p, "photos")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if snap != nil {
		t.Fatalf("snap = %v, want nil", snap)
	}
	if p.listCalls.Load() != 0 {
		t.Fatalf("List calls = %d, want 0 after cancel", p.listCalls.Load())
	}
}

// TestScanRecursiveFileRootSkips: a single-file root is seeded
// by Stat exactly as before; the recursive listing never runs.
func TestScanRecursiveFileRootSkips(t *testing.T) {
	p := &recursiveProvider{
		treeProvider: treeProvider{children: recursiveTree()},
		statNode:     &domain.Node{Path: "/photos/a.txt", Ref: "id-a", Name: "a.txt", Size: 1},
		err:          errors.New("must not be called"),
	}
	snap, err := Scan(context.Background(), p, "photos/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if p.recurCalls.Load() != 0 {
		t.Fatalf("ListRecursive calls = %d, want 0 for a file root", p.recurCalls.Load())
	}
	if len(snap.Nodes) != 1 || snap.Nodes["/a.txt"].Size != 1 {
		t.Fatalf("snap = %v, want the single file", keysOf(snap))
	}
	if !strings.Contains(keysOf(snap)[0], "a.txt") {
		t.Fatalf("keys = %v", keysOf(snap))
	}
}
