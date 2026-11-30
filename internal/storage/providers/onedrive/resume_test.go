// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/contracttest"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// newResumableProvider builds a OneDrive provider whose resume
// sessions persist in a real SQLite database (a temp file), the
// same wiring the desktop app uses: MountID + ResumeStore.
func newResumableProvider(t *testing.T, mock *mockGraph) (*Provider, *httptest.Server, *cache.DB) {
	t.Helper()
	srv := httptest.NewServer(mock)
	t.Cleanup(srv.Close)
	mock.base = srv.URL
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := New(storage.Config{
		Token:       "test-token",
		MountID:     "mnt-test",
		ResumeStore: db,
		Extra:       map[string]string{"api_base": srv.URL},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv, db
}

// bigContent builds a deterministic file of the given size (3
// parts at 5 MiB each when size is 10 MiB + tail): every byte
// depends on its offset, so a mixed old/new part fails the byte
// comparison.
func bigContent(size int64) []byte {
	c := make([]byte, size)
	for i := range c {
		c[i] = byte((i * 7) % 251)
	}
	return c
}

// readBack downloads a file through the driver and returns its bytes.
func readBack(t *testing.T, p *Provider, ref string) []byte {
	t.Helper()
	rc, err := p.OpenRead(t.Context(), ref)
	if err != nil {
		t.Fatalf("OpenRead %s: %v", ref, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll %s: %v", ref, err)
	}
	return got
}

// TestCapsResumableUpload pins the v0.23.0 contract: the driver
// claims resumable upload AND implements ResumableUploader.
func TestCapsResumableUpload(t *testing.T) {
	p, _ := newTestProvider(t, nil)
	if !p.Caps().SupportsResumableUpload {
		t.Fatal("Caps must claim SupportsResumableUpload (v0.23.0)")
	}
	contracttest.AssertCapsMatchInterfaces(t, p)
}

func TestResumeAfterInterrupt(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100) // 3 parts: 5 MiB, 5 MiB, 100 B
	content := bigContent(size)

	// Attempt 1: part 1 lands, part 2 fails with 500.
	mock.failChunkPUTsAfter = 1
	_, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatalf("UploadResumable attempt 1: expected an error (interrupted), got success")
	}
	// The session survived in SQLite: 1 part done, 5 MiB.
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: no session persisted after the interrupt")
	}
	if s.Provider != "onedrive" {
		t.Fatalf("LoadSession: Provider=%q, want onedrive", s.Provider)
	}
	if s.PartSize != chunkSize {
		t.Fatalf("LoadSession: PartSize=%d, want %d", s.PartSize, chunkSize)
	}
	// RemoteID is the pre-authenticated uploadUrl. It must never
	// appear in Meta (or in a log — there is no logging of it
	// anywhere in the driver).
	if !strings.HasPrefix(s.RemoteID, mock.base+"/session/") {
		t.Fatalf("LoadSession: RemoteID=%q, want the mock session URL", s.RemoteID)
	}
	for k, v := range s.Meta {
		if str, ok := v.(string); ok && strings.Contains(str, "/session/") {
			t.Fatalf("LoadSession: Meta[%q] leaks the uploadUrl: %q", k, str)
		}
	}
	// expirationDateTime is persisted twice: parsed in ExpiresAt
	// and raw in Meta. The mock's 202 answers a later expiry than
	// create did, so the row must carry the refreshed value.
	wantExp := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	if s.ExpiresAt == nil || !s.ExpiresAt.Equal(wantExp) {
		t.Fatalf("LoadSession: ExpiresAt=%v, want %v (refreshed by the 202)", s.ExpiresAt, wantExp)
	}
	if v, ok := s.MetaValue("expirationDateTime"); !ok || v != "2027-06-01T00:00:00Z" {
		t.Fatalf("LoadSession: Meta[expirationDateTime]=%v, want 2027-06-01T00:00:00Z", v)
	}
	if got := s.DoneBytes(); got != chunkSize {
		t.Fatalf("DoneBytes: got %d, want %d (1 part)", got, chunkSize)
	}
	if got, err := p.ResumeState(ctx, "big.bin", size); err != nil || got != chunkSize {
		t.Fatalf("ResumeState: got (%d, %v), want (%d, nil)", got, err, chunkSize)
	}
	// The failed session was NOT aborted: the server still holds
	// it (and its part), so the next attempt resumes into it.
	if got := mock.sessionCount(); got != 1 {
		t.Fatalf("mock sessions: got %d, want 1 (failed session kept, never aborted)", got)
	}

	// Attempt 2: no more failures. Only parts 2 and 3 may be PUT.
	mock.failChunkPUTsAfter = 0
	before := mock.chunkPUTCount()
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.chunkPUTCount() - before; got != 2 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 2 (only the missing parts)", got)
	}
	// The session row is gone once the upload completes.
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession after success: session row still present")
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestResumeAfterRestart(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100) // 3 parts
	content := bigContent(size)

	// Attempt 1 on the first provider instance: 1 part, then fail.
	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// "Restart": a brand-new provider on the SAME store (same
	// mount id). The uploadUrl lives in SQLite, not in memory.
	mock.failChunkPUTsAfter = 0
	p2, err := New(storage.Config{
		Token: "test-token", MountID: "mnt-test", ResumeStore: db,
		Extra: map[string]string{"api_base": srv.URL},
	})
	if err != nil {
		t.Fatalf("New (restart): %v", err)
	}
	before := mock.chunkPUTCount()
	node, err := p2.(*Provider).UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (after restart): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.chunkPUTCount() - before; got != 2 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 2 (parts 2 and 3)", got)
	}
	if got := readBack(t, p2.(*Provider), "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestResumeExpiredSession(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100)
	content := bigContent(size)

	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	// The server forgot the session (expired uploadUrl): delete it
	// from the mock, exactly as a 404 from the status GET.
	mock.expireUploadSession(s.RemoteID)

	// Attempt 2 must notice the session is gone, create a FRESH
	// one, and re-upload ALL parts in the new session.
	mock.failChunkPUTsAfter = 0
	before := mock.chunkPUTCount()
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (expired session): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.chunkPUTCount() - before; got != 3 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 3 (fresh session, all parts)", got)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestResumeExpiredAtLocal(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100)
	content := bigContent(size)

	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	// The stored expiry is in the past: the session is dead by
	// the local clock, even though the server still holds it.
	past := time.Now().Add(-time.Hour)
	s.ExpiresAt = &past
	if err := db.SaveSession("mnt-test", s); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	getsBefore := mock.sessionStatusGETs

	// Attempt 2 must rebuild WITHOUT asking the server about the
	// dead session (no status GET), and re-upload all parts.
	mock.failChunkPUTsAfter = 0
	before := mock.chunkPUTCount()
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (past ExpiresAt): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.sessionStatusGETs - getsBefore; got != 0 {
		t.Fatalf("attempt 2 made %d session status GETs, want 0 (past ExpiresAt rebuilds without asking)", got)
	}
	if got := mock.chunkPUTCount() - before; got != 3 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 3 (fresh session, all parts)", got)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestResume409StatSuccess is the resumable-path version of the
// reported 135 MB .dmg bug: the final chunk's first attempt landed
// and completed the file but its response was lost, so the retry
// conflicts. The driver must verify the target (size + SHA-1)
// and report success instead of failing.
func TestResume409StatSuccess(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100)
	content := bigContent(size)

	// Attempt 1: part 1 lands, part 2 fails with 500.
	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// Attempt 2: part 2 lands, the final chunk answers 409 after
	// writing the file (its first attempt landed, the response
	// was lost, the retry conflicted).
	mock.failChunkPUTsAfter = 0
	mock.chunk409Final = true
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2 with 409 on final chunk: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession after success: session row still present")
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestResume409MidChunkResume covers the mid-upload 409 on the
// resumed attempt: part 2's bytes land but the PUT answers 409.
// The driver must query the session, see the server already
// holds that range, and continue with part 3 instead of failing.
func TestResume409MidChunkResume(t *testing.T) {
	mock := newMockGraph()
	p, srv, _ := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100) // 3 parts
	content := bigContent(size)

	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	mock.failChunkPUTsAfter = 0
	mock.chunk409Once = true
	before := mock.chunkPUTCount()
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2 with mid-upload 409: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	// Attempt 2 sent exactly 2 chunk PUTs: part 2 (409, bytes
	// landed) and part 3 — no re-send of part 1, no re-send of
	// part 2's bytes.
	if got := mock.chunkPUTCount() - before; got != 2 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 2 (part 2 once + part 3)", got)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestResumeChangedFile(t *testing.T) {
	mock := newMockGraph()
	p, srv, _ := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100)
	content := bigContent(size)

	// Attempt 1: part 1 uploaded, then the attempt fails.
	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// The user edits the file in place between attempts: part 1's
	// bytes change, the size stays exactly the same. A naive
	// resume (trust the server's part list) would mix the OLD
	// part 1 with the new parts into a corrupt file.
	changed := bigContent(size)
	for i := int64(0); i < chunkSize; i++ {
		changed[i] = ^changed[i]
	}

	// Attempt 2: the fingerprint check must catch the edit and
	// start a fresh session, so the result is exactly the
	// CHANGED file.
	mock.failChunkPUTsAfter = 0
	before := mock.chunkPUTCount()
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(changed), size)
	if err != nil {
		t.Fatalf("attempt 2 (changed file): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.chunkPUTCount() - before; got != 3 {
		t.Fatalf("attempt 2 sent %d chunk PUTs, want 3 (fingerprint mismatch: fresh session, all parts)", got)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, changed) {
		t.Fatalf("round-trip content mismatch: got the old part 1 mixed in (%d bytes)", len(got))
	}
}

