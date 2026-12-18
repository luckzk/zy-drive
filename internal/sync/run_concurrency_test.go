// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// peakTracker records the peak number of concurrent entrants.
type peakTracker struct {
	cur atomic.Int32
	max atomic.Int32
}

func (p *peakTracker) enter() func() {
	cur := p.cur.Add(1)
	for {
		max := p.max.Load()
		if cur <= max || p.max.CompareAndSwap(max, cur) {
			break
		}
	}
	return func() { p.cur.Add(-1) }
}

// uploadPeakProvider counts concurrent plain Upload calls: an
// Upload that entered and is waiting on the pipe for data still
// counts — that is exactly the upload-slot pre-warming the
// pipe path is supposed to allow.
type uploadPeakProvider struct {
	*mockProvider
	peak peakTracker
}

func (m *uploadPeakProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	leave := m.peak.enter()
	defer leave()
	return m.mockProvider.Upload(ctx, ref, r, size)
}

// resumablePeakProvider counts concurrent UploadResumable calls
// and holds each one for delay, so upload overlap (or its
// absence) is observable instead of racy.
type resumablePeakProvider struct {
	*fakeResumableProvider
	peak  peakTracker
	delay time.Duration
}

func (m *resumablePeakProvider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	leave := m.peak.enter()
	defer leave()
	select {
	case <-ctx.Done():
		return domain.Node{}, ctx.Err()
	case <-time.After(m.delay):
	}
	return m.fakeResumableProvider.UploadResumable(ctx, ref, rs, size)
}

// TestRunnerPipeDownloadUploadConcurrencySplit (同步任务上传/
// 下载并发分别设置, pipe 路径): download=1, upload=3 — only
// one source read at a time, but up to three Uploads entered
// (the extra two hold upload slots waiting on the pipe).
func TestRunnerPipeDownloadUploadConcurrencySplit(t *testing.T) {
	srcFiles := map[string][]byte{}
	var paths []string
	for i := 0; i < 6; i++ {
		p := fmt.Sprintf("f%d.txt", i)
		srcFiles[p] = []byte("abc")
		paths = append(paths, p)
	}
	src := newMockProvider(srcFiles, 120*time.Millisecond)
	dst := &uploadPeakProvider{mockProvider: newMockProvider(map[string][]byte{}, 0)}
	r := NewRunner(nil, 4, nil)
	r.SetConcurrencyLimits(1, 3)
	run, err := r.Execute(context.Background(), copyPlan("j-conc-pipe", paths...), src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if got := atomic.LoadInt32(&src.maxReads); got > 1 {
		t.Fatalf("peak concurrent downloads = %d, want <= 1", got)
	}
	if got := dst.peak.max.Load(); got <= 1 || got > 3 {
		t.Fatalf("peak concurrent uploads = %d, want 2..3 (upload slots pre-warm past the single download)", got)
	}
	if len(dst.files) != len(paths) {
		t.Fatalf("dst has %d files, want %d", len(dst.files), len(paths))
	}
}

// TestRunnerSpoolDownloadUploadConcurrencySplit (落盘路径):
// download=1, upload=2 — spool downloads never overlap, and
// resumable uploads overlap up to 2 while the next file is
// still downloading (active bound = download+upload).
func TestRunnerSpoolDownloadUploadConcurrencySplit(t *testing.T) {
	srcFiles := map[string][]byte{}
	plan := &Plan{JobID: "j-conc-spool", Direction: domain.DirectionCopy}
	for i := 0; i < 4; i++ {
		p := fmt.Sprintf("f%d.bin", i)
		srcFiles[p] = []byte("0123456789")
		plan.Items = append(plan.Items, PlanItem{Path: p, Action: domain.ActionUpload, Size: 10})
	}
	// Upload (150ms) outlasts a download (50ms), so the second
	// file finishes downloading and starts uploading while the
	// first upload is still running — peak 2 is deterministic,
	// not a scheduling coin flip.
	src := newMockProvider(srcFiles, 50*time.Millisecond)
	dst := &resumablePeakProvider{fakeResumableProvider: newFakeResumable(4), delay: 150 * time.Millisecond}
	r := NewRunner(nil, 4, nil)
	r.SetConcurrencyLimits(1, 2)
	r.SpoolDir = t.TempDir()
	run, err := r.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if got := atomic.LoadInt32(&src.maxReads); got > 1 {
		t.Fatalf("peak concurrent downloads = %d, want <= 1", got)
	}
	if got := dst.peak.max.Load(); got <= 1 || got > 2 {
		t.Fatalf("peak concurrent uploads = %d, want 2 (bounded by upload=2, overlapped with downloads)", got)
	}
	if dst.plainUploads != 0 || dst.resumableCalls != 4 {
		t.Fatalf("plain uploads = %d, resumable calls = %d, want 0/4 (spool path)", dst.plainUploads, dst.resumableCalls)
	}
	for p := range srcFiles {
		if got := string(dst.uploaded[p]); got != "0123456789" {
			t.Fatalf("dst %s = %q, want full content", p, got)
		}
	}
}

// TestSetConcurrencyLimitsClamp: <=0 falls back to the base
// concurrency, values clamp to 1–16, defaults are the base.
func TestSetConcurrencyLimitsClamp(t *testing.T) {
	r := NewRunner(nil, 4, nil)
	if r.downloadConcurrency != 4 || r.uploadConcurrency != 4 {
		t.Fatalf("defaults = %d/%d, want 4/4", r.downloadConcurrency, r.uploadConcurrency)
	}
	r.SetConcurrencyLimits(0, 0)
	if r.downloadConcurrency != 4 || r.uploadConcurrency != 4 {
		t.Fatalf("0/0 = %d/%d, want fallback 4/4", r.downloadConcurrency, r.uploadConcurrency)
	}
	r.SetConcurrencyLimits(1, 99)
	if r.downloadConcurrency != 1 || r.uploadConcurrency != 16 {
		t.Fatalf("1/99 = %d/%d, want 1/16 (clamped)", r.downloadConcurrency, r.uploadConcurrency)
	}
	r.SetConcurrencyLimits(-5, 2)
	if r.downloadConcurrency != 4 || r.uploadConcurrency != 2 {
		t.Fatalf("-5/2 = %d/%d, want fallback 4/2", r.downloadConcurrency, r.uploadConcurrency)
	}
}

// TestCopyFileDirectNoPhaseSemaphores: a direct copyFile call
// (no executeCopies, phase semaphores nil) is unlimited and
// works exactly as before.
func TestCopyFileDirectNoPhaseSemaphores(t *testing.T) {
	src := newMockProvider(map[string][]byte{"a.txt": []byte("abc")}, 0)
	dst := newMockProvider(map[string][]byte{}, 0)
	r := NewRunner(nil, 2, nil)
	r.SetConcurrencyLimits(1, 1)
	run := &domain.Run{ID: "run-direct", JobID: "j-direct"}
	if err := r.copyFile(context.Background(), "a.txt", "a.txt", 3, src, dst, run); err != nil {
		t.Fatalf("copyFile: %v", err)
	}
	if got := string(dst.files["a.txt"]); got != "abc" {
		t.Fatalf("dst a.txt = %q, want abc", got)
	}
}
