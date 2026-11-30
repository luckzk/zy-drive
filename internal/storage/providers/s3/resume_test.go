// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"bytes"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
)

// newResumableS3Provider builds an S3 provider whose resume
// sessions persist in a real SQLite database (a temp file), the
// same wiring the desktop app uses: MountID + ResumeStore. The
// fake S3 server speaks plain S3 REST, so the driver is tested
// through the real aws-sdk-go-v2 client, not a stubbed API.
func newResumableS3Provider(t *testing.T, fake *fakeS3) (*Provider, *httptest.Server, *cache.DB) {
	t.Helper()
	srv := httptest.NewServer(fake)
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := New(storage.Config{
		AccessKey:   "test-access",
		SecretKey:   "test-secret",
		Endpoint:    srv.URL,
		MountID:     "mnt-test",
		ResumeStore: db,
		Extra:       map[string]string{"bucket": "test-bucket", "pathStyle": "true"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p.(*Provider), srv, db
}

// resumeContent builds a deterministic file of the given size:
// every byte depends on its offset, so a mixed old/new part fails
// the byte comparison.
func resumeContent(size int64) []byte {
	c := make([]byte, size)
	for i := range c {
		c[i] = byte((i * 7) % 251)
	}
	return c
}

func readBackS3(t *testing.T, p *Provider, ref string) []byte {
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

// TestS3ResumableContract pins the v0.23.0 contract: the driver
// implements storage.ResumableUploader and Caps says so, with a
// positive part size. No server needed.
func TestS3ResumableContract(t *testing.T) {
	p, err := New(storage.Config{Extra: map[string]string{"bucket": "test-bucket"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, ok := any(p).(storage.ResumableUploader); !ok {
		t.Fatal("s3 provider must implement storage.ResumableUploader")
	}
	caps := p.Caps()
	if !caps.SupportsResumableUpload {
		t.Fatal("Caps.SupportsResumableUpload must be true once ResumableUploader is implemented")
	}
	if caps.MinPartSize != minPartSize {
		t.Fatalf("Caps.MinPartSize: got %d, want %d", caps.MinPartSize, minPartSize)
	}
}

// TestS3ResumeAfterInterrupt: attempt 1 uploads 2 of 3 parts and
// then fails; attempt 2 uploads only the missing part. The
// session survives in SQLite, ResumeState reports the confirmed
// bytes, the row is deleted on success, and the upload is never
// aborted.
func TestS3ResumeAfterInterrupt(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000) // 3 parts: 5 + 5 + ~4 MiB
	content := resumeContent(size)

	// Attempt 1: allow 2 part PUTs, then fail every further PUT.
	fake.mu.Lock()
	fake.failPartPUTsAfter = 2
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("UploadResumable attempt 1: expected an error (interrupted), got success")
	}
	// The session survived in SQLite: 2 parts done, 10 MiB.
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatal("LoadSession: no session persisted after the interrupt")
	}
	if s.RemoteID == "" {
		t.Fatal("LoadSession: session has no server UploadId")
	}
	if s.Provider != "s3" {
		t.Fatalf("LoadSession: Provider %q, want %q", s.Provider, "s3")
	}
	if s.Meta["uploadId"] != s.RemoteID {
		t.Fatalf("LoadSession: Meta[uploadId] %v, want RemoteID %q", s.Meta["uploadId"], s.RemoteID)
	}
	if s.ExpiresAt != nil {
		t.Fatalf("LoadSession: ExpiresAt %v, want nil (S3 UploadIds do not expire)", s.ExpiresAt)
	}
	if got := s.DoneBytes(); got != 2*minPartSize {
		t.Fatalf("DoneBytes: got %d, want %d (2 parts)", got, 2*minPartSize)
	}
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != 2*minPartSize {
		t.Fatalf("ResumeState: got (%d, %v), want (%d, nil)", got, err, 2*minPartSize)
	}
	if got := fake.abortCount(); got != 0 {
		t.Fatalf("abortCalls: got %d, want 0 (a failed upload is never aborted)", got)
	}

	// Attempt 2: no more failures. Only part 3 may be PUT.
	fake.mu.Lock()
	fake.failPartPUTsAfter = 0
	fake.mu.Unlock()
	before := fake.partPUTCount()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fake.partPUTCount() - before; got != 1 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 1 (only the missing part)", got)
	}
	// The session row is gone once the upload completes.
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession after success: session row still present")
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3ResumeETagMismatchReuploads: a part whose server ETag no
// longer matches the ETag recorded at upload time is re-uploaded,
// while a matching part is kept.
func TestS3ResumeETagMismatchReuploads(t *testing.T) {
	fake := newFakeS3()
	p, srv, _ := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000)
	content := resumeContent(size)

	fake.mu.Lock()
	fake.failPartPUTsAfter = 2
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	// The server now reports a different ETag for part 1 than
	// the one UploadPart returned: that part must be re-sent,
	// part 2 must be kept.
	fake.mu.Lock()
	fake.failPartPUTsAfter = 0
	fake.listPartsETagOverride = map[int]string{1: `"tampered-etag"`}
	fake.mu.Unlock()
	before := fake.partPUTCount()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fake.partPUTCount() - before; got != 2 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 2 (re-upload part 1 with the changed ETag + missing part 3)", got)
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3ResumeLocalEditReuploadsChangedPart: a same-size edit to
// the local file between attempts re-uploads only the changed
// part (per-part MD5 verification), never the whole file.
func TestS3ResumeLocalEditReuploadsChangedPart(t *testing.T) {
	fake := newFakeS3()
	p, srv, _ := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000)
	content := resumeContent(size)

	fake.mu.Lock()
	fake.failPartPUTsAfter = 2
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	// Same size, different bytes in part 1 only.
	edited := bytes.Clone(content)
	edited[100] ^= 0xFF
	edited[minPartSize-1] ^= 0xFF
	fake.mu.Lock()
	fake.failPartPUTsAfter = 0
	fake.mu.Unlock()
	before := fake.partPUTCount()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(edited), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fake.partPUTCount() - before; got != 2 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 2 (changed part 1 + missing part 3; unchanged part 2 kept)", got)
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, edited) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3ResumeNoSuchUploadRebuilds: when the server no longer
// knows the UploadId (ListParts 404 NoSuchUpload), the local
// session is deleted and a fresh multipart upload is created,
// re-uploading every part under the new id.
func TestS3ResumeNoSuchUploadRebuilds(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000)
	content := resumeContent(size)

	fake.mu.Lock()
	fake.failPartPUTsAfter = 2
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: (%v, %v), want a session", s, err)
	}
	oldUploadID := s.RemoteID
	// The server forgets the upload (expired server-side).
	fake.mu.Lock()
	delete(fake.uploads, oldUploadID)
	fake.failPartPUTsAfter = 0
	fake.mu.Unlock()

	createsBefore := fake.createCount()
	before := fake.partPUTCount()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fake.createCount() - createsBefore; got != 1 {
		t.Fatalf("attempt 2 created %d multipart uploads, want 1 (fresh session after NoSuchUpload)", got)
	}
	if got := fake.partPUTCount() - before; got != 3 {
		t.Fatalf("attempt 2 sent %d part PUTs, want 3 (all parts re-uploaded under the new UploadId)", got)
	}
	if got := fake.abortCount(); got != 0 {
		t.Fatalf("abortCalls: got %d, want 0 (the forgotten upload is never aborted)", got)
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3ResumeCompleteFailureKeepsSession: a failure at
// CompleteMultipartUpload keeps the session (all parts done, no
// abort); the next attempt sends zero parts and completes.
func TestS3ResumeCompleteFailureKeepsSession(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000)
	content := resumeContent(size)

	fake.mu.Lock()
	fake.failPartPUTsAfter = 2
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	// Attempt 2: parts finish, but Complete fails.
	fake.mu.Lock()
	fake.failPartPUTsAfter = 0
	fake.failComplete = true
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 2: expected an error (complete failed), got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession after failed complete: (%v, %v), want a session", s, err)
	}
	if got := s.DoneBytes(); got != size {
		t.Fatalf("DoneBytes after failed complete: got %d, want %d (all parts done)", got, size)
	}
	if got := fake.abortCount(); got != 0 {
		t.Fatalf("abortCalls: got %d, want 0", got)
	}
	// Attempt 3: nothing to re-upload, complete succeeds.
	fake.mu.Lock()
	fake.failComplete = false
	fake.mu.Unlock()
	before := fake.partPUTCount()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 3: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fake.partPUTCount() - before; got != 0 {
		t.Fatalf("attempt 3 sent %d part PUTs, want 0 (all parts already confirmed)", got)
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3ResumeSmallFileNoSession: files under 5 MiB keep the old
// single-shot path (transfer manager) and never create a session;
// a file of exactly 5 MiB takes the resumable path (one part).
func TestS3ResumeSmallFileNoSession(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()

	small := []byte("hello s3\n")
	node, err := p.UploadResumable(t.Context(), "hello.txt", bytes.NewReader(small), int64(len(small)))
	if err != nil {
		t.Fatalf("UploadResumable small: %v", err)
	}
	if node.Size != int64(len(small)) {
		t.Fatalf("small node.Size: got %d, want %d", node.Size, len(small))
	}
	if got := fake.createCount(); got != 0 {
		t.Fatalf("small upload created %d multipart uploads, want 0 (single-shot path)", got)
	}
	if s, err := db.LoadSession("mnt-test", "hello.txt", int64(len(small))); err != nil {
		t.Fatalf("LoadSession small: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession small: a session row exists for a <5MiB file")
	}
	if got, err := p.ResumeState(t.Context(), "missing.bin", 123); err != nil || got != 0 {
		t.Fatalf("ResumeState missing: got (%d, %v), want (0, nil)", got, err)
	}

	// Exactly one part: the plain path (R8). A file of exactly
	// 5 MiB is a single part, and a single part has nothing to
	// resume, so it takes the plain Upload like Drive's
	// exactly-5 MiB files — the transfer manager may still use
	// a multipart create internally for it, but no session row
	// is ever persisted for it.
	exact := bytes.Repeat([]byte("y"), minPartSize)
	node, err = p.UploadResumable(t.Context(), "exact.bin", bytes.NewReader(exact), int64(len(exact)))
	if err != nil {
		t.Fatalf("UploadResumable exact 5MiB: %v", err)
	}
	if node.Size != int64(len(exact)) {
		t.Fatalf("exact node.Size: got %d, want %d", node.Size, len(exact))
	}
	if got := fake.createCount(); got != 1 {
		t.Fatalf("exact-size upload created %d multipart uploads, want 1", got)
	}
	if s, err := db.LoadSession("mnt-test", "exact.bin", int64(len(exact))); err != nil {
		t.Fatalf("LoadSession exact: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession exact: session row still present after success")
	}
	if got := readBackS3(t, p, "exact.bin"); !bytes.Equal(got, exact) {
		t.Fatalf("exact round-trip content mismatch (%d bytes)", len(got))
	}
}

// TestS3Exactly5MiBFailsWithoutSession (R8): a file of exactly
// 5 MiB takes the plain path, so a Complete failure leaves no
// session row behind — under the old "<" boundary it went
// resumable and the failed Complete kept a row that could never
// resume (a single part has nothing to resume).
func TestS3Exactly5MiBFailsWithoutSession(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()
	exact := bytes.Repeat([]byte("y"), minPartSize)

	fake.mu.Lock()
	fake.failComplete = true
	fake.mu.Unlock()
	if _, err := p.UploadResumable(t.Context(), "exact.bin", bytes.NewReader(exact), int64(len(exact))); err == nil {
		t.Fatal("UploadResumable exact 5MiB with Complete failing: expected an error, got success")
	}
	if s, err := db.LoadSession("mnt-test", "exact.bin", int64(len(exact))); err != nil {
		t.Fatalf("LoadSession: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession: a session row exists for a failed exactly-5MiB upload — the plain path must never persist one")
	}

	fake.mu.Lock()
	fake.failComplete = false
	fake.mu.Unlock()
	node, err := p.UploadResumable(t.Context(), "exact.bin", bytes.NewReader(exact), int64(len(exact)))
	if err != nil {
		t.Fatalf("UploadResumable exact 5MiB (clean): %v", err)
	}
	if node.Size != int64(len(exact)) {
		t.Fatalf("node.Size: got %d, want %d", node.Size, len(exact))
	}
	if got := readBackS3(t, p, "exact.bin"); !bytes.Equal(got, exact) {
		t.Fatal("round-trip content mismatch for exactly-5MiB file")
	}
}

// TestS3CompleteSizeMismatchKeepsSession (R7): after Complete,
// the driver Stats the object and compares sizes. When the
// server reports a different size than the file, the upload
// fails with a size-mismatch error and the session row is kept
// — the next attempt reconciles with the server (the completed
// UploadId is gone, so it rebuilds) and completes cleanly.
func TestS3CompleteSizeMismatchKeepsSession(t *testing.T) {
	fake := newFakeS3()
	p, srv, db := newResumableS3Provider(t, fake)
	defer srv.Close()
	size := int64(3*minPartSize - 1_000_000)
	content := resumeContent(size)

	fake.mu.Lock()
	fake.headSizeOverride = size - 1
	fake.mu.Unlock()
	_, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err == nil {
		t.Fatal("UploadResumable with a lying Stat: expected a size-mismatch error, got success")
	}
	if !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("error = %v, want it to mention a size mismatch", err)
	}
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil || s == nil {
		t.Fatalf("LoadSession after the mismatch: session=%v err=%v, want the row kept", s, err)
	}

	// The server now tells the truth: the retry reconciles
	// (ListParts 404s for the completed upload) and completes.
	fake.mu.Lock()
	fake.headSizeOverride = 0
	fake.mu.Unlock()
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable retry: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := readBackS3(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatal("round-trip content mismatch after size-mismatch retry")
	}
	if s, err := db.LoadSession("mnt-test", "big.bin", size); err != nil {
		t.Fatalf("LoadSession after success: %v", err)
	} else if s != nil {
		t.Fatal("LoadSession after success: session row still present")
	}
}
