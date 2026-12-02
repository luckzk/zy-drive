// SPDX-License-Identifier: MPL-2.0
package cloud189

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// resume_test.go — ResumableUploader (plan §5 Phase 4): a 25 MiB
// file is 3 parts of 10 MiB (10 + 10 + 5). The mock server
// records received parts, so an interrupted attempt leaves a
// real partial state behind for the resume to reconcile with.

const resumeTestSize = 25 << 20

// resumeContent builds deterministic bytes: seed picks the
// pattern, so two contents of the same size differ everywhere.
func resumeContent(size int64, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((int64(i)/1024 + int64(seed)) % 251)
	}
	return b
}

// resumeContentTailChanged copies src and flips bytes inside
// the tail (part 3), leaving the 1 MiB fingerprint head alone.
func resumeContentTailChanged(src []byte) []byte {
	out := bytes.Clone(src)
	for i := int64(21 << 20); i < int64(21<<20)+1024; i++ {
		out[i] ^= 0xFF
	}
	return out
}

// resumeContentHeadChanged copies src and flips bytes inside
// the first 1 MiB (the fingerprint head).
func resumeContentHeadChanged(src []byte) []byte {
	out := bytes.Clone(src)
	for i := 100; i < 200; i++ {
		out[i] ^= 0xFF
	}
	return out
}

// resumeStore opens a fresh SQLite session store in a temp dir.
func resumeStore(t *testing.T) *cache.DB {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// newResumeProvider builds a provider with a resume store and a
// mount id, like the app does for a saved mount.
func newResumeProvider(t *testing.T, mock *mock189, store upload.Store) (*Provider, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	cfg := mock.testConfig(t, srv, map[string]string{
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-9",
		"cloud189_user_finger":    "1234567890",
	})
	cfg.Token = "AT-1"
	cfg.Extra["refresh_token"] = "RT-1"
	cfg.MountID = "mnt-1"
	cfg.ResumeStore = store
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv
}

func putPartCalls(mock *mock189) int {
	mock.mu.Lock()
	defer mock.mu.Unlock()
	return mock.putPartCalls
}

func TestResumeStateNoSession(t *testing.T) {
	mock := newMock189(t)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	done, err := p.ResumeState(context.Background(), "big.bin", resumeTestSize)
	if err != nil {
		t.Fatalf("ResumeState: %v", err)
	}
	if done != 0 {
		t.Fatalf("ResumeState with no session = %d, want 0", done)
	}
}

func TestUploadResumableInterruptAndResume(t *testing.T) {
	mock := newMock189(t)
	mock.failPart[2] = true // part 2 fails (3 attempts, 1s backoff)
	content := resumeContent(resumeTestSize, 7)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	// Attempt 1: part 1 lands, part 2 fails — the attempt fails
	// and the session row keeps part 1.
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err == nil {
		t.Fatal("an attempt with a failing part must fail")
	}
	if got := putPartCalls(mock); got != 4 {
		t.Fatalf("attempt 1 part PUTs = %d, want 4 (part 1 once + part 2 three retries)", got)
	}
	done, err := p.ResumeState(ctx, "big.bin", resumeTestSize)
	if err != nil {
		t.Fatalf("ResumeState: %v", err)
	}
	if done != 10<<20 {
		t.Fatalf("ResumeState after interrupt = %d, want %d (part 1 only)", done, 10<<20)
	}

	// Attempt 2: only the missing parts go up — the bar
	// continues from the breakpoint, not from zero.
	delete(mock.failPart, 2)
	before := putPartCalls(mock)
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize)
	if err != nil {
		t.Fatalf("resumed UploadResumable: %v", err)
	}
	if got := putPartCalls(mock) - before; got != 2 {
		t.Fatalf("resumed attempt part PUTs = %d, want 2 (parts 2 and 3 only)", got)
	}
	if node.Size != resumeTestSize {
		t.Fatalf("resumed node size = %d, want %d", node.Size, resumeTestSize)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead after resume: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after resume")
	}
	// Success deletes the session row.
	if done, _ := p.ResumeState(ctx, "big.bin", resumeTestSize); done != 0 {
		t.Fatalf("ResumeState after success = %d, want 0 (session deleted)", done)
	}
}

