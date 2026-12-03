// SPDX-License-Identifier: MPL-2.0
package app

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// preview_proxy_test.go — playback tokens (v0.60.0): the
// 24-hour TTL, sliding renewal, revoke, and the guarantee that
// preview tokens never slide and the two kinds never interfere.

// TestPlaybackTokenTTLAndSlidingRenewal mints a playback token,
// proves it lives far past the 10-minute preview window, and
// proves each successful lookup pushes the expiry forward.
func TestPlaybackTokenTTLAndSlidingRenewal(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	tok, err := p.mintPlayback(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mintPlayback: %v", err)
	}
	p.mu.Lock()
	got := p.tokens[tok]
	p.mu.Unlock()
	if got == nil {
		t.Fatalf("token not stored")
	}
	if got.kind != "playback" {
		t.Fatalf("kind = %q, want playback", got.kind)
	}
	ttl := time.Until(got.expires)
	if ttl < 23*time.Hour || ttl > 24*time.Hour {
		t.Fatalf("playback TTL = %v, want ~24h", ttl)
	}
	// Sliding renewal: move the expiry to 1 minute from now,
	// look the token up, and check it jumped to ~10 minutes.
	p.mu.Lock()
	p.tokens[tok].expires = time.Now().Add(time.Minute)
	p.mu.Unlock()
	if _, ok := p.lookup(tok); !ok {
		t.Fatalf("lookup of a live playback token failed")
	}
	p.mu.Lock()
	after := p.tokens[tok].expires
	p.mu.Unlock()
	left := time.Until(after)
	if left < 9*time.Minute || left > 10*time.Minute {
		t.Fatalf("after lookup, token lives %v, want ~10m (slid forward)", left)
	}
	// A second lookup slides it again from now.
	time.Sleep(1100 * time.Millisecond)
	if _, ok := p.lookup(tok); !ok {
		t.Fatalf("second lookup failed")
	}
	p.mu.Lock()
	after2 := p.tokens[tok].expires
	p.mu.Unlock()
	if !after2.After(after) {
		t.Fatalf("second lookup did not slide the expiry forward (%v -> %v)", after, after2)
	}
}

// TestPreviewTokenDoesNotSlide proves the preview behaviour is
// unchanged: a 10-minute TTL, and lookups do NOT extend it.
func TestPreviewTokenDoesNotSlide(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("pic.png", []byte("0123456789"), time.Now())
	tok, err := p.mint(prov, nil, "pic.png", 10, "image/png")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	p.mu.Lock()
	before := p.tokens[tok].expires
	p.mu.Unlock()
	if ttl := time.Until(before); ttl < 9*time.Minute || ttl > 10*time.Minute {
		t.Fatalf("preview TTL = %v, want ~10m", ttl)
	}
	if _, ok := p.lookup(tok); !ok {
		t.Fatalf("lookup failed")
	}
	p.mu.Lock()
	after := p.tokens[tok].expires
	p.mu.Unlock()
	if !after.Equal(before) {
		t.Fatalf("preview lookup moved the expiry (%v -> %v), want it fixed", before, after)
	}
}

// TestPlaybackTokenRevokeAnd410 mints a playback token, serves
// one ranged request through it, revokes it, and proves the
// next request is 410 Gone.
func TestPlaybackTokenRevokeAnd410(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	tok, err := p.mintPlayback(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mintPlayback: %v", err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/preview/"+tok, nil)
	req.Header.Set("Range", "bytes=2-5")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("before revoke: status = %d, want 206", resp.StatusCode)
	}
	p.revoke(tok)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET after revoke: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusGone {
		t.Fatalf("after revoke: status = %d, want 410", resp2.StatusCode)
	}
	if _, ok := p.lookup(tok); ok {
		t.Fatalf("lookup after revoke still succeeds")
	}
}

// TestPreviewAndPlaybackTokensIndependent proves the two kinds
// never interfere: revoking one leaves the other working, for
// the same file.
func TestPreviewAndPlaybackTokensIndependent(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	previewTok, err := p.mint(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	playTok, err := p.mintPlayback(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mintPlayback: %v", err)
	}
	if previewTok == playTok {
		t.Fatalf("tokens collide: %q", previewTok)
	}
	p.revoke(playTok)
	if _, ok := p.lookup(previewTok); !ok {
		t.Fatalf("revoking the playback token killed the preview token")
	}
	if _, ok := p.lookup(playTok); ok {
		t.Fatalf("revoked playback token still looks up")
	}
	p.revoke(previewTok)
	if _, ok := p.lookup(previewTok); ok {
		t.Fatalf("revoked preview token still looks up")
	}
}

// TestPlaybackTokenExpiry proves an expired playback token is
// gone (a token whose 24h window passed answers 410, not a
// silent stream).
func TestPlaybackTokenExpiry(t *testing.T) {
	p := newPreviewProxy()
	prov := newMemProvider()
	prov.put("movie.mp4", []byte("0123456789"), time.Now())
	tok, err := p.mintPlayback(prov, nil, "movie.mp4", 10, "video/mp4")
	if err != nil {
		t.Fatalf("mintPlayback: %v", err)
	}
	p.mu.Lock()
	p.tokens[tok].expires = time.Now().Add(-time.Second)
	p.mu.Unlock()
	if _, ok := p.lookup(tok); ok {
		t.Fatalf("expired playback token still looks up")
	}
}
