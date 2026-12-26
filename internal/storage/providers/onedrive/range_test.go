// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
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

func seedRangeFile(m *mockGraph) {
	m.addItem("big.bin", "root", false, rangeContent())
}

// TestOpenReadRange pins the ranged download through the
// downloadUrl: one GET carrying exactly "bytes=10-29", answered
// 206, returns exactly content[10:30] — no byte before or after.
func TestOpenReadRange(t *testing.T) {
	p, m := newTestProvider(t, seedRangeFile)
	content := rangeContent()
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
		t.Fatalf("OpenReadRange(10, 20): got %d bytes, want content[10:30]", len(data))
	}
	if got := m.lastRange; got != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", got, "bytes=10-29")
	}
}

// TestOpenReadRangeTruncatesAtEOF pins the contract's truncation
// rule: a range running past the end of the file returns the
// tail only, with no error.
func TestOpenReadRangeTruncatesAtEOF(t *testing.T) {
	p, m := newTestProvider(t, seedRangeFile)
	content := rangeContent()
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 90, 50)
	if err != nil {
		t.Fatalf("OpenReadRange: %v", err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(data, content[90:100]) {
		t.Fatalf("OpenReadRange(90, 50): got %d bytes, want the 10-byte tail", len(data))
	}
	if got := m.lastRange; got != "bytes=90-99" {
		t.Fatalf("Range header: got %q, want %q (clamped to EOF)", got, "bytes=90-99")
	}
}

// TestOpenReadRangeBounds pins the contract's error cases: a
// negative offset, a zero length, and an offset at/past the end
// of the file are all errors, and none of them issues a download.
func TestOpenReadRangeBounds(t *testing.T) {
	p, m := newTestProvider(t, seedRangeFile)
	ctx := context.Background()
	for _, tc := range []struct{ offset, length int64 }{
		{-1, 10}, {0, 0}, {0, -5}, {100, 1}, {101, 1},
	} {
		if _, err := p.OpenReadRange(ctx, "big.bin", tc.offset, tc.length); err == nil {
			t.Fatalf("OpenReadRange(%d, %d): want an error", tc.offset, tc.length)
		}
	}
	if m.lastRange != "" {
		t.Fatalf("out-of-bounds ranges must not download, but a Range header %q was sent", m.lastRange)
	}
}

// TestOpenReadRangeServerIgnoresRange pins the never-misaligned
// rule: when the server answers 200 with the whole file instead
// of 206, OpenReadRange returns an error and no byte of the
// wrong slice leaks out.
func TestOpenReadRangeServerIgnoresRange(t *testing.T) {
	p, m := newTestProvider(t, func(m *mockGraph) {
		seedRangeFile(m)
		m.ignoreRange = true
	})
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 10, 20)
	if err == nil {
		data, _ := io.ReadAll(rc)
		rc.Close()
		t.Fatalf("OpenReadRange with a 200 answer: want an error, got %d bytes", len(data))
	}
	if rc != nil {
		t.Fatal("OpenReadRange on error must return a nil body")
	}
	if got := m.lastRange; got != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q (the header must still be sent)", got, "bytes=10-29")
	}
}

// TestOpenReadRangeContentFallback pins the downloadUrl-less
// path: when the item carries no download URL, the range goes to
// the Graph .../content endpoint instead — same header, same
// slice. A downloadUrl is short-lived, so the driver must fetch
// it fresh per call and never cache it; this test proves the
// fallback works when there is nothing to cache.
func TestOpenReadRangeContentFallback(t *testing.T) {
	p, m := newTestProvider(t, func(m *mockGraph) {
		seedRangeFile(m)
		m.noDownloadURL = true
	})
	content := rangeContent()
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 40, 15)
	if err != nil {
		t.Fatalf("OpenReadRange: %v", err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(data, content[40:55]) {
		t.Fatalf("OpenReadRange(40, 15) via /content: got %d bytes, want content[40:55]", len(data))
	}
	if got := m.lastRange; got != "bytes=40-54" {
		t.Fatalf("Range header: got %q, want %q", got, "bytes=40-54")
	}
}

// Repeated ranged reads within the cache TTL must not refetch
// the Graph item (players probe many ranges; a Graph GET per
// probe — 429 waits 60s — made playback start minutes late).
func TestDownloadItemCacheHitSkipsGraph(t *testing.T) {
	p, _ := newTestProvider(t, seedRangeFile)
	p.dlCache = map[string]dlCacheEntry{
		"/big.bin": {
			item:    driveItem{ID: "1", Size: 100, DownloadURL: "http://127.0.0.1.invalid/dl"},
			expires: time.Now().Add(time.Minute),
		},
	}
	it, err := p.downloadItem(context.Background(), "OpenReadRange", "big.bin")
	if err != nil {
		t.Fatalf("downloadItem cached: %v", err)
	}
	if it.DownloadURL != "http://127.0.0.1.invalid/dl" {
		t.Fatalf("cached item = %+v", it)
	}
	p.evictDownloadItem("big.bin")
	if _, ok := p.dlCache["/big.bin"]; ok {
		t.Fatal("evictDownloadItem left the entry")
	}
	// Expired entries are not served.
	p.dlCache["/big.bin"] = dlCacheEntry{
		item:    driveItem{ID: "1", Size: 100, DownloadURL: "http://127.0.0.1.invalid/dl"},
		expires: time.Now().Add(-time.Minute),
	}
	it, err = p.downloadItem(context.Background(), "OpenReadRange", "big.bin")
	if err != nil {
		t.Fatalf("downloadItem after expiry: %v", err)
	}
	if it.DownloadURL == "http://127.0.0.1.invalid/dl" {
		t.Fatal("expired cache entry was served")
	}
}
