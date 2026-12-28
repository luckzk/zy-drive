// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
)

// agents.go holds the multi-Agent registry (2026-11-24 decision).
// The desktop keeps the list; each entry is one headless zy-drive-agent.
// Agents are stored in the cache (agents table) and mirrored in
// memory, exactly like mounts. Secrets are referenced by TokenRef
// only; the API token itself is never held here in plaintext.

// cloneAgent deep-copies an Agent (LastHeartbeat is the only
// pointer field). Registry readers always get clones.
func cloneAgent(ag *domain.Agent) *domain.Agent {
	if ag == nil {
		return nil
	}
	cp := *ag
	if ag.LastHeartbeat != nil {
		hb := *ag.LastHeartbeat
		cp.LastHeartbeat = &hb
	}
	return &cp
}

// agentSnapshot returns a copy of the stored Agent, or nil.
func (a *App) agentSnapshot(id string) *domain.Agent {
	a.agentsMu.RLock()
	defer a.agentsMu.RUnlock()
	return cloneAgent(a.agents[id])
}

// updateAgent applies fn to a copy of the stored Agent and
// swaps it in, returning the new copy (nil when the Agent is
// gone — e.g. removed while a health probe was in flight).
func (a *App) updateAgent(id string, fn func(*domain.Agent)) *domain.Agent {
	a.agentsMu.Lock()
	defer a.agentsMu.Unlock()
	cur, ok := a.agents[id]
	if !ok {
		return nil
	}
	next := cloneAgent(cur)
	fn(next)
	a.agents[id] = next
	return cloneAgent(next)
}

