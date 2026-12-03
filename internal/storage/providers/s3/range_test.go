// SPDX-License-Identifier: MPL-2.0
package s3

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"testing"
	"time"
)

// rangeContent is the deterministic 100-byte object the range
// tests read slices of: byte i holds value i, so any slice is
// trivially recognisable.
func rangeContent() []byte {
	c := make([]byte, 100)
	for i := range c {
		c[i] = byte(i)
	}
	return c
}

func newRangeTestProvider(t *testing.T) (*Provider, *fakeS3) {
	t.Helper()
	fake := newFakeS3()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p := newTestS3Provider(t, srv.URL)
	fake.objects["big.bin"] = rangeContent()
	fake.mtimes["big.bin"] = time.Now().UTC()
	return p, fake
}

// TestOpenReadRange pins the ranged download: one GetObject
// carrying exactly "bytes=10-29", answered 206, returns exactly
// content[10:30] — no byte before or after.
func TestOpenReadRange(t *testing.T) {
	p, fake := newRangeTestProvider(t)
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
	fake.mu.Lock()
	got := fake.lastRange
	fake.mu.Unlock()
	if got != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q", got, "bytes=10-29")
	}
}

// TestOpenReadRangeTruncatesAtEOF pins the contract's truncation
// rule: a range running past the end of the object returns the
// tail only, with no error.
func TestOpenReadRangeTruncatesAtEOF(t *testing.T) {
	p, fake := newRangeTestProvider(t)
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
	fake.mu.Lock()
	got := fake.lastRange
	fake.mu.Unlock()
	if got != "bytes=90-99" {
		t.Fatalf("Range header: got %q, want %q (clamped to EOF)", got, "bytes=90-99")
	}
}

// TestOpenReadRangeBounds pins the contract's error cases: a
// negative offset, a zero length, and an offset at/past the end
// of the object are all errors, and none of them issues a
// GetObject.
func TestOpenReadRangeBounds(t *testing.T) {
	p, fake := newRangeTestProvider(t)
	ctx := context.Background()
	for _, tc := range []struct{ offset, length int64 }{
		{-1, 10}, {0, 0}, {0, -5}, {100, 1}, {101, 1},
	} {
		if _, err := p.OpenReadRange(ctx, "big.bin", tc.offset, tc.length); err == nil {
			t.Fatalf("OpenReadRange(%d, %d): want an error", tc.offset, tc.length)
		}
	}
	fake.mu.Lock()
	got := fake.lastRange
	fake.mu.Unlock()
	if got != "" {
		t.Fatalf("out-of-bounds ranges must not GetObject, but a Range header %q was sent", got)
	}
}

// TestOpenReadRangeServerIgnoresRange pins the never-misaligned
// rule: when the server answers 200 with the whole object
// instead of 206, OpenReadRange returns an error and no byte of
// the wrong slice leaks out.
func TestOpenReadRangeServerIgnoresRange(t *testing.T) {
	p, fake := newRangeTestProvider(t)
	fake.mu.Lock()
	fake.ignoreRange = true
	fake.mu.Unlock()
	rc, err := p.OpenReadRange(context.Background(), "big.bin", 10, 20)
	if err == nil {
		data, _ := io.ReadAll(rc)
		rc.Close()
		t.Fatalf("OpenReadRange with a 200 answer: want an error, got %d bytes", len(data))
	}
	if rc != nil {
		t.Fatal("OpenReadRange on error must return a nil body")
	}
	fake.mu.Lock()
	got := fake.lastRange
	fake.mu.Unlock()
	if got != "bytes=10-29" {
		t.Fatalf("Range header: got %q, want %q (the header must still be sent)", got, "bytes=10-29")
	}
}

// TestOpenReadRangeMissingObject pins that a ranged read of a
// missing key fails at the HeadObject step, before any GetObject
// is attempted.
func TestOpenReadRangeMissingObject(t *testing.T) {
	p, fake := newRangeTestProvider(t)
	if _, err := p.OpenReadRange(context.Background(), "nope.bin", 0, 10); err == nil {
		t.Fatal("OpenReadRange on a missing object: want an error")
	}
	fake.mu.Lock()
	got := fake.lastRange
	fake.mu.Unlock()
	if got != "" {
		t.Fatalf("a missing object must not GetObject, but a Range header %q was sent", got)
	}
}
