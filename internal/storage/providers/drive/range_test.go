// SPDX-License-Identifier: MPL-2.0
package drive

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luckzk/zy-drive/internal/storage"
)

// rangeContent is the deterministic 100-byte file the range tests
// read slices of: byte i holds value i, so any slice is trivially
// recognisable.
func rangeContent() []byte {
	c := make([]byte, 100)
	for i := range c {
		c[i] = byte(i)
	}
	return c
}

func newRangeTestProvider(t *testing.T, content []byte) (*Provider, *mockDrive) {
	t.Helper()
	md := newMockDrive()
	md.files["f1"] = &mockFile{id: "f1", name: "big.bin", mime: "application/octet-stream",
		parent: "root", content: content, modified: "2026-11-24T00:00:00Z"}
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	return p, md
}

// TestOpenReadRange pins the ranged download: one alt=media GET
// carrying exactly "bytes=10-29", answered 206, returns exactly
// content[10:30] — no byte before or after.
func TestOpenReadRange(t *testing.T) {
	content := rangeContent()
	p, md := newRangeTestProvider(t, content)
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 10, 20)
	if err != nil {
		t.Fatalf("OpenReadRange: %v", err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(data, content[10:30]) {
		t.Fatalf("OpenReadRange(10, 20): got %d bytes %v, want content[10:30]", len(data), data[:min(8, len(data))])
	}
	if md.lastRange != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", md.lastRange, "bytes=10-29")
	}
}

// TestOpenReadRangeTruncatesAtEOF pins the contract's truncation
// rule: a range running past the end of the file returns the
// tail only, with no error.
func TestOpenReadRangeTruncatesAtEOF(t *testing.T) {
	content := rangeContent()
	p, md := newRangeTestProvider(t, content)
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 90, 50)
	if err != nil {
		t.Fatalf("OpenReadRange: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, content[90:100]) {
		t.Fatalf("OpenReadRange(90, 50): got %d bytes, want the 10-byte tail", len(data))
	}
	if md.lastRange != "bytes=90-99" {
		t.Fatalf("Range header: got %q, want %q (clamped to EOF)", md.lastRange, "bytes=90-99")
	}
}

// TestOpenReadRangeBounds pins the contract's error cases: a
// negative offset, a zero length, and an offset at/past the end
// of the file are all errors, and none of them issues a download.
func TestOpenReadRangeBounds(t *testing.T) {
	content := rangeContent()
	p, md := newRangeTestProvider(t, content)
	ctx := context.Background()
	for _, tc := range []struct{ offset, length int64 }{
		{-1, 10}, {0, 0}, {0, -5}, {100, 1}, {101, 1},
	} {
		if _, err := p.OpenReadRange(ctx, "big.bin", tc.offset, tc.length); err == nil {
			t.Fatalf("OpenReadRange(%d, %d): want an error", tc.offset, tc.length)
		}
	}
	if md.lastRange != "" {
		t.Fatalf("out-of-bounds ranges must not download, but a Range header %q was sent", md.lastRange)
	}
}

// TestOpenReadRangeServerIgnoresRange pins the never-misaligned
// rule: when the server answers 200 with the whole file instead
// of 206, OpenReadRange returns an error and no byte of the
// wrong slice leaks out.
func TestOpenReadRangeServerIgnoresRange(t *testing.T) {
	content := rangeContent()
	p, md := newRangeTestProvider(t, content)
	md.ignoreRange = true
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 10, 20)
	if err == nil {
		data, _ := io.ReadAll(rc)
		rc.Close()
		t.Fatalf("OpenReadRange with a 200 answer: want an error, got %d bytes", len(data))
	}
	if rc != nil {
		t.Fatal("OpenReadRange on error must return a nil body")
	}
	if md.lastRange != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q (the header must still be sent)", md.lastRange, "bytes=10-29")
	}
}

// TestOpenReadRangeGoogleNative pins the export refusal:
// Google-native files have no stable byte range (they are
// served by /export), so OpenReadRange errors and the proxy
// falls back to OpenRead+discard instead of guessing.
func TestOpenReadRangeGoogleNative(t *testing.T) {
	md := newMockDrive()
	md.files["doc1"] = &mockFile{id: "doc1", name: "doc", mime: "application/vnd.google-apps.document",
		parent: "root", content: []byte("x"), modified: "2026-11-24T00:00:00Z"}
	srv := httptest.NewServer(http.HandlerFunc(md.handler))
	t.Cleanup(srv.Close)
	p, err := newWithBases(storage.Config{Token: "test-token"}, srv.URL, srv.URL)
	if err != nil {
		t.Fatalf("newWithBases: %v", err)
	}
	if _, err := p.OpenReadRange(context.Background(), "doc", 0, 1); err == nil {
		t.Fatal("OpenReadRange on a Google-native file: want an error")
	}
	if md.lastRange != "" {
		t.Fatalf("a refused range must not download, but a Range header %q was sent", md.lastRange)
	}
}
