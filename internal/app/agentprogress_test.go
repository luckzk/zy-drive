// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
)

// fakeProgressAgent is a minimal Agent HTTP server for the
// ListJobProgress tests: /api/health answers protocol "1", and
// /api/jobs/:id/progress answers a canned live run for job
// "job-agent" and 404s for anything else — an Agent build that
// predates the endpoint (v0.44.0).
func fakeProgressAgent(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/health":
			_ = json.NewEncoder(w).Encode(agentapi.HealthResponse{
				Online: true, AgentVersion: "0.44.0",
				ProtocolVersion: agentapi.ProtocolVersion,
				EngineVersion:   agentapi.EngineVersion, Time: time.Now().UTC(),
			})
		case strings.HasSuffix(r.URL.Path, "/progress"):
			if strings.Contains(r.URL.Path, "/job-agent/") {
				last := time.Date(2026, 12, 15, 14, 56, 0, 0, time.UTC)
				_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
					JobID: "job-agent", Running: true, RunID: "run-1",
					StartedAt: time.Now().UTC(), Done: 3, Total: 39, Current: "a.txt",
					LastRunAt: &last, LastRunOK: true, LastSuccessAt: &last,
				})
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestListJobProgress: the bulk binding (v0.44.0) reports a live
// Agent run and an idle local job. A job whose Agent predates
// /progress (404) is no longer silently skipped (v0.72.43 data
// split): it gets an Unavailable entry saying so, so the panel
// never replays a stale desktop copy as live.
func TestListJobProgress(t *testing.T) {
	a := newTestApp(t)
	srv := fakeProgressAgent(t)
	defer srv.Close()
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "fake", Address: srv.URL}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	save := func(id string, runOn domain.RunOn) {
		t.Helper()
		agentID := ""
		if runOn == domain.RunOnAgent {
			agentID = "ag-1"
		}
		if _, err := a.SaveSyncJob(&domain.SyncJob{
			ID: id, Name: id, SrcMount: "mnt-1", SrcRef: "",
			DstMount: "mnt-2", DstRef: "", Direction: domain.DirectionCopy,
			RunOn: runOn, AgentID: agentID, Enabled: true,
		}); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", id, err)
		}
	}
	save("job-agent", domain.RunOnAgent)
	save("job-old", domain.RunOnAgent)
	save("job-local", domain.RunOnLocal)

	// A local run in flight must also show up as running.
	a.markJobRunning("job-local", true)
	defer a.markJobRunning("job-local", false)

	out, err := a.ListJobProgress(context.Background())
	if err != nil {
		t.Fatalf("ListJobProgress: %v", err)
	}
	byID := map[string]agentapi.JobProgress{}
	for _, p := range out {
		byID[p.JobID] = p
	}
	old, ok := byID["job-old"]
	if !ok || !old.Unavailable || old.UnavailableReason == "" || !old.ObservedAt.IsZero() {
		t.Fatalf("job-old progress = %+v, want unavailable entry with reason, never observed", old)
	}
	agent, ok := byID["job-agent"]
	if !ok {
		t.Fatalf("progress = %+v, want a live entry for job-agent", out)
	}
	if !agent.Running || agent.RunID != "run-1" || agent.Done != 3 || agent.Total != 39 || agent.Current != "a.txt" {
		t.Fatalf("job-agent progress = %+v, want running run-1 3/39 current a.txt", agent)
	}
	if agent.Unavailable || agent.ObservedAt.IsZero() {
		t.Fatalf("job-agent progress = %+v, want available with ObservedAt stamped", agent)
	}
	// v0.72.61: the Agent's run stamps correct the desktop
	// job row, so the list stops saying 还没跑过.
	if agent.LastSuccessAt == nil {
		t.Fatalf("job-agent progress = %+v, want lastSuccessAt from Agent", agent)
	}
	for _, j := range a.ListSyncJobs() {
		if j.ID == "job-agent" && (j.LastRunAt == nil || !j.LastRunOK || j.LastSuccessAt == nil) {
			t.Fatalf("desktop job row not corrected: %+v", j)
		}
	}
	local, ok := byID["job-local"]
	if !ok {
		t.Fatalf("progress = %+v, want an entry for job-local", out)
	}
	if !local.Running {
		t.Fatalf("job-local progress = %+v, want running (marked in flight)", local)
	}
}