// ListAgents returns the configured Agents in a stable order:
// the default Agent first, the rest by creation time (the order
// they were added), ties broken by name then ID. The registry is
// a map, whose iteration order is random in Go — without this
// sort the Dashboard cards, the Settings list and the sync-job
// executor dropdown reshuffled on every poll (v0.72.71).
func (a *App) ListAgents() []*domain.Agent {
	a.agentsMu.RLock()
	out := make([]*domain.Agent, 0, len(a.agents))
	for _, ag := range a.agents {
		out = append(out, cloneAgent(ag))
	}
	a.agentsMu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Default != out[j].Default {
			return out[i].Default
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// LoadAgents restores the persisted Agent registry from SQLite
// into memory (v0.39.0): AddAgent only ever wrote the row —
// nothing read it back at startup, so every restart emptied the
// list even though the rows were still in app.db (the user hit
// exactly this on 2026-12-01: the Agent added on 09:52 was gone
// after updating to v0.38.0 and restarting, while mounts and
// sync jobs survived). A plain local SELECT: no network, no
// timeouts, no background goroutine — unlike LoadMounts, which
// dials providers and must run async. The desktop calls this
// synchronously before the window opens, so the first
// ListAgents / AgentStatus already sees the saved Agents.
// A nil DB skips silently; the DB is the source of truth, so
// the map is rebuilt from it (rows deleted from the DB do not
// come back).
func (a *App) LoadAgents() error {
	if a.DB == nil {
		return nil
	}
	list, err := a.DB.ListAgents()
	if err != nil {
		return err
	}
	restored := make(map[string]*domain.Agent, len(list))
	for _, ag := range list {
		restored[ag.ID] = cloneAgent(ag)
	}
	a.agentsMu.Lock()
	a.agents = restored
	a.agentsMu.Unlock()
	if len(list) > 0 {
		log.Printf("agents: restored %d agent(s) from db", len(list))
	}
	return nil
}

// AddAgent registers an Agent and persists it. The first Agent added
// becomes the default unless another one already is.
func (a *App) AddAgent(ag *domain.Agent) error {
	if ag.ID == "" {
		return fmt.Errorf("app: agent id is required")
	}
	if ag.Address == "" {
		return fmt.Errorf("app: agent address is required")
	}
	// Zero timestamps must not survive: the mygo JSON binding rejects
	// "" for time.Time outright (2026-12-01: adding an Agent from
	// Settings failed before reaching the DB because the new-agent
	// form sent createdAt/updatedAt as empty strings), and a zero
	// time in memory would round-trip back to the UI as year 1.
	// Same shape as SaveSyncJob's now default (syncjobs.go).
	now := time.Now().UTC()
	if ag.CreatedAt.IsZero() {
		ag.CreatedAt = now
	}
	if ag.UpdatedAt.IsZero() {
		ag.UpdatedAt = now
	}
	a.agentsMu.Lock()
	if len(a.agents) == 0 {
		ag.Default = true
	}
	stored := cloneAgent(ag)
	a.agentsMu.Unlock()
	if a.DB != nil {
		if err := a.DB.SaveAgent(stored); err != nil {
			return err
		}
	}
	a.agentsMu.Lock()
	if a.agents == nil {
		a.agents = map[string]*domain.Agent{}
	}
	a.agents[stored.ID] = stored
	a.agentsMu.Unlock()
	return nil
}

// RemoveAgent unregisters an Agent. Jobs naming it keep their AgentID;
// the UI must re-point them before running.
func (a *App) RemoveAgent(id string) error {
	a.agentsMu.Lock()
	if _, ok := a.agents[id]; !ok {
		a.agentsMu.Unlock()
		return errUnknownAgent
	}
	delete(a.agents, id)
	a.agentsMu.Unlock()
	if a.DB != nil {
		return a.DB.DeleteAgent(id)
	}
	return nil
}

// DefaultAgent returns the default Agent, or nil when none is set.
func (a *App) DefaultAgent() *domain.Agent {
	a.agentsMu.RLock()
	defer a.agentsMu.RUnlock()
	for _, ag := range a.agents {
		if ag.Default {
			return cloneAgent(ag)
		}
	}
	return nil
}

// SaveAgent upserts an Agent (add or edit). The first Agent added
// becomes the default unless another one already is.
func (a *App) SaveAgent(ag *domain.Agent) (*domain.Agent, error) {
	if err := a.AddAgent(ag); err != nil {
		return nil, err
	}
	return ag, nil
}

// SetDefaultAgent flags one Agent as default and clears the flag on
// every other Agent, in memory and in SQLite.
func (a *App) SetDefaultAgent(id string) error {
	a.agentsMu.Lock()
	if _, ok := a.agents[id]; !ok {
		a.agentsMu.Unlock()
		return errUnknownAgent
	}
	for key, other := range a.agents {
		next := cloneAgent(other)
		next.Default = key == id
		a.agents[key] = next
	}
	ag := cloneAgent(a.agents[id])
	a.agentsMu.Unlock()
	if a.DB != nil {
		return a.DB.SaveAgent(ag)
	}
	return nil
}

// AgentStatus summarises the Agent list for the sidebar card.
func (a *App) AgentStatus() domain.AgentStatus {
	a.agentsMu.RLock()
	defer a.agentsMu.RUnlock()
	st := domain.AgentStatus{Total: len(a.agents)}
	for _, ag := range a.agents {
		if ag.Online {
			st.Online++
		}
		if ag.Default {
			st.Default = ag.Name
		}
	}
	return st
}

// TestAgent calls an Agent's unauthenticated /api/health and reports
// whether it answers and which versions it runs. A reachable Agent
// updates its stored online/version/heartbeat fields; an unreachable
// one is marked offline. No credential is ever sent: health needs no
// token, and the API token (when one is configured) is only used for
// /api/jobs calls.
func (a *App) TestAgent(ctx context.Context, id string) (*AgentTestResult, error) {
	ag := a.agentSnapshot(id)
	if ag == nil {
		return nil, errUnknownAgent
	}
	addr := strings.TrimSpace(ag.Address)
	if addr == "" {
		return nil, fmt.Errorf("app: Agent「%s」还没有填地址", ag.Name)
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(addr, "/")+"/api/health", nil)
	if err != nil {
		return nil, err
	}
	httpClient := netproxy.NewClient(10)
	resp, err := httpClient.Do(req)
	if err != nil {
		if updated := a.updateAgent(id, func(next *domain.Agent) { next.Online = false }); updated != nil && a.DB != nil {
			_ = a.DB.SaveAgent(updated)
		}
		log.Printf("agent test: id=%s address=%s: %v", id, addr, err)
		return &AgentTestResult{Online: false, Message: humanTestError(err)}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if updated := a.updateAgent(id, func(next *domain.Agent) { next.Online = false }); updated != nil && a.DB != nil {
			_ = a.DB.SaveAgent(updated)
		}
		return &AgentTestResult{Online: false, Message: fmt.Sprintf("Agent 返回 HTTP %d", resp.StatusCode)}, nil
	}
	var h agentapi.HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return &AgentTestResult{Online: false, Message: "Agent 返回了无法解析的健康检查结果"}, nil
	}
	now := time.Now().UTC()
	if updated := a.updateAgent(id, func(next *domain.Agent) {
		next.Online = h.Online
		next.Version = h.AgentVersion
		next.ProtocolVersion = h.ProtocolVersion
		next.LastHeartbeat = &now
	}); updated != nil && a.DB != nil {
		_ = a.DB.SaveAgent(updated)
	}
	msg := "连接正常"
	if h.ProtocolVersion != "" && h.ProtocolVersion != agentapi.ProtocolVersion {
		msg = fmt.Sprintf("已连接，但协议版本不一致（Agent %s，桌面 %s），请升级 Agent", h.ProtocolVersion, agentapi.ProtocolVersion)
	}
	return &AgentTestResult{Online: h.Online, Version: h.AgentVersion, ProtocolVersion: h.ProtocolVersion, Message: msg}, nil
}

// humanTestError turns a dial/timeout error into plain language.
// It never echoes the raw error: the default is a generic retry
// prompt, the raw cause goes to the log at the TestAgent call site.
func humanTestError(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "连接被拒绝：Agent 没在运行，或地址/端口不对"
	case strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "Client.Timeout"):
		return "连接超时：地址不可达或网络不通"
	case strings.Contains(msg, "no such host"):
		return "找不到这个主机：检查地址是否写对"
	default:
		return "连接失败，请检查地址、网络或代理设置后再试"
	}
}

