// SPDX-License-Identifier: MPL-2.0
package agentapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// stateExecutor adds JobStateReporter to fakeExecutor.
type stateExecutor struct {
	fakeExecutor
	running map[string]bool
}

func (e *stateExecutor) RunningJobCount() int {
	n := 0
	for _, r := range e.running {
		if r {
			n++
		}
	}
	return n
}
func (e *stateExecutor) IsJobRunning(id string) bool { return e.running[id] }

func dashboardServer(t *testing.T, running map[string]bool) (*Server, string) {
	t.Helper()
	srv := NewServer("tok")
	dir := t.TempDir()
	spool := filepath.Join(dir, "sync-spool")
	if err := os.MkdirAll(spool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, "a.bin"), make([]byte, 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.SetRuntimeInfo(dir, spool)
	srv.SetExecutor(&stateExecutor{running: running})
	srv.jobs["job-1"] = domain.SyncJob{ID: "job-1", Name: "t"}
	return srv, dir
}

func authed(srv *Server, method, path string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestSystemInfo(t *testing.T) {
	srv, _ := dashboardServer(t, map[string]bool{"job-1": true})
	rec := authed(srv, http.MethodGet, "/api/system", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var info SystemInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Arch != runtime.GOARCH || info.CPUCores < 1 || info.JobCount != 1 || info.RunningCount != 1 {
		t.Fatalf("info=%+v", info)
	}
	if info.SpoolBytes != 1234 {
		t.Fatalf("spoolBytes=%d want 1234", info.SpoolBytes)
	}
	if runtime.GOOS == "linux" && (!info.MemKnown || info.MemTotalBytes <= 0) {
		t.Fatalf("mem not known on linux: %+v", info)
	}
	if !info.DiskKnown || info.DiskTotalBytes <= 0 {
		t.Fatalf("disk not known: %+v", info)
	}
	// Auth required.
	req := httptest.NewRequest(http.MethodGet, "/api/system", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("unauth code=%d", rec2.Code)
	}
}

func TestSpeedtestDownloadUpload(t *testing.T) {
	srv, _ := dashboardServer(t, nil)
	rec := authed(srv, http.MethodGet, "/api/speedtest/download?bytes=100000", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() != 100000 {
		t.Fatalf("download code=%d len=%d", rec.Code, rec.Body.Len())
	}
	rec = authed(srv, http.MethodGet, "/api/speedtest/download?bytes=999999999", nil)
	if rec.Body.Len() != speedDownloadMaxBytes {
		t.Fatalf("download cap len=%d", rec.Body.Len())
	}
	rec = authed(srv, http.MethodPost, "/api/speedtest/upload", make([]byte, 50000))
	var res SpeedTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Bytes != 50000 {
		t.Fatalf("upload res=%+v err=%v", res, err)
	}
}

func TestSpeedtestInternet(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "Mozilla") {
			t.Error("probe request missing UA")
		}
		_, _ = w.Write(make([]byte, 200000))
	}))
	defer probe.Close()
	old := internetSpeedURL
	internetSpeedURL = probe.URL + "/100mb.test"
	defer func() { internetSpeedURL = old }()
	srv, _ := dashboardServer(t, nil)
	rec := authed(srv, http.MethodPost, "/api/speedtest/internet", nil)
	var res SpeedTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || res.Bytes != 200000 || res.Mbps <= 0 {
		t.Fatalf("internet res=%+v code=%d body=%s", res, rec.Code, rec.Body)
	}
}

// elfBytes returns this test binary's bytes (a real ELF for
// GOARCH on Linux), optionally with e_machine patched.
func elfBytes(t *testing.T, patchMachine uint16) []byte {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if patchMachine != 0 {
		binary.LittleEndian.PutUint16(data[18:20], patchMachine)
	}
	return data
}

func stubUpdateHooks(t *testing.T, reported string) *string {
	t.Helper()
	execed := new(string)
	oldProbe, oldSched := probeBinaryVersion, scheduleExec
	probeBinaryVersion = func(ctx context.Context, path string) (string, error) { return reported, nil }
	scheduleExec = func(path string) { *execed = path }
	t.Cleanup(func() { probeBinaryVersion, scheduleExec = oldProbe, oldSched })
	return execed
}

