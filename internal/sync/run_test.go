// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// mockProvider is an in-memory Provider for runner tests. OpenRead
// sleeps readDelay (simulating a slow cloud) and tracks the peak
// number of concurrent reads, so the tests prove parallelism and
// the limiter instead of assuming them.
type mockProvider struct {
	mu        sync.Mutex
	files     map[string][]byte
	deleted   []string
	order     []string // "copy:<path>" / "delete:<path>" in execution order
	readDelay time.Duration
	curReads  int32
	maxReads  int32
	// Incomplete-upload sweep support (v0.68.0, P1-5):
	// cleanupCalls counts how often the runner swept this
	// provider; cleanupErr is returned by the sweep when set.
	cleanupCalls int
	cleanupErr   error
}

func newMockProvider(files map[string][]byte, readDelay time.Duration) *mockProvider {
	return &mockProvider{files: files, readDelay: readDelay}
}

func (m *mockProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, nil
}

func (m *mockProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[ref]
	if !ok {
		return domain.Node{}, fmt.Errorf("mock: no such file %s", ref)
	}
	return domain.Node{Path: ref, Ref: ref, Name: ref, Size: int64(len(b))}, nil
}

func (m *mockProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	cur := atomic.AddInt32(&m.curReads, 1)
	for {
		max := atomic.LoadInt32(&m.maxReads)
		if cur <= max || atomic.CompareAndSwapInt32(&m.maxReads, max, cur) {
			break
		}
	}
	defer atomic.AddInt32(&m.curReads, -1)
	if m.readDelay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(m.readDelay):
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.files[ref]
	if !ok {
		return nil, fmt.Errorf("mock: no such file %s", ref)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *mockProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.files == nil {
		m.files = map[string][]byte{}
	}
	m.files[ref] = b
	m.order = append(m.order, "copy:"+ref)
	return domain.Node{Path: ref, Ref: ref, Name: ref, Size: int64(len(b))}, nil
}

func (m *mockProvider) Mkdir(ctx context.Context, ref string) error { return nil }

func (m *mockProvider) Rename(ctx context.Context, src, dst string) error { return nil }

func (m *mockProvider) Delete(ctx context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, ref)
	m.deleted = append(m.deleted, ref)
	m.order = append(m.order, "delete:"+ref)
	return nil
}

func (m *mockProvider) Caps() domain.Caps { return domain.Caps{} }

// CleanupIncompleteUploads implements
// storage.IncompleteUploadCleaner for runner tests: it only
// counts the sweep (and fails when cleanupErr is set), so the
// tests prove the runner sweeps the destination once per run
// without needing a real S3 bucket.
func (m *mockProvider) CleanupIncompleteUploads(ctx context.Context, olderThan time.Duration) (storage.IncompleteUploadCleanup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupCalls++
	if m.cleanupErr != nil {
		return storage.IncompleteUploadCleanup{}, m.cleanupErr
	}
	return storage.IncompleteUploadCleanup{}, nil
}

var _ storage.Provider = (*mockProvider)(nil)
var _ storage.IncompleteUploadCleaner = (*mockProvider)(nil)

func copyPlan(jobID string, paths ...string) *Plan {
	p := &Plan{JobID: jobID, Direction: domain.DirectionCopy}
	for _, path := range paths {
		p.Items = append(p.Items, PlanItem{Path: path, Action: domain.ActionUpload, Size: 3})
	}
	return p
}

// TestRunnerCopiesInParallel: 4 files × 200ms reads at concurrency 4
// must finish in well under the ~800ms a sequential runner needs,
// and the peak concurrent reads must actually reach 4.
func TestRunnerCopiesInParallel(t *testing.T) {
	srcFiles := map[string][]byte{
		"a.txt": []byte("aaa"), "b.txt": []byte("bbb"),
		"c.txt": []byte("ccc"), "d.txt": []byte("ddd"),
	}
	src := newMockProvider(srcFiles, 200*time.Millisecond)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 4, nil)
	start := time.Now()
	run, err := r.Execute(context.Background(), copyPlan("j1", "a.txt", "b.txt", "c.txt", "d.txt"), src, dst, "src", "dst")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if elapsed > 650*time.Millisecond {
		t.Fatalf("4 parallel copies took %v, want < 650ms (sequential would be ~800ms)", elapsed)
	}
	if got := atomic.LoadInt32(&src.maxReads); got != 4 {
		t.Fatalf("peak concurrent reads = %d, want 4", got)
	}
	for p, want := range srcFiles {
		if got := dst.files[p]; !bytes.Equal(got, want) {
			t.Fatalf("dst %s = %q, want %q", p, got, want)
		}
	}
}

