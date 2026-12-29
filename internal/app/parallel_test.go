// SPDX-License-Identifier: MPL-2.0
package app

// Bounded-parallel batch tests (parallel.go + callers):
// concurrency cap honoured, results in input order,
// partial failure stays per-item.

import (
	"context"
	"fmt"
	"github.com/luckzk/zy-drive/internal/domain"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallelDoLimitAndOrder(t *testing.T) {
	const n = 20
	out := make([]int, n)
	var cur, peak atomic.Int32
	parallelDo(context.Background(), n, 4, func(i int) {
		c := cur.Add(1)
		for {
			p := peak.Load()
			if c <= p || peak.CompareAndSwap(p, c) {
				break
			}
		}
		// Later items finish first: order must still hold.
		time.Sleep(time.Duration(n-i) * time.Millisecond)
		cur.Add(-1)
		out[i] = i * 2
	})
	if peak.Load() > 4 {
		t.Fatalf("peak concurrency %d > limit 4", peak.Load())
	}
	if peak.Load() < 2 {
		t.Fatalf("peak concurrency %d: not actually parallel", peak.Load())
	}
	for i := 0; i < n; i++ {
		if out[i] != i*2 {
			t.Fatalf("out[%d] = %d, want %d", i, out[i], i*2)
		}
	}
}

func TestParallelDoCancelledStillRecords(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	seen := make([]bool, 5)
	parallelDo(ctx, 5, 2, func(i int) { seen[i] = true })
	for i, ok := range seen {
		if !ok {
			t.Fatalf("item %d never recorded under cancelled ctx", i)
		}
	}
}

func TestContainedRefs(t *testing.T) {
	refs := []string{"a", "a/b.txt", "a/b/c.txt", "ab.txt", "x"}
	got := containedRefs(refs)
	if got[1] != 0 || got[2] != 0 {
		t.Fatalf("contained = %v, want 1->0 and 2->0 (outermost)", got)
	}
	if _, ok := got[3]; ok {
		t.Fatalf("ab.txt wrongly contained in a: %v", got)
	}
	if _, ok := got[0]; ok {
		t.Fatalf("root wrongly contained: %v", got)
	}
}

// Batch delete: parallel, order kept, folder+child
// selection reports both done (child rides with the
// folder), a missing ref fails alone. Fake MEGA because
// the local driver deletes idempotently.
func TestDeleteNodesParallelPartialFailure(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	seedFakeMegaFile(p, "a.txt", "a")
	seedFakeMegaFile(p, "b.txt", "b")
	seedFakeMegaFile(p, "c.txt", "c")
	seedFakeMegaFile(p, "sub", "")
	seedFakeMegaFile(p, "sub/inner.txt", "y")
	res, err := a.DeleteNodes(context.Background(), m.ID,
		[]string{"b.txt", "missing.txt", "sub", "sub/inner.txt", "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	wantDone := []string{"b.txt", "sub", "sub/inner.txt", "a.txt"}
	if fmt.Sprint(res.Done) != fmt.Sprint(wantDone) {
		t.Fatalf("done = %v, want %v (selection order)", res.Done, wantDone)
	}
	if len(res.Failed) != 1 || res.Failed[0].Path != "missing.txt" {
		t.Fatalf("failed = %+v, want only missing.txt", res.Failed)
	}
	if _, err := p.Stat(context.Background(), "c.txt"); err != nil {
		t.Fatal("unselected file deleted")
	}
}

// Same-mount move: same-name targets dedupe
// deterministically (first wins), order kept.
func TestMoveNodesSameNameDedupe(t *testing.T) {
	a := newTestApp(t)
	dir := t.TempDir()
	for _, sub := range []string{"one", "two", "dst"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, sub, "same.txt"), []byte(sub), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := addLocalMount(t, a, dir, "本地")
	res, err := a.MoveNodes(context.Background(), m.ID,
		[]string{"one/same.txt", "two/same.txt"}, m.ID, "dst")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Done) != 1 || res.Done[0] != "one/same.txt" {
		t.Fatalf("done = %v, want [one/same.txt]", res.Done)
	}
	if len(res.Failed) != 1 || res.Failed[0].Path != "two/same.txt" {
		t.Fatalf("failed = %+v, want two/same.txt deduped", res.Failed)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "dst", "same.txt"))
	if err != nil || string(raw) != "one" {
		t.Fatalf("dst content = %q err=%v, want first wins", raw, err)
	}
}

// Content-cache settings round-trip + old-client zero
// values keep stored values instead of flipping prefetch
// off.
func TestContentCacheSettingsRoundTrip(t *testing.T) {
	a := newTestApp(t)
	s, err := a.GetSettings()
	if err != nil {
		t.Fatal(err)
	}
	if !s.ContentPrefetchEnabled || s.ContentPrefetchThresholdKB != 1024 || s.ContentCacheLimitMB != 1024 {
		t.Fatalf("defaults = %+v", s)
	}
	s.ContentPrefetchEnabled = false
	s.ContentPrefetchThresholdKB = 512
	s.ContentCacheLimitMB = 2048
	if err := a.SaveSettings(s); err != nil {
		t.Fatal(err)
	}
	got, _ := a.GetSettings()
	if got.ContentPrefetchEnabled || got.ContentPrefetchThresholdKB != 512 || got.ContentCacheLimitMB != 2048 {
		t.Fatalf("round trip = %+v", got)
	}
	// Old client: zero fields must not reset stored values.
	old := got
	old.ContentPrefetchEnabled = false
	old.ContentPrefetchThresholdKB = 0
	old.ContentCacheLimitMB = 0
	if err := a.SaveSettings(old); err != nil {
		t.Fatal(err)
	}
	got, _ = a.GetSettings()
	if got.ContentPrefetchThresholdKB != 512 || got.ContentCacheLimitMB != 2048 {
		t.Fatalf("old client reset values: %+v", got)
	}
	bad := got
	bad.ContentCacheLimitMB = 777
	if err := a.SaveSettings(bad); err == nil {
		t.Fatal("invalid cache limit accepted")
	}
}