func TestResumeState(t *testing.T) {
	mock := newMockGraph()
	p, srv, _ := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	if got, err := p.ResumeState(ctx, "nope.bin", 12345); err != nil || got != 0 {
		t.Fatalf("ResumeState (unknown): got (%d, %v), want (0, nil)", got, err)
	}
	size := int64(2*chunkSize + 100)
	content := bigContent(size)
	mock.failChunkPUTsAfter = 1
	_, _ = p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if got, err := p.ResumeState(ctx, "big.bin", size); err != nil || got != chunkSize {
		t.Fatalf("ResumeState (1 part): got (%d, %v), want (%d, nil)", got, err, chunkSize)
	}
}

func TestUploadResumableSmallFile(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	content := []byte("small file, no upload session")
	node, err := p.UploadResumable(ctx, "small.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("UploadResumable (small): %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("node.Size: got %d, want %d", node.Size, len(content))
	}
	// No session was persisted: small files never enter the
	// upload-session path.
	if s, err := db.LoadSession("mnt-test", "small.txt", int64(len(content))); err != nil {
		t.Fatalf("LoadSession: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession: a session row exists for a small file")
	}
	if got := readBack(t, p, "small.txt"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch")
	}
}

func TestUploadResumableNoStore(t *testing.T) {
	p, mock := newTestProvider(t, nil) // no MountID, no ResumeStore
	ctx := context.Background()
	// Without a store the resumable path falls back to plain
	// Upload: the same file, interrupted, fails with no session
	// kept anywhere.
	size := int64(2*chunkSize + 100)
	content := bigContent(size)
	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("UploadResumable (no store): expected an error, got success")
	}
	// And with no failure it still completes through plain Upload.
	mock.failChunkPUTsAfter = 0
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable (no store, clean): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
}

