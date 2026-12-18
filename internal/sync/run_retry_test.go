// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// v0.72.67 regression tests: one file's failure must not cancel
// the rest of the run, transient errors retry per item without
// double-counting progress bytes, a user cancel still stops the
// run, and an unusable spool dir disables spooling for the whole
// run with a single log line.

// errAfterReader yields data, then fails with err — a source
// stream that drops mid-file (connection reset / unexpected EOF).
type errAfterReader struct {
	data []byte
	off  int
	err  error
}

func (r *errAfterReader) Read(p []byte) (int, error) {
	if r.off < len(r.data) {
		n := copy(p, r.data[r.off:])
		r.off += n
		return n, nil
	}
	return 0, r.err
}

func (r *errAfterReader) Close() error { return nil }

// flakySrcProvider fails the first failTimes OpenRead streams of
// a path after yielding yieldBytes, then serves the file whole.
type flakySrcProvider struct {
	*mockProvider
	mu        sync.Mutex
	failTimes map[string]int
	yield     map[string]int
	failErr   error
	opens     map[string]int
}

func (m *flakySrcProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	m.mu.Lock()
	if m.opens == nil {
		m.opens = map[string]int{}
	}
	m.opens[ref]++
	fail := m.failTimes[ref] > 0
	if fail {
		m.failTimes[ref]--
	}
	yield := m.yield[ref]
	data := m.files[ref]
	m.mu.Unlock()
	if fail {
		if yield > len(data) {
			yield = len(data)
		}
		return &errAfterReader{data: data[:yield], err: m.failErr}, nil
	}
	return m.mockProvider.OpenRead(ctx, ref)
}

func (m *flakySrcProvider) openCount(ref string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.opens[ref]
}

// failDstProvider fails Upload/Delete for specific paths with a
// fixed error and counts the attempts.
type failDstProvider struct {
	*mockProvider
	mu          sync.Mutex
	uploadErr   map[string]error
	deleteErr   map[string]error
	uploadCalls map[string]int
}

func (m *failDstProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	m.mu.Lock()
	if m.uploadCalls == nil {
		m.uploadCalls = map[string]int{}
	}
	m.uploadCalls[ref]++
	err := m.uploadErr[ref]
	m.mu.Unlock()
	if err != nil {
		_, _ = io.Copy(io.Discard, r)
		return domain.Node{}, err
	}
	return m.mockProvider.Upload(ctx, ref, r, size)
}

func (m *failDstProvider) Delete(ctx context.Context, ref string) error {
	m.mu.Lock()
	err := m.deleteErr[ref]
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return m.mockProvider.Delete(ctx, ref)
}

func (m *failDstProvider) uploadCount(ref string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uploadCalls[ref]
}

func uploadPlan(jobID string, items ...PlanItem) *Plan {
	return &Plan{JobID: jobID, Direction: domain.DirectionCopy, Items: items}
}

func upItem(path string, size int64) PlanItem {
	return PlanItem{Path: path, Action: domain.ActionUpload, Size: size}
}

// fastRetry keeps the retry tests instant.
func fastRetry(r *Runner) {
	r.retryWait = func(attempt int, err error) time.Duration { return time.Millisecond }
}

