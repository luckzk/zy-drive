// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/local"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// startTestWorker runs the transfer worker with the app's executor
// (the same code path cmd/desktop wires up) until the test ends.
// The worker is also assigned to a.Worker, like main does —
// CancelTransfer needs it.
func startTestWorker(t *testing.T, a *App) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w := transfer.NewWorker(a.Queue, a.ExecuteTransfer, 2, nil)
	a.Worker = w
	go w.Start(ctx)
}

// waitTransfersTerminal polls Transfers() until every listed ID is
// completed / failed / cancelled, or fails the test on timeout.
func waitTransfersTerminal(t *testing.T, a *App, ids []string, timeout time.Duration) map[string]*domain.Transfer {
	t.Helper()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		got := map[string]*domain.Transfer{}
		allDone := true
		for _, tr := range a.Transfers() {
			if !want[tr.ID] {
				continue
			}
			got[tr.ID] = tr
			switch tr.Status {
			case domain.TransferCompleted, domain.TransferFailed, domain.TransferCancelled:
			default:
				allDone = false
			}
		}
		if len(got) == len(want) && allDone {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("transfers did not reach a terminal state in %s: %+v", timeout, a.Transfers())
	return nil
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func transferIDs(ts []*domain.Transfer) []string {
	ids := make([]string, 0, len(ts))
	for _, tr := range ts {
		ids = append(ids, tr.ID)
	}
	return ids
}

func TestUploadFilesLocalEndToEnd(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")
	writeTestFile(t, filepath.Join(src, "sub", "b.txt"), "nested")
	writeTestFile(t, filepath.Join(src, "sub", "deep", "c.txt"), "deep")

	dst := t.TempDir()
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地目标", Provider: domain.ProviderLocal, LocalPath: dst,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}

	res, err := a.UploadFiles(ctx, m.ID, "", []string{
		filepath.Join(src, "a.txt"),
		filepath.Join(src, "sub"),
	})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 3 {
		t.Fatalf("want 3 transfers, got %d (%+v, skipped %+v)", len(res.Transfers), res.Transfers, res.Skipped)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("want no skipped files, got %+v", res.Skipped)
	}
	// The queue shows the uploads from enqueue time (before the
	// worker finishes them): Transfers() is the live view.
	if got := a.Transfers(); len(got) < 3 {
		t.Fatalf("Transfers() right after enqueue: got %d, want >= 3", len(got))
	}

	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q, error %q", tr, tr.Status, tr.Error)
		}
		if tr.Kind != domain.TransferUpload || tr.Done != tr.Size {
			t.Fatalf("transfer %+v: kind/done mismatch", tr)
		}
	}
	// Directory recursion kept relative paths; contents match.
	for rel, want := range map[string]string{
		"a.txt":          "hello",
		"sub/b.txt":      "nested",
		"sub/deep/c.txt": "deep",
	} {
		got, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil {
			t.Fatalf("read dst %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("dst %s: got %q, want %q", rel, got, want)
		}
	}
}

// TestUploadFolderExcludesAndCreatesEmptyDirs (v0.32.0, folder
// upload): files matching the sync default exclude rules
// (.DS_Store, .git/ subtree) never enter the queue and are
// counted in res.Excluded; empty folders — a picked folder with
// no kept file, and an empty subfolder — are created on the
// target with Mkdir instead of landing in Skipped.
func TestUploadFolderExcludesAndCreatesEmptyDirs(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "pkg", "keep.txt"), "keep")
	writeTestFile(t, filepath.Join(src, "pkg", ".DS_Store"), "junk")
	writeTestFile(t, filepath.Join(src, "pkg", ".git", "config"), "junk")
	if err := os.MkdirAll(filepath.Join(src, "pkg", "empty"), 0o755); err != nil {
		t.Fatalf("mkdir empty subdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(src, "emptyonly"), 0o755); err != nil {
		t.Fatalf("mkdir emptyonly: %v", err)
	}

	dst := t.TempDir()
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地目标", Provider: domain.ProviderLocal, LocalPath: dst,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}

	res, err := a.UploadFiles(ctx, m.ID, "", []string{
		filepath.Join(src, "pkg"),
		filepath.Join(src, "emptyonly"),
	})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 1 {
		t.Fatalf("want 1 transfer, got %d (%+v)", len(res.Transfers), res.Transfers)
	}
	if res.Excluded != 2 {
		t.Fatalf("Excluded = %d, want 2 (.DS_Store + .git/config)", res.Excluded)
	}
	if len(res.Skipped) != 0 {
		t.Fatalf("want no skipped files, got %+v", res.Skipped)
	}

	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q, error %q", tr, tr.Status, tr.Error)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dst, "pkg", "keep.txt")); err != nil || string(got) != "keep" {
		t.Fatalf("dst pkg/keep.txt: %q, %v", got, err)
	}
	for _, dir := range []string{
		filepath.Join(dst, "pkg", "empty"),
		filepath.Join(dst, "emptyonly"),
	} {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			t.Fatalf("empty folder %s was not created on the target: %v", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "pkg", ".DS_Store")); !os.IsNotExist(err) {
		t.Fatalf(".DS_Store must never be uploaded")
	}
	if _, err := os.Stat(filepath.Join(dst, "pkg", ".git")); !os.IsNotExist(err) {
		t.Fatalf(".git subtree must never be uploaded")
	}
}

// TestPickFoldersHook (v0.32.0): without the desktop hook the
// picker reports itself unavailable; with the hook it returns
// the hook's paths, mirroring PickFiles.
func TestPickFoldersHook(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.PickFolders(context.Background()); err == nil || !strings.Contains(err.Error(), "文件夹选择器") {
		t.Fatalf("PickFolders without hook: got err %v, want the unavailable-picker error", err)
	}
	a.SetPickFoldersHook(func(ctx context.Context) ([]string, error) {
		return []string{"/tmp/a", "/tmp/b"}, nil
	})
	got, err := a.PickFolders(context.Background())
	if err != nil {
		t.Fatalf("PickFolders with hook: %v", err)
	}
	if len(got) != 2 || got[0] != "/tmp/a" {
		t.Fatalf("PickFolders with hook: got %v", got)
	}
}