// TestFingerprintMtimeIsReal (#2): the resume fingerprint's mtime
// component must come from the file's real mtime — a same-size,
// same-head edit that only changes the mtime must fingerprint
// differently. (The queue path used to wrap the file in a
// resumableReader without Stat, so the mtime was always zero.)
func TestFingerprintMtimeIsReal(t *testing.T) {
	p, _, _ := newResumableProvider(t, newMockGraph())
	dir := t.TempDir()
	path := filepath.Join(dir, "big.bin")
	content := bigContent(2*chunkSize + 100)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	size := int64(len(content))
	t1 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, t1, t1); err != nil {
		t.Fatal(err)
	}
	fp1, err := p.fingerprintOf(f, size)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if err := os.Chtimes(path, t2, t2); err != nil {
		t.Fatal(err)
	}
	fp2, err := p.fingerprintOf(f, size)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if fp1 == fp2 {
		t.Fatalf("fingerprint did not change when only the mtime changed (%q == %q): the mtime component is dead", fp1, fp2)
	}
}

// TestSameSizeEditBeyondHeadDetected (#2): a file edited between
// attempts — same size, same first 1 MiB (so the fingerprint
// matches), same mtime (restored), but different bytes past the
// fingerprinted head — must never mix old server parts with new
// local bytes. The per-part SHA-256 catches it: the stored
// session is discarded and the upload restarts from scratch, so
// the server ends up with exactly the new content.
func TestSameSizeEditBeyondHeadDetected(t *testing.T) {
	mock := newMockGraph()
	p, srv, db := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100) // 3 parts: 5 MiB, 5 MiB, 100 B
	content := bigContent(size)

	// Attempt 1: part 1 lands, part 2 fails with 500.
	mock.failChunkPUTsAfter = 1
	if _, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after attempt 1: session=%v err=%v, want a persisted session", s, err)
	}

	// Same size, same head, same mtime — but bytes past the
	// first 1 MiB changed (inside part 1, past the head hash).
	changed := append([]byte(nil), content...)
	for i := int64(2 << 20); i < int64(2<<20)+1024; i++ {
		changed[i] ^= 0xff
	}
	if bytes.Equal(changed, content) {
		t.Fatal("test setup: changed content equals the original")
	}

	// Attempt 2 must not complete a mix: it restarts fresh and
	// lands exactly the new bytes.
	mock.failChunkPUTsAfter = 0
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(changed), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, changed) {
		t.Fatal("server content is not the new file: old and new bytes were mixed")
	}
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession after success: session row still present")
	}
}