// TestRunnerConcurrencyOneIsSequential: concurrency 1 behaves like
// the old runner — peak reads stay 1 and the elapsed time is the
// sum of the reads.
func TestRunnerConcurrencyOneIsSequential(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa"), "b.txt": []byte("bbb")}, 150*time.Millisecond)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 1, nil)
	start := time.Now()
	if _, err := r.Execute(context.Background(), copyPlan("j1", "a.txt", "b.txt"), src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 280*time.Millisecond {
		t.Fatalf("concurrency 1 took %v, want >= 280ms (sequential)", elapsed)
	}
	if got := atomic.LoadInt32(&src.maxReads); got != 1 {
		t.Fatalf("peak concurrent reads = %d, want 1", got)
	}
}

// TestRunnerLimiterCapsThroughput: 4 files × 50 KB through one
// shared 100 KB/s limiter must take ~2s for 200 KB, not ~0s.
func TestRunnerLimiterCapsThroughput(t *testing.T) {
	payload := []byte(strings.Repeat("x", 50*1024))
	srcFiles := map[string][]byte{
		"a.bin": payload, "b.bin": payload, "c.bin": payload, "d.bin": payload,
	}
	src := newMockProvider(srcFiles, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	lim := transfer.NewLimiter(100 * 1024)
	r := NewRunner(nil, 4, lim)
	plan := copyPlan("j1", "a.bin", "b.bin", "c.bin", "d.bin")
	for i := range plan.Items {
		plan.Items[i].Size = int64(len(payload))
	}
	start := time.Now()
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("200 KB at 100 KB/s took %v, want >= 1.5s", elapsed)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("200 KB at 100 KB/s took %v, want < 6s", elapsed)
	}
}

// TestRunnerDeletesStillLast: deletes run after every copy even
// when copies run in parallel.
func TestRunnerDeletesStillLast(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa")}, 50*time.Millisecond)
	dst := newMockProvider(map[string][]byte{"old.txt": []byte("old")}, 0)
	r := NewRunner(nil, 4, nil)
	plan := &Plan{JobID: "j1", Direction: domain.DirectionMirror, Items: []PlanItem{
		{Path: "a.txt", Action: domain.ActionUpload, Size: 3},
		{Path: "old.txt", Action: domain.ActionDelete},
	}}
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(dst.order) != 2 || dst.order[0] != "copy:a.txt" || dst.order[1] != "delete:old.txt" {
		t.Fatalf("execution order = %v, want [copy:a.txt delete:old.txt]", dst.order)
	}
}

// TestRunnerDeletesDeepestFirst: when a whole subtree is deleted
// (mirror), the files go before their parent directories —
// otherwise a RemoveAll-style driver deletes the directory first
// and the later file delete fails with "not found".
func TestRunnerDeletesDeepestFirst(t *testing.T) {
	src := newMockProvider(map[string][]byte{"keep.txt": []byte("k")}, 0)
	dst := newMockProvider(map[string][]byte{
		"/a/b/c.txt": []byte("c"), "/a/b/d.txt": []byte("d"),
	}, 0)
	r := NewRunner(nil, 4, nil)
	plan := &Plan{JobID: "j1", Direction: domain.DirectionMirror, Items: []PlanItem{
		{Path: "/a", Action: domain.ActionDelete},
		{Path: "keep.txt", Action: domain.ActionUpload, Size: 1},
		{Path: "/a/b", Action: domain.ActionDelete},
		{Path: "/a/b/c.txt", Action: domain.ActionDelete},
		{Path: "/a/b/d.txt", Action: domain.ActionDelete},
	}}
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	deletes := []string{}
	for _, op := range dst.order {
		if strings.HasPrefix(op, "delete:") {
			deletes = append(deletes, strings.TrimPrefix(op, "delete:"))
		}
	}
	if len(deletes) != 4 {
		t.Fatalf("deletes = %v, want 4", deletes)
	}
	// The two files (depth 3) must come before /a/b (depth 2) and /a.
	if deletes[2] != "/a/b" || deletes[3] != "/a" {
		t.Fatalf("delete order = %v, want files first, then /a/b, then /a", deletes)
	}
}

// TestRunnerProgressHooks: the per-file hooks (v0.44.0) fire once
// per item — start before the item, done after it succeeds —
// including deletes. The Agent runner wires them to its live
// progress map; a nil hook (the desktop's default) means no
// behavior change.
func TestRunnerProgressHooks(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa"), "b.txt": []byte("bbb")}, 0)
	dst := newMockProvider(map[string][]byte{"old.txt": []byte("old")}, 0)
	r := NewRunner(nil, 1, nil)
	var mu sync.Mutex
	var events []string
	var seenRunID string
	record := func(kind, runID, path string) {
		mu.Lock()
		defer mu.Unlock()
		if seenRunID == "" {
			seenRunID = runID
		}
		if runID != seenRunID {
			t.Errorf("hook runID = %q, want %q", runID, seenRunID)
		}
		events = append(events, kind+":"+path)
	}
	r.OnItemStart = func(runID, path string) { record("start", runID, path) }
	r.OnItemDone = func(runID, path string) { record("done", runID, path) }
	plan := &Plan{JobID: "j1", Direction: domain.DirectionMirror, Items: []PlanItem{
		{Path: "a.txt", Action: domain.ActionUpload, Size: 3},
		{Path: "b.txt", Action: domain.ActionUpload, Size: 3},
		{Path: "old.txt", Action: domain.ActionDelete},
	}}
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if seenRunID != run.ID {
		t.Fatalf("hook runID = %q, want run.ID %q", seenRunID, run.ID)
	}
	want := []string{"start:a.txt", "done:a.txt", "start:b.txt", "done:b.txt", "start:old.txt", "done:old.txt"}
	// Execution order across items is not deterministic (the
	// copies launch as goroutines and race for the semaphore),
	// so compare as a multiset — but each item's own start must
	// still precede its done.
	if len(events) != len(want) {
		t.Fatalf("hook events = %v, want %v", events, want)
	}
	seen := map[string]int{}
	idx := map[string]int{}
	for i, e := range events {
		seen[e]++
		idx[e] = i
	}
	for _, e := range want {
		if seen[e] != 1 {
			t.Fatalf("hook events = %v, want each of %v exactly once", events, want)
		}
	}
	for _, p := range []string{"a.txt", "b.txt", "old.txt"} {
		if idx["start:"+p] > idx["done:"+p] {
			t.Fatalf("hook events = %v, want start:%s before done:%s", events, p, p)
		}
	}
}

// TestRunnerBytesHook (v0.48.0): the byte counter reports every
// byte the copy pipe reads from the source, summed across files.
// A 100 KiB file copied through the runner must report exactly
// 100 KiB — no more (the limiter and the pipe add nothing), no
// less (no chunk is skipped).
func TestRunnerBytesHook(t *testing.T) {
	big := make([]byte, 100*1024)
	for i := range big {
		big[i] = byte(i)
	}
	src := newMockProvider(map[string][]byte{"big.bin": big}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 1, nil)
	var mu sync.Mutex
	var total int64
	var seenRunID string
	r.OnBytesCopied = func(runID string, n int64) {
		mu.Lock()
		defer mu.Unlock()
		if seenRunID == "" {
			seenRunID = runID
		}
		if runID != seenRunID {
			t.Errorf("hook runID = %q, want %q", runID, seenRunID)
		}
		if n <= 0 {
			t.Errorf("hook chunk = %d, want > 0", n)
		}
		total += n
	}
	plan := &Plan{JobID: "j1", Direction: domain.DirectionCopy, Items: []PlanItem{
		{Path: "big.bin", Action: domain.ActionUpload, Size: int64(len(big))},
	}}
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if total != int64(len(big)) {
		t.Errorf("bytes reported = %d, want %d", total, len(big))
	}
	if seenRunID != run.ID {
		t.Errorf("hook runID = %q, want run.ID %q", seenRunID, run.ID)
	}
}

// TestPlanTotalCopyBytes (v0.48.0): the planned transfer volume
// sums upload/update/conflict sizes and excludes deletes (they
// move no bytes). A nil plan is 0, not a panic.
func TestPlanTotalCopyBytes(t *testing.T) {
	var nilPlan *Plan
	if got := nilPlan.TotalCopyBytes(); got != 0 {
		t.Errorf("nil plan TotalCopyBytes = %d, want 0", got)
	}
	p := &Plan{Items: []PlanItem{
		{Path: "a.txt", Action: domain.ActionUpload, Size: 100},
		{Path: "b.txt", Action: domain.ActionUpdate, Size: 200},
		{Path: "c.txt", Action: domain.ActionConflict, Size: 300},
		{Path: "d.txt", Action: domain.ActionDelete, Size: 400},
	}}
	if got := p.TotalCopyBytes(); got != 600 {
		t.Errorf("TotalCopyBytes = %d, want 600", got)
	}
}

// TestRunnerSweepsIncompleteUploads (v0.68.0, P1-5): every sync
// run sweeps the destination's abandoned multipart uploads
// exactly once — the periodic entry for the S3 residue cleanup
// — and only the destination, never the source.
func TestRunnerSweepsIncompleteUploads(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa")}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), copyPlan("j1", "a.txt"), src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if dst.cleanupCalls != 1 {
		t.Fatalf("dst cleanup calls = %d, want 1 (once per run)", dst.cleanupCalls)
	}
	if src.cleanupCalls != 0 {
		t.Fatalf("src cleanup calls = %d, want 0 (the sweep only touches the destination)", src.cleanupCalls)
	}
}

