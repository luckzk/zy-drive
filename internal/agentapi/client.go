// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
)

// Client is the desktop-side Agent client. It negotiates the protocol
// version first: Health must report ProtocolVersion "1" before any job
// is pushed, and an incompatible Agent is reported as "Agent needs
// upgrade" with both versions shown — never silently run against it.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient returns a Client for an Agent at baseURL (e.g.
// https://agent.example.com, no trailing slash).
func NewClient(baseURL, apiToken string) *Client {
	return &Client{baseURL: baseURL, token: apiToken, http: netproxy.NewClient(30)}
}

// Health checks the Agent and verifies the protocol version.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var h HealthResponse
	if err := c.do(ctx, http.MethodGet, "/api/health", nil, &h); err != nil {
		return nil, err
	}
	if h.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("agentapi: protocol mismatch: agent=%s, desktop=%s — Agent needs upgrade",
			h.ProtocolVersion, ProtocolVersion)
	}
	return &h, nil
}

// PushJob creates or updates a job on the Agent.
func (c *Client) PushJob(ctx context.Context, job domain.SyncJob, encryptedToken string) (*JobResponse, error) {
	var out JobResponse
	err := c.do(ctx, http.MethodPost, "/api/jobs",
		JobRequest{Job: job, EncryptedToken: encryptedToken}, &out)
	return &out, err
}

// PushBundle pushes one plaintext task bundle to the Agent
// (POST /api/bundles, one-click push). The bundle carries live
// cloud credentials in the clear — it must only ever travel
// over the SSH tunnel to the user's own Agent, authenticated
// by the API token; there is no passphrase on this path.
func (c *Client) PushBundle(ctx context.Context, bundle *Bundle) (*BundlePushResponse, error) {
	var out BundlePushResponse
	err := c.do(ctx, http.MethodPost, "/api/bundles", bundle, &out)
	return &out, err
}

// ListJobs returns the Agent's jobs — the execution source of truth
// when desktop and Agent disagree.
func (c *Client) ListJobs(ctx context.Context) ([]JobResponse, error) {
	var out []JobResponse
	err := c.do(ctx, http.MethodGet, "/api/jobs", nil, &out)
	return out, err
}

// RunJob triggers an immediate run of a job on the Agent.
func (c *Client) RunJob(ctx context.Context, jobID string) error {
	return c.do(ctx, http.MethodPost, "/api/jobs/"+jobID+"/run", nil, nil)
}

// RunJobIncremental triggers 增量同步 on the Agent (v0.72.51)
// via its own endpoint, so an older Agent answers 404 instead
// of silently running a full sync.
func (c *Client) RunJobIncremental(ctx context.Context, jobID string) error {
	err := c.do(ctx, http.MethodPost, "/api/jobs/"+jobID+"/run-incremental", nil, nil)
	if err != nil && strings.Contains(err.Error(), "404") {
		return fmt.Errorf("服务器上的 Agent 版本较旧，不支持增量同步，请更新")
	}
	return err
}

// ListRuns returns the run history for a job, newest first, each
// run with its items.
func (c *Client) ListRuns(ctx context.Context, jobID string) ([]RunResponse, error) {
	var out []RunResponse
	err := c.do(ctx, http.MethodGet, "/api/jobs/"+jobID+"/runs", nil, &out)
	return out, err
}

// Progress returns the live progress of a job's current run, if any
// (GET /api/jobs/:id/progress, v0.44.0). An Agent that predates the
// endpoint answers 404 — the caller treats that as "no live
// progress" instead of failing the whole page.
// ControlJob sends a panel control action (pause/resume/
// cancel, v0.72.37) to a running job on the Agent.
func (c *Client) ControlJob(ctx context.Context, jobID, action string) error {
	return c.do(ctx, http.MethodPost, "/api/jobs/"+jobID+"/control", map[string]string{"action": action}, nil)
}

// RunDetail returns one historical run's persisted panel
// detail (v0.72.39). Nil when the run predates persistence or
// the Agent is too old (404/503) — panel falls back to record.
func (c *Client) RunDetail(ctx context.Context, jobID, runID string) (*JobProgress, error) {
	var out JobProgress
	err := c.do(ctx, http.MethodGet, "/api/jobs/"+jobID+"/runs/"+runID+"/detail", nil, &out)
	if err != nil {
		if strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "503") {
			return nil, nil
		}
		return nil, err
	}
	out.Running = false
	return &out, nil
}

