// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// slowTreeProvider wraps treeProvider with a per-List delay and
// concurrency counters, so the parallel scan's bound is
// observable rather than assumed.
type slowTreeProvider struct {
	treeProvider
	delay   time.Duration
	failRef string
	cur     atomic.Int32
	max     atomic.Int32
}

func (p *slowTreeProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	c := p.cur.Add(1)
	for {
		m := p.max.Load()
		if c <= m || p.max.CompareAndSwap(m, c) {
			break
		}
	}
	defer p.cur.Add(-1)
	select {
	case <-time.After(p.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.failRef != "" && strings.Trim(ref, "/") == p.failRef {
		return nil, errors.New("list boom")
	}
	return p.treeProvider.List(ctx, ref)
}

func wideTree(dirs int) map[string][]domain.Node {
	children := map[string][]domain.Node{}
	for i := 0; i < dirs; i++ {
		d := fmt.Sprintf("d%02d", i)
		children[""] = append(children[""], domain.Node{Path: "/" + d, Ref: d, Name: d, IsDir: true})
		children[d] = []domain.Node{{Path: "/" + d + "/f.txt", Ref: d + "/f.txt", Name: "f.txt", Size: 1}}
	}
	return children
}

// TestScanParallelBounded: a wide tree lists folders
// concurrently (max > 1) but never beyond ScanConcurrency(), and
// the snapshot is complete.
func TestScanParallelBounded(t *testing.T) {
	SetScanConcurrency(4)
	defer SetScanConcurrency(1)
	p := &slowTreeProvider{treeProvider: treeProvider{children: wideTree(24)}, delay: 20 * time.Millisecond}
	start := time.Now()
	snap, err := Scan(context.Background(), p, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Nodes) != 48 {
		t.Fatalf("nodes = %d, want 48", len(snap.Nodes))
	}
	if p.max.Load() <= 1 {
		t.Fatalf("max concurrent List = %d, want > 1 (scan is still serial)", p.max.Load())
	}
	if p.max.Load() > int32(ScanConcurrency()) {
		t.Fatalf("max concurrent List = %d, exceeds bound %d", p.max.Load(), ScanConcurrency())
	}
	// Serial would be 25 lists × 20ms = 500ms. The bound is
	// loose on purpose: max > 1 above is the real parallelism
	// proof, and a tight wall-clock bound flakes when other
	// packages' tests saturate the CPU in the same go test run.
	if elapsed := time.Since(start); elapsed > 450*time.Millisecond {
		t.Fatalf("scan took %v, want under the serial 500ms", elapsed)
	}
}

// TestScanParallelError: one failing folder fails the whole
// scan with that error — no partial snapshot as complete.
func TestScanParallelError(t *testing.T) {
	p := &slowTreeProvider{treeProvider: treeProvider{children: wideTree(10)}, delay: 5 * time.Millisecond, failRef: "d03"}
	snap, err := Scan(context.Background(), p, "")
	if err == nil || !strings.Contains(err.Error(), "list boom") {
		t.Fatalf("err = %v, want list boom", err)
	}
	if snap != nil {
		t.Fatalf("snap = %v, want nil on error", snap)
	}
}

// TestScanLevelsUnchanged: levels=1 lists only the root's
// children even with the parallel walk.
func TestScanLevelsUnchanged(t *testing.T) {
	p := &treeProvider{children: wideTree(3)}
	snap := &Snapshot{Nodes: map[string]domain.Node{}}
	if err := scanInto(context.Background(), p, "", "", snap, 1); err != nil {
		t.Fatal(err)
	}
	if len(snap.Nodes) != 3 {
		t.Fatalf("levels=1 nodes = %d (%v), want the 3 root dirs only", len(snap.Nodes), keysOf(snap))
	}
}

// flaky429Provider fails the first failTimes List calls of the
// root with a rate-limit error, then serves the tree.
type flaky429Provider struct {
	treeProvider
	failTimes int32
	calls     atomic.Int32
}

func (p *flaky429Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	if strings.Trim(ref, "/") == "" && p.calls.Add(1) <= p.failTimes {
		return nil, errors.New("http: rate limited (429), giving up after 1 retry")
	}
	return p.treeProvider.List(ctx, ref)
}

// TestScanRetriesRateLimit: a 429 on List backs off and retries
// (v0.72.34) instead of failing the whole scan; persistent 429s
// still fail after the retries.
func TestScanRetriesRateLimit(t *testing.T) {
	old := scanRetryBackoff
	scanRetryBackoff = time.Millisecond
	defer func() { scanRetryBackoff = old }()

	p := &flaky429Provider{treeProvider: treeProvider{children: wideTree(2)}, failTimes: 2}
	snap, err := Scan(context.Background(), p, "")
	if err != nil {
		t.Fatalf("scan after 2x429: %v", err)
	}
	if len(snap.Nodes) != 4 {
		t.Fatalf("nodes = %d, want 4", len(snap.Nodes))
	}

	p2 := &flaky429Provider{treeProvider: treeProvider{children: wideTree(2)}, failTimes: 99}
	if _, err := Scan(context.Background(), p2, ""); err == nil {
		t.Fatal("persistent 429 must fail the scan")
	}
	if got := p2.calls.Load(); got != 4 {
		t.Fatalf("root List calls = %d, want 4 (1 + 3 retries)", got)
	}
}
