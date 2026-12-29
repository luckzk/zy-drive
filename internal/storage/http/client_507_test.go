// SPDX-License-Identifier: MPL-2.0
package http

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/netproxy"
)

// Test507QuotaNotRetriedAndCodeKept (2026-12-29 图床真机):
// Graph 507 quotaLimitReached is a quota refusal — no retries,
// and the provider code survives into the error chain so the
// app layer can say 空间已满 instead of a generic retry.
func Test507QuotaNotRetriedAndCodeKept(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInsufficientStorage)
		_, _ = w.Write([]byte(`{"error":{"code":"quotaLimitReached","message":"Quota limit reached"}}`))
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.BaseBackoff = time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, bytes.NewReader([]byte("{}")))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	_, err = c.Do(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "507") ||
		!strings.Contains(err.Error(), "quotaLimitReached") {
		t.Fatalf("err = %v, want 507 with quotaLimitReached kept", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("507 was requested %d times, want exactly 1 (no retry)", got)
	}
}

// Test5xxCodeKept: other 5xx still retry, but the final error
// keeps the provider code too.
func Test5xxCodeKept(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"generalException"}}`))
	}))
	defer srv.Close()

	policy := DefaultPolicy
	policy.MaxRetries = 1
	policy.BaseBackoff = time.Millisecond
	c := NewWithProxy(&policy, netproxy.Config{Mode: netproxy.ModeDirect})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	_, err = c.Do(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "generalException") {
		t.Fatalf("err = %v, want provider code kept", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("500 requested %d times, want 2 (1 retry)", got)
	}
}