func TestUploadFilesSkipsOversizeAndMissing(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "small.txt"), "12345")              // 5 B
	writeTestFile(t, filepath.Join(src, "big.txt"), "12345678901234567890") // 20 B

	dst := t.TempDir()
	a := newTestApp(t)
	startTestWorker(t, a)
	// Hand-inserted mount with a 10-byte cap: the real local driver
	// for storage, a tiny Caps.MaxFileSize for the cap check.
	lp, err := local.New(storage.Config{Extra: map[string]string{"root": dst}})
	if err != nil {
		t.Fatalf("local.New: %v", err)
	}
	a.mounts["m-small"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-small", DisplayName: "小盘", Provider: domain.ProviderLocal,
			RootRef: dst, Caps: domain.Caps{MaxFileSize: 10}, Status: domain.MountOK,
		},
		Provider: lp,
	}

	ctx := context.Background()
	res, err := a.UploadFiles(ctx, "m-small", "", []string{
		filepath.Join(src, "small.txt"),
		filepath.Join(src, "big.txt"),
		filepath.Join(src, "missing.txt"),
	})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 1 {
		t.Fatalf("want 1 transfer, got %d (%+v)", len(res.Transfers), res.Transfers)
	}
	if len(res.Skipped) != 2 {
		t.Fatalf("want 2 skipped, got %+v", res.Skipped)
	}
	var bigReason, missingReason string
	for _, s := range res.Skipped {
		switch {
		case strings.HasSuffix(s.Path, "big.txt"):
			bigReason = s.Reason
		case strings.HasSuffix(s.Path, "missing.txt"):
			missingReason = s.Reason
		}
	}
	if !strings.Contains(bigReason, "太大") || !strings.Contains(bigReason, "10 B") {
		t.Fatalf("oversize reason should name the limit, got %q", bigReason)
	}
	if missingReason == "" {
		t.Fatalf("missing file must be skipped with a reason")
	}

	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("small transfer: status %q, error %q", tr.Status, tr.Error)
		}
	}
	got, err := os.ReadFile(filepath.Join(dst, "small.txt"))
	if err != nil || string(got) != "12345" {
		t.Fatalf("dst small.txt: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "big.txt")); !os.IsNotExist(err) {
		t.Fatalf("oversize file must never land on the target")
	}
}

func TestUploadFilesUnknownMount(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.UploadFiles(context.Background(), "nope", "", []string{"/tmp/x"}); err == nil {
		t.Fatalf("unknown mount must fail the whole call")
	}
}

// failUploadProvider is a stub driver whose Upload always fails, so a
// queued upload can be observed reaching "failed" with its error.
type failUploadProvider struct{ caps domain.Caps }

func (failUploadProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return nil, fmt.Errorf("failUpload: list not implemented")
}
func (failUploadProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	return domain.Node{}, fmt.Errorf("failUpload: stat not implemented")
}
func (failUploadProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("failUpload: open not implemented")
}
func (failUploadProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	return domain.Node{}, fmt.Errorf("failUpload: 目标拒绝写入")
}
func (failUploadProvider) Mkdir(ctx context.Context, ref string) error { return nil }
func (failUploadProvider) Rename(ctx context.Context, src, dst string) error {
	return fmt.Errorf("failUpload: rename not implemented")
}
func (failUploadProvider) Delete(ctx context.Context, ref string) error {
	return fmt.Errorf("failUpload: delete not implemented")
}
func (f failUploadProvider) Caps() domain.Caps { return f.caps }

func TestUploadFilesFailedTransferKeepsHumanError(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "hello")
	a := newTestApp(t)
	startTestWorker(t, a)
	a.mounts["m-fail"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-fail", DisplayName: "坏盘", Provider: domain.ProviderLocal,
			RootRef: src, Status: domain.MountOK,
		},
		Provider: failUploadProvider{},
	}
	res, err := a.UploadFiles(context.Background(), "m-fail", "", []string{filepath.Join(src, "a.txt")})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 1 {
		t.Fatalf("want 1 transfer, got %d", len(res.Transfers))
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferFailed {
			t.Fatalf("transfer status: got %q, want failed", tr.Status)
		}
		// Transfer.Error is shown verbatim in the transfer dock,
		// so it must be the human sentence, never the raw
		// provider text ("failUpload: ...").
		if strings.Contains(tr.Error, "failUpload") {
			t.Fatalf("failed transfer error leaks raw provider text, got %q", tr.Error)
		}
		if !strings.Contains(tr.Error, "上传失败") {
			t.Fatalf("failed transfer must keep a human error, got %q", tr.Error)
		}
	}
}

func TestJoinRef(t *testing.T) {
	for k, want := range map[[2]string]string{
		{"", "a.txt"}:              "a.txt",
		{"/", "a.txt"}:             "a.txt",
		{"/photos", "a.txt"}:       "/photos/a.txt",
		{"/photos/", "sub/b.txt"}:  "/photos/sub/b.txt",
		{"bucket/prefix", "a.txt"}: "bucket/prefix/a.txt",
	} {
		if got := joinRef(k[0], k[1]); got != want {
			t.Fatalf("joinRef(%q, %q) = %q, want %q", k[0], k[1], got, want)
		}
	}
}

