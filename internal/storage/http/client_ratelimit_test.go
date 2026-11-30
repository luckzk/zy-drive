// SPDX-License-Identifier: MPL-2.0
package http

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/netproxy"
)

// TestRateLimitWaitIsCapped (#15, S10): a server that answers
// "Retry-After: 3600" must not park the caller for an hour. The
// wait is capped at Max429Wait (default 60s); after the capped
// wait the retry runs, and a second 429 gives up as a rate-limited
// error — which is what marks the mount throttled for the session.
func TestRateLimitWaitIsCapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.MaxRetries = 0
	policy.Max429Retries = 1
	policy.Backoff429 = time.Millisecond
	policy.Max429Wait = 20 * time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	start := time.Now()
	_, err = c.Do(t.Context(), req)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("429 with Retry-After: 3600 took %v, want the capped wait (well under an hour)", elapsed)
	}
	if err == nil || !IsRateLimited(err) {
		t.Fatalf("429 give-up: err=%v, want a rate-limited error", err)
	}
}

// TestRateLimitRetryAfterCapLetsRetrySucceed is the other half of
// the cap: when the server 429s once and then recovers, the capped
// wait is still honoured and the retry succeeds — the cap only
// shortens the wait, it never skips the retry.
func TestRateLimitRetryAfterCapLetsRetrySucceed(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.MaxRetries = 0
	policy.Max429Retries = 1
	policy.Backoff429 = time.Millisecond
	policy.Max429Wait = 20 * time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	start := time.Now()
	resp, err := c.Do(t.Context(), req)
	if err != nil {
		t.Fatalf("Do after one capped 429 wait: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("one 429 + Retry-After: 3600 took %v, want the capped wait", elapsed)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (one 429 + one retry)", calls)
	}
}

// TestServiceUnavailableWithRetryAfterIsRateLimited (S10):
// OneDrive / Graph throttles with 503 + Retry-After. That is rate
// limiting, not a plain 5xx: the client waits the (capped)
// Retry-After and retries once, and a second 503 gives up as a
// rate-limited error.
func TestServiceUnavailableWithRetryAfterIsRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.MaxRetries = 0
	policy.Max429Retries = 1
	policy.Backoff429 = time.Millisecond
	policy.Max429Wait = 20 * time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	start := time.Now()
	_, err = c.Do(t.Context(), req)
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("503 + Retry-After: 3600 took %v, want the capped wait", elapsed)
	}
	if err == nil || !IsRateLimited(err) {
		t.Fatalf("503 + Retry-After give-up: err=%v, want a rate-limited error", err)
	}
	if got := err.Error(); !strings.Contains(got, "503") {
		t.Fatalf("503 give-up must name the status: %q", got)
	}
}

// TestServiceUnavailableWithoutRetryAfterIsPlainServerError: a 503
// with no Retry-After is an ordinary server error — it retries on
// the normal 5xx backoff and is NOT reported as rate limiting.
func TestServiceUnavailableWithoutRetryAfterIsPlainServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.MaxRetries = 1
	policy.Max429Retries = 1
	policy.BaseBackoff = time.Millisecond
	policy.MaxBackoff = time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, bytes.NewReader(nil))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	_, err = c.Do(t.Context(), req)
	if err == nil {
		t.Fatalf("persistent 503 must fail")
	}
	if IsRateLimited(err) {
		t.Fatalf("503 without Retry-After must not be rate limiting: %v", err)
	}
}