// TestRunnerSweepFailureDoesNotFailRun (v0.68.0, P1-5): a
// failing sweep is best-effort — the run still completes and
// the copies still land.
func TestRunnerSweepFailureDoesNotFailRun(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa")}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	dst.cleanupErr = fmt.Errorf("mock: listing failed")
	r := NewRunner(nil, 2, nil)
	run, err := r.Execute(context.Background(), copyPlan("j1", "a.txt"), src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute with a failing sweep: %v (the sweep must never fail the run)", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if got := dst.files["a.txt"]; !bytes.Equal(got, []byte("aaa")) {
		t.Fatalf("dst a.txt = %q, want %q (the copy must still land)", got, "aaa")
	}
	if dst.cleanupCalls != 1 {
		t.Fatalf("dst cleanup calls = %d, want 1 (the sweep was attempted)", dst.cleanupCalls)
	}
}

// TestRunnerOnCopyCompleted: the hook fires once per file a copy
// finishes, with its size — and never for a failed copy. The app
// layer wires it to the daily-stats ledger, so this hook is what
// makes sync traffic count toward 本日 / 本周 totals (the queue
// never sees sync copies).
func TestRunnerOnCopyCompleted(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("aaa")}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 2, nil)
	var mu sync.Mutex
	var sizes []int64
	r.OnCopyCompleted = func(size int64) {
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, size)
	}
	if _, err := r.Execute(context.Background(), copyPlan("j1", "a.txt"), src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	mu.Lock()
	if len(sizes) != 1 || sizes[0] != 3 {
		t.Fatalf("OnCopyCompleted sizes = %v, want [3]", sizes)
	}
	mu.Unlock()

	// A copy that fails (source file missing) must not record.
	r2 := NewRunner(nil, 2, nil)
	var sizes2 []int64
	r2.OnCopyCompleted = func(size int64) {
		mu.Lock()
		defer mu.Unlock()
		sizes2 = append(sizes2, size)
	}
	if _, err := r2.Execute(context.Background(), copyPlan("j1", "missing.txt"), src, dst, "src", "dst"); err == nil {
		t.Fatalf("Execute of a missing file must fail")
	}
	if len(sizes2) != 0 {
		t.Fatalf("OnCopyCompleted sizes after failure = %v, want none", sizes2)
	}
}