// TestRunnerOneFailureDoesNotCancelRest (v0.72.67): a permanent
// failure (OneDrive-style 409) on one file is recorded against
// that file only — every other file still copies, the run
// reports failure with the count, and the failed item is not
// retried in place (409 is not transient).
func TestRunnerOneFailureDoesNotCancelRest(t *testing.T) {
	src := newMockProvider(map[string][]byte{
		"/a.bin": []byte("aaa"), "/b.bin": []byte("bbb"), "/c.bin": []byte("ccc"),
	}, 0)
	dst := &failDstProvider{
		mockProvider: newMockProvider(map[string][]byte{}, 0),
		uploadErr:    map[string]error{"/b.bin": fmt.Errorf("storage: onedrive.Upload: graph api 409 (nameAlreadyExists): Name already exists")},
	}
	r := NewRunner(nil, 2, nil)
	fastRetry(r)
	var mu sync.Mutex
	results := map[string]error{}
	r.OnItemResult = func(runID string, item PlanItem, err error) {
		mu.Lock()
		results[item.Path] = err
		mu.Unlock()
	}
	plan := uploadPlan("j-onefail", upItem("/a.bin", 3), upItem("/b.bin", 3), upItem("/c.bin", 3))
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err == nil {
		t.Fatal("Execute succeeded, want failure for /b.bin")
	}
	if !strings.Contains(err.Error(), "1 个文件同步失败") || !strings.Contains(err.Error(), "409") {
		t.Fatalf("run error = %q, want failure count + first error", err)
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	for _, p := range []string{"/a.bin", "/c.bin"} {
		if got := dst.files[p]; len(got) != 3 {
			t.Fatalf("dst %s = %q, want copied despite /b.bin failing", p, got)
		}
		if results[p] != nil {
			t.Fatalf("result %s = %v, want success", p, results[p])
		}
	}
	if results["/b.bin"] == nil {
		t.Fatal("result /b.bin = nil, want the 409 recorded")
	}
	if n := dst.uploadCount("/b.bin"); n != 1 {
		t.Fatalf("/b.bin upload attempts = %d, want 1 (409 must not retry)", n)
	}
}

// TestRunnerTransientRetrySucceeds (v0.72.67): a stream that
// drops mid-file (unexpected EOF after 6 of 10 bytes) retries
// the item, succeeds, records no failure — and the progress
// bytes are counted once (10), not 6 + 10.
func TestRunnerTransientRetrySucceeds(t *testing.T) {
	data := []byte("0123456789")
	src := &flakySrcProvider{
		mockProvider: newMockProvider(map[string][]byte{"/big.bin": data}, 0),
		failTimes:    map[string]int{"/big.bin": 1},
		yield:        map[string]int{"/big.bin": 6},
		failErr:      io.ErrUnexpectedEOF,
	}
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 1, nil)
	fastRetry(r)
	var copied, itemBytes atomic.Int64
	var results atomic.Int32
	r.OnBytesCopied = func(runID string, n int64) { copied.Add(n) }
	r.OnItemBytes = func(runID, path string, n int64) { itemBytes.Add(n) }
	r.OnItemResult = func(runID string, item PlanItem, err error) {
		results.Add(1)
		if err != nil {
			t.Errorf("OnItemResult err = %v, want nil after successful retry", err)
		}
	}
	run, err := r.Execute(context.Background(), uploadPlan("j-retry", upItem("/big.bin", 10)), src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if got := dst.files["/big.bin"]; !bytes.Equal(got, data) {
		t.Fatalf("dst content = %q, want %q", got, data)
	}
	if n := src.openCount("/big.bin"); n != 2 {
		t.Fatalf("source opens = %d, want 2 (one drop + one retry)", n)
	}
	if got := copied.Load(); got != 10 {
		t.Fatalf("OnBytesCopied total = %d, want 10 (retry must not double-count)", got)
	}
	if got := itemBytes.Load(); got != 10 {
		t.Fatalf("OnItemBytes total = %d, want 10", got)
	}
	if got := results.Load(); got != 1 {
		t.Fatalf("OnItemResult calls = %d, want 1 per item", got)
	}
}

// TestRunnerTransientRetryExhausts (v0.72.67): a file that keeps
// resetting is tried maxItemAttempts times, then recorded as
// failed while the rest of the run completes.
func TestRunnerTransientRetryExhausts(t *testing.T) {
	src := &flakySrcProvider{
		mockProvider: newMockProvider(map[string][]byte{
			"/bad.bin": []byte("0123456789"), "/ok.bin": []byte("ok!"),
		}, 0),
		failTimes: map[string]int{"/bad.bin": 99},
		yield:     map[string]int{"/bad.bin": 4},
		failErr:   fmt.Errorf("read tcp: read: connection reset by peer"),
	}
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 2, nil)
	fastRetry(r)
	plan := uploadPlan("j-exhaust", upItem("/bad.bin", 10), upItem("/ok.bin", 3))
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err == nil || !strings.Contains(err.Error(), "1 个文件同步失败") {
		t.Fatalf("Execute err = %v, want 1-file failure", err)
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	if n := src.openCount("/bad.bin"); n != maxItemAttempts {
		t.Fatalf("/bad.bin attempts = %d, want %d", n, maxItemAttempts)
	}
	if got := dst.files["/ok.bin"]; string(got) != "ok!" {
		t.Fatalf("dst /ok.bin = %q, want copied", got)
	}
}

// TestRunnerDeleteFailureDoesNotCancelRest (v0.72.67): deletes
// follow the same rule — one failed delete is recorded, the
// remaining deletes still happen, the run reports the count.
func TestRunnerDeleteFailureDoesNotCancelRest(t *testing.T) {
	src := newMockProvider(map[string][]byte{}, 0)
	dst := &failDstProvider{
		mockProvider: newMockProvider(map[string][]byte{
			"/a.bin": []byte("a"), "/b.bin": []byte("b"), "/c.bin": []byte("c"),
		}, 0),
		deleteErr: map[string]error{"/b.bin": fmt.Errorf("graph api 403 (accessDenied)")},
	}
	r := NewRunner(nil, 2, nil)
	fastRetry(r)
	plan := &Plan{JobID: "j-delfail", Direction: domain.DirectionMirror, TargetFileCount: 100, Items: []PlanItem{
		{Path: "/a.bin", Action: domain.ActionDelete, Size: 1},
		{Path: "/b.bin", Action: domain.ActionDelete, Size: 1},
		{Path: "/c.bin", Action: domain.ActionDelete, Size: 1},
	}}
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err == nil || !strings.Contains(err.Error(), "1 个文件删除失败") {
		t.Fatalf("Execute err = %v, want 1-file delete failure", err)
	}
	if run.Status != domain.RunFailed {
		t.Fatalf("run status = %v, want failed", run.Status)
	}
	if _, ok := dst.files["/a.bin"]; ok {
		t.Fatal("/a.bin still on dst, want deleted despite /b.bin failing")
	}
	if _, ok := dst.files["/c.bin"]; ok {
		t.Fatal("/c.bin still on dst, want deleted despite /b.bin failing")
	}
	if _, ok := dst.files["/b.bin"]; !ok {
		t.Fatal("/b.bin gone, want kept (its delete failed)")
	}
}

// blockingSrcProvider blocks OpenRead of one path until ctx ends.
type blockingSrcProvider struct {
	*mockProvider
	blockPath string
	entered   chan struct{}
	once      sync.Once
}

func (m *blockingSrcProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	if ref == m.blockPath {
		m.once.Do(func() { close(m.entered) })
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m.mockProvider.OpenRead(ctx, ref)
}

// TestRunnerUserCancelStillStops (v0.72.67): cancelling the
// parent ctx stops the run promptly, reports the ctx error, and
// items that never started are not recorded as failures.
func TestRunnerUserCancelStillStops(t *testing.T) {
	src := &blockingSrcProvider{
		mockProvider: newMockProvider(map[string][]byte{
			"/a.bin": []byte("aaa"), "/b.bin": []byte("bbb"), "/c.bin": []byte("ccc"),
		}, 0),
		blockPath: "/a.bin",
		entered:   make(chan struct{}),
	}
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 1, nil)
	fastRetry(r)
	var mu sync.Mutex
	failed := 0
	r.OnItemResult = func(runID string, item PlanItem, err error) {
		if err != nil {
			mu.Lock()
			failed++
			mu.Unlock()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Execute(ctx, uploadPlan("j-cancel",
			upItem("/a.bin", 3), upItem("/b.bin", 3), upItem("/c.bin", 3)), src, dst, "src", "dst")
		done <- err
	}()
	<-src.entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Execute err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}
	mu.Lock()
	defer mu.Unlock()
	// Concurrency 1 now means download=1 + upload=1, so the
	// active bound is 2: one item transferring, one queued on
	// a phase slot inside executeItem — both may report the
	// cancel. The third item never started and must not.
	if failed > 2 {
		t.Fatalf("failed results = %d, want at most the in-flight items (download+upload)", failed)
	}
}

// TestRunnerSpoolDirUnusableDisablesOnce (v0.72.67): when the
// spool dir cannot be created, the whole run falls back to plain
// copy and logs the reason exactly once — not once per file.
func TestRunnerSpoolDirUnusableDisablesOnce(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := []byte("0123456789")
	src := newMockProvider(map[string][]byte{
		"/a.bin": data, "/b.bin": data, "/c.bin": data,
	}, 0)
	dst := newFakeResumable(4)
	r := NewRunner(nil, 2, nil)
	fastRetry(r)
	r.SpoolDir = filepath.Join(blocker, "spool") // MkdirAll: not a directory

	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	plan := uploadPlan("j-spool", upItem("/a.bin", 10), upItem("/b.bin", 10), upItem("/c.bin", 10))
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed via plain copy", run.Status)
	}
	if dst.plainUploads != 3 || dst.resumableCalls != 0 {
		t.Fatalf("plain=%d resumable=%d, want 3/0 (spool disabled for the run)", dst.plainUploads, dst.resumableCalls)
	}
	if n := strings.Count(buf.String(), "spool dir"); n != 1 {
		t.Fatalf("spool log lines = %d, want exactly 1:\n%s", n, buf.String())
	}
	// A second run probes again (once per run, not once forever).
	if _, err := r.Execute(context.Background(), plan, src, dst, "src", "dst"); err != nil {
		t.Fatalf("second Execute: %v", err)
	}
	if n := strings.Count(buf.String(), "spool dir"); n != 2 {
		t.Fatalf("spool log lines after second run = %d, want 2 (one per run)", n)
	}
}