func TestUpdateHappyPathAndRollback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ELF check is Linux-only")
	}
	execed := stubUpdateHooks(t, "9.9.9")
	srv, dir := dashboardServer(t, nil)
	rec := authed(srv, http.MethodPost, "/api/update?version=9.9.9", elfBytes(t, 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("update code=%d body=%s", rec.Code, rec.Body)
	}
	if !strings.HasSuffix(*execed, "zy-drive-agent-9.9.9") {
		t.Fatalf("execed=%q", *execed)
	}
	ptr, err := readUpdatePointer(dir)
	if err != nil || ptr == nil || ptr.CurrentVersion != "9.9.9" || ptr.PreviousVersion == "" {
		t.Fatalf("ptr=%+v err=%v", ptr, err)
	}
	// Rollback swaps back to the base install.
	rec = authed(srv, http.MethodPost, "/api/update/rollback", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback code=%d body=%s", rec.Code, rec.Body)
	}
	ptr, _ = readUpdatePointer(dir)
	if ptr.CurrentVersion == "9.9.9" || ptr.PreviousVersion != "9.9.9" {
		t.Fatalf("after rollback ptr=%+v", ptr)
	}
}

func TestUpdateRejects(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ELF check is Linux-only")
	}
	// Running job → 409, pointer untouched.
	stubUpdateHooks(t, "9.9.9")
	srv, dir := dashboardServer(t, map[string]bool{"job-1": true})
	rec := authed(srv, http.MethodPost, "/api/update?version=9.9.9", elfBytes(t, 0))
	if rec.Code != http.StatusConflict {
		t.Fatalf("running code=%d body=%s", rec.Code, rec.Body)
	}
	if ptr, _ := readUpdatePointer(dir); ptr != nil {
		t.Fatalf("pointer written despite rejection: %+v", ptr)
	}
	// Version mismatch.
	stubUpdateHooks(t, "1.2.3")
	srv, dir = dashboardServer(t, nil)
	rec = authed(srv, http.MethodPost, "/api/update?version=9.9.9", elfBytes(t, 0))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "不一致") {
		t.Fatalf("mismatch code=%d body=%s", rec.Code, rec.Body)
	}
	// Arch mismatch: patch e_machine to the other arch.
	other := uint16(183) // AARCH64
	if runtime.GOARCH == "arm64" {
		other = 62 // x86-64
	}
	rec = authed(srv, http.MethodPost, "/api/update?version=9.9.9", elfBytes(t, other))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "架构") {
		t.Fatalf("arch code=%d body=%s", rec.Code, rec.Body)
	}
	// Not an ELF at all.
	rec = authed(srv, http.MethodPost, "/api/update?version=9.9.9", []byte("hello"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-elf code=%d body=%s", rec.Code, rec.Body)
	}
	// No temp files left behind after rejections.
	entries, _ := os.ReadDir(filepath.Join(dir, "updates"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
	// Rollback with no previous → 400 human error.
	rec = authed(srv, http.MethodPost, "/api/update/rollback", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rollback-none code=%d body=%s", rec.Code, rec.Body)
	}
}

func TestCompareVersions(t *testing.T) {
	if compareVersions("0.72.70", "0.72.69") <= 0 || compareVersions("0.72.69", "0.72.70") >= 0 ||
		compareVersions("1.0.0", "1.0.0") != 0 {
		t.Fatal("compareVersions wrong")
	}
}

func TestClientDashboardRoundTrip(t *testing.T) {
	srv, _ := dashboardServer(t, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := NewClient(ts.URL, "tok")
	ctx := context.Background()
	sys, err := c.System(ctx)
	if err != nil || sys.JobCount != 1 {
		t.Fatalf("system=%+v err=%v", sys, err)
	}
	dl, err := c.SpeedDownload(ctx, 100000)
	if err != nil || dl.Bytes != 100000 {
		t.Fatalf("dl=%+v err=%v", dl, err)
	}
	ul, err := c.SpeedUpload(ctx, 100000)
	if err != nil || ul.Bytes != 100000 {
		t.Fatalf("ul=%+v err=%v", ul, err)
	}
	jobs, err := c.ListJobs(ctx)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs=%v err=%v", jobs, err)
	}
	if err := c.DeleteJob(ctx, "job-1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
}
