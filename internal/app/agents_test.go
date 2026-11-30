// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestHumanTestErrorDefaultIsGeneric: an Agent test failure that
// matches no known dial pattern must not echo the raw error on
// the UI — the default is a generic retry prompt, the raw cause
// goes to the log at the TestAgent call site.
func TestHumanTestErrorDefaultIsGeneric(t *testing.T) {
	got := humanTestError(errors.New("server gave HTTP response to HTTPS client"))
	if !strings.Contains(got, "连接失败") {
		t.Fatalf("humanTestError default should say 连接失败, got %q", got)
	}
	if strings.Contains(got, "server gave") || strings.Contains(got, "HTTPS") {
		t.Fatalf("humanTestError default echoes raw text: %q", got)
	}
}

// TestAgentTestLogsRawError: TestAgent reports a plain-language
// message for an unrecognised failure while the backend log keeps
// the raw cause. An https:// URL pointed at a plain-http server
// produces exactly such a failure ("server gave HTTP response to
// HTTPS client").
func TestAgentTestLogsRawError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	a := newTestApp(t)
	addr := "https://" + strings.TrimPrefix(srv.URL, "http://")
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "测试 Agent", Address: addr}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	buf := captureLog(t)
	res, err := a.TestAgent(context.Background(), "ag-1")
	if err != nil {
		t.Fatalf("TestAgent: %v", err)
	}
	if res.Online {
		t.Fatal("TestAgent(https to http server): want offline")
	}
	if strings.Contains(res.Message, "server gave") || strings.Contains(res.Message, "HTTPS") {
		t.Fatalf("TestAgent message echoes raw text: %q", res.Message)
	}
	if !strings.Contains(res.Message, "连接失败") {
		t.Fatalf("TestAgent message should be the generic human text, got %q", res.Message)
	}
	if !strings.Contains(buf.String(), "server gave HTTP response to HTTPS client") {
		t.Fatalf("backend log must keep the raw agent-test error, got %q", buf.String())
	}
}
