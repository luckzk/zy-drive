// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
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

// Wrong token (v0.72.71): health needs no token so the card
// probes online, but /api/system 401s with
// {"error":"unauthorized"}. The card must carry the
// token-wrong reason, and detail errors must say 令牌不对 —
// never a bare "unauthorized" (the frontend maps that to an
// expired cloud-drive OAuth session).
func TestAgentDashboardWrongToken(t *testing.T) {
	srv := agentapi.NewServer("right-token")
	srv.SetRuntimeInfo(t.TempDir(), t.TempDir())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	a := &App{agents: map[string]*domain.Agent{
		"a1": {ID: "a1", Name: "s22871", Address: ts.URL},
	}}
	ctx := context.Background()

	cards := a.AgentDashboardCards(ctx)
	if len(cards) != 1 || !cards[0].Online {
		t.Fatalf("cards=%+v", cards)
	}
	if !strings.Contains(cards[0].Error, "令牌不对") {
		t.Fatalf("card error should name the token: %q", cards[0].Error)
	}
	if _, err := a.AgentSystem(ctx, "a1"); err == nil || !strings.Contains(err.Error(), "令牌不对") || strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("AgentSystem err=%v", err)
	}
	if _, err := a.AgentJobs(ctx, "a1"); err == nil || !strings.Contains(err.Error(), "令牌不对") {
		t.Fatalf("AgentJobs err=%v", err)
	}
}

func TestHumanAgentError401(t *testing.T) {
	ag := &domain.Agent{Name: "s22871"}
	// Exact client error shape (agentapi/client.go).
	err := errors.New(`agentapi: GET /api/system: status 401: {"error":"unauthorized"}`)
	if got := humanAgentError(ag, err); !strings.Contains(got, "令牌不对") {
		t.Fatalf("got %q", got)
	}
	// Other inner human sentences still pass through verbatim.
	err = errors.New(`agentapi: POST /api/update: status 409: {"error":"有任务正在运行，更新已拒绝"}`)
	if got := humanAgentError(ag, err); got != "有任务正在运行，更新已拒绝" {
		t.Fatalf("got %q", got)
	}
}
