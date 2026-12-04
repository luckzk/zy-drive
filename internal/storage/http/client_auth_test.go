// SPDX-License-Identifier: MPL-2.0
package http

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/netproxy"
)

// TestClientRetriesNilBodyGetAfter401 (2026-12-04, Drive Quota/List
// live root cause): a GET built with a nil body has no GetBody —
// there is no body to replay — so a 401 refresh must still retry
// it. Before the fix the shared client answered every such retry
// with "http: request body is not replayable, cannot retry"
// (client.go replay), which is exactly what the user's Drive
// Quota and List calls reported.
func TestClientRetriesNilBodyGetAfter401(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := NewWithProxy(&DefaultPolicy, netproxy.Config{Mode: netproxy.ModeDirect})
	c.OnAuthExpired = func(ctx context.Context) error { return nil }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := c.Do(t.Context(), req)
	if err != nil {
		t.Fatalf("Do after 401 refresh: %v (want the retry to succeed — a nil body has nothing to replay)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Do status: got %d, want 200", resp.StatusCode)
	}
	if calls != 2 {
		t.Fatalf("server calls: got %d, want 2 (original + one retry)", calls)
	}
}

// TestClientStillRejectsNonReplayableStreamBody: the nil-body
// exemption above must not silently drop a real body — a POST
// whose body is a one-shot stream (no GetBody) still cannot be
// retried, and the client must say so instead of replaying an
// empty body.
type oneShotReader struct {
	data []byte
	done bool
}

func (r *oneShotReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(p, r.data), nil
}

func TestClientStillRejectsNonReplayableStreamBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := NewWithProxy(&DefaultPolicy, netproxy.Config{Mode: netproxy.ModeDirect})
	c.OnAuthExpired = func(ctx context.Context) error { return nil }
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL,
		&oneShotReader{data: []byte(`{"a":1}`)})
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	_, err = c.Do(t.Context(), req)
	if err == nil || !strings.Contains(err.Error(), "not replayable") {
		t.Fatalf("Do with a one-shot body: got err %v, want a 'not replayable' error", err)
	}
}