// TestSessionSHA1AlwaysRecomputed (#2): the whole-file SHA-1
// used by the 409 recovery must be recomputed on every
// verification — a value cached in the session row goes stale
// the moment the file is edited, and the next verification
// would then bless content that was never uploaded.
func TestSessionSHA1AlwaysRecomputed(t *testing.T) {
	p, _, _ := newResumableProvider(t, newMockGraph())
	size := int64(2*chunkSize + 100)
	a := bigContent(size)
	b := append([]byte(nil), a...)
	b[len(b)-1] ^= 0xff
	// A stale cached value sits in the row, as a previous
	// attempt would have left it.
	s, err := upload.NewSession("onedrive-x", "big.bin", size, chunkSize)
	if err != nil {
		t.Fatal(err)
	}
	sumA := sha1.Sum(a)
	s.SetMeta("sha1", hex.EncodeToString(sumA[:]))
	got, err := p.sessionSHA1(bytes.NewReader(b), size)
	if err != nil {
		t.Fatalf("sessionSHA1: %v", err)
	}
	sumB := sha1.Sum(b)
	if got != hex.EncodeToString(sumB[:]) {
		t.Fatalf("sessionSHA1 returned the cached hash of the old bytes %q, want the recomputed hash of the current bytes", got)
	}
}

// TestChunk409OtherCodeRecovers (R6): a 409 whose error.code is
// NOT resourceModified (here: nameAlreadyExists) gets the same
// recovery chance as a resourceModified — verify the target,
// then resume from the session's nextExpectedRanges — instead
// of failing outright.
func TestChunk409OtherCodeRecovers(t *testing.T) {
	mock := newMockGraph()
	p, srv, _ := newResumableProvider(t, mock)
	defer srv.Close()
	ctx := context.Background()
	size := int64(2*chunkSize + 100)
	content := bigContent(size)
	mock.chunk409Once = true
	mock.chunk409CodeOnce = "nameAlreadyExists"
	node, err := p.UploadResumable(ctx, "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable with a non-resourceModified 409: %v (must recover, not fail)", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after 409 recovery")
	}
}
