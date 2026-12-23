// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The shell broker round-trip: RequestShell broadcasts a
// shell:pick-files SSE event carrying an id; the shell POSTs
// /api/shell-result with that id and the hook unblocks.
func TestShellBrokerPickFiles(t *testing.T) {
	s := newTestServer(t)
	ch := make(chan sseEvent, 4)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()

	done := make(chan []string, 1)
	go func() {
		paths, err := s.PickFilesHook(context.Background())
		if err != nil {
			t.Errorf("PickFilesHook: %v", err)
		}
		done <- paths
	}()

	var req shellRequest
	select {
	case ev := <-ch:
		if ev.name != "shell:pick-files" {
			t.Fatalf("event = %q, want shell:pick-files", ev.name)
		}
		req = ev.data.(shellRequest)
	case <-time.After(2 * time.Second):
		t.Fatal("no shell request broadcast")
	}

	body, _ := json.Marshal(map[string]any{"id": req.ID, "paths": []string{"/tmp/a.txt"}})
	httpReq := httptest.NewRequest(http.MethodPost, "/api/shell-result", strings.NewReader(string(body)))
	httpReq.Host = "127.0.0.1:1234"
	httpReq.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httpReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("shell-result code = %d", rec.Code)
	}
	select {
	case paths := <-done:
		if len(paths) != 1 || paths[0] != "/tmp/a.txt" {
			t.Fatalf("paths = %v", paths)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hook did not unblock")
	}
}

// Stage 2: the token must not ride a URL query param anymore
// (bridge uses fetch-stream with an Authorization header).
func TestQueryTokenRejected(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/exit-state?token=test-token", nil)
	req.Host = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("query token code = %d, want 401", rec.Code)
	}
}

func TestExitStateShape(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/exit-state", nil)
	req.Host = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exit-state code = %d body=%s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("exit-state json: %v", err)
	}
	for _, k := range []string{"dirtyCount", "dirtyBytes", "openFiles", "runningSyncJobs", "activeTransfers"} {
		if _, ok := out[k]; !ok {
			t.Fatalf("exit-state missing %q: %v", k, out)
		}
	}
}

// Contract: the generated TS client (frontend/src/mygo.ts) and
// the Go DesktopService must expose the identical method set —
// the shell bridge dispatches by name, so drift here is a
// runtime 404 in the shell build only.
func TestMethodSetMatchesGeneratedClient(t *testing.T) {
	s := newTestServer(t)
	raw, err := os.ReadFile(filepath.Join("..", "..", "frontend", "src", "mygo.ts"))
	if err != nil {
		t.Fatalf("read mygo.ts: %v", err)
	}
	re := regexp.MustCompile(`"DesktopService\.([A-Za-z0-9]+)"`)
	ts := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
		ts[m[1]] = true
	}
	if len(ts) != len(s.methods) {
		t.Fatalf("mygo.ts methods = %d, Go methods = %d", len(ts), len(s.methods))
	}
	for name := range s.methods {
		if !ts[name] {
			t.Errorf("Go method %s missing from mygo.ts", name)
		}
	}
	for name := range ts {
		if _, ok := s.methods[name]; !ok {
			t.Errorf("mygo.ts method %s missing from Go DesktopService", name)
		}
	}
}