// mockS3UploadServer is a minimal in-memory S3: PUT stores the object,
// HEAD answers Stat, ListBucket answers the probe/Browse. It is a
// contract mock, not a real R2 account.
type mockS3UploadServer struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (s *mockS3UploadServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/test-bucket/")
	key = strings.TrimPrefix(key, "/")
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.objs[key] = body
		s.mu.Unlock()
		w.Header().Set("ETag", `"mock-etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead:
		s.mu.Lock()
		body, ok := s.objs[key]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Header().Set("ETag", `"mock-etag"`)
		w.Header().Set("Last-Modified", "Wed, 25 Nov 2026 00:00:00 GMT")
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		if r.URL.Query().Get("list-type") == "2" {
			prefix := r.URL.Query().Get("prefix")
			s.mu.Lock()
			var contents strings.Builder
			count := 0
			for k, body := range s.objs {
				if !strings.HasPrefix(k, prefix) {
					continue
				}
				rest := strings.TrimPrefix(k, prefix)
				if idx := strings.Index(rest, "/"); idx >= 0 {
					// Directory grouping is not needed for this test's
					// flat keys; skip nested keys at this level.
					_ = idx
					continue
				}
				count++
				fmt.Fprintf(&contents, `<Contents><Key>%s</Key><LastModified>2026-11-25T00:00:00Z</LastModified><ETag>"mock-etag"</ETag><Size>%d</Size><StorageClass>STANDARD</StorageClass></Contents>`, k, len(body))
			}
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>test-bucket</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>%s</ListBucketResult>`, prefix, count, contents.String())
			return
		}
		s.mu.Lock()
		body, ok := s.objs[key]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(body)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestUploadFilesS3MockEndToEnd(t *testing.T) {
	store := &mockS3UploadServer{objs: map[string][]byte{}}
	srv := httptest.NewServer(store)
	defer srv.Close()

	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "up.txt"), "s3-content")
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "Mock S3", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3 mock): %v", err)
	}
	res, err := a.UploadFiles(ctx, m.ID, "", []string{filepath.Join(src, "up.txt")})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("want 1 transfer, 0 skipped, got %+v %+v", res.Transfers, res.Skipped)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("s3 transfer: status %q, error %q", tr.Status, tr.Error)
		}
	}
	store.mu.Lock()
	got := store.objs["up.txt"]
	store.mu.Unlock()
	if string(got) != "s3-content" {
		t.Fatalf("mock S3 stored %q, want %q", got, "s3-content")
	}
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 1 || nodes[0].Name != "up.txt" {
		t.Fatalf("Browse s3 after upload: %v, %+v", err, nodes)
	}
}

// TestBatchCopyLocalEndToEnd: 10 files across folders, one batch
// copy, queue progress, all complete with structure kept.
func TestBatchCopyLocalEndToEnd(t *testing.T) {
	srcDir := t.TempDir()
	for i := 0; i < 10; i++ {
		sub := ""
		if i >= 5 {
			sub = "sub"
		}
		writeTestFile(t, filepath.Join(srcDir, sub, fmt.Sprintf("f%d.txt", i)), fmt.Sprintf("content-%d", i))
	}
	dstDir := t.TempDir()
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	src, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(src): %v", err)
	}
	dst, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "目标", Provider: domain.ProviderLocal, LocalPath: dstDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(dst): %v", err)
	}
	refs := []string{"f0.txt", "f1.txt", "f2.txt", "f3.txt", "f4.txt", "sub"}
	res, err := a.BatchCopy(ctx, src.ID, refs, dst.ID, "")
	if err != nil {
		t.Fatalf("BatchCopy: %v", err)
	}
	if len(res.Transfers) != 10 {
		t.Fatalf("BatchCopy transfers = %d, want 10 (skipped %+v)", len(res.Transfers), res.Skipped)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q, error %q", tr, tr.Status, tr.Error)
		}
		if tr.Kind != domain.TransferCopy {
			t.Fatalf("transfer %+v: kind %q, want copy", tr, tr.Kind)
		}
	}
	for i := 0; i < 10; i++ {
		rel := fmt.Sprintf("f%d.txt", i)
		if i >= 5 {
			rel = filepath.Join("sub", rel)
		}
		got, err := os.ReadFile(filepath.Join(dstDir, rel))
		if err != nil {
			t.Fatalf("read dst %s: %v", rel, err)
		}
		if string(got) != fmt.Sprintf("content-%d", i) {
			t.Fatalf("dst %s: got %q", rel, got)
		}
	}
}

// TestBatchDownloadLocalEndToEnd: files + a folder download into a
// local directory, structure kept.
func TestBatchDownloadLocalEndToEnd(t *testing.T) {
	srcDir := t.TempDir()
	writeTestFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	writeTestFile(t, filepath.Join(srcDir, "photos", "b.txt"), "bbb")
	writeTestFile(t, filepath.Join(srcDir, "photos", "c.txt"), "ccc")
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	src, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(src): %v", err)
	}
	destDir := t.TempDir()
	res, err := a.BatchDownload(ctx, src.ID, []string{"a.txt", "photos"}, destDir)
	if err != nil {
		t.Fatalf("BatchDownload: %v", err)
	}
	if len(res.Transfers) != 3 {
		t.Fatalf("BatchDownload transfers = %d, want 3 (skipped %+v)", len(res.Transfers), res.Skipped)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q, error %q", tr, tr.Status, tr.Error)
		}
	}
	for rel, want := range map[string]string{
		"a.txt": "aaa", "photos/b.txt": "bbb", "photos/c.txt": "ccc",
	} {
		got, err := os.ReadFile(filepath.Join(destDir, rel))
		if err != nil {
			t.Fatalf("read dest %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("dest %s: got %q, want %q", rel, got, want)
		}
	}
}

