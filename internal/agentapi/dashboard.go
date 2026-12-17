// SPDX-License-Identifier: MPL-2.0
package agentapi

// dashboard.go: GET /api/system and the speed-test endpoints
// (v0.72.70, desktop Agent Dashboard). All behind the same
// Bearer auth as /api/jobs — system details and a bandwidth
// hose are not for anonymous callers.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/version"
	"golang.org/x/sys/unix"
)

// JobStateReporter is the optional live-state path for the
// Dashboard: which jobs are running right now. The update
// endpoint also uses it to refuse switching binaries under a
// running sync. Executors without it report 0 running.
type JobStateReporter interface {
	RunningJobCount() int
	IsJobRunning(jobID string) bool
}

func (s *Server) runningCount() int {
	s.mu.RLock()
	exec := s.executor
	s.mu.RUnlock()
	if rep, ok := exec.(JobStateReporter); ok && exec != nil {
		return rep.RunningJobCount()
	}
	return 0
}

func (s *Server) jobRunning(id string) bool {
	s.mu.RLock()
	exec := s.executor
	s.mu.RUnlock()
	if rep, ok := exec.(JobStateReporter); ok && exec != nil {
		return rep.IsJobRunning(id)
	}
	return false
}

// SetRuntimeInfo tells the server where its state lives, for
// /api/system (disk + spool sizes) and /api/update (the
// updates/ directory under the config dir). cmd/agent calls
// it once at startup; tests point it at a temp dir.
func (s *Server) SetRuntimeInfo(configDir, spoolDir string) {
	s.mu.Lock()
	s.configDir = configDir
	s.spoolDir = spoolDir
	s.mu.Unlock()
}

func (s *Server) runtimeDirs() (string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.configDir, s.spoolDir
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	configDir, spoolDir := s.runtimeDirs()
	hostname, _ := os.Hostname()
	info := SystemInfo{
		AgentVersion:    version.AppVersion,
		ProtocolVersion: ProtocolVersion,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Hostname:        hostname,
		UptimeSecs:      int64(time.Since(s.startedAt).Seconds()),
		CPUCores:        runtime.NumCPU(),
		RunningCount:    s.runningCount(),
	}
	s.mu.RLock()
	info.JobCount = len(s.jobs)
	s.mu.RUnlock()
	if total, used, ok := readMemInfo(); ok {
		info.MemTotalBytes, info.MemUsedBytes, info.MemKnown = total, used, true
	}
	if configDir != "" {
		if total, free, ok := diskUsage(configDir); ok {
			info.DiskTotalBytes, info.DiskFreeBytes, info.DiskKnown = total, free, true
		}
		if ptr, err := readUpdatePointer(configDir); err == nil && ptr != nil {
			info.UpdateVersion = ptr.CurrentVersion
			info.RollbackVersion = ptr.PreviousVersion
		}
	}
	if spoolDir != "" {
		info.SpoolBytes = dirSize(spoolDir)
	}
	writeJSON(w, http.StatusOK, info)
}

// readMemInfo parses /proc/meminfo (Linux). Used = total −
// available, the number that matches what `free` calls used
// closely enough for a dashboard. Non-Linux / unreadable →
// ok=false and the UI shows 未知.
func readMemInfo() (total, used int64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var avail int64 = -1
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		}
	}
	if total <= 0 || avail < 0 {
		return 0, 0, false
	}
	return total, total - avail, true
}

func diskUsage(dir string) (total, free int64, ok bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bs := int64(st.Bsize)
	return int64(st.Blocks) * bs, int64(st.Bavail) * bs, true
}

func dirSize(dir string) int64 {
	var sum int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				sum += fi.Size()
			}
		}
		return nil
	})
	return sum
}

// --- speed test ---

const (
	speedDownloadMaxBytes = 200 << 20 // 200 MB cap per request
	speedDownloadDefault  = 50 << 20
	speedUploadMaxBytes   = 200 << 20
)

// handleSpeedDownload streams zero bytes for the desktop to
// time (desktop ← Agent). Auth'd like everything else: an
// open bandwidth hose on a public Agent would be abused.
func (s *Server) handleSpeedDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := int64(speedDownloadDefault)
	if v := r.URL.Query().Get("bytes"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bytes 参数不对"})
			return
		}
		n = parsed
	}
	if n > speedDownloadMaxBytes {
		n = speedDownloadMaxBytes
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	w.Header().Set("Cache-Control", "no-store")
	chunk := make([]byte, 64<<10)
	for n > 0 {
		m := int64(len(chunk))
		if n < m {
			m = n
		}
		written, err := w.Write(chunk[:m])
		n -= int64(written)
		if err != nil {
			return // desktop went away; nothing to report
		}
	}
}

// handleSpeedUpload drains the request body and reports how
// much arrived how fast (desktop → Agent). The desktop also
// times its side; this is the Agent's own count.
func (s *Server) handleSpeedUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	start := time.Now()
	n, err := io.Copy(io.Discard, io.LimitReader(r.Body, speedUploadMaxBytes+1))
	elapsed := time.Since(start)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上传测速数据没收完整，请重试"})
		return
	}
	writeJSON(w, http.StatusOK, speedResult(n, elapsed, ""))
}

func speedResult(n int64, elapsed time.Duration, source string) SpeedTestResult {
	mbps := 0.0
	if elapsed > 0 {
		mbps = float64(n) * 8 / elapsed.Seconds() / 1e6
	}
	return SpeedTestResult{Bytes: n, Millis: elapsed.Milliseconds(), Mbps: mbps, Source: source}
}

// internetSpeedURL is the Agent-side public download probe.
// CacheFly's test file: datacenter IPs are welcome there,
// unlike Cloudflare's speed endpoints, which 403 them
// (measured 2026-12-17 on s22871). A var so tests can point
// it at a local server.
var internetSpeedURL = "http://cachefly.cachefly.net/100mb.test"

const (
	internetSpeedMaxBytes = 100 << 20
	internetSpeedTimeout  = 20 * time.Second
)

// handleSpeedInternet measures the Agent's own public
// download: GET the probe file, count bytes for at most
// internetSpeedTimeout. This is the number that predicts
// sync speed to cloud drives — the desktop↔Agent legs only
// measure the management path.
func (s *Server) handleSpeedInternet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), internetSpeedTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, internetSpeedURL, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "公网测速请求建不起来"})
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (zy-drive-agent speedtest)")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("Agent 连不上测速源（%s），检查它的公网/DNS", hostOf(internetSpeedURL))})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("测速源返回 HTTP %d，稍后再试", resp.StatusCode)})
		return
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, internetSpeedMaxBytes))
	elapsed := time.Since(start)
	if n == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "公网测速没收到数据，检查 Agent 的公网"})
		return
	}
	writeJSON(w, http.StatusOK, speedResult(n, elapsed, hostOf(internetSpeedURL)))
}

func hostOf(rawurl string) string {
	rest := rawurl
	if i := strings.Index(rest, "://"); i >= 0 {
		rest = rest[i+3:]
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return rest
}
