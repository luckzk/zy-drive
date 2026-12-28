// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func menuReq(t *testing.T, s *Server, method, path, body, token string) (int, map[string]any) {
	t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Host = "127.0.0.1:1234"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// GET /api/menu-status returns the MenuBarStatus shape the
// shell renders, behind the same bearer auth as /api/rpc.
func TestMenuStatusShapeAndAuth(t *testing.T) {
	s := newTestServer(t)
	code, out := menuReq(t, s, http.MethodGet, "/api/menu-status", "", "test-token")
	if code != http.StatusOK {
		t.Fatalf("menu-status code = %d, out = %v", code, out)
	}
	for _, key := range []string{
		"version", "runningJobs", "uploadBps", "downloadBps",
		"mountedCount", "mounts", "expiredMounts", "lastSyncAt",
		"activeTransfers", "unavailableJobs", "failedJobs",
		"header", "waitingConfirmJobs", "pausedJobs", "pausableJobs",
		"agentMissingJobs", "neverRanJobs", "cancelledJobs",
		"interruptedJobs", "runningTransfers", "queuedTransfers",
		"pausedTransfers", "failedTransfers", "interruptedTransfers",
		"mountErrorCount", "mountUnknownCount", "mountPendingCount",
		"jobs", "imageHost", "recentImages",
	} {
		if _, ok := out[key]; !ok {
			t.Errorf("menu-status missing key %q (out = %v)", key, out)
		}
	}
	// Empty slices are [], never null.
	for _, key := range []string{"runningJobs", "mounts", "expiredMounts", "jobs", "recentImages"} {
		if arr, ok := out[key].([]any); !ok || arr == nil {
			t.Errorf("menu-status %q = %v, want []", key, out[key])
		}
	}
	ih, ok := out["imageHost"].(map[string]any)
	if !ok {
		t.Fatalf("imageHost = %v, want object", out["imageHost"])
	}
	for _, key := range []string{"configured", "mountId", "mountName", "folder", "status"} {
		if _, ok := ih[key]; !ok {
			t.Errorf("imageHost missing key %q (%v)", key, ih)
		}
	}
	if code, _ := menuReq(t, s, http.MethodGet, "/api/menu-status", "", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("menu-status wrong token code = %d, want 401", code)
	}
	if code, _ := menuReq(t, s, http.MethodPost, "/api/menu-status", "", "test-token"); code != http.StatusMethodNotAllowed {
		t.Fatalf("menu-status POST code = %d, want 405", code)
	}
}

// POST /api/menu-action: pause-all on an idle app is a
// clean ok, run-job on a missing job and an unknown
// action come back as {ok:false, error:"人话"} at 200.
func TestMenuAction(t *testing.T) {
	s := newTestServer(t)

	code, out := menuReq(t, s, http.MethodPost, "/api/menu-action",
		`{"action":"pause-all"}`, "test-token")
	if code != http.StatusOK || out["ok"] != true || out["paused"] != float64(0) ||
		out["unknown"] != float64(0) {
		t.Fatalf("pause-all = %d %v, want 200 ok paused=0 unknown=0", code, out)
	}

	code, out = menuReq(t, s, http.MethodPost, "/api/menu-action",
		`{"action":"run-job","jobId":"no-such-job"}`, "test-token")
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("run-job unknown = %d %v, want 200 ok=false", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "找不到这个同步任务") ||
		strings.HasPrefix(msg, "app: ") {
		t.Fatalf("run-job error = %q, want human copy without app: prefix", msg)
	}

	code, out = menuReq(t, s, http.MethodPost, "/api/menu-action",
		`{"action":"explode"}`, "test-token")
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("unknown action = %d %v, want 200 ok=false", code, out)
	}
	if msg, _ := out["error"].(string); msg == "" {
		t.Fatalf("unknown action error empty: %v", out)
	}

	if code, _ := menuReq(t, s, http.MethodPost, "/api/menu-action",
		`{"action":"pause-all"}`, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("menu-action wrong token code = %d, want 401", code)
	}
	if code, _ := menuReq(t, s, http.MethodPost, "/api/menu-action",
		`not json`, "test-token"); code != http.StatusBadRequest {
		t.Fatalf("menu-action bad body code = %d, want 400", code)
	}
}