// TestBatchRetryDoesNotRedoFinished: after a batch finishes, a retry
// of the one failed transfer re-runs ONLY that transfer — the
// finished files are never copied again (mtimes prove it).
func TestBatchRetryDoesNotRedoFinished(t *testing.T) {
	srcDir := t.TempDir()
	for i := 0; i < 4; i++ {
		writeTestFile(t, filepath.Join(srcDir, fmt.Sprintf("f%d.txt", i)), fmt.Sprintf("v%d", i))
	}
	dstDir := t.TempDir()
	a := newTestApp(t)
	startTestWorker(t, a)
	ctx := context.Background()
	src, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(src): %v", err)
	}
	dst, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "目标", Provider: domain.ProviderLocal, LocalPath: dstDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(dst): %v", err)
	}
	res, err := a.BatchCopy(ctx, src.ID, []string{"f0.txt", "f1.txt", "f2.txt", "f3.txt"}, dst.ID, "")
	if err != nil {
		t.Fatalf("BatchCopy: %v", err)
	}
	done := waitTransfersTerminal(t, a, transferIDs(res.Transfers), 10*time.Second)
	for _, tr := range done {
		if tr.Status != domain.TransferCompleted {
			t.Fatalf("transfer %+v: status %q", tr, tr.Status)
		}
	}
	// One transfer that fails: source file deleted after enqueue.
	bad := &domain.Transfer{
		Kind: domain.TransferCopy, SrcMount: src.ID, SrcRef: "gone.txt",
		DstMount: dst.ID, DstRef: "gone.txt", Size: 3,
	}
	if err := a.Queue.Enqueue(bad); err != nil {
		t.Fatalf("Enqueue(bad): %v", err)
	}
	failed := waitTransfersTerminal(t, a, []string{bad.ID}, 10*time.Second)
	if failed[bad.ID].Status != domain.TransferFailed {
		t.Fatalf("bad transfer status = %q, want failed", failed[bad.ID].Status)
	}
	mtimes := map[string]time.Time{}
	for i := 0; i < 4; i++ {
		st, err := os.Stat(filepath.Join(dstDir, fmt.Sprintf("f%d.txt", i)))
		if err != nil {
			t.Fatal(err)
		}
		mtimes[fmt.Sprintf("f%d.txt", i)] = st.ModTime()
	}
	// Retry only the failed one; the four finished files must not
	// be touched (their mtimes stay exactly the same).
	if _, err := a.RetryTransfer(ctx, bad.ID); err != nil {
		t.Fatalf("RetryTransfer: %v", err)
	}
	failed2 := waitTransfersTerminal(t, a, []string{bad.ID}, 10*time.Second)
	if failed2[bad.ID].Status != domain.TransferFailed {
		t.Fatalf("retried transfer status = %q, want failed again (source still missing)", failed2[bad.ID].Status)
	}
	if failed2[bad.ID].Retries != 1 {
		t.Fatalf("retried transfer Retries = %d, want 1", failed2[bad.ID].Retries)
	}
	for rel, before := range mtimes {
		st, err := os.Stat(filepath.Join(dstDir, rel))
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(before) {
			t.Fatalf("finished file %s was re-copied on retry (mtime %v -> %v)", rel, before, st.ModTime())
		}
	}
	// A completed transfer cannot be re-queued at all.
	if _, err := a.RetryTransfer(ctx, res.Transfers[0].ID); err == nil {
		t.Fatal("re-queueing a completed transfer must fail")
	}
	// RetryFailedTransfers picks up the still-failed one.
	if n, err := a.RetryFailedTransfers(); err != nil || n != 1 {
		t.Fatalf("RetryFailedTransfers = %d, %v, want 1, nil", n, err)
	}
}

// TestBatchSkipsMissingAndSelfCopy: unreadable refs are skipped
// with a reason instead of failing the batch, and copying a file
// onto itself is refused.
func TestBatchSkipsMissingAndSelfCopy(t *testing.T) {
	srcDir := t.TempDir()
	writeTestFile(t, filepath.Join(srcDir, "a.txt"), "aaa")
	a := newTestApp(t)
	ctx := context.Background()
	src, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "源", Provider: domain.ProviderLocal, LocalPath: srcDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(src): %v", err)
	}
	res, err := a.BatchDownload(ctx, src.ID, []string{"a.txt", "nope.txt"}, t.TempDir())
	if err != nil {
		t.Fatalf("BatchDownload: %v", err)
	}
	if len(res.Transfers) != 1 || len(res.Skipped) != 1 {
		t.Fatalf("BatchDownload: transfers=%d skipped=%d, want 1/1", len(res.Transfers), len(res.Skipped))
	}
	res2, err := a.BatchCopy(ctx, src.ID, []string{"a.txt"}, src.ID, "")
	if err != nil {
		t.Fatalf("BatchCopy: %v", err)
	}
	if len(res2.Transfers) != 0 || len(res2.Skipped) != 1 {
		t.Fatalf("self-copy: transfers=%d skipped=%d, want 0/1 (%+v)", len(res2.Transfers), len(res2.Skipped), res2.Skipped)
	}
}

// failOpenReadProvider is a fakeBaseProvider whose OpenRead always
// fails with a raw provider error (bare HTTP status + English
// text), the shape a real driver returns on e.g. an S3 403.
type failOpenReadProvider struct {
	fakeBaseProvider
	err error
}

func (f *failOpenReadProvider) OpenRead(context.Context, string) (io.ReadCloser, error) {
	return nil, f.err
}

