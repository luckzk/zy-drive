// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
)

// newResumableTestProvider builds a Dropbox provider whose
// resume sessions persist in a real SQLite database (a temp
// file), the same wiring the desktop app uses: MountID +
// ResumeStore.
func newResumableTestProvider(t *testing.T, fs *mockFS) (*Provider, *httptest.Server, *cache.DB) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	db, err := cache.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p, err := newWithBases(storage.Config{
		Token: "test-token", MountID: "mnt-test", ResumeStore: db,
	}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, srv, db
}

// resumeSize is just over the 150 MiB single-upload limit so
// the resumable path is taken: 39 parts (38 full 4 MiB parts +
// a ~2 MiB tail). Dropbox's threshold makes these tests heavy
// (~160 MiB in memory per file); there is no smaller faithful
// size — a file at or under the limit takes the single-call
// path and never touches a session.
const resumeSize int64 = singleUploadLimit + chunkSize + 100

// resumeParts is how many 4 MiB parts resumeSize splits into.
func resumeParts() int { return int((resumeSize + chunkSize - 1) / chunkSize) }

// resumeContent builds a deterministic file of the given size:
// every byte depends on its offset, so a mixed old/new part
// fails the byte comparison.
func resumeContent(size int64) []byte {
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

// failReadAt is a SeekableSource whose ReadAt fails at or past
// failAt: the upload attempt dies mid-file with the parts
// before that offset already sent, exactly like a crash or a
// dropped connection mid-upload.
type failReadAt struct {
	r      *bytes.Reader
	failAt int64
}

func (f *failReadAt) Read(p []byte) (int, error) { return f.r.Read(p) }
func (f *failReadAt) Seek(off int64, whence int) (int64, error) {
	return f.r.Seek(off, whence)
}
func (f *failReadAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.failAt {
		return 0, fmt.Errorf("test: simulated read failure at offset %d", off)
	}
	return f.r.ReadAt(p, off)
}

func TestDropboxResumeAfterInterrupt(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	// Attempt 1: parts 1-2 upload, then the source dies while
	// part 3 is read.
	src := &failReadAt{r: bytes.NewReader(content), failAt: 2 * chunkSize}
	if _, err := p.UploadResumable(t.Context(), "big.bin", src, size); err == nil {
		t.Fatalf("UploadResumable attempt 1: expected an error (interrupted), got success")
	}
	// The session survived in SQLite: 2 parts done, 8 MiB.
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if s == nil {
		t.Fatalf("LoadSession: no session persisted after the interrupt")
	}
	if s.RemoteID == "" {
		t.Fatalf("LoadSession: session has no server session_id")
	}
	if s.Provider != "dropbox" {
		t.Fatalf("LoadSession: Provider = %q, want dropbox", s.Provider)
	}
	if s.ExpiresAt == nil || time.Until(*s.ExpiresAt) > 48*time.Hour || time.Until(*s.ExpiresAt) <= 0 {
		t.Fatalf("LoadSession: ExpiresAt = %v, want ~48h in the future", s.ExpiresAt)
	}
	if got := s.DoneBytes(); got != 2*chunkSize {
		t.Fatalf("DoneBytes: got %d, want %d (2 parts)", got, 2*chunkSize)
	}
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != 2*chunkSize {
		t.Fatalf("ResumeState: got (%d, %v), want (%d, nil)", got, err, 2*chunkSize)
	}
	// The failure kept the session — nothing was aborted: the
	// server still holds the 2 parts.
	if ms, ok := fs.sessions[s.RemoteID]; !ok || int64(len(ms.data)) != 2*chunkSize {
		t.Fatalf("server session: present=%v bytes=%d, want the 2 uploaded parts kept", ok, len(ms.data))
	}

	// Attempt 2: no more failures. Only the missing parts may
	// be sent.
	before := fs.appendCalls
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fs.appendCalls - before; got != resumeParts()-2 {
		t.Fatalf("attempt 2 sent %d accepted appends, want %d (only the missing parts)", got, resumeParts()-2)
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

func TestDropboxResumeAfterRestart(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	src := &failReadAt{r: bytes.NewReader(content), failAt: chunkSize}
	if _, err := p.UploadResumable(t.Context(), "big.bin", src, size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// "Restart": a brand-new provider on the SAME store (same
	// mount id). The session_id lives in SQLite, not in memory.
	p2, err := newWithBases(storage.Config{
		Token: "test-token", MountID: "mnt-test", ResumeStore: db,
	}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases (restart): %v", err)
	}
	before := fs.appendCalls
	node, err := p2.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (after restart): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fs.appendCalls - before; got != resumeParts()-1 {
		t.Fatalf("attempt 2 sent %d accepted appends, want %d (all but part 1)", got, resumeParts()-1)
	}
	if got := readBack(t, p2, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestDropboxResumeIncorrectOffsetServerAhead(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	// The first append's bytes land on the server but its
	// response is lost (500): the client's retry meets
	// incorrect_offset with the server's true offset. The
	// driver must continue from that offset, not restart.
	fs.failAppendOnce = http.StatusInternalServerError
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	// Each part accepted exactly once: part 1 was not re-sent
	// after the lost response.
	if fs.appendCalls != resumeParts() {
		t.Fatalf("accepted appends: got %d, want %d (one per part)", fs.appendCalls, resumeParts())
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

func TestDropboxResumeIncorrectOffsetServerBehind(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	src := &failReadAt{r: bytes.NewReader(content), failAt: 2 * chunkSize}
	if _, err := p.UploadResumable(t.Context(), "big.bin", src, size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// The server "lost" the tail the client believes it sent:
	// only part 1 is really there.
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	fs.truncateSession(s.RemoteID, chunkSize)

	// Attempt 2: the append of part 3 at 8 MiB meets
	// incorrect_offset (correct_offset = 4 MiB); the driver
	// rewinds and re-sends parts 2..N, not part 1.
	before := fs.appendCalls
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if got := fs.appendCalls - before; got != resumeParts()-1 {
		t.Fatalf("attempt 2 sent %d accepted appends, want %d (parts 2..N, not part 1)", got, resumeParts()-1)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestDropboxResumeExpiredSession(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	src := &failReadAt{r: bytes.NewReader(content), failAt: chunkSize}
	if _, err := p.UploadResumable(t.Context(), "big.bin", src, size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v", err, s)
	}
	oldID := s.RemoteID
	// The 48h stamp passed: the row must be discarded and a
	// fresh session started, without waiting for the server.
	past := time.Now().Add(-time.Hour)
	s.ExpiresAt = &past
	if err := db.SaveSession("mnt-test", s); err != nil {
		t.Fatalf("SaveSession (expire): %v", err)
	}

	beforeAppends, beforeStarts := fs.appendCalls, fs.startCalls
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2 (expired session): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if fs.startCalls-beforeStarts != 1 {
		t.Fatalf("attempt 2 started %d sessions, want 1 fresh session", fs.startCalls-beforeStarts)
	}
	if got := fs.appendCalls - beforeAppends; got != resumeParts() {
		t.Fatalf("attempt 2 sent %d accepted appends, want %d (fresh session, all parts)", got, resumeParts())
	}
	// The old server session was left alone, not aborted.
	if ms, ok := fs.sessions[oldID]; !ok || int64(len(ms.data)) != chunkSize {
		t.Fatalf("old server session: present=%v bytes=%d, want it kept, not aborted", ok, len(ms.data))
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestDropboxResumeChangedFile(t *testing.T) {
	fs := newMockFS()
	p, srv, _ := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	src := &failReadAt{r: bytes.NewReader(content), failAt: chunkSize}
	if _, err := p.UploadResumable(t.Context(), "big.bin", src, size); err == nil {
		t.Fatalf("attempt 1: expected an error, got success")
	}
	// The user edits the file in place between attempts: part
	// 1's bytes change, the size stays exactly the same. The
	// server already holds the OLD part 1, so no append can
	// repair the session — the driver must abandon it and
	// start fresh, never mixing old and new bytes.
	changed := resumeContent(size)
	for i := int64(0); i < chunkSize; i++ {
		changed[i] = ^changed[i]
	}

	beforeAppends, beforeStarts := fs.appendCalls, fs.startCalls
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(changed), size)
	if err != nil {
		t.Fatalf("attempt 2 (changed file): %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if fs.startCalls-beforeStarts != 1 {
		t.Fatalf("attempt 2 started %d sessions, want 1 fresh session", fs.startCalls-beforeStarts)
	}
	if got := fs.appendCalls - beforeAppends; got != resumeParts() {
		t.Fatalf("attempt 2 sent %d accepted appends, want %d (fresh session, all parts)", got, resumeParts())
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, changed) {
		t.Fatalf("round-trip content mismatch: got the old part 1 mixed in (%d bytes)", len(got))
	}
}

func TestDropboxFinishLostResponseStatVerify(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	// The finish commits the file but its response is lost
	// (500): the client's retry meets lookup_failed/closed.
	// The driver must Stat the target, recognise its own
	// committed bytes, and succeed — not re-upload.
	fs.failFinishCommitOnce = true
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if fs.finishCalls != 2 {
		t.Fatalf("finish calls: got %d, want 2 (commit-then-500, then closed)", fs.finishCalls)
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

func TestDropboxResumeAfterFinishFailure(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	size := resumeSize
	content := resumeContent(size)

	// The finish fails hard (500 on every retry of the first
	// attempt) without committing: the attempt fails, the
	// session stays with all parts done.
	fs.failFinishCalls = 4
	if _, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatalf("attempt 1: expected an error (finish failed), got success")
	}
	s, err := db.LoadSession("mnt-test", "big.bin", size)
	if err != nil || s == nil {
		t.Fatalf("LoadSession: %v, session=%v (the failed session must be kept)", err, s)
	}
	if got := s.DoneBytes(); got != size {
		t.Fatalf("DoneBytes: got %d, want %d (all parts uploaded)", got, size)
	}
	if _, ok := fs.files["/big.bin"]; ok {
		t.Fatalf("file must not be committed after the failed finish")
	}

	// Attempt 2: all bytes are up, so Stat runs before finish,
	// finds nothing committed, and the finish goes through —
	// exactly one more finish call.
	before := fs.finishCalls
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if node.Size != size {
		t.Fatalf("node.Size: got %d, want %d", node.Size, size)
	}
	if fs.finishCalls-before != 1 {
		t.Fatalf("attempt 2 made %d finish calls, want 1", fs.finishCalls-before)
	}
	if got := readBack(t, p, "big.bin"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch (%d bytes)", len(got))
	}
}

func TestDropboxResumeState(t *testing.T) {
	fs := newMockFS()
	p, srv, _ := newResumableTestProvider(t, fs)
	defer srv.Close()
	if got, err := p.ResumeState(t.Context(), "nope.bin", 12345); err != nil || got != 0 {
		t.Fatalf("ResumeState (unknown): got (%d, %v), want (0, nil)", got, err)
	}
	size := resumeSize
	content := resumeContent(size)
	src := &failReadAt{r: bytes.NewReader(content), failAt: chunkSize}
	_, _ = p.UploadResumable(t.Context(), "big.bin", src, size)
	if got, err := p.ResumeState(t.Context(), "big.bin", size); err != nil || got != chunkSize {
		t.Fatalf("ResumeState (1 part): got (%d, %v), want (%d, nil)", got, err, chunkSize)
	}
}

func TestDropboxUploadResumableSmallFile(t *testing.T) {
	fs := newMockFS()
	p, srv, db := newResumableTestProvider(t, fs)
	defer srv.Close()
	content := []byte("small file, no session")
	node, err := p.UploadResumable(t.Context(), "small.txt", bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("UploadResumable (small): %v", err)
	}
	if node.Size != int64(len(content)) {
		t.Fatalf("node.Size: got %d, want %d", node.Size, len(content))
	}
	// No session was persisted: small files never enter the
	// session path.
	if s, err := db.LoadSession("mnt-test", "small.txt", int64(len(content))); err != nil {
		t.Fatalf("LoadSession: %v", err)
	} else if s != nil {
		t.Fatalf("LoadSession: a session row exists for a small file")
	}
	if got := readBack(t, p, "small.txt"); !bytes.Equal(got, content) {
		t.Fatalf("round-trip content mismatch")
	}
}

func TestDropboxUploadResumableNoStore(t *testing.T) {
	p, srv := newTestProvider(t) // no MountID, no ResumeStore
	defer srv.Close()
	// Without a store the resumable path falls back to plain
	// Upload: the same file, interrupted, fails with no session
	// kept anywhere. size -1 forces the session path even for
	// a small body.
	if _, ok := any(p).(storage.ResumableUploader); !ok {
		t.Fatal("dropbox provider must implement storage.ResumableUploader")
	}
	if !p.Caps().SupportsResumableUpload {
		t.Fatal("dropbox Caps must advertise SupportsResumableUpload (it implements ResumableUploader)")
	}
	data := bytes.Repeat([]byte("x"), 100)
	node, err := p.UploadResumable(t.Context(), "big.bin", bytes.NewReader(data), -1)
	if err != nil {
		t.Fatalf("UploadResumable (no store): %v", err)
	}
	if node.Size != int64(len(data)) {
		t.Fatalf("node.Size: got %d, want %d", node.Size, len(data))
	}
}
