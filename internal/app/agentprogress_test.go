// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
				_ = json.NewEncoder(w).Encode(agentapi.JobProgress{
					JobID: "job-agent", Running: true, RunID: "run-1",
					StartedAt: time.Now().UTC(), Done: 3, Total: 39, Current: "a.txt",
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
// Agent run, an idle local job, and skips a job whose Agent
// predates /progress (404) instead of failing the whole poll.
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
	if _, ok := byID["job-old"]; ok {
		t.Fatalf("progress = %+v, want job-old skipped (its Agent 404s /progress)", out)
	}
	agent, ok := byID["job-agent"]
	if !ok {
		t.Fatalf("progress = %+v, want a live entry for job-agent", out)
	}
	if !agent.Running || agent.RunID != "run-1" || agent.Done != 3 || agent.Total != 39 || agent.Current != "a.txt" {
		t.Fatalf("job-agent progress = %+v, want running run-1 3/39 current a.txt", agent)
	}
	local, ok := byID["job-local"]
	if !ok {
		t.Fatalf("progress = %+v, want an entry for job-local", out)
	}
	if !local.Running {
		t.Fatalf("job-local progress = %+v, want running (marked in flight)", local)
	}
}