// assertHumanError checks a user-facing error: it must be one
// plain-language sentence (no raw provider text, no HTTP status)
// and the backend log must still hold the complete raw error.
// ("app:" is not checked here: direct Bind returns keep the
// "app:" prefix, which the frontend strips; only Transfer.Error,
// rendered verbatim in the dock, must not carry it — that is
// asserted separately in TestExecuteTransferHumanErrors.)
func assertHumanError(t *testing.T, buf *bytes.Buffer, err error, raw, want string) {
	t.Helper()
	if err == nil {
		t.Fatal("want an error, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, raw) || strings.Contains(msg, "StatusCode") ||
		strings.Contains(msg, "storage:") || strings.Contains(msg, "AccessDenied") ||
		strings.Contains(msg, "Forbidden") {
		t.Fatalf("error leaks raw provider text or a prefix: %q", msg)
	}
	if !strings.Contains(msg, want) {
		t.Fatalf("error = %q, want it to contain %q", msg, want)
	}
	if !strings.Contains(buf.String(), raw) {
		t.Fatalf("backend log must keep the raw error %q, got %q", raw, buf.String())
	}
}

// TestDownloadHumanErrorLogsRaw: the blocking Download must return
// a human sentence for a provider OpenRead failure, with the raw
// error in the log.
func TestDownloadHumanErrorLogsRaw(t *testing.T) {
	a := newTestApp(t)
	raw := "storage: s3.Get: operation error S3: GetObject, https response error StatusCode: 403, AccessDenied"
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, &failOpenReadProvider{err: errors.New(raw)})
	buf := captureLog(t)
	err := a.Download(context.Background(), "m-s3", "a.txt", filepath.Join(t.TempDir(), "a.txt"))
	assertHumanError(t, buf, err, raw, "下载失败")
	if !strings.Contains(err.Error(), "S3 拒绝访问") {
		t.Fatalf("Download error should explain the S3 403 in plain language, got %q", err.Error())
	}
}

// TestExecuteTransferHumanErrors: the queued worker path
// (ExecuteTransfer, whose error lands verbatim in Transfer.Error
// and the transfer dock) must humanise download and upload
// failures the same way, with the raw error in the log.
func TestExecuteTransferHumanErrors(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	// Download: OpenRead fails with a raw S3 403.
	raw := "storage: s3.Get: operation error S3: GetObject, https response error StatusCode: 403, AccessDenied"
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, &failOpenReadProvider{err: errors.New(raw)})
	buf := captureLog(t)
	tr := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: "m-s3", SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: filepath.Join(t.TempDir(), "a.txt"),
	}
	err := a.ExecuteTransfer(ctx, tr, func(done, speedBps int64) {})
	assertHumanError(t, buf, err, raw, "下载失败")
	if strings.Contains(err.Error(), "app:") {
		t.Fatalf("Transfer.Error is rendered verbatim in the dock and must not carry an \"app:\" prefix, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "S3 拒绝访问") {
		t.Fatalf("ExecuteTransfer(download) should explain the S3 403 in plain language, got %q", err.Error())
	}

	// Upload: the destination driver refuses the write.
	srcDir := t.TempDir()
	writeTestFile(t, filepath.Join(srcDir, "a.txt"), "hello")
	a.mounts["m-fail"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-fail", DisplayName: "坏盘", Provider: domain.ProviderLocal,
			RootRef: srcDir, Status: domain.MountOK,
		},
		Provider: failUploadProvider{},
	}
	rawUp := "failUpload: 目标拒绝写入"
	buf2 := captureLog(t)
	up := &domain.Transfer{
		Kind: domain.TransferUpload, SrcMount: domain.LocalMountID, SrcRef: filepath.Join(srcDir, "a.txt"),
		DstMount: "m-fail", DstRef: "a.txt", Size: 5,
	}
	err = a.ExecuteTransfer(ctx, up, func(done, speedBps int64) {})
	assertHumanError(t, buf2, err, rawUp, "上传失败")
}

// TestExecuteCopyDeleteSourceFailureHumanError: "复制成功但删源
// 失败" (both the server-side Copier path and the streaming
// fallback) must tell the user the copy landed and the source is
// still there — in plain language, with the raw delete error only
// in the log. The file exists in both places afterwards (safe,
// never lost).
func TestExecuteCopyDeleteSourceFailureHumanError(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true, SupportsServerSideCopy: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	ctx := context.Background()

	// Server-side path: same mount, Copier Copy succeeds, then
	// the source delete fails.
	seedFakeMegaFile(p, "a.txt", "hello")
	fakeMegaFailDelete = map[string]bool{"a.txt": true}
	buf := captureLog(t)
	tr := &domain.Transfer{
		Kind: domain.TransferCopy, SrcMount: m.ID, SrcRef: "a.txt",
		DstMount: m.ID, DstRef: "copies/a.txt", Size: 5, DeleteSource: true,
	}
	err := a.ExecuteTransfer(ctx, tr, func(done, speedBps int64) {})
	assertHumanError(t, buf, err, "mega: delete", "已复制到目标，但删除源文件失败（源文件还在）")
	if n, statErr := p.Stat(ctx, "copies/a.txt"); statErr != nil || n.Size != 5 {
		t.Fatalf("copied file must be at the target: %+v %v", n, statErr)
	}
	if _, statErr := p.Stat(ctx, "a.txt"); statErr != nil {
		t.Fatalf("source must survive a failed delete: %v", statErr)
	}

	// Streaming path: cross-mount (MEGA -> local) copy succeeds,
	// then the source delete fails.
	dstDir := t.TempDir()
	dstM := addLocalMount(t, a, dstDir, "本地目标")
	seedFakeMegaFile(p, "b.txt", "world")
	fakeMegaFailDelete = map[string]bool{"b.txt": true}
	buf2 := captureLog(t)
	tr2 := &domain.Transfer{
		Kind: domain.TransferCopy, SrcMount: m.ID, SrcRef: "b.txt",
		DstMount: dstM.ID, DstRef: "b.txt", Size: 5, DeleteSource: true,
	}
	err = a.ExecuteTransfer(ctx, tr2, func(done, speedBps int64) {})
	assertHumanError(t, buf2, err, "mega: delete", "已复制到目标，但删除源文件失败（源文件还在）")
	if got, readErr := os.ReadFile(filepath.Join(dstDir, "b.txt")); readErr != nil || string(got) != "world" {
		t.Fatalf("copied file at the target: %q %v", got, readErr)
	}
	if _, statErr := p.Stat(ctx, "b.txt"); statErr != nil {
		t.Fatalf("source must survive a failed delete: %v", statErr)
	}
}

