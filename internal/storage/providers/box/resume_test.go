// SPDX-License-Identifier: MPL-2.0
package box

import (
	"bytes"
	"io"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
)

// newResumableBoxProvider builds a Box provider whose resume
// sessions persist in a real SQLite database (a temp file), the
// same wiring the desktop app uses: MountID + ResumeStore.
func newResumableBoxProvider(t *testing.T, mock *mockBox) (*Provider, *httptest.Server, *cache.DB) {
	t.Helper()
	srv := httptest.NewServer(mock)
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := New(storage.Config{
		Token: "test-token", MountID: "mnt-box-test", ResumeStore: db,
		Extra: map[string]string{
			"api_base":    srv.URL + "/2.0",
			"upload_base": srv.URL + "/upload/2.0",
			"token_url":   srv.URL + "/oauth2/token",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv, db
}

// boxBigContent builds a deterministic file of the given size:
// every byte depends on its offset, so a mixed old/new part fails
// the byte comparison.
func boxBigContent(size int64) []byte {
	c := make([]byte, size)
	for i := range c {
		c[i] = byte((i * 7) % 251)
	}
	return c
}

// readBoxBack downloads a file through the driver and returns its
// bytes.
func readBoxBack(t *testing.T, p *Provider, ref string) []byte {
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

func TestBoxResumeAfterInterrupt(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	// 25 MiB: above the 20 MiB session threshold, 4 parts at the
	// mock's 8 MiB part size (8+8+8+1).
	size := int64(25 << 20)
	content := boxBigContent(size)

	// Attempt 1: allow 2 part PUTs, then fail every further PUT.
	mock.failPartPUTsAfter = 2
	_, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatalf("UploadResumable attempt 1: expected an error (interrupted), got success")
	}
	// The session survived in SQLite: 2 parts done, 16 MiB.
	s, err := db.LoadSession("mnt-box-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: no session persisted after the interrupt")
	}
	if s.Provider != "box" {
		t.Fatalf("LoadSession: Provider=%q, want %q", s.Provider, "box")
	}
	if s.RemoteID == "" {
		t.Fatalf("LoadSession: session has no server session id")
	}
	if s.ExpiresAt == nil || s.ExpiresAt.Before(time.Now()) {
		t.Fatalf("LoadSession: session has no future ExpiresAt (%v)", s.ExpiresAt)
	}
	if got := s.DoneBytes(); got != 2*(8<<20) {
		t.Fatalf("DoneBytes: got %d, want %d (2 parts)", got, 2*(8<<20))
	}
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != 2*(8<<20) {
		t.Fatalf("ResumeState: got (%d, %v), want (%d, nil)", got, err, 2*(8<<20))
	}
	// The failed attempt did NOT abort the server session: the
	// session is still there, and DELETE was never called.
	if _, ok := mock.sessions[s.RemoteID]; !ok {
		t.Fatalf("server session %q is gone after the failed attempt (aborted?)", s.RemoteID)
	}
	if mock.abortCount != 0 {
		t.Fatalf("abortCount=%d after a failed attempt, want 0 (failure retains, never aborts)", mock.abortCount)
	}

	// Attempt 2: no more failures. Only parts 3 and 4 may be PUT.
	mock.failPartPUTsAfter = 0
	before := mock.partPUTs
	srcModTime := time.Date(2019, 6, 7, 8, 9, 10, 0, time.UTC)
	node, err := p.UploadResumable(storage.WithUploadModTime(t.Context(), srcModTime), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	// v0.72.56: the resumable commit carries the source mtime.
	if !node.ModTime.Equal(srcModTime) {
		t.Fatalf("node.ModTime: got %v, want source mtime %v", node.ModTime, srcModTime)
	}
	if got := mock.partPUTs - before; got != 2 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 2 (only the missing parts)", got)
	}
	// The session row is gone once the upload completes.
	if s, err := db.LoadSession("mnt-box-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession after success: session row still present")
	}
	if got := readBoxBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestBoxResumeAfterRestart(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	// Attempt 1 on the first provider instance: 1 part, then fail.
	mock.failPartPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// "Restart": a brand-new provider on the SAME store (same
	// mount id). The session id lives in SQLite, not in memory.
	mock.failPartPUTsAfter = 0
	p2, err := New(storage.Config{
		Token: "test-token", MountID: "mnt-box-test", ResumeStore: db,
		Extra: map[string]string{
			"api_base":    srv.URL + "/2.0",
			"upload_base": srv.URL + "/upload/2.0",
			"token_url":   srv.URL + "/oauth2/token",
		},
	})
	if err != nil {
		t.Fatalf("New p2: %v", err)
	}
	before := mock.partPUTs
	node, err := p2.(*Provider).UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable after restart: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.partPUTs - before; got != 3 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 3 (parts 2-4 only)", got)
	}
	if got := readBoxBack(t, p2.(*Provider), "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestBoxSessionExpiredRebuild(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	// The first session is born already expired.
	mock.nextSessionExpiresAt = time.Now().Add(-time.Hour)
	mock.failPartPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-box-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: no session persisted after the interrupt")
	}
	oldID := s.RemoteID
	if s.ExpiresAt == nil || !s.ExpiresAt.Before(time.Now()) {
		t.Fatalf("LoadSession: ExpiresAt=%v, want a past expiry", s.ExpiresAt)
	}

	// Attempt 2: the stored expiry has passed, so the driver
	// discards the row and builds a fresh session — all 4 parts
	// go up again, under a new session id.
	mock.failPartPUTsAfter = 0
	before := mock.partPUTs
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.partPUTs - before; got != 4 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 4 (fresh session, all parts)", got)
	}
	if mock.lastSessionID == oldID {
		t.Fatalf("attempt 2 reused the expired session id %q", oldID)
	}
	if got := readBoxBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestBoxCommit202Retry(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	// The first commit answers 202 Accepted (Retry-After: 0);
	// the driver must retry the same commit and succeed.
	mock.commit202Remaining = 1
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable with a 202 commit: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if mock.commitAttempts != 2 {
		t.Fatalf("commitAttempts=%d, want 2 (202 once, then 201)", mock.commitAttempts)
	}
	if s, err := db.LoadSession("mnt-box-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession after success: session row still present")
	}
	if got := readBoxBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestBoxCommit202ExhaustedRetainsSession(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	// Every commit answers 202: the driver retries up to its
	// limit, then fails with the session retained — all parts
	// done, commit_state recorded as processing.
	mock.commit202Remaining = 99
	_, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatalf("UploadResumable: expected an error (commit never leaves 202), got success")
	}
	if mock.commitAttempts != commitMaxAttempts {
		t.Fatalf("commitAttempts=%d, want %d (bounded retries)", mock.commitAttempts, commitMaxAttempts)
	}
	s, err := db.LoadSession("mnt-box-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: session row is gone after the failed commit (must be retained)")
	}
	if got := s.DoneBytes(); got != size {
		t.Fatalf("DoneBytes: got %d, want %d (all parts uploaded)", got, size)
	}
	if v, ok := s.MetaValue("commit_state"); !ok || v != "processing" {
		t.Fatalf("Meta commit_state=%v (present=%v), want %q", v, ok, "processing")
	}
	if _, ok := mock.sessions[s.RemoteID]; !ok {
		t.Fatalf("server session %q is gone after the failed commit", s.RemoteID)
	}
	if mock.abortCount != 0 {
		t.Fatalf("abortCount=%d, want 0", mock.abortCount)
	}

	// Retry with commits working again: no part is re-uploaded,
	// only the commit is retried.
	mock.commit202Remaining = 0
	beforePUTs := mock.partPUTs
	beforeCommits := mock.commitAttempts
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable retry after 202s clear: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := mock.partPUTs - beforePUTs; got != 0 {
		t.Fatalf("retry sent %d part PUTs, want 0 (all parts were done)", got)
	}
	if got := mock.commitAttempts - beforeCommits; got != 1 {
		t.Fatalf("retry made %d commit attempts, want 1", got)
	}
}