// --- Agent API token (V0.9.0) ---
//
// The token is the Agent API's password (set with --token when the
// Agent starts, or ZY_DRIVE_AGENT_TOKEN in its environment). It is
// stored encrypted under "agent:<id>" in the secrets table, exactly
// like mount credentials, and only decrypted in memory when the
// desktop talks to that Agent. It is never the same secret as any
// cloud credential.

// normalizeAgentToken strips what users paste along with the bare
// token value (v0.72.72): the whole env-file line
// "ZY_DRIVE_AGENT_TOKEN=<value>" (or the legacy MCM_AGENT_TOKEN=),
// surrounding whitespace, and wrapping single/double quotes. A bare
// value passes through unchanged.
func normalizeAgentToken(token string) string {
	token = strings.TrimSpace(token)
	for _, prefix := range []string{"ZY_DRIVE_AGENT_TOKEN=", "MCM_AGENT_TOKEN="} {
		if strings.HasPrefix(token, prefix) {
			token = strings.TrimSpace(strings.TrimPrefix(token, prefix))
			break
		}
	}
	if len(token) >= 2 {
		if q := token[0]; (q == '\'' || q == '"') && token[len(token)-1] == q {
			token = strings.TrimSpace(token[1 : len(token)-1])
		}
	}
	return token
}