// TestRunnerResumedDeleteRecheck (v0.72.50): a plan resumed from
// an old snapshot rechecks each delete against the live target —
// a file edited since the scan is kept (logged, not counted as
// success/failure), an unchanged one still deletes.
func TestRunnerResumedDeleteRecheck(t *testing.T) {
	src := newMockProvider(map[string][]byte{}, 0)
	dst := newMockProvider(map[string][]byte{
		"changed.txt":   []byte("edited meanwhile, longer"),
		"unchanged.txt": []byte("old"),
	}, 0)
	r := NewRunner(nil, 1, nil)
	var logs []string
	var results []string
	r.OnLog = func(text string) { logs = append(logs, text) }
	r.OnItemResult = func(runID string, item PlanItem, err error) {
		results = append(results, item.Path)
	}
	plan := &Plan{JobID: "j1", Direction: domain.DirectionMirror,
		Resume: &ResumeInfo{SnapshotAgeMinutes: 60 * 30},
		Items: []PlanItem{
			{Path: "changed.txt", Action: domain.ActionDelete, Size: 3, DstSize: 3},
			{Path: "unchanged.txt", Action: domain.ActionDelete, Size: 3, DstSize: 3},
		}}
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if _, ok := dst.files["changed.txt"]; !ok {
		t.Fatal("changed.txt was deleted despite target-side edit")
	}
	if _, ok := dst.files["unchanged.txt"]; ok {
		t.Fatal("unchanged.txt was not deleted")
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "跳过删除 changed.txt") {
		t.Fatalf("logs = %v, want one 跳过删除 line", logs)
	}
	if len(results) != 1 || results[0] != "unchanged.txt" {
		t.Fatalf("results = %v, want only unchanged.txt counted", results)
	}
	// The skipped delete is reported as held back (v0.72.53):
	// count on the run, path on the runner, so the incremental
	// baseline keeps changed.txt pending instead of forgetting
	// it was meant to go.
	if run.DeferredDeletes != 1 {
		t.Fatalf("run DeferredDeletes = %d, want 1 (recheck skip)", run.DeferredDeletes)
	}
	if len(r.SkippedDeletePaths) != 1 || r.SkippedDeletePaths[0] != "changed.txt" {
		t.Fatalf("SkippedDeletePaths = %v, want [changed.txt]", r.SkippedDeletePaths)
	}
}

