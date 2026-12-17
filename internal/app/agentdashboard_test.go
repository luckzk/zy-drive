// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
)

// Dashboard app methods against a real agentapi server
// (v0.72.70): cards probe, system, jobs, speed legs.
func TestAgentDashboardRoundTrip(t *testing.T) {
	srv := agentapi.NewServer("")
	srv.SetRuntimeInfo(t.TempDir(), t.TempDir())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	a := &App{agents: map[string]*domain.Agent{
		"a1": {ID: "a1", Name: "s22871", Address: ts.URL},
		"a2": {ID: "a2", Name: "down", Address: "http://127.0.0.1:1"},
	}}
	ctx := context.Background()

	cards := a.AgentDashboardCards(ctx)
	if len(cards) != 2 {
		t.Fatalf("cards=%d", len(cards))
	}
	byID := map[string]AgentCard{}
	for _, c := range cards {
		byID[c.Agent.ID] = c
	}
	if !byID["a1"].Online || byID["a1"].Version == "" {
		t.Fatalf("a1 card=%+v", byID["a1"])
	}
	if byID["a2"].Online || byID["a2"].Error == "" {
		t.Fatalf("a2 should be offline with reason: %+v", byID["a2"])
	}

	sys, err := a.AgentSystem(ctx, "a1")
	if err != nil || sys.AgentVersion == "" {
		t.Fatalf("sys=%+v err=%v", sys, err)
	}
	jobs, err := a.AgentJobs(ctx, "a1")
	if err != nil || len(jobs) != 0 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	// Internet leg will fail or succeed depending on the test
	// host's network; either way it must not sink the result.
	res, err := a.AgentSpeedTest(ctx, "a1")
	if err != nil {
		t.Fatalf("speed: %v", err)
	}
	if res.Download == nil || res.Upload == nil {
		t.Fatalf("speed legs missing: %+v", res)
	}
	if _, err := a.AgentSystem(ctx, "nope"); err == nil {
		t.Fatal("unknown agent should error")
	}
}
