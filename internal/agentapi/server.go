// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/platform/scheduler"
	"github.com/luckzk/zy-drive/internal/version"
)

// Server is the Agent-side HTTP API. Jobs and runs are persisted in
// the Agent's SQLite database (V0.9.0 — V0.1 kept them in memory, so
// a restart forgot every job and every run record). The in-memory
// map is only a read cache kept in sync with the DB.
//
// The Agent must sit behind HTTPS (reverse proxy terminates TLS)
// with an API token — the port is never exposed bare. The API token
// and cloud credentials are two different secrets: the token guards
// the API. Credentials reach the Agent two ways, both in the user's
// own hands: the encrypted config bundle file (see bundle.go),
// imported by hand — or the one-click push, POST /api/bundles,
// which carries the same bundle as plaintext JSON over the
// SSH tunnel, authenticated by the Bearer token and never by a
// passphrase. Either way they never pass through any of our
// servers (there are none). The pushed bundle is sealed under
// the Agent's local archive key before it is written to disk
// (see agentrun.ImportBundlePlain), so the archive on disk is
// ciphertext even though the push itself carries plaintext.
type Server struct {
	mu    sync.RWMutex
	db    *cache.DB
	jobs  map[string]domain.SyncJob
	token string // API token, compared in constant time

	executor Executor

	// Dashboard runtime info (v0.72.70): process start for
	// uptime, config/spool dirs for /api/system + /api/update.
	startedAt time.Time
	configDir string
	spoolDir  string

	subMu sync.Mutex
	subs  map[string][]chan Event
}

// ErrMountMissing marks a job that references a mount the Agent
// never imported: a client error (400), not a server failure.
var ErrMountMissing = errors.New("agentapi: mount not on this Agent")

// Executor runs jobs on the Agent. It is implemented by
// internal/agentrun.Runner and installed by cmd/agent; the server
// itself never executes a sync.
type Executor interface {
	// RunNow starts an immediate run (async) and returns its run id.
	RunNow(ctx context.Context, jobID string) (string, error)
	// JobUpserted (re)registers a job with the scheduler.
	JobUpserted(job domain.SyncJob)
	// JobDeleted removes a job from the scheduler.
	JobDeleted(jobID string)
}

// JobDeleter is the optional full job-delete path (v0.24.0): the
// executor removes the job row + runs + manifest + bundle file +
// unreferenced mounts (see agentrun.DeleteJob). When the executor
// does not implement it, the server falls back to deleting only
// the job row + runs + scheduler registration. Deleting a job
// that does not exist must succeed (idempotent).
type JobDeleter interface {
	DeleteJob(jobID string) error
}

// BundleImporter is the optional one-click push path: the
// executor installs an already-decoded (plaintext) bundle
// received over POST /api/bundles — same install as the CLI
// import, minus decryption (see agentrun.ImportBundlePlain).
// The raw bytes are the received bundle JSON verbatim; the
// executor seals them under the local archive key before
// archiving (see agentrun/bundlekey.go), so the file on disk is
// never the plaintext that arrived. When the executor does not
// implement it, the server answers 503 (the Agent build
// predates the push endpoint).
type BundleImporter interface {
	ImportBundlePlain(bundle *Bundle, raw []byte) (*Bundle, error)
}

// ProgressReporter is the optional live-progress path (v0.44.0):
// the executor reports the in-memory progress of a job's current
// run, if any. When the executor does not implement it, the
// server answers 503 (the Agent build predates the endpoint) and
// the desktop treats that as "no live progress".
type ProgressReporter interface {
	Progress(ctx context.Context, jobID string) (JobProgress, error)
}

// JobController is the optional panel-control path (v0.72.37):
// pause/resume/cancel a running job. Older Agents answer 503
// and the desktop tells the user to update the Agent.
type JobController interface {
	ControlJob(jobID, action string) error
}

// IncrementalRunner is the optional 增量同步 path (v0.72.51).
type IncrementalRunner interface {
	RunNowIncremental(ctx context.Context, jobID string) (string, error)
}

