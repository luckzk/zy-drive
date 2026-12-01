// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestAddAgentDefaultsZeroTimes: the 2026-12-01 bug — the Settings
// "add Agent" form built a new Agent with createdAt/updatedAt as
// empty strings, and the mygo JSON binding refuses "" for time.Time,
// so saving died before reaching the DB. The frontend now sends
// ISO timestamps, and AddAgent also defaults zero times itself, so
// no caller can store a year-1 timestamp again.
func TestAddAgentDefaultsZeroTimes(t *testing.T) {
	a := newTestApp(t)
	before := time.Now().UTC().Add(-time.Minute)
	ag := &domain.Agent{ID: "ag-1", Name: "凤凰城amd-1", Address: "https://agent.myahs.org/"}
	if err := a.AddAgent(ag); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	if ag.CreatedAt.IsZero() || ag.UpdatedAt.IsZero() {
		t.Fatalf("AddAgent must default zero times, got createdAt=%v updatedAt=%v", ag.CreatedAt, ag.UpdatedAt)
	}
	if ag.CreatedAt.Before(before) || ag.UpdatedAt.Before(before) {
		t.Fatalf("defaulted times must be ~now, got createdAt=%v updatedAt=%v", ag.CreatedAt, ag.UpdatedAt)
	}
	// Round-trip through SQLite: read back and the timestamps must
	// still be legal, recent ISO times — never "" or year 1.
	listed, err := a.DB.ListAgents()
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("want 1 agent, got %d", len(listed))
	}
	back := listed[0]
	if back.CreatedAt.IsZero() || back.UpdatedAt.IsZero() {
		t.Fatalf("round-trip lost timestamps: %+v", back)
	}
	raw, err := json.Marshal(back)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, k := range []string{"createdAt", "updatedAt"} {
		s, _ := decoded[k].(string)
		if s == "" {
			t.Fatalf("%s marshalled to empty string", k)
		}
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			t.Fatalf("%s is not a legal ISO timestamp: %q (%v)", k, s, err)
		}
	}
}

// TestAgentJSONEmptyTimeRejected: pins the exact failure the user
// hit — a "" createdAt/updatedAt cannot unmarshal into time.Time,
// so the desktop must never send empty strings (it now sends
// new Date().toISOString()). ISO strings must unmarshal cleanly.
func TestAgentJSONEmptyTimeRejected(t *testing.T) {
	var ag domain.Agent
	if err := json.Unmarshal([]byte(`{"id":"ag-1","name":"x","address":"h:1","online":false,"jobsRunning":0,"default":false,"createdAt":"","updatedAt":""}`), &ag); err == nil {
		t.Fatal("empty createdAt/updatedAt must fail to unmarshal into time.Time")
	}
	if err := json.Unmarshal([]byte(`{"id":"ag-1","name":"x","address":"h:1","online":false,"jobsRunning":0,"default":false,"createdAt":"2026-12-01T09:38:00.000Z","updatedAt":"2026-12-01T09:38:00.000Z"}`), &ag); err != nil {
		t.Fatalf("ISO timestamps must unmarshal: %v", err)
	}
	if ag.CreatedAt.IsZero() || ag.UpdatedAt.IsZero() {
		t.Fatal("ISO timestamps unmarshalled to zero time")
	}
}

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