// failStatProvider is a fakeBaseProvider whose Stat always fails
// with a raw provider error, the shape a real driver returns when
// the selected ref is gone or unreadable.
type failStatProvider struct {
	fakeBaseProvider
	err error
}

func (f *failStatProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{}, f.err
}

// failListProvider is a fakeBaseProvider whose Stat reports one
// folder but whose List always fails with a raw provider error.
type failListProvider struct {
	fakeBaseProvider
	err error
}

func (f *failListProvider) Stat(context.Context, string) (domain.Node, error) {
	return domain.Node{Ref: "photos", Name: "photos", IsDir: true}, nil
}

func (f *failListProvider) List(context.Context, string) ([]domain.Node, error) {
	return nil, f.err
}

// assertSkippedHuman checks one Skipped/Failed reason: a human
// sentence (no raw provider text) with the raw error in the log.
func assertSkippedHuman(t *testing.T, buf *bytes.Buffer, reason, raw string, wants ...string) {
	t.Helper()
	if strings.Contains(reason, raw) || strings.Contains(reason, "StatusCode") ||
		strings.Contains(reason, "storage:") || strings.Contains(reason, "AccessDenied") ||
		strings.Contains(reason, "Forbidden") || strings.Contains(reason, "no such file") ||
		strings.Contains(reason, "mega:") || strings.Contains(reason, "unknown mount") {
		t.Fatalf("skipped reason leaks raw text: %q", reason)
	}
	for _, want := range wants {
		if !strings.Contains(reason, want) {
			t.Fatalf("skipped reason = %q, want it to contain %q", reason, want)
		}
	}
	if !strings.Contains(buf.String(), raw) {
		t.Fatalf("backend log must keep the raw error %q, got %q", raw, buf.String())
	}
}

// TestBatchSkippedReasonsAreHuman: the batch paths (BatchDownload
// Stat/List, BatchCopy Stat, UploadFiles local Stat) must report
// skipped files with human sentences, never "…：<raw error>",
// with the raw error only in the backend log.
func TestBatchSkippedReasonsAreHuman(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	// BatchDownload Stat failure: raw S3 403.
	raw := "storage: s3.Stat: operation error S3: HeadObject, https response error StatusCode: 403, AccessDenied"
	addTestMount(t, a, "m-s3", "备份 R2", domain.ProviderS3, &failStatProvider{err: errors.New(raw)})
	buf := captureLog(t)
	res, err := a.BatchDownload(ctx, "m-s3", []string{"gone.txt"}, t.TempDir())
	if err != nil {
		t.Fatalf("BatchDownload: %v", err)
	}
	if len(res.Skipped) != 1 || len(res.Transfers) != 0 {
		t.Fatalf("BatchDownload: skipped=%d transfers=%d, want 1/0", len(res.Skipped), len(res.Transfers))
	}
	assertSkippedHuman(t, buf, res.Skipped[0].Reason, raw, "下载失败", "S3 拒绝访问")

	// BatchCopy Stat failure: same provider error, "复制" verb.
	buf2 := captureLog(t)
	res2, err := a.BatchCopy(ctx, "m-s3", []string{"gone.txt"}, "m-s3", "dst")
	if err != nil {
		t.Fatalf("BatchCopy: %v", err)
	}
	if len(res2.Skipped) != 1 {
		t.Fatalf("BatchCopy: skipped=%d, want 1", len(res2.Skipped))
	}
	assertSkippedHuman(t, buf2, res2.Skipped[0].Reason, raw, "复制失败", "S3 拒绝访问")

	// BatchDownload List failure inside a folder: raw 429.
	rawList := "storage: s3.List: rate limited (429), giving up"
	addTestMount(t, a, "m-s3-list", "备份 R2", domain.ProviderS3, &failListProvider{err: errors.New(rawList)})
	buf3 := captureLog(t)
	res3, err := a.BatchDownload(ctx, "m-s3-list", []string{"photos"}, t.TempDir())
	if err != nil {
		t.Fatalf("BatchDownload(dir): %v", err)
	}
	if len(res3.Skipped) != 1 {
		t.Fatalf("BatchDownload(dir): skipped=%d, want 1", len(res3.Skipped))
	}
	if strings.Contains(res3.Skipped[0].Reason, "429") {
		t.Fatalf("skipped reason leaks the raw status: %q", res3.Skipped[0].Reason)
	}
	assertSkippedHuman(t, buf3, res3.Skipped[0].Reason, rawList, "打开这个文件夹失败", "限流")

	// UploadFiles: a dropped path that is gone locally.
	dstM := addLocalMount(t, a, t.TempDir(), "本地目标")
	gone := filepath.Join(t.TempDir(), "gone.txt")
	buf4 := captureLog(t)
	upRes, err := a.UploadFiles(ctx, dstM.ID, "", []string{gone})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(upRes.Skipped) != 1 {
		t.Fatalf("UploadFiles: skipped=%d, want 1", len(upRes.Skipped))
	}
	assertSkippedHuman(t, buf4, upRes.Skipped[0].Reason, "no such file", "上传失败", "找不到这个位置")
}