// SaveAgentToken stores (or clears, when token is "") an Agent's
// API token and records the reference on the Agent row. The pasted
// value is normalized first (env-line prefix / quotes stripped).
func (a *App) SaveAgentToken(agentID, token string) error {
	if a.agentSnapshot(agentID) == nil {
		return errUnknownAgent
	}
	if a.secrets == nil {
		return fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	token = normalizeAgentToken(token)
	if token == "" {
		if a.DB != nil {
			_ = a.DB.DeleteSecret(agentTokenSecretID(agentID))
		}
	} else {
		ct, err := a.secrets.Encrypt([]byte(token))
		if err != nil {
			return fmt.Errorf("app: 加密 Agent 令牌失败：%w", err)
		}
		if a.DB != nil {
			if err := a.DB.SaveSecret(agentTokenSecretID(agentID), ct); err != nil {
				return err
			}
		}
	}
	tokenRef := ""
	if token != "" {
		tokenRef = agentTokenSecretID(agentID)
	}
	ag := a.updateAgent(agentID, func(next *domain.Agent) {
		next.TokenRef = tokenRef
		next.UpdatedAt = time.Now().UTC()
	})
	if ag == nil {
		return errUnknownAgent
	}
	if a.DB != nil {
		return a.DB.SaveAgent(ag)
	}
	return nil
}

// AgentToken decrypts an Agent's stored API token ("" when none is
// configured — the Agent then runs without auth, local dev only).
func (a *App) AgentToken(agentID string) (string, error) {
	ag := a.agentSnapshot(agentID)
	if ag == nil {
		return "", errUnknownAgent
	}
	if ag.TokenRef == "" || a.DB == nil || a.secrets == nil {
		return "", nil
	}
	ct, err := a.DB.LoadSecret(ag.TokenRef)
	if err != nil {
		return "", err
	}
	plain, err := a.secrets.Decrypt(ct)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func agentTokenSecretID(agentID string) string { return "agent:" + agentID }

// agentBaseURL normalizes an Agent address into a base URL.
func agentBaseURL(ag *domain.Agent) string {
	addr := strings.TrimSpace(ag.Address)
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return strings.TrimSuffix(addr, "/")
}

// agentClient builds a protocol-checked client for one Agent.
func (a *App) agentClient(ctx context.Context, ag *domain.Agent) (*agentapi.Client, error) {
	token, err := a.AgentToken(ag.ID)
	if err != nil {
		return nil, err
	}
	c := agentapi.NewClient(agentBaseURL(ag), token)
	if _, err := c.Health(ctx); err != nil {
		return nil, fmt.Errorf("app: Agent %q 不可达或协议不匹配：%w", ag.Name, err)
	}
	return c, nil
}

// PushJobToAgent pushes a job's config to its Agent (health-checked
// first, protocol version negotiated). Credentials are NOT pushed:
// the Agent gets them only from the encrypted bundle the user
// imports by hand, or from a one-click bundle push
// (PushTaskBundleToAgent) — a push for a job whose mounts are not on the
// Agent yet succeeds, and the run then fails with a clear "请先导入
// 配置包" error instead of silently doing nothing.
func (a *App) PushJobToAgent(ctx context.Context, jobID string) error {
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return errUnknownJob
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return err
	}
	if ag == nil {
		return fmt.Errorf("app: 任务 %q 在本机运行，不用推送到 Agent", job.Name)
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return err
	}
	if _, err := c.PushJob(ctx, *job, ""); err != nil {
		return fmt.Errorf("app: 推送任务到 Agent %q 失败：%w", ag.Name, err)
	}
	return nil
}

// PushTaskBundleToAgent pushes ONE task — its config plus the
// 1–2 mounts it touches, credentials included — to its Agent in
// a single call (health-checked first, protocol version
// negotiated). This is the one-click push: the plaintext bundle
// goes over the SSH tunnel, authenticated by the Agent API
// token; no file, no passphrase. Unlike PushJobToAgent (config
// only, mounts must already be on the Agent), a bundle push
// installs the mounts too, so the task can run right away.
func (a *App) PushTaskBundleToAgent(ctx context.Context, jobID string) error {
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return errUnknownJob
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return err
	}
	if ag == nil {
		return fmt.Errorf("app: 任务 %q 在本机运行，不用推送到 Agent", job.Name)
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return err
	}
	bundle, err := a.buildAgentTaskBundle(ag.ID, jobID)
	if err != nil {
		return err
	}
	if _, err := c.PushBundle(ctx, bundle); err != nil {
		return fmt.Errorf("app: 推送任务到 Agent %q 失败：%w", ag.Name, err)
	}
	return nil
}

// TriggerAgentJob pushes the latest job config and triggers an
// immediate run on its Agent. The push is the one-click bundle
// push (PushTaskBundleToAgent: config plus the mounts the job
// touches, credentials included), not the config-only
// PushJobToAgent — a job that was never pushed before must run
// on the first "立即同步" instead of failing with "mount not on
// this Agent". Repeat pushes are safe: the Agent-side import
// upserts mounts and jobs by ID (see installBundle) and the
// re-push case is covered by TestImportBundlePlainSuccess in
// internal/agentrun. The run itself is async; the run record
// appears in ListJobRuns once the Agent reports it.
func (a *App) TriggerAgentJob(ctx context.Context, jobID string) error {
	return a.TriggerAgentJobMode(ctx, jobID, false)
}