// shell-event forwards an optional payload as the SSE
// data verbatim (zydrive:menu-action routing), and keeps
// the old {} data when no payload rides along
// (exit-request must not regress).
func TestShellEventPayloadForwarding(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	defer s.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.Contains(line, "connected") {
		t.Fatalf("connected line = %q, %v", line, err)
	}

	post := func(body string) {
		t.Helper()
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/shell-event", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-token")
		pr, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("POST shell-event: %v", err)
		}
		pr.Body.Close()
		if pr.StatusCode != http.StatusNoContent {
			t.Fatalf("POST shell-event %s: code = %d, want 204", body, pr.StatusCode)
		}
	}
	// nextEvent reads one SSE event (event:/data: lines),
	// skipping blank lines and heartbeats.
	nextEvent := func() (string, string) {
		t.Helper()
		type result struct{ name, data string }
		ch := make(chan result, 1)
		go func() {
			var name, data string
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					ch <- result{name, data}
					return
				}
				line = strings.TrimRight(line, "\n")
				switch {
				case strings.HasPrefix(line, "event: "):
					name = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					data = strings.TrimPrefix(line, "data: ")
					ch <- result{name, data}
					return
				}
			}
		}()
		select {
		case r := <-ch:
			return r.name, r.data
		case <-time.After(3 * time.Second):
			t.Fatal("no SSE event within 3s")
			return "", ""
		}
	}

	post(`{"name":"zydrive:menu-action","payload":{"action":"gallery"}}`)
	if name, data := nextEvent(); name != "zydrive:menu-action" || data != `{"action":"gallery"}` {
		t.Fatalf("payload event = %q %q, want zydrive:menu-action {\"action\":\"gallery\"}", name, data)
	}

	post(`{"name":"zydrive:exit-request"}`)
	if name, data := nextEvent(); name != "zydrive:exit-request" || data != `{}` {
		t.Fatalf("bare event = %q %q, want zydrive:exit-request {}", name, data)
	}
}

// GET /api/menu-status?light=1 is the badge-poll shape:
// exactly {version, expiredMounts}, expiredMounts [] not
// null. GET /api/menu-image-host is exactly the 图床
// target object. Both sit behind the same bearer auth.
func TestMenuStatusLightAndImageHost(t *testing.T) {
	s := newTestServer(t)

	code, out := menuReq(t, s, http.MethodGet, "/api/menu-status?light=1", "", "test-token")
	if code != http.StatusOK {
		t.Fatalf("menu-status?light=1 code = %d, out = %v", code, out)
	}
	if len(out) != 2 {
		t.Fatalf("light shape = %v, want exactly {version, expiredMounts}", out)
	}
	if _, ok := out["version"].(string); !ok {
		t.Fatalf("light version = %v, want string", out["version"])
	}
	if arr, ok := out["expiredMounts"].([]any); !ok || arr == nil || len(arr) != 0 {
		t.Fatalf("light expiredMounts = %v, want []", out["expiredMounts"])
	}
	if code, _ := menuReq(t, s, http.MethodGet, "/api/menu-status?light=1", "", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("light wrong token code = %d, want 401", code)
	}

	code, out = menuReq(t, s, http.MethodGet, "/api/menu-image-host", "", "test-token")
	if code != http.StatusOK {
		t.Fatalf("menu-image-host code = %d, out = %v", code, out)
	}
	if len(out) != 5 {
		t.Fatalf("menu-image-host shape = %v, want exactly {configured, mountId, mountName, folder, status}", out)
	}
	for _, key := range []string{"configured", "mountId", "mountName", "folder", "status"} {
		if _, ok := out[key]; !ok {
			t.Errorf("menu-image-host missing key %q (%v)", key, out)
		}
	}
	if out["configured"] != false || out["status"] != "none" {
		t.Fatalf("menu-image-host = %v, want configured=false status=none on an empty app", out)
	}
	if code, _ := menuReq(t, s, http.MethodGet, "/api/menu-image-host", "", "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("menu-image-host wrong token code = %d, want 401", code)
	}
	if code, _ := menuReq(t, s, http.MethodPost, "/api/menu-image-host", "", "test-token"); code != http.StatusMethodNotAllowed {
		t.Fatalf("menu-image-host POST code = %d, want 405", code)
	}
}