func TestBoxFailedPlainUploadRetainsSession(t *testing.T) {
	// Plain Upload (no ResumeStore): the old code best-effort
	// DELETE-aborted the session on failure; now it retains it.
	mock := newMockBox()
	p, srv := newTestProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	mock.failPartPUTsAfter = 1
	if _, err := p.Upload(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("Upload: expected an error (interrupted), got success")
	}
	if mock.abortCount != 0 {
		t.Fatalf("abortCount=%d after a failed plain upload, want 0 (failure retains, never aborts)", mock.abortCount)
	}
	if len(mock.sessions) != 1 {
		t.Fatalf("server sessions=%d after a failed plain upload, want 1 (retained)", len(mock.sessions))
	}
}

// TestBoxPartPUT404RebuildsInline (R10): a part PUT that answers
// 404 means the server forgot the session mid-upload. The driver
// must recognise it as session-gone immediately and rebuild a
// fresh session inline — not fail the attempt and wait for the
// next one to notice. The upload still completes with the exact
// bytes, and the part that 404'd is re-sent in the new session.
func TestBoxPartPUT404RebuildsInline(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	// 25 MiB: 4 parts at the mock's 8 MiB part size (8+8+8+1).
	size := int64(25 << 20)
	content := boxBigContent(size)

	// The 2nd part PUT 404s once: part 1 lands, then the
	// rebuild re-sends parts 1-4 in a fresh session.
	mock.failPartPUT404Once = true
	beforePUTs := mock.partPUTs
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable with a mid-upload 404: %v (must rebuild inline, not fail)", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	// 1 PUT before the 404 + 4 PUTs in the rebuilt session.
	if got := mock.partPUTs - beforePUTs; got != 5 {
		t.Fatalf("part PUTs = %d, want 5 (1 before the 404 + 4 in the rebuilt session)", got)
	}
	if got := readBoxBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after 404 rebuild")
	}
	if s, err := db.LoadSession("mnt-box-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession after success: session row still present")
	}
}

// TestBoxDefaultExpiryOnUnparsableCreate (R10): when the server's
// session_expires_at cannot be parsed, the persisted session
// gets the conservative 7-day default — never a nil expiry that
// would make the local row look immortal.
func TestBoxDefaultExpiryOnUnparsableCreate(t *testing.T) {
	mock := newMockBox()
	p, srv, db := newResumableBoxProvider(t, mock)
	defer srv.Close()
	size := int64(25 << 20)
	content := boxBigContent(size)

	mock.nextSessionExpiresRaw = "not-a-date"
	// Interrupt after part 1 so the session row survives.
	mock.failPartPUTsAfter = 1
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	s, err := db.LoadSession("mnt-box-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatal("LoadSession: no session persisted after the interrupt")
	}
	if s.ExpiresAt == nil {
		t.Fatal("ExpiresAt is nil after an unparsable session_expires_at: the row must carry the 7-day default, never live forever")
	}
	remaining := time.Until(*s.ExpiresAt)
	if remaining < 6*24*time.Hour || remaining > 7*24*time.Hour+time.Minute {
		t.Fatalf("ExpiresAt = %v (in %v), want ~7 days from now", s.ExpiresAt, remaining)
	}
}