// TestListJobProgressAgentUnreachable (v0.72.43): after a
// successful fetch, an Agent that goes away yields the last
// observed state explicitly marked Unavailable with its
// ObservedAt — stale, labelled, never presented as live.
func TestListJobProgressAgentUnreachable(t *testing.T) {
	a := newTestApp(t)
	srv := fakeProgressAgent(t)
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "fake", Address: srv.URL}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	if _, err := a.SaveSyncJob(&domain.SyncJob{
		ID: "job-agent", Name: "job-agent", SrcMount: "mnt-1",
		DstMount: "mnt-2", Direction: domain.DirectionCopy,
		RunOn: domain.RunOnAgent, AgentID: "ag-1", Enabled: true,
	}); err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	out, err := a.ListJobProgress(context.Background())
	if err != nil || len(out) != 1 || out[0].Unavailable {
		t.Fatalf("first poll = %+v, %v; want one live entry", out, err)
	}
	seenAt := out[0].ObservedAt
	srv.Close()
	out, err = a.ListJobProgress(context.Background())
	if err != nil || len(out) != 1 {
		t.Fatalf("second poll = %+v, %v; want one entry", out, err)
	}
	p := out[0]
	if !p.Unavailable || p.UnavailableReason == "" {
		t.Fatalf("unreachable progress = %+v, want Unavailable with reason", p)
	}
	if !p.ObservedAt.Equal(seenAt) || p.RunID != "run-1" || p.Done != 3 {
		t.Fatalf("unreachable progress = %+v, want last observed run-1 3/39 at %v", p, seenAt)
	}
}

// TestListJobProgressParallelOrder: Agent fetches run in
// parallel (bounded) and results stay in job order even
// when later jobs answer first. Concurrency is asserted
// with a counter, not wall-clock timing.
func TestListJobProgressParallelOrder(t *testing.T) {
	a := newTestApp(t)
	var inflight, maxInflight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/health":
			_ = json.NewEncoder(w).Encode(agentapi.HealthResponse{
				Online: true, ProtocolVersion: agentapi.ProtocolVersion,
				EngineVersion: agentapi.EngineVersion, Time: time.Now().UTC(),
			})
		case strings.HasSuffix(r.URL.Path, "/progress"):
			cur := inflight.Add(1)
			for {
				old := maxInflight.Load()
				if cur <= old || maxInflight.CompareAndSwap(old, cur) {
					break
				}
			}
			// Earlier jobs answer last: completion order is
			// the reverse of job order.
			parts := strings.Split(r.URL.Path, "/")
			id := parts[len(parts)-2]
			var n int
			_, _ = fmt.Sscanf(id, "job-%02d", &n)
			time.Sleep(time.Duration(12-n) * 15 * time.Millisecond)
			inflight.Add(-1)
			_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
				JobID: id, Running: true, Phase: "transferring", Done: n,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := a.AddAgent(&domain.Agent{ID: "ag-1", Name: "fake", Address: srv.URL}); err != nil {
		t.Fatalf("AddAgent: %v", err)
	}
	const n = 12
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("job-%02d", i)
		if err := a.DB.SaveSyncJob(&domain.SyncJob{
			ID: id, Name: id, SrcMount: "mnt-1", DstMount: "mnt-2",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent,
			AgentID: "ag-1", Enabled: true,
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("SaveSyncJob %s: %v", id, err)
		}
	}
	wantOrder := make([]string, 0, n)
	for _, j := range a.ListSyncJobs() {
		wantOrder = append(wantOrder, j.ID)
	}
	out, err := a.ListJobProgress(context.Background())
	if err != nil {
		t.Fatalf("ListJobProgress: %v", err)
	}
	if len(out) != n {
		t.Fatalf("progress entries = %d, want %d", len(out), n)
	}
	for i, p := range out {
		if p.JobID != wantOrder[i] || p.Unavailable || !p.Running {
			t.Fatalf("out[%d] = %+v, want job %s live (order preserved)", i, p, wantOrder[i])
		}
	}
	if max := maxInflight.Load(); max < 2 || max > listJobProgressConcurrency {
		t.Fatalf("max concurrent progress fetches = %d, want 2..%d (parallel but bounded)",
			max, listJobProgressConcurrency)
	}
}
