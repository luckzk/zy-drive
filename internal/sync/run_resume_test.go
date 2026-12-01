// SPDX-License-Identifier: MPL-2.0
package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// fakeResumableProvider is a mockProvider that implements
// storage.ResumableUploader with a tiny part size, so the sync
// resumable path can be exercised without HTTP. done simulates
// the server-side persisted session: parts the fake has already
// received are skipped on the next UploadResumable call.
// failAfterParts makes a call die after reading that many parts
// in the call (a mid-upload failure); forget simulates an
// expired server session (the done set is dropped at the start
// of the call, so everything is re-uploaded).
type fakeResumableProvider struct {
	*mockProvider
	partSize int64

	mu             sync.Mutex
	done           map[string]map[int]bool
	uploaded       map[string][]byte
	callParts      []resumableCall
	plainUploads   int
	resumableCalls int
	failAfterParts int // -1 = never fail
	forget         bool
}

type resumableCall struct {
	ref   string
	parts []int
}

func newFakeResumable(partSize int64) *fakeResumableProvider {
	return &fakeResumableProvider{
		mockProvider:   newMockProvider(map[string][]byte{}, 0),
		partSize:       partSize,
		done:           map[string]map[int]bool{},
		uploaded:       map[string][]byte{},
		failAfterParts: -1,
	}
}

func (m *fakeResumableProvider) Caps() domain.Caps {
	return domain.Caps{SupportsResumableUpload: true, MinPartSize: m.partSize}
}

func (m *fakeResumableProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	m.mu.Lock()
	m.plainUploads++
	m.mu.Unlock()
	return m.mockProvider.Upload(ctx, ref, r, size)
}

func (m *fakeResumableProvider) partCount(size int64) int {
	return int((size + m.partSize - 1) / m.partSize)
}

func (m *fakeResumableProvider) partSizeAt(n int, size int64) int64 {
	off := int64(n-1) * m.partSize
	if off+m.partSize > size {
		return size - off
	}
	return m.partSize
}

func (m *fakeResumableProvider) ResumeState(ctx context.Context, ref string, size int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var done int64
	for n := 1; n <= m.partCount(size); n++ {
		if m.done[ref][n] {
			done += m.partSizeAt(n, size)
		}
	}
	return done, nil
}

func (m *fakeResumableProvider) UploadResumable(ctx context.Context, ref string, rs storage.SeekableSource, size int64) (domain.Node, error) {
	m.mu.Lock()
	if m.forget {
		delete(m.done, ref)
	}
	if m.done[ref] == nil {
		m.done[ref] = map[int]bool{}
	}
	if m.uploaded[ref] == nil {
		m.uploaded[ref] = make([]byte, size)
	}
	m.resumableCalls++
	m.mu.Unlock()

	read := []int{}
	for n := 1; n <= m.partCount(size); n++ {
		m.mu.Lock()
		isDone := m.done[ref][n]
		m.mu.Unlock()
		if isDone {
			continue
		}
		off := int64(n-1) * m.partSize
		psz := m.partSizeAt(n, size)
		sr := io.NewSectionReader(rs, off, psz)
		buf := make([]byte, psz)
		if _, err := io.ReadFull(sr, buf); err != nil {
			return domain.Node{}, fmt.Errorf("fake: read part %d: %w", n, err)
		}
		read = append(read, n)
		m.mu.Lock()
		copy(m.uploaded[ref][off:], buf)
		m.done[ref][n] = true
		m.mu.Unlock()
		if m.failAfterParts >= 0 && len(read) >= m.failAfterParts {
			m.mu.Lock()
			m.callParts = append(m.callParts, resumableCall{ref: ref, parts: append([]int(nil), read...)})
			m.mu.Unlock()
			return domain.Node{}, errors.New("fake: upload failed mid-file")
		}
	}
	m.mu.Lock()
	m.callParts = append(m.callParts, resumableCall{ref: ref, parts: append([]int(nil), read...)})
	m.mu.Unlock()
	return domain.Node{Path: ref, Ref: ref, Name: ref, Size: size}, nil
}

