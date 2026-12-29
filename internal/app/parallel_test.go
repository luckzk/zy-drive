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

// A panicking item must not crash the process (fn runs on a
// worker goroutine, outside the RPC recover): the panic is
// recovered, returned in that item's slot, and the remaining
// items still run — including on the same worker.
func TestParallelDoPanicRecoveredPerItem(t *testing.T) {
	done := make([]bool, 5)
	panicErrs := parallelDo(context.Background(), 5, 1, func(i int) {
		if i == 2 {
			panic("boom")
		}
		done[i] = true
	})
	if len(panicErrs) != 5 {
		t.Fatalf("panicErrs len = %d, want 5", len(panicErrs))
	}
	for i := range done {
		if i == 2 {
			if panicErrs[i] == nil {
				t.Fatal("panicking item returned no error")
			}
			continue
		}
		if !done[i] {
			t.Fatalf("item %d did not run after panic", i)
		}
		if panicErrs[i] != nil {
			t.Fatalf("item %d panicErr = %v, want nil", i, panicErrs[i])
		}
	}
}

// expandProbeProvider tracks combined Stat+List concurrency
// (and can panic on chosen refs) for the expand tests.
type expandProbeProvider struct {
	fakeBaseProvider
	cur, peak   atomic.Int32
	panicStatOn string
	panicListOn string
}

func (p *expandProbeProvider) enter() func() {
	c := p.cur.Add(1)
	for {
		peak := p.peak.Load()
		if c <= peak || p.peak.CompareAndSwap(peak, c) {
			break
		}
	}
	time.Sleep(20 * time.Millisecond)
	return func() { p.cur.Add(-1) }
}

func (p *expandProbeProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	defer p.enter()()
	if ref == p.panicStatOn {
		panic("stat boom")
	}
	return domain.Node{Path: ref, Ref: ref, Name: ref, IsDir: true}, nil
}

func (p *expandProbeProvider) List(_ context.Context, ref string) ([]domain.Node, error) {
	defer p.enter()()
	if ref == p.panicListOn {
		panic("list boom")
	}
	return p.list[ref], nil
}

func expandProbeTree(p *expandProbeProvider, tops int) []string {
	p.list = map[string][]domain.Node{}
	var refs []string
	for i := 0; i < tops; i++ {
		top := fmt.Sprintf("d%d", i)
		refs = append(refs, top)
		p.list[top] = []domain.Node{
			{Ref: top + "/sub", Name: "sub", IsDir: true},
			{Ref: top + "/a.txt", Name: "a.txt"},
		}
		p.list[top+"/sub"] = []domain.Node{{Ref: top + "/sub/b.txt", Name: "b.txt"}}
	}
	return refs
}

// Stat and List share one cap: the declared expand width is
// the real provider width, not Stat-width + List-width.
func TestExpandBatchRefsConcurrencyCap(t *testing.T) {
	p := &expandProbeProvider{}
	refs := expandProbeTree(p, 8)
	entries, skipped := (&App{}).expandBatchRefs(context.Background(), p, refs, "下载", domain.ProviderLocal, "test")
	if len(skipped) != 0 {
		t.Fatalf("skipped = %+v, want none", skipped)
	}
	if len(entries) != 16 {
		t.Fatalf("entries = %d, want 16", len(entries))
	}
	if p.peak.Load() > expandBatchConcurrency {
		t.Fatalf("peak Stat+List concurrency %d > declared %d", p.peak.Load(), expandBatchConcurrency)
	}
	if p.peak.Load() < 2 {
		t.Fatalf("peak concurrency %d: not actually parallel", p.peak.Load())
	}
}

// A panicking Stat or List skips only its own ref/folder.
func TestExpandBatchRefsPanicSkips(t *testing.T) {
	p := &expandProbeProvider{panicStatOn: "d1", panicListOn: "d2/sub"}
	refs := expandProbeTree(p, 4)
	entries, skipped := (&App{}).expandBatchRefs(context.Background(), p, refs, "下载", domain.ProviderLocal, "test")
	// d0: 2, d1: Stat panic 0, d2: a.txt only, d3: 2.
	if len(entries) != 5 {
		t.Fatalf("entries = %d (%+v), want 5", len(entries), entries)
	}
	if len(skipped) != 2 {
		t.Fatalf("skipped = %+v, want d1 and d2/sub", skipped)
	}
	paths := map[string]bool{}
	for _, s := range skipped {
		paths[s.Path] = true
	}
	if !paths["d1"] || !paths["d2/sub"] {
		t.Fatalf("skipped paths = %v, want d1 and d2/sub", paths)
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
