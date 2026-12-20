// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// fakeExecutor records RunNow calls and job notifications.
type fakeExecutor struct {
	ran      []string
	upserted []domain.SyncJob
	deleted  []string
	// importDB / importDir turn ImportBundlePlain into a
	// minimal real install for the /api/bundles tests: job rows
	// land in the test DB and the raw bundle is archived to
	// importDir/<jobID>.json (0600). Unset, it just records.
	importDB  *cache.DB
	importDir string
	imported  []Bundle
}

func (f *fakeExecutor) RunNow(ctx context.Context, jobID string) (string, error) {
	f.ran = append(f.ran, jobID)
	return "run-123", nil
}

func (f *fakeExecutor) JobUpserted(job domain.SyncJob) { f.upserted = append(f.upserted, job) }
func (f *fakeExecutor) JobDeleted(jobID string)        { f.deleted = append(f.deleted, jobID) }

// ImportBundlePlain records the bundle and, when importDB /
// importDir are set, persists its jobs and archives the raw
// bytes — enough for the handler test to assert the job is
// really stored and the archive file really exists.
func (f *fakeExecutor) ImportBundlePlain(bundle *Bundle, raw []byte) (*Bundle, error) {
	f.imported = append(f.imported, *bundle)
	if f.importDB != nil {
		for i := range bundle.Jobs {
			if err := f.importDB.SaveSyncJob(&bundle.Jobs[i]); err != nil {
				return nil, err
			}
		}
	}
	if f.importDir != "" {
		for _, j := range bundle.Jobs {
			if err := os.WriteFile(filepath.Join(f.importDir, j.ID+".json"), raw, 0o600); err != nil {
				return nil, err
			}
		}
	}
	return bundle, nil
}

// bareExecutor implements only Executor, not BundleImporter:
// an Agent build that predates the push endpoint. It embeds
// nothing — embedding fakeExecutor would promote its
// ImportBundlePlain method and defeat the point.
type bareExecutor struct{}

func (b *bareExecutor) RunNow(ctx context.Context, jobID string) (string, error) {
	return "run-123", nil
}
func (b *bareExecutor) JobUpserted(job domain.SyncJob) {}
func (b *bareExecutor) JobDeleted(jobID string)        {}

func newTestServer(t *testing.T) (*Server, *cache.DB, *fakeExecutor) {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	srv := NewServer("test-token")
	if err := srv.SetStore(db); err != nil {
		t.Fatal(err)
	}
	exec := &fakeExecutor{}
	srv.SetExecutor(exec)
	return srv, db, exec
}

// seedMounts stores bare mount rows so a job referencing them
// passes the B7a mount-existence check in storeJob.
func seedMounts(t *testing.T, db *cache.DB, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := db.SaveMount(&domain.Mount{
			ID: id, DisplayName: id, Provider: domain.ProviderS3,
		}, map[string]string{}); err != nil {
			t.Fatalf("seed mount %s: %v", id, err)
		}
	}
}

func doReq(t *testing.T, srv *Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(data)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestServerJobsPersistAndValidate(t *testing.T) {
	srv, db, exec := newTestServer(t)
	seedMounts(t, db, "mnt-a", "mnt-b")
	job := domain.SyncJob{
		ID: "job-1", Name: "照片同步", SrcMount: "mnt-a", DstMount: "mnt-b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
		Schedule: "daily 02:00", Enabled: true,
	}
	rec := doReq(t, srv, http.MethodPost, "/api/jobs", "test-token", JobRequest{Job: job})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/jobs = %d, body %s, want 201", rec.Code, rec.Body.String())
	}
	// Persisted: a fresh server over the same DB sees it.
	srv2 := NewServer("test-token")
	if err := srv2.SetStore(db); err != nil {
		t.Fatal(err)
	}
	rec = doReq(t, srv2, http.MethodGet, "/api/jobs", "test-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs = %d", rec.Code)
	}
	var jobs []JobResponse
	if err := json.NewDecoder(rec.Body).Decode(&jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Job.ID != "job-1" || jobs[0].Job.Schedule != "daily 02:00" {
		t.Fatalf("jobs = %+v, want [job-1 daily 02:00]", jobs)
	}
	if len(exec.upserted) != 1 || exec.upserted[0].ID != "job-1" {
		t.Fatalf("executor upserted = %+v, want [job-1]", exec.upserted)
	}
	// A bad schedule is rejected, not stored.
	bad := job
	bad.ID = "job-bad"
	bad.Schedule = "every friday"
	rec = doReq(t, srv, http.MethodPost, "/api/jobs", "test-token", JobRequest{Job: bad})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad schedule POST = %d, want 400", rec.Code)
	}
	// B7a: a job referencing a mount the Agent never imported
	// is refused (400), not stored to fail at 02:00.
	unknown := job
	unknown.ID = "job-unknown-mount"
	unknown.DstMount = "mnt-gone"
	rec = doReq(t, srv, http.MethodPost, "/api/jobs", "test-token", JobRequest{Job: unknown})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown-mount POST = %d, body %s, want 400", rec.Code, rec.Body.String())
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 1 {
		t.Fatalf("jobs in DB = %d, want 1 (the refused job must not be stored)", len(jobs))
	}
	// Runs start empty.
	rec = doReq(t, srv, http.MethodGet, "/api/jobs/job-1/runs", "test-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /runs = %d", rec.Code)
	}
	var runs []RunResponse
	if err := json.NewDecoder(rec.Body).Decode(&runs); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("runs = %+v, want []", runs)
	}
	// Immediate run goes to the executor and returns its run id.
	rec = doReq(t, srv, http.MethodPost, "/api/jobs/job-1/run", "test-token", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /run = %d, body %s, want 202", rec.Code, rec.Body.String())
	}
	var runResp map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&runResp); err != nil {
		t.Fatal(err)
	}
	if runResp["runId"] != "run-123" {
		t.Fatalf("run response = %+v, want runId run-123", runResp)
	}
	if len(exec.ran) != 1 || exec.ran[0] != "job-1" {
		t.Fatalf("executor ran = %v, want [job-1]", exec.ran)
	}
	// Unknown job: 404.
	rec = doReq(t, srv, http.MethodPost, "/api/jobs/nope/run", "test-token", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST /run unknown job = %d, want 404", rec.Code)
	}
	// No token: 401.
	rec = doReq(t, srv, http.MethodGet, "/api/jobs", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d, want 401", rec.Code)
	}
	// Delete removes the job (and notifies the executor).
	rec = doReq(t, srv, http.MethodDelete, "/api/jobs/job-1", "test-token", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", rec.Code)
	}
	if len(exec.deleted) != 1 || exec.deleted[0] != "job-1" {
		t.Fatalf("executor deleted = %v, want [job-1]", exec.deleted)
	}
	jobs2, err := db.ListSyncJobs()
	if err != nil || len(jobs2) != 0 {
		t.Fatalf("jobs in DB after delete = %d, %v, want 0", len(jobs2), err)
	}
}