// NewServer returns a Server. An empty token disables auth only when
// explicitly allowed by the caller (local dev); production must pass one.
func NewServer(apiToken string) *Server {
	return &Server{jobs: map[string]domain.SyncJob{}, token: apiToken, subs: map[string][]chan Event{}, startedAt: time.Now()}
}

// SetStore attaches the Agent database and loads persisted jobs
// into the read cache. Call once at startup, before serving.
func (s *Server) SetStore(db *cache.DB) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.db = db
	if db == nil {
		return nil
	}
	jobs, err := db.ListSyncJobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		s.jobs[j.ID] = *j
	}
	return nil
}

// SetExecutor installs the job runner.
func (s *Server) SetExecutor(e Executor) {
	s.mu.Lock()
	s.executor = e
	s.mu.Unlock()
}

// Publish broadcasts an SSE event to the subscribers of one job.
// Slow subscribers never block the runner: a full buffer drops
// the event (the client re-syncs via /runs, so nothing is lost).
func (s *Server) Publish(jobID string, ev Event) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, ch := range s.subs[jobID] {
		select {
		case ch <- ev:
		default:
		}
	}
}

// Handler returns the mux with auth applied to every /api route.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/bundles", s.auth(s.handleBundles))
	mux.HandleFunc("/api/jobs", s.auth(s.handleJobs))
	mux.HandleFunc("/api/jobs/", s.auth(s.handleJobSub))
	mux.HandleFunc("/api/system", s.auth(s.handleSystem))
	mux.HandleFunc("/api/speedtest/download", s.auth(s.handleSpeedDownload))
	mux.HandleFunc("/api/speedtest/upload", s.auth(s.handleSpeedUpload))
	mux.HandleFunc("/api/speedtest/internet", s.auth(s.handleSpeedInternet))
	mux.HandleFunc("/api/update", s.auth(s.handleUpdate))
	mux.HandleFunc("/api/update/rollback", s.auth(s.handleRollback))
	return mux
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtleCompare(got, s.token) != 0 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func subtleCompare(a, b string) int {
	if len(a) != len(b) {
		return 1
	}
	diff := 0
	for i := range a {
		diff |= int(a[i] ^ b[i])
	}
	return diff
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, HealthResponse{
		Online: true, AgentVersion: version.AppVersion,
		ProtocolVersion: ProtocolVersion, EngineVersion: EngineVersion,
		Time: time.Now().UTC(),
	})
}

// handleBundles serves POST /api/bundles (one-click push): the
// request body is one agentapi.Bundle as plaintext JSON —
// credentials included, no passphrase, no encrypted envelope.
// Transport security is the SSH tunnel + the Bearer token (auth
// middleware); the body is read as raw bytes first so the
// executor can seal exactly what arrived under the local
// archive key before archiving it.
//
// Errors follow the handleJobs style: {"error": "<human words>"}
// — a rejected bundle says why in plain language, never a bare
// status code and never a raw Go error. Import rejections (bad
// bundle, stale package, unbuildable mount) are 400: the bundle
// is the client's to fix. A missing executor / an executor
// without the push path is 503: the Agent side is not ready.
func (s *Server) handleBundles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置包读取失败，请重试"})
		return
	}
	var bundle Bundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置包解析失败：不是有效的任务包"})
		return
	}
	if err := ValidateTaskBundle(&bundle); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	for _, j := range bundle.Jobs {
		if !ValidJobID(j.ID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("配置包里的任务 ID %q 不合法，导不了", j.ID)})
			return
		}
	}
	s.mu.RLock()
	exec := s.executor
	s.mu.RUnlock()
	if exec == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent 还没准备好（任务执行器未配置），请稍后再试"})
		return
	}
	importer, ok := exec.(BundleImporter)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "当前 Agent 不支持一键推送配置包，请升级 Agent"})
		return
	}
	imported, err := importer.ImportBundlePlain(&bundle, raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// The import wrote straight to the DB, bypassing storeJob:
	// sync the in-memory read cache, or GET /api/jobs (and
	// POST /run, which checks it) would not see the pushed job
	// until the Agent restarts.
	s.mu.Lock()
	for _, j := range imported.Jobs {
		s.jobs[j.ID] = j
	}
	s.mu.Unlock()
	resp := BundlePushResponse{MountCount: len(imported.Mounts)}
	if len(imported.Jobs) > 0 {
		resp.JobName = imported.Jobs[0].Name
		resp.JobID = imported.Jobs[0].ID
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.RLock()
		out := make([]JobResponse, 0, len(s.jobs))
		for _, j := range s.jobs {
			out = append(out, JobResponse{Job: j, LastRunAt: j.LastRunAt, NextRunAt: j.NextRunAt, LastRunOK: j.LastRunOK})
		}
		s.mu.RUnlock()
		for i := range out {
			out[i].Running = s.jobRunning(out[i].Job.ID)
		}
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var req JobRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if req.Job.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "job.id is required"})
			return
		}
		if err := scheduler.ValidateSchedule(req.Job.Schedule); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// NOTE: req.EncryptedToken is ciphertext; the Agent stores it as
		// ciphertext and only decrypts in memory at run time. In
		// practice credentials arrive via the encrypted config bundle
		// (bundle.go), not this field — a job pushed without its
		// mounts on the Agent fails at run time with a clear error
		// telling the user to import the bundle.
		if err := s.storeJob(req.Job); err != nil {
			if errors.Is(err, ErrMountMissing) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, JobResponse{Job: req.Job})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// storeJob persists a job (when a DB is attached) and notifies the
