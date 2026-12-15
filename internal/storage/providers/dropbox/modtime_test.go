// SPDX-License-Identifier: MPL-2.0
package dropbox

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// v0.72.56: upload preserves the source mtime as
// client_modified — in the single-call upload argument and
// in the upload-session finish commit info — and node()
// reads client_modified back as ModTime in preference to
// server_modified (the mock reports the latter as
// 2026-11-24, so a preserved 2020 time can only have come
// from client_modified).

var (
	srcModTime     = time.Date(2020, 3, 4, 5, 6, 7, 123456789, time.UTC)
	srcModTimeWire = "2020-03-04T05:06:07Z" // UTC, second precision
)

func modTimeCtx() context.Context {
	return storage.WithUploadModTime(context.Background(), srcModTime)
}

func newModTimeProvider(t *testing.T) (*Provider, *mockFS) {
	t.Helper()
	fs := newMockFS()
	srv := httptest.NewServer(http.HandlerFunc(fs.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, fs
}

func TestUploadPreservesModTime(t *testing.T) {
	p, fs := newModTimeProvider(t)
	if !p.Caps().SupportsPreserveModTime {
		t.Fatal("Caps must claim SupportsPreserveModTime")
	}
	ctx := modTimeCtx()

	// Small file: single-call upload argument carries client_modified.
	node, err := p.Upload(ctx, "small.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload small: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("small node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(fs.uploadClientModified) != 1 || fs.uploadClientModified[0] != srcModTimeWire {
		t.Fatalf("uploadClientModified=%v, want [%s]", fs.uploadClientModified, srcModTimeWire)
	}
	st, err := p.Stat(context.Background(), "small.txt")
	if err != nil {
		t.Fatalf("Stat small: %v", err)
	}
	if got := st.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("Stat ModTime=%s, want preserved %s", got, srcModTimeWire)
	}

	// Session path (size -1 forces it): the finish commit
	// info carries client_modified.
	node, err = p.Upload(ctx, "big.bin", bytes.NewReader(bytes.Repeat([]byte("x"), 100)), -1)
	if err != nil {
		t.Fatalf("Upload session: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("session node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(fs.finishClientModified) != 1 || fs.finishClientModified[0] != srcModTimeWire {
		t.Fatalf("finishClientModified=%v, want [%s]", fs.finishClientModified, srcModTimeWire)
	}

	// No mtime in ctx: neither request carries the field, and
	// ModTime is the entry's client_modified as reported
	// (mock default 2026-11-20), never server_modified.
	node, err = p.Upload(context.Background(), "plain.txt", bytes.NewReader([]byte("hi")), 2)
	if err != nil {
		t.Fatalf("Upload plain: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != "2026-11-20T00:00:00Z" {
		t.Fatalf("plain node ModTime=%s, want client_modified 2026-11-20T00:00:00Z", got)
	}
	if len(fs.uploadClientModified) != 2 || fs.uploadClientModified[1] != "" {
		t.Fatalf("uploadClientModified=%v, want second entry \"\" (no mtime)", fs.uploadClientModified)
	}
	if _, err := p.Upload(context.Background(), "plainbig.bin", bytes.NewReader(bytes.Repeat([]byte("x"), 100)), -1); err != nil {
		t.Fatalf("Upload plain session: %v", err)
	}
	if len(fs.finishClientModified) != 2 || fs.finishClientModified[1] != "" {
		t.Fatalf("finishClientModified=%v, want second entry \"\" (no mtime)", fs.finishClientModified)
	}
}

func TestUploadResumablePreservesModTime(t *testing.T) {
	fs := newMockFS()
	p, _, _ := newResumableTestProvider(t, fs)
	content := resumeContent(resumeSize)
	node, err := p.UploadResumable(modTimeCtx(), "big.bin", bytes.NewReader(content), resumeSize)
	if err != nil {
		t.Fatalf("UploadResumable: %v", err)
	}
	if got := node.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("node ModTime=%s, want %s", got, srcModTimeWire)
	}
	if len(fs.finishClientModified) != 1 || fs.finishClientModified[0] != srcModTimeWire {
		t.Fatalf("finishClientModified=%v, want [%s] (commit info)", fs.finishClientModified, srcModTimeWire)
	}
	st, err := p.Stat(context.Background(), "big.bin")
	if err != nil {
		t.Fatalf("Stat big: %v", err)
	}
	if got := st.ModTime.Format(time.RFC3339); got != srcModTimeWire {
		t.Fatalf("Stat ModTime=%s, want preserved %s", got, srcModTimeWire)
	}
}