func TestServerRunWithoutExecutor(t *testing.T) {
	srv, db, _ := newTestServer(t)
	seedMounts(t, db, "a", "b")
	srv.SetExecutor(nil)
	job := domain.SyncJob{ID: "job-1", Name: "x", SrcMount: "a", DstMount: "b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent}
	rec := doReq(t, srv, http.MethodPost, "/api/jobs", "test-token", JobRequest{Job: job})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d", rec.Code)
	}
	rec = doReq(t, srv, http.MethodPost, "/api/jobs/job-1/run", "test-token", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /run without executor = %d, want 503", rec.Code)
	}
}

// lockedRecorder serialises ResponseRecorder access: the
// SSE handler writes from its own goroutine while the test
// polls the body — a bare recorder races under -race.
type lockedRecorder struct {
	*httptest.ResponseRecorder
	mu sync.Mutex
}

func (r *lockedRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ResponseRecorder.Write(p)
}

func (r *lockedRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ResponseRecorder.WriteHeader(code)
}

func (r *lockedRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ResponseRecorder.Flush()
}

func (r *lockedRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Body.String()
}

func TestServerSSEHello(t *testing.T) {
	srv, _, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/jobs/job-1/events", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	ctx, cancel := context.WithCancel(context.Background())
	req = req.WithContext(ctx)
	rec := &lockedRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Handler().ServeHTTP(rec, req)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(rec.body(), "event: hello") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if !strings.Contains(rec.body(), "event: hello") {
		t.Fatalf("SSE body = %q, want a hello event", rec.body())
	}
}

// fakeDeleter implements the v0.24.0 full job-delete path.
type fakeDeleter struct {
	*fakeExecutor
	deletedJobs []string
}

func (f *fakeDeleter) DeleteJob(jobID string) error {
	f.deletedJobs = append(f.deletedJobs, jobID)
	return nil
}

func TestServerDeleteJobIdempotent(t *testing.T) {
	srv, _, _ := newTestServer(t)
	// Deleting a job that was never there returns 204, not 404
	// (desktop outbox replay must be idempotent).
	rec := doReq(t, srv, http.MethodDelete, "/api/jobs/job-does-not-exist", "test-token", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE missing job = %d, body %s, want 204", rec.Code, rec.Body.String())
	}
}

func TestServerDeleteJobUsesFullCleanup(t *testing.T) {
	srv, db, exec := newTestServer(t)
	d := &fakeDeleter{fakeExecutor: exec}
	srv.SetExecutor(d)
	job := domain.SyncJob{
		ID: "job-1", Name: "照片同步", SrcMount: "mnt-a", DstMount: "mnt-b",
		Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
		Schedule: "daily 02:00", Enabled: true,
	}
	if err := db.SaveSyncJob(&job); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, srv, http.MethodDelete, "/api/jobs/job-1", "test-token", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE job-1 = %d, body %s, want 204", rec.Code, rec.Body.String())
	}
	if len(d.deletedJobs) != 1 || d.deletedJobs[0] != "job-1" {
		t.Fatalf("DeleteJob calls = %v, want [job-1]", d.deletedJobs)
	}
}