// TriggerAgentJobMode is TriggerAgentJob with the 增量同步
// switch (v0.72.51).
func (a *App) TriggerAgentJobMode(ctx context.Context, jobID string, incremental bool) error {
	if err := a.PushTaskBundleToAgent(ctx, jobID); err != nil {
		return err
	}
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return err
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return err
	}
	run := c.RunJob
	if incremental {
		run = c.RunJobIncremental
	}
	if err := run(ctx, jobID); err != nil {
		return fmt.Errorf("app: 在 Agent %q 上启动任务失败：%w", ag.Name, err)
	}
	return nil
}

// ListJobRuns returns a job's run history. Local jobs read the
// local DB; Agent jobs ask the Agent (its DB is the source of truth
// for its runs — the desktop never guesses whether a scheduled run
// happened).
// ControlSyncJob applies a panel control action (pause/
// resume/cancel, v0.72.37): local runs flip their in-process
// gate/context, Agent runs get the action over the Agent API.
func (a *App) ControlSyncJob(ctx context.Context, jobID, action string) error {
	defer a.invalidateMenuStatusCache()
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return errUnknownJob
	}
	if job.RunOn == domain.RunOnLocal {
		return a.ControlLocalJob(jobID, action)
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return err
	}
	if ag == nil {
		return fmt.Errorf("app: 任务 %q 没有指定 Agent", job.Name)
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return err
	}
	if err := c.ControlJob(ctx, jobID, action); err != nil {
		return fmt.Errorf("app: 在 Agent %q 上控制任务失败：%w", ag.Name, err)
	}
	return nil
}

func (a *App) ListJobRuns(ctx context.Context, jobID string) ([]agentapi.RunResponse, error) {
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return nil, errUnknownJob
	}
	if job.RunOn == domain.RunOnLocal || a.DB == nil {
		if a.DB == nil {
			return []agentapi.RunResponse{}, nil
		}
		runs, err := a.DB.ListRuns(jobID, 50)
		if err != nil {
			return nil, err
		}
		out := make([]agentapi.RunResponse, 0, len(runs))
		for _, r := range runs {
			items, err := a.DB.ListRunItems(r.ID)
			if err != nil {
				return nil, err
			}
			out = append(out, agentapi.RunResponse{Run: *r, Items: items})
		}
		return out, nil
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return nil, err
	}
	if ag == nil {
		return nil, fmt.Errorf("app: 任务 %q 没有指定 Agent", job.Name)
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return nil, err
	}
	return c.ListRuns(ctx, jobID)
}

// listJobProgressConcurrency bounds parallel Agent fetches in
// one ListJobProgress poll: enough that a menu open / page
// poll with many Agent jobs is not serialized behind each
// Agent's health+progress round-trips, small enough not to
// stampede one Agent (or the proxy in front of it) when many
// jobs share it.
const listJobProgressConcurrency = 8