// notFoundStatProvider makes Stat answer a provable not-found
// for paths the mock does not hold (the mock's plain error is
// not ErrNotFound, which the recheck rightly treats as "keep").
type notFoundStatProvider struct{ *mockProvider }

func (p notFoundStatProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	node, err := p.mockProvider.Stat(ctx, ref)
	if err != nil {
		return domain.Node{}, storage.ErrNotFound
	}
	return node, nil
}

// TestRunnerRecheckGoneIsResolved (v0.72.53): a delete whose
// target is already gone is resolved, not held back — it must
// not count as deferred or land in SkippedDeletePaths, or the
// baseline would keep proposing a file that no longer exists.
func TestRunnerRecheckGoneIsResolved(t *testing.T) {
	src := newMockProvider(map[string][]byte{}, 0)
	dst := notFoundStatProvider{newMockProvider(map[string][]byte{}, 0)}
	r := NewRunner(nil, 1, nil)
	plan := &Plan{JobID: "j1", Direction: domain.DirectionMirror, Incremental: true,
		Items: []PlanItem{
			{Path: "gone.txt", Action: domain.ActionDelete, Size: 3, DstSize: 3},
		}}
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.DeferredDeletes != 0 || len(r.SkippedDeletePaths) != 0 {
		t.Fatalf("gone target counted as held back: deferred=%d skipped=%v",
			run.DeferredDeletes, r.SkippedDeletePaths)
	}
}

// TestRunnerPhaseBytesHook: the pipe path counts both sides —
// download (read from source) and upload (consumed by the
// destination driver) each total the file size, so their
// difference is the live backlog.
func TestRunnerPhaseBytesHook(t *testing.T) {
	big := make([]byte, 100*1024)
	src := newMockProvider(map[string][]byte{"big.bin": big}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 1, nil)
	var mu sync.Mutex
	totals := map[string]int64{}
	r.OnPhaseBytes = func(runID, phase string, n int64) {
		mu.Lock()
		totals[phase] += n
		mu.Unlock()
	}
	plan := &Plan{JobID: "j1", Direction: domain.DirectionCopy, Items: []PlanItem{
		{Path: "big.bin", Action: domain.ActionUpload, Size: int64(len(big))},
	}}
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if totals["download"] != int64(len(big)) || totals["upload"] != int64(len(big)) {
		t.Fatalf("phase totals = %v, want download=upload=%d", totals, len(big))
	}
}
