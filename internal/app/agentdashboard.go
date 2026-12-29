// SPDX-License-Identifier: MPL-2.0
package app

// agentdashboard.go: desktop side of the Agent Dashboard
// (v0.72.70) — system snapshot, Agent-side job management,
// speed tests and remote update, all through agentapi.Client
// with the stored token. Errors are humanized here so the
// page never shows a raw agentapi error.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
)

// AgentCard is one Dashboard card: the stored Agent plus a
// live health probe (online / version / latency). An
// unreachable Agent reports Online=false with the reason —
// never the last stored state dressed as live.
type AgentCard struct {
	Agent     *domain.Agent `json:"agent"`
	Online    bool          `json:"online"`
	Version   string        `json:"version,omitempty"`
	LatencyMs int64         `json:"latencyMs,omitempty"`
	// RunningCount/JobsKnown come from /api/system when the
	// Agent is new enough; JobsKnown=false hides the count
	// instead of showing a fabricated 0.
	RunningCount int    `json:"runningCount"`
	JobsKnown    bool   `json:"jobsKnown"`
	Error        string `json:"error,omitempty"`
}

// AgentDashboardCards probes every configured Agent.
// Agents probe bounded-parallel (4 wide; one slow Agent no
// longer delays every later card); per Agent, health then
// system stays serial — system only runs on a reachable
// Agent. Card order follows ListAgents.
func (a *App) AgentDashboardCards(ctx context.Context) []AgentCard {
	agents := a.ListAgents()
	cards := make([]AgentCard, len(agents))
	panicErrs := parallelDo(ctx, len(agents), 4, func(i int) {
		ag := agents[i]
		card := AgentCard{Agent: ag}
		defer func() { cards[i] = card }()
		token, err := a.AgentToken(ag.ID)
		if err != nil {
			card.Error = "令牌读不出来，请在设置里重新填写"
			return
		}
		c := agentapi.NewClient(agentBaseURL(ag), token)
		start := time.Now()
		h, err := c.Health(ctx)
		card.LatencyMs = time.Since(start).Milliseconds()
		if err != nil {
			card.Error = humanAgentError(ag, err)
			return
		}
		card.Online = h.Online
		card.Version = h.AgentVersion
		// Health needs no token, so a wrong-token Agent still
		// probes online; the authenticated /api/system is what
		// exposes it. Surface that error on the card instead of
		// letting it look all-normal until the detail is opened
		// (v0.72.71). Online stays true: the process IS up.
		if sys, err := c.System(ctx); err == nil {
			card.RunningCount = sys.RunningCount
			card.JobsKnown = true
		} else {
			card.Error = humanAgentError(ag, err)
		}
	})
	for i, err := range panicErrs {
		if err != nil && cards[i].Error == "" {
			cards[i].Error = "状态读取失败，请重试"
		}
	}
	return cards
}

func (a *App) agentByID(id string) (*domain.Agent, error) {
	ag := a.agentSnapshot(id)
	if ag == nil {
		return nil, fmt.Errorf("app: 找不到这个 Agent，它可能已被删除")
	}
	return ag, nil
}

// humanAgentError turns an agentapi client error into plain
// language, keeping the Agent's own human sentence when it
// sent one ({"error":"…"} bodies ride inside the client
// error text after "status NNN: ").
func humanAgentError(ag *domain.Agent, err error) string {
	msg := err.Error()
	// 401 first, before the inner-error extraction below: the
	// auth middleware answers {"error":"unauthorized"}, and
	// extracting that verbatim handed the frontend a bare
	// "unauthorized", which its generic 401 branch mislabelled
	// as an expired cloud-drive OAuth session (v0.72.71). The
	// client error format is "agentapi: GET /api/system:
	// status 401: {\"error\":\"unauthorized\"}".
	if strings.Contains(msg, "status 401") || strings.Contains(msg, `"error":"unauthorized"`) || strings.Contains(msg, `"error": "unauthorized"`) {
		return fmt.Sprintf("Agent「%s」拒绝了请求：令牌不对，去设置里核对", ag.Name)
	}
	if i := strings.Index(msg, `"error":"`); i >= 0 {
		rest := msg[i+len(`"error":"`):]
		if j := strings.Index(rest, `"`); j > 0 {
			return rest[:j]
		}
	}
	switch {
	case strings.Contains(msg, "status 404"):
		return fmt.Sprintf("Agent「%s」版本较旧，没有这个接口，请先更新 Agent", ag.Name)
	case strings.Contains(msg, "connection refused"):
		return fmt.Sprintf("连不上 Agent「%s」：没在运行，或地址/端口不对", ag.Name)
	case strings.Contains(msg, "no such host"):
		return fmt.Sprintf("找不到 Agent「%s」的主机：检查地址是否写对", ag.Name)
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return fmt.Sprintf("连 Agent「%s」超时：地址不可达或网络不通", ag.Name)
	case strings.Contains(msg, "协议版本对不上") || strings.Contains(msg, "protocol mismatch"):
		return fmt.Sprintf("Agent「%s」协议版本不一致，请升级 Agent", ag.Name)
	default:
		return fmt.Sprintf("Agent「%s」请求失败，请检查地址、令牌和网络后重试", ag.Name)
	}
}