func TestUploadResumableSessionSurvivesRestart(t *testing.T) {
	mock := newMock189(t)
	mock.failPart[2] = true
	content := resumeContent(resumeTestSize, 7)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	// Provider 1 (first "run"): interrupted upload, session row
	// persisted to SQLite.
	db1, err := cache.Open(dbPath)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	p1, _ := newResumeProvider(t, mock, db1)
	ctx := context.Background()
	if _, err := p1.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err == nil {
		t.Fatal("attempt 1 must fail")
	}
	_ = db1.Close()

	// Provider 2 (a restart: new instance, same store file):
	// the session is found and the upload resumes from part 2.
	db2, err := cache.Open(dbPath)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer func() { _ = db2.Close() }()
	p2, _ := newResumeProvider(t, mock, db2)
	done, err := p2.ResumeState(ctx, "big.bin", resumeTestSize)
	if err != nil {
		t.Fatalf("ResumeState after restart: %v", err)
	}
	if done != 10<<20 {
		t.Fatalf("ResumeState after restart = %d, want %d", done, 10<<20)
	}
	delete(mock.failPart, 2)
	before := putPartCalls(mock)
	if _, err := p2.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err != nil {
		t.Fatalf("resumed after restart: %v", err)
	}
	if got := putPartCalls(mock) - before; got != 2 {
		t.Fatalf("resumed attempt part PUTs = %d, want 2", got)
	}
}

func TestUploadResumableSessionExpired(t *testing.T) {
	mock := newMock189(t)
	store := resumeStore(t)
	content := resumeContent(resumeTestSize, 7)
	p, _ := newResumeProvider(t, mock, store)
	ctx := context.Background()

	// A persisted session whose server side is gone (a bogus
	// uploadFileId the mock never issued).
	s, err := upload.NewSession("stale", "big.bin", resumeTestSize, 10<<20)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s.RemoteID = "up-gone"
	s.Provider = "cloud189"
	if err := store.SaveSession("mnt-1", s); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize)
	if err != nil {
		t.Fatalf("UploadResumable with an expired session: %v", err)
	}
	if node.Size != resumeTestSize {
		t.Fatalf("node size = %d, want %d", node.Size, resumeTestSize)
	}
	if got := putPartCalls(mock); got != 3 {
		t.Fatalf("a rebuilt session must upload all 3 parts, got %d PUTs", got)
	}
}

func TestUploadResumableContentChangedBeyondHead(t *testing.T) {
	mock := newMock189(t)
	mock.failPart[2] = true
	contentA := resumeContent(resumeTestSize, 7)
	// Same size, different bytes in part 3 only: the 1 MiB
	// fingerprint head (inside part 1) is unchanged, so the
	// session survives — but the changed part must be caught by
	// the per-part MD5 check at commit time.
	contentB := resumeContentTailChanged(contentA)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(contentA), resumeTestSize); err == nil {
		t.Fatal("attempt 1 must fail")
	}
	delete(mock.failPart, 2)
	before := putPartCalls(mock)
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(contentB), resumeTestSize)
	if err != nil {
		t.Fatalf("UploadResumable with changed tail: %v", err)
	}
	if got := putPartCalls(mock) - before; got != 2 {
		t.Fatalf("changed-tail attempt part PUTs = %d, want 2 (parts 2 and 3)", got)
	}
	if node.Size != resumeTestSize {
		t.Fatalf("node size = %d, want %d", node.Size, resumeTestSize)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, contentB) {
		t.Fatal("the resumed upload must contain the NEW bytes, not a mix with the old part")
	}
}

