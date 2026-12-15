// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// v0.72.56: upload preserves the source mtime as metadata
// modifiedTime — in the multipart metadata part and in the
// resumable-session metadata, on create and update alike —
// and node() reads modifiedTime back as ModTime (the mock
// otherwise reports 2026-11-24, so a preserved 2020 time can
// only have come from the metadata).

var (
	srcModTime     = time.Date(2020, 3, 4, 5, 6, 7, 123456789, time.UTC)
	srcModTimeWire = "2020-03-04T05:06:07Z" // UTC, second precision
)

func modTimeCtx() context.Context {
	return storage.WithUploadModTime(context.Background(), srcModTime)
}

func newModTimeProvider(t *testing.T) (*Provider, *mockDrive) {
	t.Helper()
	md := newMockDrive()
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, md
}

func TestUploadPreservesModTime(t *testing.T) {
	p, md := newModTimeProvider(t)
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	ctx := modTimeCtx()

	// Small file, create: multipart metadata carries modifiedTime.
	node, err := p.Upload(ctx, "small.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload small: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("small node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(md.uploadModified) != 1 || md.uploadModified[0] != srcModTimeWire {
		t.Fatalf("uploadModified=%v, want [%s]", md.uploadModified, srcModTimeWire)
	}
	if len(md.patchModified) != 0 {
		t.Fatalf("patchModified=%v, want none (metadata already stamped)", md.patchModified)
	}
	st, err := p.Stat(context.Background(), "small.txt")
	if err != nil {
		t.Fatalf("Stat small: %v", err)
	}
	if got := st.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("Stat ModTime=%s, want preserved %s", got, srcModTimeWire)
	}

	// Overwrite the same name: the update metadata carries it too.
	later := time.Date(2021, 6, 7, 8, 9, 10, 0, time.UTC)
	node, err = p.Upload(storage.WithUploadModTime(context.Background(), later),
		"small.txt", bytes.NewReader([]byte("hello")), 5)
	if err != nil {
		t.Fatalf("Upload overwrite: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != "2021-06-07T08:09:10Z" {
		t.Fatalf("overwrite node ModTime=%s, want 2021-06-07T08:09:10Z", got)
	}
	if len(md.uploadModified) != 2 || md.uploadModified[1] != "2021-06-07T08:09:10Z" {
		t.Fatalf("uploadModified=%v, want second entry 2021-06-07T08:09:10Z", md.uploadModified)
	}

	// Resumable session (size -1 forces it): the session
	// metadata carries modifiedTime.
	node, err = p.Upload(ctx, "big.bin", bytes.NewReader(bytes.Repeat([]byte("y"), 100)), -1)
	if err != nil {
		t.Fatalf("Upload resumable: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("resumable node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(md.uploadModified) != 3 || md.uploadModified[2] != srcModTimeWire {
		t.Fatalf("uploadModified=%v, want third entry %s", md.uploadModified, srcModTimeWire)
	}
	if len(md.patchModified) != 0 {
		t.Fatalf("patchModified=%v, want none", md.patchModified)
	}

	// No mtime in ctx: metadata carries none, exactly as before.
	node, err = p.Upload(context.Background(), "plain.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != "2026-11-24T00:00:00Z" {
		t.Fatalf("plain node ModTime=%s, want mock server time 2026-11-24T00:00:00Z", got)
	}
	if len(md.uploadModified) != 4 || md.uploadModified[3] != "" {
		t.Fatalf("uploadModified=%v, want fourth entry \"\" (no mtime)", md.uploadModified)
	}
}

func TestUploadResumablePreservesModTime(t *testing.T) {
	mock := newMockDrive()
	p, _, _ := newResumableTestProvider(t, mock)
	size := int64(chunkSize + 100)
	content := bigDriveContent(size)
	node, err := p.UploadResumable(modTimeCtx(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(mock.uploadModified) != 1 || mock.uploadModified[0] != srcModTimeWire {
		t.Fatalf("uploadModified=%v, want [%s] (session metadata)", mock.uploadModified, srcModTimeWire)
	}
	if len(mock.patchModified) != 0 {
		t.Fatalf("patchModified=%v, want none (session metadata already stamped)", mock.patchModified)
	}
}

// A session created without the mtime (an earlier attempt, or
// one persisted before v0.72.56) completes with the server
// time; the finishing attempt must PATCH modifiedTime on.
func TestUploadResumableStampsResumedSession(t *testing.T) {
	mock := newMockDrive()
	p, _, _ := newResumableTestProvider(t, mock)
	size := int64(2*chunkSize + 100)
	content := bigDriveContent(size)

	mock.failDataPUTsAfter = 1
	if _, err := p.UploadResumable(context.Background(), "big.bin", bytes.NewReader(content), size); err == nil {
		t.Fatal("attempt 1: expected an error (interrupted), got success")
	}
	mock.failDataPUTsAfter = 0
	node, err := p.UploadResumable(modTimeCtx(), "big.bin", bytes.NewReader(content), size)
	if err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(mock.uploadModified) != 1 || mock.uploadModified[0] != "" {
		t.Fatalf("uploadModified=%v, want [\"\"] (session created without mtime)", mock.uploadModified)
	}
	if len(mock.patchModified) != 1 || mock.patchModified[0] != srcModTimeWire {
		t.Fatalf("patchModified=%v, want [%s] (resumed session stamped at finish)", mock.patchModified, srcModTimeWire)
	}
	st, err := p.Stat(context.Background(), "big.bin")
	if err != nil {
		t.Fatalf("Stat big: %v", err)
	}
	if got := st.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("Stat ModTime=%s, want preserved %s", got, srcModTimeWire)
	}
}