// ListJobProgress returns the live progress of every sync job
// (v0.44.0), one entry per job, for the sync page's poll —
// the source of truth for the "立即同步" button's running state
// and for the resident task panel.
//
// Data split (v0.72.43, docs/agent-desktop-data-split.md): the
// Agent is the source of truth for an Agent job's execution
// state (progress/log/summary/records/snapshot/resume), so
// every poll fetches it from the Agent; the desktop persists
// no copy to replay. When the Agent cannot be reached the job
// still gets an entry, marked Unavailable: with this session's
// last successfully observed state + ObservedAt when there is
// one (explicitly stale, never presented as live), or empty
// when nothing was ever fetched. Local jobs are the desktop's
// own truth: live in-process progress, falling back to the
// persisted last-run detail after an app restart.
func (a *App) ListJobProgress(ctx context.Context) ([]agentapi.JobProgress, error) {
	jobs := a.ListSyncJobs()
	out := make([]agentapi.JobProgress, len(jobs))
	// fetched[i] marks an Agent entry that was really pulled
	// live; its run stamps + remembered copy are applied
	// after the parallel fetch, in job order, so DB writes
	// and the remembered-progress map stay single-threaded
	// even though the fetches race.
	fetched := make([]bool, len(jobs))
	sem := make(chan struct{}, listJobProgressConcurrency)
	var wg sync.WaitGroup
	for i, j := range jobs {
		job := j
		if job.RunOn == domain.RunOnLocal {
			fillLocalStamps := func(p *agentapi.JobProgress) {
				if a.DB == nil {
					return
				}
				if last, ok, success, err := a.DB.RunStamps(job.ID); err == nil {
					p.LastRunAt, p.LastRunOK, p.LastSuccessAt = last, ok, success
				}
			}
			// A local run in flight reports its live progress
			// (v0.48.0: done/total/current + bytes/speed); a
			// job with no live entry yet (plan still building
			// or between runs) falls back to the running flag.
			watching := a.continuous != nil && a.continuous.Watching(job.ID)
			if p, ok := a.localProgressSnapshot(job.ID); ok {
				a.ContinuousStatus(&p, job, watching)
				fillLocalStamps(&p)
				out[i] = p
			} else if p, ok := a.latestPersistedDetail(job.ID); ok {
				// Resident panel (v0.72.39): after an app
				// restart the last run's detail still shows.
				// Local jobs only — Agent jobs never replay a
				// desktop-side copy (v0.72.43).
				a.ContinuousStatus(&p, job, watching)
				fillLocalStamps(&p)
				out[i] = p
			} else {
				p := agentapi.JobProgress{JobID: job.ID, Running: a.isJobRunning(job.ID)}
				a.ContinuousStatus(&p, job, watching)
				fillLocalStamps(&p)
				out[i] = p
			}
			continue
		}
		// Agent jobs fetch in parallel (bounded, order kept by
		// writing out[i]); ctx cancellation stops queued
		// fetches from starting and aborts in-flight HTTP.
		wg.Add(1)
		go func(i int, job *domain.SyncJob) {
			defer wg.Done()
			defer func() {
				// A panic fetching one job must not kill the
				// process from a worker goroutine; the job
				// reads unavailable for this poll.
				if r := recover(); r != nil {
					log.Printf("app: list job progress: job %q panic: %v", job.Name, r)
					out[i] = a.unavailableAgentProgress(job.ID,
						"拿不到这个任务的实时状态。")
					fetched[i] = false
				}
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				out[i] = a.unavailableAgentProgress(job.ID,
					"状态获取已取消，拿不到这个任务的实时状态。")
				return
			}
			ag, err := a.AgentForJob(job)
			if err != nil || ag == nil {
				out[i] = a.unavailableAgentProgress(job.ID,
					"这个任务没有指定可用的 Agent，拿不到它的运行状态。")
				return
			}
			c, err := a.agentClient(ctx, ag)
			if err != nil {
				log.Printf("app: list job progress: agent %q unreachable: %v", ag.Name, err)
				out[i] = a.unavailableAgentProgress(job.ID,
					fmt.Sprintf("连不上 Agent「%s」，拿不到实时状态。", ag.Name))
				return
			}
			p, err := c.Progress(ctx, job.ID)
			if err != nil {
				// An Agent that predates /progress answers 404:
				// say so plainly instead of dropping the job.
				log.Printf("app: list job progress: job %q: %v", job.Name, err)
				out[i] = a.unavailableAgentProgress(job.ID,
					fmt.Sprintf("Agent「%s」版本较旧，没有进度接口，请更新服务器上的 Agent。", ag.Name))
				return
			}
			p.JobID = job.ID
			p.Unavailable = false
			p.UnavailableReason = ""
			p.ObservedAt = time.Now().UTC()
			out[i] = p
			fetched[i] = true
		}(i, job)
	}
	wg.Wait()
	for i, job := range jobs {
		if !fetched[i] {
			continue
		}
		p := out[i]
		// v0.72.61: correct the desktop job row's run stamps
		// from the Agent's records — the run finished over
		// there, so this row otherwise says 还没跑过 forever.
		if a.DB != nil && (p.LastRunAt != nil || p.LastSuccessAt != nil) {
			_ = a.DB.SyncJobRunStamps(job.ID, p.LastRunAt, p.LastRunOK, p.LastSuccessAt)
		}
		a.rememberAgentProgress(p)
	}
	return out, nil
}