func pushBundle(t *testing.T) Bundle {
	t.Helper()
	return Bundle{
		Version: 2, ExportedAt: time.Now().UTC(),
		AgentName: "测试服务器", Scope: "task", TaskID: "job-push-1",
		Mounts: []BundleMount{
			{Mount: domain.Mount{ID: "mnt-a", DisplayName: "源桶", Provider: domain.ProviderS3},
				Config:      map[string]string{"endpoint": "http://127.0.0.1:9", "region": "us-east-1", "bucket": "bkt-a"},
				Credentials: BundleCredentials{AccessKey: "ak-a", SecretKey: "sk-a"}},
			{Mount: domain.Mount{ID: "mnt-b", DisplayName: "目标桶", Provider: domain.ProviderS3},
				Config:      map[string]string{"endpoint": "http://127.0.0.1:9", "region": "us-east-1", "bucket": "bkt-b"},
				Credentials: BundleCredentials{AccessKey: "ak-b", SecretKey: "sk-b"}},
		},
		Jobs: []domain.SyncJob{{
			ID: "job-push-1", Name: "推送任务", SrcMount: "mnt-a", DstMount: "mnt-b",
			Direction: domain.DirectionCopy, RunOn: domain.RunOnAgent, AgentID: "ag-1",
			Schedule: "daily 02:00", Enabled: true,
		}},
	}
}

func TestServerPushBundle(t *testing.T) {
	srv, db, exec := newTestServer(t)
	exec.importDB = db
	exec.importDir = t.TempDir()
	b := pushBundle(t)

	// No token: 401, nothing imported.
	rec := doReq(t, srv, http.MethodPost, "/api/bundles", "", b)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST /api/bundles = %d, want 401", rec.Code)
	}
	if jobs, _ := db.ListSyncJobs(); len(jobs) != 0 {
		t.Fatalf("jobs after unauthenticated push = %d, want 0", len(jobs))
	}
	// Wrong method: 405.
	rec = doReq(t, srv, http.MethodGet, "/api/bundles", "test-token", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/bundles = %d, want 405", rec.Code)
	}
	// Illegal bundle: taskId does not match the job.
	bad := pushBundle(t)
	bad.TaskID = "job-someone-else"
	rec = doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", bad)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched taskId POST = %d, body %s, want 400", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "error") {
		t.Fatalf("400 body = %s, want a human error message", rec.Body.String())
	}
	// Illegal bundle: a RunOn=local job can never run on an Agent.
	local := pushBundle(t)
	local.Jobs[0].RunOn = domain.RunOnLocal
	rec = doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", local)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("local job POST = %d, want 400", rec.Code)
	}
	// Illegal job ID (path traversal): 400.
	traversal := pushBundle(t)
	traversal.Jobs[0].ID = "../evil"
	traversal.TaskID = "../evil"
	rec = doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", traversal)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal job ID POST = %d, want 400", rec.Code)
	}

	// Success: 201 + job name/id/mount count.
	rec = doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", b)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/bundles = %d, body %s, want 201", rec.Code, rec.Body.String())
	}
	var resp BundlePushResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.JobID != "job-push-1" || resp.JobName != "推送任务" || resp.MountCount != 2 {
		t.Fatalf("push response = %+v, want job-push-1/推送任务/2 mounts", resp)
	}
	if len(exec.imported) != 1 || exec.imported[0].Jobs[0].ID != "job-push-1" {
		t.Fatalf("executor imported = %v, want [job-push-1]", exec.imported)
	}
	// The job is really in the DB…
	jobs, err := db.ListSyncJobs()
	if err != nil || len(jobs) != 1 || jobs[0].ID != "job-push-1" {
		t.Fatalf("jobs in DB = %+v, %v, want [job-push-1]", jobs, err)
	}
	// …the archive file really exists (0600, raw bytes)…
	arch := filepath.Join(exec.importDir, "job-push-1.json")
	st, err := os.Stat(arch)
	if err != nil {
		t.Fatalf("archive file missing: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("archive perm = %v, want 0600", st.Mode())
	}
	// …and the in-memory read cache sees the job without a restart.
	rec = doReq(t, srv, http.MethodGet, "/api/jobs", "test-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs = %d", rec.Code)
	}
	var listed []JobResponse
	if err := json.NewDecoder(rec.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Job.ID != "job-push-1" {
		t.Fatalf("listed jobs = %+v, want [job-push-1]", listed)
	}
}

func TestServerPushBundleWithoutImporter(t *testing.T) {
	srv, _, _ := newTestServer(t)
	// Executor without the BundleImporter method: 503.
	srv.SetExecutor(&bareExecutor{})
	rec := doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", pushBundle(t))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST without importer = %d, body %s, want 503", rec.Code, rec.Body.String())
	}
	// No executor at all: 503 too.
	srv.SetExecutor(nil)
	rec = doReq(t, srv, http.MethodPost, "/api/bundles", "test-token", pushBundle(t))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST without executor = %d, want 503", rec.Code)
	}
}