func (a *App) dashboardClient(ctx context.Context, id string) (*domain.Agent, *agentapi.Client, error) {
	ag, err := a.agentByID(id)
	if err != nil {
		return nil, nil, err
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return nil, nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return ag, c, nil
}

// AgentSystem returns the Agent host snapshot for the
// Dashboard detail.
func (a *App) AgentSystem(ctx context.Context, id string) (*agentapi.SystemInfo, error) {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return nil, err
	}
	sys, err := c.System(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return sys, nil
}

// AgentJobs lists the jobs stored on the Agent (its truth,
// not the desktop's copies).
func (a *App) AgentJobs(ctx context.Context, id string) ([]agentapi.JobResponse, error) {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return nil, err
	}
	jobs, err := c.ListJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	if jobs == nil {
		jobs = []agentapi.JobResponse{}
	}
	return jobs, nil
}

// AgentJobRun triggers an immediate run on the Agent. Unlike
// TriggerAgentJob it does not re-push the bundle first: the
// Dashboard manages what is already on the Agent.
func (a *App) AgentJobRun(ctx context.Context, id, jobID string) error {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return err
	}
	if err := c.RunJob(ctx, jobID); err != nil {
		return fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return nil
}

// AgentJobStop cancels a running job on the Agent.
func (a *App) AgentJobStop(ctx context.Context, id, jobID string) error {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return err
	}
	if err := c.StopJob(ctx, jobID); err != nil {
		return fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return nil
}

// AgentJobDelete removes a job from the Agent (bundle and
// unreferenced mounts included, Agent-side cleanup).
func (a *App) AgentJobDelete(ctx context.Context, id, jobID string) error {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return err
	}
	if err := c.DeleteJob(ctx, jobID); err != nil {
		return fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return nil
}

// AgentSpeedTestResult bundles the four legs; a failed leg
// carries its human error and leaves the others usable.
type AgentSpeedTestResult struct {
	LatencyMs     int64                     `json:"latencyMs"`
	Download      *agentapi.SpeedTestResult `json:"download,omitempty"`
	DownloadError string                    `json:"downloadError,omitempty"`
	Upload        *agentapi.SpeedTestResult `json:"upload,omitempty"`
	UploadError   string                    `json:"uploadError,omitempty"`
	Internet      *agentapi.SpeedTestResult `json:"internet,omitempty"`
	InternetError string                    `json:"internetError,omitempty"`
}

const agentSpeedTestBytes = 50 << 20

// AgentSpeedTest runs latency → download → upload → Agent
// public download, sequentially (parallel legs would
// measure contention, not capacity).
func (a *App) AgentSpeedTest(ctx context.Context, id string) (*AgentSpeedTestResult, error) {
	ag, err := a.agentByID(id)
	if err != nil {
		return nil, err
	}
	token, err := a.AgentToken(ag.ID)
	if err != nil {
		return nil, fmt.Errorf("令牌读不出来，请在设置里重新填写")
	}
	c := agentapi.NewClient(agentBaseURL(ag), token)
	out := &AgentSpeedTestResult{}
	start := time.Now()
	if _, err := c.Health(ctx); err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	out.LatencyMs = time.Since(start).Milliseconds()
	if r, err := c.SpeedDownload(ctx, agentSpeedTestBytes); err != nil {
		out.DownloadError = humanAgentError(ag, err)
	} else {
		out.Download = r
	}
	if r, err := c.SpeedUpload(ctx, agentSpeedTestBytes); err != nil {
		out.UploadError = humanAgentError(ag, err)
	} else {
		out.Upload = r
	}
	if r, err := c.SpeedInternet(ctx); err != nil {
		out.InternetError = humanAgentError(ag, err)
	} else {
		out.Internet = r
	}
	return out, nil
}

// AgentUpdate uploads a local Agent binary file for the
// Agent to validate and exec into. version is the declared
// version the binary must self-report.
func (a *App) AgentUpdate(ctx context.Context, id, binaryPath, version string) (*agentapi.UpdateResponse, error) {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("打不开二进制文件 %s：确认路径对不对", binaryPath)
	}
	defer f.Close()
	resp, err := c.Update(ctx, strings.TrimSpace(version), f)
	if err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return resp, nil
}

// AgentRollback switches the Agent back to its previous
// version.
func (a *App) AgentRollback(ctx context.Context, id string) (*agentapi.UpdateResponse, error) {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return nil, err
	}
	resp, err := c.Rollback(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return resp, nil
}