// executor so the scheduler picks the new schedule up. The mount
// check and the save run under the DB-wide serializing lock (B7):
// a job delete counts a mount's references and then deletes the
// mount under the same lock, so a job can never be created here
// against a mount deleted a moment earlier — and a job that
// references a mount the Agent never imported is refused with a
// clear message instead of failing at 02:00 with a confusing
// error. Local-folder mounts ("local") are not checked: they have
// no row on the Agent by design.
func (s *Server) storeJob(job domain.SyncJob) error {
	if s.db != nil {
		if err := s.db.RunSerialized(func() error {
			if err := s.mountsExist(job); err != nil {
				return err
			}
			return s.db.SaveSyncJob(&job)
		}); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.jobs[job.ID] = job
	exec := s.executor
	s.mu.Unlock()
	if exec != nil {
		exec.JobUpserted(job)
	}
	return nil
}

// mountsExist checks that every cloud mount a job references is
// actually stored on this Agent. A missing mount means the bundle
// was never imported (or its job was deleted and took the mount
// with it) — the job would fail every run until someone notices.
func (s *Server) mountsExist(job domain.SyncJob) error {
	mounts, err := s.db.ListMounts()
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, m := range mounts {
		have[m.Mount.ID] = true
	}
	for _, id := range []string{job.SrcMount, job.DstMount} {
		if id == "" || id == domain.LocalMountID {
			continue
		}
		if !have[id] {
			return fmt.Errorf("%w：网盘 %q 不在 Agent 上，先导入含这个网盘的配置包，再推任务", ErrMountMissing, id)
		}
	}
	return nil
}

func (s *Server) deleteJob(id string) error {
	s.mu.Lock()
	exec := s.executor
	s.mu.Unlock()
	// Full cleanup path (v0.24.0): the runner owns the scheduler,
	// the rows, the manifest, the bundle file and the mounts, in
	// that order. Missing jobs succeed (idempotent 204).
	if d, ok := exec.(JobDeleter); ok {
		if err := d.DeleteJob(id); err != nil {
			return err
		}
		s.mu.Lock()
		delete(s.jobs, id)
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	if s.db != nil {
		if err := s.db.DeleteSyncJob(id); err != nil {
			s.mu.Unlock()
			return err
		}
		if err := s.db.DeleteRunsForJob(id); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	delete(s.jobs, id)
	s.mu.Unlock()
	if exec != nil {
		exec.JobDeleted(id)
	}
	return nil
}

// handleJobSub serves /api/jobs/:id, /run, /runs and /events.
func (s *Server) handleJobSub(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/jobs/")
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	if strings.HasPrefix(action, "runs/") && strings.HasSuffix(action, "/detail") {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		runID := strings.TrimSuffix(strings.TrimPrefix(action, "runs/"), "/detail")
		s.mu.RLock()
		db := s.db
		s.mu.RUnlock()
		if db == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent store not configured"})
			return
		}
		raw, found, err := db.GetRunDetail(runID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "run detail not found"})
			return
		}
		// Reconcile against the run record (v0.72.42): a detail
		// persisted mid-run must not replay as still scanning
		// after the run ended/interrupted.
		var prog JobProgress
		if json.Unmarshal([]byte(raw), &prog) == nil {
			prog.Running = false
			if run, ok, err := db.GetRun(runID); err == nil && ok {
				prog.ReconcileWithRun(run)
			}
			writeJSON(w, http.StatusOK, prog)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(raw))
		return
	}
	switch action {
	case "run", "run-incremental":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.mu.RLock()
		_, ok := s.jobs[id]
		exec := s.executor
		s.mu.RUnlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		if exec == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent runner is not configured"})
			return
		}
		var runID string
		var err error
		if action == "run-incremental" {
			inc, ok := exec.(IncrementalRunner)
			if !ok {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "Agent 版本较旧，不支持增量同步，请更新服务器上的 Agent"})
				return
			}
			runID, err = inc.RunNowIncremental(r.Context(), id)
		} else {
			runID, err = exec.RunNow(r.Context(), id)
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "queued", "jobId": id, "runId": runID})
	case "runs":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out, err := s.listRuns(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, out)
	case "progress":
		// Live progress of the job's current run, if any
		// (v0.44.0). A 404 here would mean "unknown job"; a
		// 503 means the executor predates the endpoint — the
		// desktop then treats the job as having no live
		// progress instead of failing the page.
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.mu.RLock()
		exec := s.executor
		s.mu.RUnlock()
		rep, ok := exec.(ProgressReporter)
		if !ok || exec == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent runner does not report progress"})
			return
		}
		p, err := rep.Progress(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, p)
	case "control":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.mu.RLock()
		exec := s.executor
		s.mu.RUnlock()
		ctl, ok := exec.(JobController)
		if !ok || exec == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent 版本较旧，不支持暂停/取消，请更新服务器上的 Agent"})
			return
		}
		var req struct {
			Action string `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if err := ctl.ControlJob(id, req.Action); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "jobId": id, "action": req.Action})
	case "events":
		// SSE progress stream. If the client disconnects it re-syncs
		// via /runs, so no state is lost.
		s.handleEvents(w, r, id)
	case "":
		if r.Method == http.MethodPut {
			var req JobRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
				return
			}
			if err := scheduler.ValidateSchedule(req.Job.Schedule); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			req.Job.ID = id
			if err := s.storeJob(req.Job); err != nil {
				if errors.Is(err, ErrMountMissing) {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, JobResponse{Job: req.Job})
			return
		}
		if r.Method == http.MethodDelete {
			if err := s.deleteJob(id); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			// Deleting a job also deletes its runs; stored credential
			// ciphertext (if any was ever pushed) is not kept in the
			// job row — credentials live in the secrets table under
			// the mount, untouched by a job delete.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}

// listRuns returns a job's runs newest-first, each with its items.
// Without a DB there is no history to return (the runner persists
// runs to the DB; memory-only mode keeps none).
func (s *Server) listRuns(jobID string) ([]RunResponse, error) {
	out := []RunResponse{}
	s.mu.RLock()
	db := s.db
	s.mu.RUnlock()
	if db == nil {
		return out, nil
	}
	runs, err := db.ListRuns(jobID, 50)
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		items, err := db.ListRunItems(r.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, RunResponse{Run: *r, Items: items})
	}
	return out, nil
}

// handleEvents is the SSE endpoint: hello first, then the runner's
// progress/done/error events for this job as they arrive.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, jobID string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}
	ch := make(chan Event, 16)
	s.subMu.Lock()
	s.subs[jobID] = append(s.subs[jobID], ch)
	s.subMu.Unlock()
	defer func() {
		s.subMu.Lock()
		subs := s.subs[jobID]
		for i, c := range subs {
			if c == ch {
				s.subs[jobID] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
		s.subMu.Unlock()
	}()
	fmt.Fprintf(w, "event: hello\ndata: {\"jobId\": %q}\n\n", jobID)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data)
			flusher.Flush()
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
