// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage"
)

// preview_proxy_ranged_test.go — Phase 3 RangedReader wiring:
// a ranged request must reach the provider through OpenReadRange
// (no OpenRead, no discard) when the provider implements it, and
// must still serve the right bytes through the old OpenRead +
// discard path when it does not (or when the ranged read fails).

// rangeCall records one OpenReadRange call.
type rangeCall struct {
	offset, length int64
}

// countingReadCloser counts the bytes actually pulled through it.
type countingReadCloser struct {
	io.ReadCloser
	n *int64
}

func (c countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	*c.n += int64(n)
	return n, err
}

// countingProvider wraps memProvider and records how the proxy
// reads: OpenRead calls + bytes pulled through them, and
// OpenReadRange calls with their arguments. failRange, when set,
// makes OpenReadRange fail so the fallback path can be tested.
type countingProvider struct {
	*memProvider
	openReadCalls int
	openReadBytes int64
	rangeCalls    []rangeCall
	failRange     error
}

func (c *countingProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	c.openReadCalls++
	rc, err := c.memProvider.OpenRead(ctx, ref)
	if err != nil {
		return nil, err
	}
	return countingReadCloser{ReadCloser: rc, n: &c.openReadBytes}, nil
}

func (c *countingProvider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	data, ok := c.files[ref]
	if !ok {
		return nil, fmt.Errorf("counting: no such file %q", ref)
	}
	if offset < 0 || offset >= int64(len(data)) {
		return nil, fmt.Errorf("counting: offset %d out of range for size %d", offset, len(data))
	}
	c.rangeCalls = append(c.rangeCalls, rangeCall{offset, length})
	if c.failRange != nil {
		return nil, c.failRange
	}
	end := offset + length
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return io.NopCloser(bytes.NewReader(data[offset:end])), nil
}

var _ storage.Provider = (*countingProvider)(nil)
var _ storage.RangedReader = (*countingProvider)(nil)

func TestPreviewProxyRangedReaderNoDiscard(t *testing.T) {
	prov := &countingProvider{memProvider: newMemProvider()}
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	px := newPreviewProxy()
	tok, err := px.mint(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	get := func(rangeHdr string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/preview/"+tok, nil)
		if rangeHdr != "" {
			req.Header.Set("Range", rangeHdr)
		}
		rec := httptest.NewRecorder()
		px.ServeHTTP(rec, req)
		return rec
	}
	// Closed range in the middle: exactly those bytes, 206,
	// one ranged call, zero OpenRead calls (no discard path).
	rec := get("bytes=3-6")
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("closed range: status = %d, want 206", rec.Code)
	}
	if got := rec.Body.String(); got != "3456" {
		t.Fatalf("closed range: body = %q, want %q", got, "3456")
	}
	if prov.openReadCalls != 0 {
		t.Fatalf("closed range: OpenRead called %d times, want 0 (must not discard)", prov.openReadCalls)
	}
	if len(prov.rangeCalls) != 1 || prov.rangeCalls[0] != (rangeCall{3, 4}) {
		t.Fatalf("closed range: rangeCalls = %v, want [{3 4}]", prov.rangeCalls)
	}
	// Open-ended range: to EOF.
	rec = get("bytes=7-")
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("open range: status = %d, want 206", rec.Code)
	}
	if got := rec.Body.String(); got != "789" {
		t.Fatalf("open range: body = %q, want %q", got, "789")
	}
	if prov.openReadCalls != 0 {
		t.Fatalf("open range: OpenRead called %d times, want 0", prov.openReadCalls)
	}
	if len(prov.rangeCalls) != 2 || prov.rangeCalls[1] != (rangeCall{7, 3}) {
		t.Fatalf("open range: rangeCalls = %v, want [{3 4} {7 3}]", prov.rangeCalls)
	}
	// Full (non-ranged) request: OpenRead once, no ranged call.
	rec = get("")
	if rec.Code != http.StatusOK {
		t.Fatalf("full: status = %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "0123456789" {
		t.Fatalf("full: body = %q, want %q", got, "0123456789")
	}
	if prov.openReadCalls != 1 {
		t.Fatalf("full: OpenRead called %d times, want 1", prov.openReadCalls)
	}
	if len(prov.rangeCalls) != 2 {
		t.Fatalf("full: rangeCalls = %v, want no new ranged call", prov.rangeCalls)
	}
}

func TestPreviewProxyNoRangedReaderFallsBackToDiscard(t *testing.T) {
	// Plain memProvider: no RangedReader, so the proxy must fall
	// back to OpenRead + discard and still serve the right bytes.
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	px := newPreviewProxy()
	tok, err := px.mint(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/preview/"+tok, nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	px.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if got := rec.Body.String(); got != "2345" {
		t.Fatalf("body = %q, want %q", got, "2345")
	}
	if prov.opens != 1 {
		t.Fatalf("OpenRead called %d times, want 1 (discard path)", prov.opens)
	}
}

func TestPreviewProxyRangedReadErrorFallsBackToDiscard(t *testing.T) {
	prov := &countingProvider{memProvider: newMemProvider(), failRange: errors.New("boom")}
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	px := newPreviewProxy()
	tok, err := px.mint(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/preview/"+tok, nil)
	req.Header.Set("Range", "bytes=2-5")
	rec := httptest.NewRecorder()
	px.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if got := rec.Body.String(); got != "2345" {
		t.Fatalf("body = %q, want %q", got, "2345")
	}
	if len(prov.rangeCalls) != 1 || prov.rangeCalls[0] != (rangeCall{2, 4}) {
		t.Fatalf("rangeCalls = %v, want one attempt [{2 4}]", prov.rangeCalls)
	}
	if prov.openReadCalls != 1 {
		t.Fatalf("OpenRead called %d times, want 1 (fallback after ranged failure)", prov.openReadCalls)
	}
	// The discard path must not have pulled the prefix through
	// the limiter-counted stream — but it did pull it through
	// OpenRead itself: 2 discarded + 4 served = 6 bytes read.
	if prov.openReadBytes != 6 {
		t.Fatalf("bytes pulled through OpenRead = %d, want 6 (2 discarded + 4 served)", prov.openReadBytes)
	}
}
