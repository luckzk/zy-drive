// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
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

// TestLoadAgentsRestoresAfterRestart: the 2026-12-01 bug — the
// Agent list was write-only: AddAgent saved the row to SQLite
// but nothing read it back at startup, so the Settings page
// showed "还没有配置 Agent" after every restart even though the
// row was still in app.db (the user added 凤凰城amd-1 at 09:52,
// updated to v0.38.0, restarted, and it was gone while mounts
// and sync jobs survived). A fresh App on the same DB file must
// see the saved Agent — with Default/Online intact — after
// LoadAgents, without anyone re-adding it.
func TestLoadAgentsRestoresAfterRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a1 := newTestAppWithDB(t, dbPath)
	ag := &domain.Agent{ID: "ag-1", Name: "凤凰城amd-1", Address: "https://agent.myahs.org/", Online: true}
	if err := a1.AddAgent(ag); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	// Simulate a restart: close the first DB, build a fresh App
	// on the same file, restore.
	if err := a1.DB.Close(); err != nil {
		t.Fatalf("close first DB: %v", err)
	}
	a2 := newTestAppWithDB(t, dbPath)
	if len(a2.ListAgents()) != 0 {
		t.Fatal("fresh App must start with an empty in-memory registry")
	}
	if err := a2.LoadAgents(); err != nil {
		t.Fatalf("LoadAgents: %v", err)
	}
	listed := a2.ListAgents()
	if len(listed) != 1 {
		t.Fatalf("want 1 restored agent, got %d", len(listed))
	}
	back := listed[0]
	if back.ID != "ag-1" || back.Name != "凤凰城amd-1" || back.Address != "https://agent.myahs.org/" {
		t.Fatalf("restored agent mismatch: %+v", back)
	}
	if !back.Default {
		t.Fatal("first Agent must still be the default after restore")
	}
	if !back.Online {
		t.Fatal("Online flag must survive the restore")
	}
	if def := a2.DefaultAgent(); def == nil || def.ID != "ag-1" {
		t.Fatalf("DefaultAgent after restore: %+v", def)
	}
	st := a2.AgentStatus()
	if st.Total != 1 || st.Online != 1 || st.Default != "凤凰城amd-1" {
		t.Fatalf("AgentStatus after restore: %+v", st)
	}
}