var (
	_ storage.Provider          = (*fakeResumableProvider)(nil)
	_ storage.ResumableUploader = (*fakeResumableProvider)(nil)
)

func resumePlan(jobID, path string, size int64) *Plan {
	return &Plan{JobID: jobID, Direction: domain.DirectionCopy, Items: []PlanItem{{Path: path, Action: domain.ActionUpload, Size: size}}}
}

func intSliceEqual(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestCopyFileResumableOnlyMissingParts (v0.49.0): a 10-byte file
// (part size 4 → parts [4,4,2]) fails after part 1, then the next
// run resumes from the spool + session and uploads only parts 2
// and 3 — never part 1 again — and the bytes are counted exactly
// once per attempt.
func TestCopyFileResumableOnlyMissingParts(t *testing.T) {
	srcData := []byte("0123456789")
	src := newMockProvider(map[string][]byte{"/big.bin": srcData}, 0)
	dst := newFakeResumable(4)
	dst.failAfterParts = 1
	spoolDir := t.TempDir()
	plan := resumePlan("j-resume", "/big.bin", int64(len(srcData)))

	var attempt1Bytes atomic.Int64
	r1 := NewRunner(nil, 2, nil)
	r1.SpoolDir = spoolDir
	r1.OnBytesCopied = func(runID string, n int64) { attempt1Bytes.Add(n) }
	if _, err := r1.Execute(context.Background(), plan, src, dst, "src", "dst"); err == nil {
		t.Fatalf("attempt 1 succeeded, want the mid-file failure")
	}
	if got := attempt1Bytes.Load(); got != 4 {
		t.Fatalf("attempt 1 counted %d bytes, want 4 (part 1 only)", got)
	}
	// The spool is kept after the failure, for the retry.
	entries, err := os.ReadDir(spoolDir)
	if err != nil {
		t.Fatalf("ReadDir spool: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("spool dir has %d entries after failure, want 1 (kept spool)", len(entries))
	}

	dst.failAfterParts = -1
	var attempt2Bytes atomic.Int64
	r2 := NewRunner(nil, 2, nil)
	r2.SpoolDir = spoolDir
	r2.OnBytesCopied = func(runID string, n int64) { attempt2Bytes.Add(n) }
	run, err := r2.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if len(dst.callParts) != 2 {
		t.Fatalf("UploadResumable calls = %d, want 2", len(dst.callParts))
	}
	if !intSliceEqual(dst.callParts[0].parts, []int{1}) {
		t.Fatalf("attempt 1 read parts %v, want [1]", dst.callParts[0].parts)
	}
	if !intSliceEqual(dst.callParts[1].parts, []int{2, 3}) {
		t.Fatalf("attempt 2 read parts %v, want [2 3] (only the missing parts)", dst.callParts[1].parts)
	}
	if got := dst.uploaded["/big.bin"]; !bytes.Equal(got, srcData) {
		t.Fatalf("reassembled content = %q, want %q", got, srcData)
	}
	// Attempt 2 seeds 4 (ResumeState) + reads parts 2,3 (6) = 10:
	// every byte counted once, no more.
	if got := attempt2Bytes.Load(); got != 10 {
		t.Fatalf("attempt 2 counted %d bytes, want 10 (seed 4 + fresh 6)", got)
	}
	// The spool is deleted on success.
	entries, err = os.ReadDir(spoolDir)
	if err != nil {
		t.Fatalf("ReadDir spool: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("spool dir has %d entries after success, want 0", len(entries))
	}
}

// TestCopyFileResumableSessionExpiredRebuilds (v0.49.0): the
// server session dies between attempts (the local ResumeState
// row still claims 4 bytes done, but the server lost them), so
// the second attempt re-uploads every part — and the byte
// counter still lands exactly on the file size, because the
// counting source starts its high-water mark at the seeded
// value and re-reads below it report nothing.
func TestCopyFileResumableSessionExpiredRebuilds(t *testing.T) {
	srcData := []byte("0123456789")
	src := newMockProvider(map[string][]byte{"/big.bin": srcData}, 0)
	dst := newFakeResumable(4)
	dst.failAfterParts = 1
	spoolDir := t.TempDir()
	plan := resumePlan("j-resume", "/big.bin", int64(len(srcData)))

	r1 := NewRunner(nil, 2, nil)
	r1.SpoolDir = spoolDir
	if _, err := r1.Execute(context.Background(), plan, src, dst, "src", "dst"); err == nil {
		t.Fatalf("attempt 1 succeeded, want the mid-file failure")
	}

	dst.failAfterParts = -1
	dst.forget = true // the server session is gone on attempt 2
	var attempt2Bytes atomic.Int64
	r2 := NewRunner(nil, 2, nil)
	r2.SpoolDir = spoolDir
	r2.OnBytesCopied = func(runID string, n int64) { attempt2Bytes.Add(n) }
	run, err := r2.Execute(context.Background(), plan, src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if !intSliceEqual(dst.callParts[1].parts, []int{1, 2, 3}) {
		t.Fatalf("attempt 2 read parts %v, want [1 2 3] (expired session rebuilds from part 1)", dst.callParts[1].parts)
	}
	if got := dst.uploaded["/big.bin"]; !bytes.Equal(got, srcData) {
		t.Fatalf("reassembled content = %q, want %q", got, srcData)
	}
	if got := attempt2Bytes.Load(); got != 10 {
		t.Fatalf("attempt 2 counted %d bytes, want 10 (seed 4 + fresh 6, re-reads below the mark count 0)", got)
	}
}

// TestCopyFileFallsBackToPlainUpload (v0.49.0): no spool, no
// resumable call when the destination cannot resume (plain
// provider) or the file fits in one part (size <= MinPartSize).
func TestCopyFileFallsBackToPlainUpload(t *testing.T) {
	t.Run("plain destination", func(t *testing.T) {
		srcData := []byte("0123456789")
		src := newMockProvider(map[string][]byte{"/big.bin": srcData}, 0)
		dst := newMockProvider(map[string][]byte{}, 0)
		spoolDir := t.TempDir()
		r := NewRunner(nil, 2, nil)
		r.SpoolDir = spoolDir
		run, err := r.Execute(context.Background(), resumePlan("j-fallback", "/big.bin", int64(len(srcData))), src, dst, "src", "dst")
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if run.Status != domain.RunCompleted {
			t.Fatalf("run status = %v, want completed", run.Status)
		}
		if got := dst.files["/big.bin"]; !bytes.Equal(got, srcData) {
			t.Fatalf("dst content = %q, want %q", got, srcData)
		}
		entries, _ := os.ReadDir(spoolDir)
		if len(entries) != 0 {
			t.Fatalf("spool dir has %d entries, want 0 (no spool for a plain destination)", len(entries))
		}
	})
	t.Run("single part file", func(t *testing.T) {
		srcData := []byte("abc")
		src := newMockProvider(map[string][]byte{"/small.bin": srcData}, 0)
		dst := newFakeResumable(4)
		spoolDir := t.TempDir()
		r := NewRunner(nil, 2, nil)
		r.SpoolDir = spoolDir
		run, err := r.Execute(context.Background(), resumePlan("j-fallback", "/small.bin", int64(len(srcData))), src, dst, "src", "dst")
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if run.Status != domain.RunCompleted {
			t.Fatalf("run status = %v, want completed", run.Status)
		}
		if dst.resumableCalls != 0 {
			t.Fatalf("UploadResumable calls = %d, want 0 (single-part file)", dst.resumableCalls)
		}
		if dst.plainUploads != 1 {
			t.Fatalf("plain Upload calls = %d, want 1", dst.plainUploads)
		}
		if got := dst.files["/small.bin"]; !bytes.Equal(got, srcData) {
			t.Fatalf("dst content = %q, want %q", got, srcData)
		}
		entries, _ := os.ReadDir(spoolDir)
		if len(entries) != 0 {
			t.Fatalf("spool dir has %d entries, want 0 (no spool for a single-part file)", len(entries))
		}
	})
}

// fileSrcProvider serves one real temp file: its OpenRead returns
// a freshly opened *os.File, which IS a storage.SeekableSource.
type fileSrcProvider struct {
	*mockProvider
	path  string
	size  int64
	mtime time.Time
}

func (m *fileSrcProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return os.Open(m.path)
}

func (m *fileSrcProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	return domain.Node{Path: ref, Ref: ref, Name: ref, Size: m.size, ModTime: m.mtime}, nil
}

// TestCopyFileResumableDirectSeekableSource (v0.49.0): a local
// source file is already seekable, so the runner hands it to
// UploadResumable directly — no spool file is created at all.
func TestCopyFileResumableDirectSeekableSource(t *testing.T) {
	srcData := []byte("0123456789")
	tmp, err := os.CreateTemp(t.TempDir(), "src-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(srcData); err != nil {
		t.Fatal(err)
	}
	fi, err := tmp.Stat()
	if err != nil {
		t.Fatal(err)
	}
	_ = tmp.Close()
	src := &fileSrcProvider{
		mockProvider: newMockProvider(map[string][]byte{}, 0),
		path:         tmp.Name(),
		size:         int64(len(srcData)),
		mtime:        fi.ModTime(),
	}
	dst := newFakeResumable(4)
	spoolDir := t.TempDir()
	var copied atomic.Int64
	r := NewRunner(nil, 2, nil)
	r.SpoolDir = spoolDir
	r.OnBytesCopied = func(runID string, n int64) { copied.Add(n) }
	run, err := r.Execute(context.Background(), resumePlan("j-direct", "/big.bin", int64(len(srcData))), src, dst, "src", "dst")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if run.Status != domain.RunCompleted {
		t.Fatalf("run status = %v, want completed", run.Status)
	}
	if dst.resumableCalls != 1 {
		t.Fatalf("UploadResumable calls = %d, want 1", dst.resumableCalls)
	}
	if got := dst.uploaded["/big.bin"]; !bytes.Equal(got, srcData) {
		t.Fatalf("reassembled content = %q, want %q", got, srcData)
	}
	if got := copied.Load(); got != 10 {
		t.Fatalf("OnBytesCopied total = %d, want 10", got)
	}
	entries, _ := os.ReadDir(spoolDir)
	if len(entries) != 0 {
		t.Fatalf("spool dir has %d entries, want 0 (seekable source needs no spool)", len(entries))
	}
}

// TestPrefixedProviderForwardsResumable (v0.49.0): the sync-root
// wrappers must not hide the inner driver's ResumableUploader —
// without forwarding, the runner's type assertion fails and
// every sync copy silently falls back to plain Upload.
func TestPrefixedProviderForwardsResumable(t *testing.T) {
	inner := newFakeResumable(4)
	wrapped := PrefixedProvider(inner, "/job")
	ctx := context.Background()
	rs := bytes.NewReader([]byte("0123456789"))
	if _, err := wrapped.(storage.ResumableUploader).UploadResumable(ctx, "/x.bin", rs, 10); err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if _, ok := inner.uploaded["/job/x.bin"]; !ok {
		t.Fatalf("inner received no upload for /job/x.bin (got keys %v)", resumableKeysOf(inner.uploaded))
	}
	if done, err := wrapped.(storage.ResumableUploader).ResumeState(ctx, "/x.bin", 10); err != nil || done != 10 {
		t.Fatalf("ResumeState = (%d, %v), want (10, nil)", done, err)
	}

	// A non-resumable inner degrades to plain Upload with the
	// joined ref, never an error.
	plain := newMockProvider(map[string][]byte{}, 0)
	wrappedPlain := PrefixedProvider(plain, "/job")
	if _, err := wrappedPlain.(storage.ResumableUploader).UploadResumable(ctx, "/y.bin", bytes.NewReader([]byte("abc")), 3); err != nil {
		t.Fatalf("UploadResumable on plain inner: %v", err)
	}
	if got := plain.files["/job/y.bin"]; !bytes.Equal(got, []byte("abc")) {
		t.Fatalf("plain inner files[/job/y.bin] = %q, want abc", got)
	}

	// A file root resolves every ref to the root file.
	rooted := FileRootProvider(inner, "/job/big.bin")
	if _, err := rooted.(storage.ResumableUploader).UploadResumable(ctx, "/anything", bytes.NewReader([]byte("0123456789")), 10); err != nil {
		t.Fatalf("UploadResumable on file root: %v", err)
	}
	if _, ok := inner.uploaded["/job/big.bin"]; !ok {
		t.Fatalf("inner received no upload for /job/big.bin (got keys %v)", resumableKeysOf(inner.uploaded))
	}
}

func resumableKeysOf(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestCountingSeekableSourceCountsOnce (v0.49.0): the high-water
// mark counts each byte range once — a re-read below the mark
// (a driver rebuilding an expired session) reports nothing.
func TestCountingSeekableSourceCountsOnce(t *testing.T) {
	data := []byte("0123456789")
	var got atomic.Int64
	cs := &countingSeekableSource{
		rs:      bytes.NewReader(data),
		counted: 4, // as if ResumeState seeded 4 bytes
		onRead:  func(n int64) { got.Add(n) },
	}
	buf := make([]byte, 4)
	if _, err := cs.ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt(0): %v", err)
	}
	if got.Load() != 0 {
		t.Fatalf("re-read below the mark counted %d bytes, want 0", got.Load())
	}
	if _, err := cs.ReadAt(buf, 4); err != nil {
		t.Fatalf("ReadAt(4): %v", err)
	}
	buf2 := make([]byte, 2)
	if _, err := cs.ReadAt(buf2, 8); err != nil {
		t.Fatalf("ReadAt(8): %v", err)
	}
	if got.Load() != 6 {
		t.Fatalf("counted %d bytes, want 6 (fresh ranges only)", got.Load())
	}
	// Stat delegates, and the modTime override replaces only ModTime.
	mtime := time.Unix(1234567890, 0)
	tmp, err := os.CreateTemp(t.TempDir(), "stat-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Write(data); err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	cs2 := &countingSeekableSource{rs: tmp, modTime: mtime}
	fi, err := cs2.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if !fi.ModTime().Equal(mtime) {
		t.Fatalf("Stat ModTime = %v, want %v", fi.ModTime(), mtime)
	}
	if fi.Size() != int64(len(data)) {
		t.Fatalf("Stat Size = %d, want %d", fi.Size(), len(data))
	}
	// Without the override the real file mtime comes through.
	cs3 := &countingSeekableSource{rs: tmp}
	fi3, err := cs3.Stat()
	if err != nil {
		t.Fatalf("Stat without override: %v", err)
	}
	if fi3.ModTime().Equal(mtime) {
		t.Fatalf("Stat ModTime = %v, want the file's real mtime, not the override", fi3.ModTime())
	}
	// A source that cannot Stat (bytes.Reader) reports an error
	// instead of a fake zero time — the drivers treat that as
	// non-fatal and fall back to size + head hash.
	cs4 := &countingSeekableSource{rs: bytes.NewReader(data)}
	if _, err := cs4.Stat(); err == nil {
		t.Fatalf("Stat on a source that cannot Stat succeeded, want an error")
	}
	_ = tmp.Close()
}

// TestSpoolNameStableAndSweep (v0.49.0): the spool name is a
// pure function of job + source + size + source mtime, and the
// sweep only removes files older than the cutoff.
func TestSpoolNameStableAndSweep(t *testing.T) {
	mtime := time.Unix(1000, 0)
	a := spoolName("j1", "/x.bin", 10, mtime)
	if b := spoolName("j1", "/x.bin", 10, mtime); a != b {
		t.Fatalf("spoolName not deterministic: %q vs %q", a, b)
	}
	if c := spoolName("j1", "/x.bin", 10, time.Unix(1001, 0)); c == a {
		t.Fatalf("spoolName ignores source mtime: %q", c)
	}
	if !strings.HasSuffix(a, ".bin") {
		t.Fatalf("spoolName = %q, want a .bin suffix", a)
	}

	dir := t.TempDir()
	old := filepath.Join(dir, "v1-old.bin")
	if err := os.WriteFile(old, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "v1-new.bin")
	if err := os.WriteFile(fresh, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	sweepOldSpools(dir, 7*24*time.Hour)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old spool still exists after sweep")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh spool deleted by sweep: %v", err)
	}
}