// TestSkippedReasonHelpers: the two reason builders return human
// sentences and log the raw error (the Enqueue-failure path has
// no provider sentence to map, so it is a plain retry prompt).
func TestSkippedReasonHelpers(t *testing.T) {
	buf := captureLog(t)
	got := skippedReason("transfer", "下载", domain.ProviderS3, "a.txt", errors.New("storage: s3.Stat: 403 AccessDenied"))
	if !strings.Contains(got, "下载失败") || !strings.Contains(got, "S3 拒绝访问") {
		t.Fatalf("skippedReason = %q, want a human S3 sentence", got)
	}
	if strings.Contains(got, "403") || strings.Contains(got, "AccessDenied") {
		t.Fatalf("skippedReason leaks raw text: %q", got)
	}
	if !strings.Contains(buf.String(), "403 AccessDenied") {
		t.Fatalf("backend log must keep the raw error, got %q", buf.String())
	}
	got = queueSkippedReason("transfer", "a.txt", errors.New("cache: SaveTransfer: disk I/O error xyz"))
	if got != "加入传输队列失败，请重试" {
		t.Fatalf("queueSkippedReason = %q, want the plain retry prompt", got)
	}
	if !strings.Contains(buf.String(), "disk I/O error xyz") {
		t.Fatalf("backend log must keep the queue error, got %q", buf.String())
	}
}

// TestBlockingDownloadUploadLocalDiskErrorsAreHuman (E11): the
// blocking Download/Upload used to return local disk errors raw
// (os.Create / Close / Rename / Open / Stat) — no Transfer.Error,
// no log. They must now come back as a human sentence with the
// raw error in the backend log, like every other transfer
// failure.
func TestBlockingDownloadUploadLocalDiskErrorsAreHuman(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	srcDir := t.TempDir()
	writeTestFile(t, filepath.Join(srcDir, "a.txt"), "hello")
	src := addLocalMount(t, a, srcDir, "本地源")

	// Download: the destination's parent directory does not
	// exist, so os.Create fails.
	buf := captureLog(t)
	err := a.Download(ctx, src.ID, "a.txt", filepath.Join(t.TempDir(), "no-such-dir", "a.txt"))
	assertHumanError(t, buf, err, "no such file", "下载失败")

	// Download: the destination is an existing non-empty
	// directory, so the atomic Rename fails.
	dstDir := t.TempDir()
	writeTestFile(t, filepath.Join(dstDir, "keep.txt"), "keep")
	buf2 := captureLog(t)
	err = a.Download(ctx, src.ID, "a.txt", dstDir)
	assertHumanError(t, buf2, err, "file exists", "下载失败")

	// Upload: the local file does not exist, so os.Open fails.
	addTestMount(t, a, "m-drime", "测试 Drime", domain.ProviderDrime, &fakeBaseProvider{})
	buf3 := captureLog(t)
	_, err = a.Upload(ctx, "m-drime", "a.txt", filepath.Join(t.TempDir(), "missing.txt"))
	assertHumanError(t, buf3, err, "no such file", "上传失败")
}

// TestExecuteTransferLocalDiskErrorsAreHuman: the queued worker's
// local-disk failures (ProviderFor, MkdirAll, Create) land
// verbatim in Transfer.Error, so they must be human sentences
// with no "app:" prefix and no raw text, raw error in the log.
func TestExecuteTransferLocalDiskErrorsAreHuman(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	report := func(done, speedBps int64) {}

	// Unknown source mount: ProviderFor fails.
	buf := captureLog(t)
	tr := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: "mnt-nope", SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: filepath.Join(t.TempDir(), "a.txt"),
	}
	err := a.ExecuteTransfer(ctx, tr, report)
	assertHumanError(t, buf, err, "unknown mount", "下载失败")
	if strings.Contains(err.Error(), "app:") || strings.Contains(err.Error(), "unknown mount") {
		t.Fatalf("Transfer.Error must not carry \"app:\" or raw text, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "找不到这个网盘") {
		t.Fatalf("unknown mount should name the missing drive in plain language, got %q", err.Error())
	}

	// Unknown destination mount for upload, unknown source for copy.
	srcDir := t.TempDir()
	writeTestFile(t, filepath.Join(srcDir, "a.txt"), "hello")
	buf2 := captureLog(t)
	up := &domain.Transfer{
		Kind: domain.TransferUpload, SrcMount: domain.LocalMountID, SrcRef: filepath.Join(srcDir, "a.txt"),
		DstMount: "mnt-nope", DstRef: "a.txt", Size: 5,
	}
	err = a.ExecuteTransfer(ctx, up, report)
	assertHumanError(t, buf2, err, "unknown mount", "上传失败")
	if !strings.Contains(err.Error(), "找不到这个网盘") {
		t.Fatalf("upload to an unknown mount: got %q", err.Error())
	}
	buf3 := captureLog(t)
	cp := &domain.Transfer{
		Kind: domain.TransferCopy, SrcMount: "mnt-nope", SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: "a.txt",
	}
	err = a.ExecuteTransfer(ctx, cp, report)
	assertHumanError(t, buf3, err, "unknown mount", "复制失败")
	if !strings.Contains(err.Error(), "找不到这个网盘") {
		t.Fatalf("copy from an unknown mount: got %q", err.Error())
	}

	// Auth-expired mount: ProviderFor returns an already-human
	// Chinese error; the transfer maps it to the auth branch.
	a.mounts["m-expired"] = MountHandle{
		Mount: &domain.Mount{
			ID: "m-expired", DisplayName: "过期盘",
			Provider: domain.ProviderDrive, Status: domain.MountAuthExpired,
		},
	}
	buf4 := captureLog(t)
	tr4 := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: "m-expired", SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: filepath.Join(t.TempDir(), "a.txt"),
	}
	err = a.ExecuteTransfer(ctx, tr4, report)
	if err == nil {
		t.Fatal("want an error for an expired mount, got nil")
	}
	// The raw error is already Chinese, so assertHumanError's
	// "raw must not appear" check does not apply here: the human
	// sentence legitimately reuses the word "授权". What must
	// not leak is the mount id / the "app:" prefix / the
	// re-auth navigation detail.
	if msg := err.Error(); strings.Contains(msg, "m-expired") || strings.Contains(msg, "app:") || strings.Contains(msg, "设置") {
		t.Fatalf("expired-mount error leaks raw text: %q", msg)
	} else if !strings.Contains(msg, "下载失败") || !strings.Contains(msg, "授权") {
		t.Fatalf("expired mount should explain the auth failure in plain language, got %q", msg)
	}
	if !strings.Contains(buf4.String(), "授权已过期") {
		t.Fatalf("backend log must keep the raw error, got %q", buf4.String())
	}

	// Local disk: MkdirAll fails because a file blocks the path.
	srcM := addLocalMount(t, a, srcDir, "本地源")
	blocker := filepath.Join(t.TempDir(), "blocker")
	writeTestFile(t, blocker, "x")
	buf5 := captureLog(t)
	tr5 := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: srcM.ID, SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: filepath.Join(blocker, "sub", "a.txt"),
	}
	err = a.ExecuteTransfer(ctx, tr5, report)
	assertHumanError(t, buf5, err, "not a directory", "下载失败")
	if !strings.Contains(err.Error(), "目标路径不对") {
		t.Fatalf("blocked MkdirAll should name the bad path in plain language, got %q", err.Error())
	}

	// Local disk: Create fails because "<dst>.part" is a
	// directory (kept non-empty so the stale-part cleanup
	// cannot remove it first).
	dstDir := t.TempDir()
	dst := filepath.Join(dstDir, "a.txt")
	if err := os.Mkdir(dst+".part", 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dst+".part", "keep.txt"), "keep")
	buf6 := captureLog(t)
	tr6 := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: srcM.ID, SrcRef: "a.txt",
		DstMount: domain.LocalMountID, DstRef: dst,
	}
	err = a.ExecuteTransfer(ctx, tr6, report)
	assertHumanError(t, buf6, err, "is a directory", "下载失败")
	if !strings.Contains(err.Error(), "目标位置是个文件夹") {
		t.Fatalf("blocked Create should name the occupied path in plain language, got %q", err.Error())
	}
}