func TestUploadResumableContentChangedInHead(t *testing.T) {
	mock := newMock189(t)
	mock.failPart[2] = true
	contentA := resumeContent(resumeTestSize, 7)
	// Same size, different bytes inside the 1 MiB fingerprint
	// head: the fingerprint mismatches, so the whole session is
	// discarded and the upload starts fresh.
	contentC := resumeContentHeadChanged(contentA)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(contentA), resumeTestSize); err == nil {
		t.Fatal("attempt 1 must fail")
	}
	delete(mock.failPart, 2)
	before := putPartCalls(mock)
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(contentC), resumeTestSize); err != nil {
		t.Fatalf("UploadResumable with changed head: %v", err)
	}
	if got := putPartCalls(mock) - before; got != 3 {
		t.Fatalf("changed-head attempt part PUTs = %d, want 3 (fresh session, all parts)", got)
	}
	rc, err := p.OpenRead(ctx, "big.bin")
	if err != nil {
		t.Fatalf("OpenRead: %v", err)
	}
	got, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, contentC) {
		t.Fatal("round-trip content mismatch after a fresh upload")
	}
}

func TestUploadResumableNoStore(t *testing.T) {
	mock := newMock189(t)
	content := resumeContent(resumeTestSize, 7)
	p, _ := newReadProvider(t, mock) // no ResumeStore, no MountID
	ctx := context.Background()

	// No store: falls back to plain Upload (fresh session, abort
	// on failure) — still succeeds, just without resume.
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize)
	if err != nil {
		t.Fatalf("UploadResumable without a store: %v", err)
	}
	if node.Size != resumeTestSize {
		t.Fatalf("node size = %d, want %d", node.Size, resumeTestSize)
	}
	if got := putPartCalls(mock); got != 3 {
		t.Fatalf("plain-upload fallback must upload 3 parts, got %d", got)
	}
}

func TestUploadResumableSmallFile(t *testing.T) {
	mock := newMock189(t)
	content := []byte("small file")
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	// One part: nothing to resume, plain Upload path.
	node, err := p.UploadResumable(ctx, "small.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("UploadResumable small file: %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("node size = %d, want %d", node.Size, len(content))
	}
}

func TestResumeStateTransientFallback(t *testing.T) {
	mock := newMock189(t)
	mock.failPart[2] = true
	content := resumeContent(resumeTestSize, 7)
	p, _ := newResumeProvider(t, mock, resumeStore(t))
	ctx := context.Background()

	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err == nil {
		t.Fatal("attempt 1 must fail")
	}
	// The status query is broken (truncated JSON): ResumeState
	// falls back to the local record instead of erroring.
	mock.uploadStatusMode = "badjson"
	done, err := p.ResumeState(ctx, "big.bin", resumeTestSize)
	if err != nil {
		t.Fatalf("ResumeState with a broken status endpoint: %v", err)
	}
	if done != 10<<20 {
		t.Fatalf("ResumeState transient fallback = %d, want local %d", done, 10<<20)
	}
	// UploadResumable fails the attempt but keeps the session.
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err == nil {
		t.Fatal("an attempt with a broken status endpoint must fail")
	}
	mock.uploadStatusMode = ""
	if done, _ := p.ResumeState(ctx, "big.bin", resumeTestSize); done != 10<<20 {
		t.Fatalf("the session must survive a transient failure, ResumeState = %d", done)
	}
	// And the retry completes.
	delete(mock.failPart, 2)
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), resumeTestSize); err != nil {
		t.Fatalf("retry after transient failure: %v", err)
	}
}

func TestCloud189CapsResumable(t *testing.T) {
	mock := newMock189(t)
	p, _ := newReadProvider(t, mock)
	caps := p.Caps()
	if !caps.SupportsResumableUpload {
		t.Fatalf("Caps must claim resumable upload: %+v", caps)
	}
	if caps.MinPartSize != 10<<20 {
		t.Fatalf("Caps.MinPartSize = %d, want %d", caps.MinPartSize, 10<<20)
	}
	if _, ok := any(p).(storage.ResumableUploader); !ok {
		t.Fatal("provider must implement storage.ResumableUploader")
	}
	if _, ok := any(p).(interface {
		ResumeState(context.Context, string, int64) (int64, error)
	}); !ok {
		t.Fatal("provider must implement ResumeState")
	}
}