// rememberAgentProgress keeps this session's last successfully
// fetched Agent progress (memory only, v0.72.43) so a later
// unreachable poll can label it stale with its ObservedAt.
func (a *App) rememberAgentProgress(p agentapi.JobProgress) {
	a.agentProgressMu.Lock()
	defer a.agentProgressMu.Unlock()
	if a.agentProgressSeen == nil {
		a.agentProgressSeen = map[string]agentapi.JobProgress{}
	}
	a.agentProgressSeen[p.JobID] = p
}

// unavailableAgentProgress builds the honest "cannot reach the
// Agent" entry: last observed state when this session has one
// (marked Unavailable, ObservedAt preserved), else empty.
func (a *App) unavailableAgentProgress(jobID, reason string) agentapi.JobProgress {
	a.agentProgressMu.Lock()
	p, ok := a.agentProgressSeen[jobID]
	a.agentProgressMu.Unlock()
	if !ok {
		p = agentapi.JobProgress{JobID: jobID}
	}
	p.JobID = jobID
	p.Unavailable = true
	p.UnavailableReason = reason
	// A stale entry must not offer live controls (pause/cancel/
	// delete-confirm) the desktop cannot deliver.
	p.Paused = false
	p.GateTriggered = false
	return p
}

func (a *App) AgentForJob(job *domain.SyncJob) (*domain.Agent, error) {
	switch job.RunOn {
	case domain.RunOnLocal:
		return nil, nil
	case domain.RunOnAgent:
		ag := a.agentSnapshot(job.AgentID)
		if ag == nil {
			return nil, fmt.Errorf("app: 任务「%s」指定的 Agent 找不到，它可能已被删除", job.Name)
		}
		return ag, nil
	case domain.RunOnServer:
		if job.AgentID != "" {
			ag := a.agentSnapshot(job.AgentID)
			if ag == nil {
				return nil, fmt.Errorf("app: 任务「%s」指定的 Agent 找不到，它可能已被删除", job.Name)
			}
			return ag, nil
		}
		return a.DefaultAgent(), nil
	default:
		return nil, fmt.Errorf("app: 执行位置不对，请重新选一次")
	}
}

// latestPersistedDetail loads a local job's most recent
// persisted run detail (v0.72.39).
func (a *App) latestPersistedDetail(jobID string) (agentapi.JobProgress, bool) {
	if a.DB == nil {
		return agentapi.JobProgress{}, false
	}
	raw, found, err := a.DB.LatestRunDetail(jobID)
	if err != nil || !found {
		return agentapi.JobProgress{}, false
	}
	var p agentapi.JobProgress
	if json.Unmarshal([]byte(raw), &p) != nil {
		return agentapi.JobProgress{}, false
	}
	p.Running = false
	// Run record wins over a mid-run detail (v0.72.42).
	if run, ok, err := a.DB.GetRun(p.RunID); err == nil && ok {
		p.ReconcileWithRun(run)
	}
	return p, true
}

// GetJobRunDetail returns one historical run's persisted panel
// detail (v0.72.39). Local jobs read the desktop DB; Agent jobs
// always fetch from the Agent (v0.72.43 data split) — the
// desktop keeps no copy, so an unreachable Agent is an error
// the panel must show, not a stale replay. Nil (no error) when
// that run predates detail persistence; the panel then falls
// back to the run record fetched in the same breath.
func (a *App) GetJobRunDetail(ctx context.Context, jobID, runID string) (*agentapi.JobProgress, error) {
	var job *domain.SyncJob
	for _, j := range a.ListSyncJobs() {
		if j.ID == jobID {
			job = j
			break
		}
	}
	if job == nil {
		return nil, errUnknownJob
	}
	if job.RunOn == domain.RunOnLocal {
		if a.DB == nil {
			return nil, nil
		}
		raw, found, err := a.DB.GetRunDetail(runID)
		if err != nil || !found {
			return nil, err
		}
		var p agentapi.JobProgress
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		p.Running = false
		if run, ok, err := a.DB.GetRun(runID); err == nil && ok {
			p.ReconcileWithRun(run)
		}
		return &p, nil
	}
	ag, err := a.AgentForJob(job)
	if err != nil {
		return nil, err
	}
	if ag == nil {
		return nil, fmt.Errorf("app: 任务 %q 没有指定 Agent", job.Name)
	}
	c, err := a.agentClient(ctx, ag)
	if err != nil {
		return nil, err
	}
	return c.RunDetail(ctx, jobID, runID)
}