func (c *Client) Progress(ctx context.Context, jobID string) (JobProgress, error) {
	var out JobProgress
	err := c.do(ctx, http.MethodGet, "/api/jobs/"+jobID+"/progress", nil, &out)
	return out, err
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("agentapi: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("agentapi: %s %s: status %d: %s", method, path, resp.StatusCode, string(data))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// --- Dashboard (v0.72.70) ---

// System returns the Agent host snapshot (GET /api/system).
// An older Agent answers 404 — the caller shows 请更新 Agent.
func (c *Client) System(ctx context.Context) (*SystemInfo, error) {
	var out SystemInfo
	err := c.do(ctx, http.MethodGet, "/api/system", nil, &out)
	if err != nil && strings.Contains(err.Error(), "404") {
		return nil, fmt.Errorf("服务器上的 Agent 版本较旧，没有系统信息接口，请先更新 Agent")
	}
	return &out, err
}

// DeleteJob removes a job from the Agent (DELETE /api/jobs/:id,
// full cleanup incl. bundle + unreferenced mounts).
func (c *Client) DeleteJob(ctx context.Context, jobID string) error {
	return c.do(ctx, http.MethodDelete, "/api/jobs/"+jobID, nil, nil)
}

// StopJob cancels a running job (control action "cancel").
func (c *Client) StopJob(ctx context.Context, jobID string) error {
	return c.ControlJob(ctx, jobID, "cancel")
}

// longClient is for speed tests and binary upload: the 30s
// default would cut a 50MB leg on a slow link. Context still
// bounds the call.
func (c *Client) longClient() *http.Client {
	hc := *c.http
	hc.Timeout = 0
	return &hc
}

func (c *Client) rawRequest(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.longClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("agentapi: %s %s: %w", method, path, err)
	}
	if resp.StatusCode >= 400 {
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("agentapi: %s %s: status %d: %s", method, path, resp.StatusCode, string(data))
	}
	return resp, nil
}

// SpeedDownload streams n zero bytes from the Agent and
// reports the measured rate (desktop ← Agent).
func (c *Client) SpeedDownload(ctx context.Context, n int64) (*SpeedTestResult, error) {
	start := time.Now()
	resp, err := c.rawRequest(ctx, http.MethodGet, fmt.Sprintf("/api/speedtest/download?bytes=%d", n), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	got, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return nil, err
	}
	return speedResultPtr(got, time.Since(start)), nil
}

// SpeedUpload sends n zero bytes to the Agent (desktop →
// Agent) and reports the desktop-side measured rate.
func (c *Client) SpeedUpload(ctx context.Context, n int64) (*SpeedTestResult, error) {
	start := time.Now()
	resp, err := c.rawRequest(ctx, http.MethodPost, "/api/speedtest/upload",
		io.LimitReader(zeroReader{}, n), "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out SpeedTestResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	// Desktop-side timing includes the round trip; prefer it
	// over the Agent's receive-only window.
	return speedResultPtr(out.Bytes, time.Since(start)), nil
}

// SpeedInternet asks the Agent to measure its own public
// download (POST /api/speedtest/internet).
func (c *Client) SpeedInternet(ctx context.Context) (*SpeedTestResult, error) {
	var out SpeedTestResult
	err := c.do(ctx, http.MethodPost, "/api/speedtest/internet", nil, &out)
	return &out, err
}

// Update uploads a new Agent binary; the Agent validates it
// (arch + self-reported version) and execs into it. The
// response arrives before the switch; poll Health after.
func (c *Client) Update(ctx context.Context, version string, binary io.Reader) (*UpdateResponse, error) {
	resp, err := c.rawRequest(ctx, http.MethodPost, "/api/update?version="+version, binary, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out UpdateResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Rollback switches the Agent back to its previous version.
func (c *Client) Rollback(ctx context.Context) (*UpdateResponse, error) {
	var out UpdateResponse
	err := c.do(ctx, http.MethodPost, "/api/update/rollback", nil, &out)
	return &out, err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

func speedResultPtr(n int64, elapsed time.Duration) *SpeedTestResult {
	r := speedResult(n, elapsed, "")
	return &r
}