// TestCancelTransfer (v0.53.0): a queued transfer cancels
// synchronously; a running one stops through the worker's
// context and comes back cancelled; a finished (cancelled)
// transfer cannot be cancelled again.
func TestCancelTransfer(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()

	// Queued: no worker running, so the row is marked
	// cancelled directly and never picked up.
	queued := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: domain.LocalMountID, SrcRef: "/a.txt",
		DstMount: domain.LocalMountID, DstRef: "/tmp/a.txt", Size: 10,
	}
	if err := a.Queue.Enqueue(queued); err != nil {
		t.Fatalf("Enqueue queued: %v", err)
	}
	got, err := a.CancelTransfer(ctx, queued.ID)
	if err != nil {
		t.Fatalf("CancelTransfer queued: %v", err)
	}
	if got.Status != domain.TransferCancelled {
		t.Fatalf("queued cancel: status = %v, want cancelled", got.Status)
	}
	if _, err := a.CancelTransfer(ctx, queued.ID); err == nil {
		t.Fatal("cancelling an already-cancelled transfer must fail")
	}
	if _, err := a.CancelTransfer(ctx, "no-such-id"); err == nil {
		t.Fatal("cancelling an unknown transfer must fail")
	}

	// Running: a worker whose executor blocks until its
	// context is cancelled, so the cancel path is exercised
	// deterministically instead of racing a real upload.
	started := make(chan struct{})
	var once sync.Once
	w := transfer.NewWorker(a.Queue, func(wctx context.Context, tr *domain.Transfer, report func(int64, int64)) error {
		once.Do(func() { close(started) })
		<-wctx.Done()
		return wctx.Err()
	}, 1, nil)
	a.Worker = w
	wctx, wcancel := context.WithCancel(context.Background())
	t.Cleanup(wcancel)
	go w.Start(wctx)
	running := &domain.Transfer{
		Kind: domain.TransferDownload, SrcMount: domain.LocalMountID, SrcRef: "/b.txt",
		DstMount: domain.LocalMountID, DstRef: "/tmp/b.txt", Size: 10,
	}
	if err := a.Queue.Enqueue(running); err != nil {
		t.Fatalf("Enqueue running: %v", err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start the transfer in 5s")
	}
	got, err = a.CancelTransfer(ctx, running.ID)
	if err != nil {
		t.Fatalf("CancelTransfer running: %v", err)
	}
	if got.Status != domain.TransferCancelled {
		t.Fatalf("running cancel: status = %v, want cancelled (CancelTransfer waits for runOne to mark it)", got.Status)
	}
}

// TestTransferDisplayNamePersisted (v0.53.0): the dock title
// survives a round-trip through SQLite — an upload enqueued
// via UploadFiles carries the file name, and a reload from
// the store still has it.
func TestTransferDisplayNamePersisted(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "report.pdf"), "pdf-bytes")
	dst := t.TempDir()
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地目标", Provider: domain.ProviderLocal, LocalPath: dst,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	res, err := a.UploadFiles(ctx, m.ID, "", []string{filepath.Join(src, "report.pdf")})
	if err != nil {
		t.Fatalf("UploadFiles: %v", err)
	}
	if len(res.Transfers) != 1 || res.Transfers[0].DisplayName != "report.pdf" {
		t.Fatalf("upload DisplayName: got %+v, want report.pdf", res.Transfers)
	}
	loaded, err := a.DB.LoadTransfers(domain.TransferQueued)
	if err != nil {
		t.Fatalf("LoadTransfers: %v", err)
	}
	if len(loaded) != 1 || loaded[0].DisplayName != "report.pdf" {
		t.Fatalf("loaded DisplayName: got %+v, want report.pdf", loaded)
	}
}