// TestLoadAgentsAfterDeleteIsEmpty: the reverse — a row deleted
// from the DB must not be resurrected by the restore. Restore,
// delete, then a fresh App restores to empty.
func TestLoadAgentsAfterDeleteIsEmpty(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a1 := newTestAppWithDB(t, dbPath)
	if err := a1.AddAgent(&domain.Agent{ID: "ag-1", Name: "凤凰城amd-1", Address: "https://agent.myahs.org/"}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	if err := a1.DB.Close(); err != nil {
		t.Fatalf("close first DB: %v", err)
	}
	a2 := newTestAppWithDB(t, dbPath)
	if err := a2.LoadAgents(); err != nil {
		t.Fatalf("LoadAgents: %v", err)
	}
	if len(a2.ListAgents()) != 1 {
		t.Fatalf("want 1 restored agent before delete, got %d", len(a2.ListAgents()))
	}
	if err := a2.RemoveAgent("ag-1"); err != nil {
		t.Fatalf("RemoveAgent: %v", err)
	}
	if err := a2.DB.Close(); err != nil {
		t.Fatalf("close second DB: %v", err)
	}
	a3 := newTestAppWithDB(t, dbPath)
	if err := a3.LoadAgents(); err != nil {
		t.Fatalf("LoadAgents: %v", err)
	}
	if got := a3.ListAgents(); len(got) != 0 {
		t.Fatalf("want 0 agents after delete + restore, got %d", len(got))
	}
	if def := a3.DefaultAgent(); def != nil {
		t.Fatalf("DefaultAgent after delete + restore must be nil, got %+v", def)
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

// TestListAgentsStableOrder: the registry is a map, so ListAgents
// must sort — default first, then creation order, ties by name
// then ID — or the Dashboard cards reshuffle on every poll
// (v0.72.71). The default here is NOT the first Agent added.
func TestListAgentsStableOrder(t *testing.T) {
	a := newTestApp(t)
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	add := func(id, name string, created time.Time) {
		t.Helper()
		ag := &domain.Agent{ID: id, Name: name, Address: "https://" + id + ".example.org", CreatedAt: created, UpdatedAt: created}
		if err := a.AddAgent(ag); err != nil {
			t.Fatalf("AddAgent(%s): %v", id, err)
		}
	}
	add("ag-first", "first-added", base.Add(time.Hour)) // becomes default on add
	add("ag-early", "early", base)
	add("ag-tie-b", "tie", base.Add(2*time.Hour))
	add("ag-tie-a", "tie", base.Add(2*time.Hour))
	add("ag-aaa", "aaa", base.Add(2*time.Hour))
	// Move the default to an Agent added later.
	if err := a.SetDefaultAgent("ag-early"); err != nil {
		t.Fatalf("SetDefaultAgent: %v", err)
	}
	want := []string{"ag-early", "ag-first", "ag-aaa", "ag-tie-a", "ag-tie-b"}
	for run := 0; run < 20; run++ {
		got := a.ListAgents()
		if len(got) != len(want) {
			t.Fatalf("run %d: want %d agents, got %d", run, len(want), len(got))
		}
		for i, id := range want {
			if got[i].ID != id {
				t.Fatalf("run %d position %d: want %s, got %s (full order %v)", run, i, id, got[i].ID, got)
			}
		}
		if !got[0].Default {
			t.Fatalf("run %d: first agent must be the default", run)
		}
	}
}

// TestNormalizeAgentToken (v0.72.72): pasting the whole env-file
// line, a quoted value, or the bare value must all store the bare
// token — the s22871 401 came from "ZY_DRIVE_AGENT_TOKEN=<value>"
// saved verbatim.
func TestNormalizeAgentToken(t *testing.T) {
	cases := []struct{ in, want string }{
		{"abc123", "abc123"},
		{"  abc123  ", "abc123"},
		{"ZY_DRIVE_AGENT_TOKEN=abc123", "abc123"},
		{"  ZY_DRIVE_AGENT_TOKEN=abc123\n", "abc123"},
		{"MCM_AGENT_TOKEN=abc123", "abc123"},
		{`ZY_DRIVE_AGENT_TOKEN="abc123"`, "abc123"},
		{"ZY_DRIVE_AGENT_TOKEN='abc123'", "abc123"},
		{`"abc123"`, "abc123"},
		{"'abc123'", "abc123"},
		{"", ""},
		{"   ", ""},
		{"ZY_DRIVE_AGENT_TOKEN=", ""},
	}
	for _, c := range cases {
		if got := normalizeAgentToken(c.in); got != c.want {
			t.Errorf("normalizeAgentToken(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAgentsConcurrentPollAndWrite: the sidebar/dashboard poll
// ListAgents/AgentStatus on their own goroutines while Settings
// can add/remove/default an Agent. The registry map and the
// Agent structs it points at must be safe for that overlap —
// an unguarded map iteration racing a write is a Go fatal
// throw (concurrent map iteration and map write), not a
// recoverable panic.
func TestAgentsConcurrentPollAndWrite(t *testing.T) {
	a := newTestApp(t)
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "one", Address: "https://one.example.org"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				for _, ag := range a.ListAgents() {
					_ = ag.Name
					_ = ag.Default
					_ = ag.Online
				}
				_ = a.AgentStatus()
				_ = a.DefaultAgent()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			id := "ag-x"
			_ = a.AddAgent(&domain.Agent{ID: id, Name: "x", Address: "https://x.example.org"})
			_ = a.SetDefaultAgent(id)
			_ = a.SetDefaultAgent("ag-1")
			_ = a.RemoveAgent(id)
		}
	}()
	wg.Wait()
}