// TestIsTransientSyncError (v0.72.67) pins the retry
// classification: network drops and 429/5xx retry; permanent
// errors (409/403/404/permission) do not.
func TestIsTransientSyncError(t *testing.T) {
	transient := []error{
		io.ErrUnexpectedEOF,
		fmt.Errorf("sync: read /a.mp4: read tcp [::1]:443: read: connection reset by peer"),
		fmt.Errorf("sync: read /a.mp4: unexpected EOF"),
		fmt.Errorf("storage: onedrive.Upload: graph api 503 (serviceUnavailable)"),
		fmt.Errorf("storage: drive.Upload: googleapi: Error 429: rate limit exceeded"),
		fmt.Errorf("dial tcp: i/o timeout"),
		fmt.Errorf("sync: copy /a.mp4: http 502 bad gateway"),
	}
	for _, err := range transient {
		if !isTransientSyncError(err) {
			t.Errorf("isTransientSyncError(%q) = false, want true", err)
		}
	}
	permanent := []error{
		fmt.Errorf("storage: onedrive.Upload: graph api 409 (nameAlreadyExists): Name already exists"),
		fmt.Errorf("graph api 403 (accessDenied)"),
		fmt.Errorf("mock: no such file /a.mp4"),
		fmt.Errorf("permission denied"),
		context.Canceled,
		nil,
	}
	for _, err := range permanent {
		if isTransientSyncError(err) {
			t.Errorf("isTransientSyncError(%v) = true, want false", err)
		}
	}
}
