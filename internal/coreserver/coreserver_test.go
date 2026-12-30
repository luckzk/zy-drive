// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	db, err := cache.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	application := app.New(db, storage.Default(), transfer.NewQueue(db))
	return New(application, Options{Token: "test-token"})
}

func rpc(t *testing.T, s *Server, body string, token string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/rpc", strings.NewReader(body))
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

// Every DesktopService method must be dispatchable: signature
// shapes limited to (), (error), (T), (T, error) with an
// optional leading context.Context (plan §4.1).
func TestAllMethodShapesDispatchable(t *testing.T) {
	s := newTestServer(t)
	if s.MethodCount() < 198 {
		t.Fatalf("MethodCount = %d, want >= 198", s.MethodCount())
	}
	for name, fn := range s.methods {
		typ := fn.Type()
		for i := 0; i < typ.NumIn(); i++ {
			if typ.In(i) == ctxType && i != 0 {
				t.Errorf("%s: context.Context not first parameter", name)
			}
		}
		switch typ.NumOut() {
		case 0:
		case 1:
		case 2:
			if typ.Out(1) != errType {
				t.Errorf("%s: second return is %v, want error", name, typ.Out(1))
			}
		default:
			t.Errorf("%s: %d returns, unsupported", name, typ.NumOut())
		}
	}
}

func TestRPCListMountsAndAuth(t *testing.T) {
	s := newTestServer(t)
	code, out := rpc(t, s, `{"method":"DesktopService.ListMounts","args":[]}`, "test-token")
	if code != http.StatusOK {
		t.Fatalf("ListMounts code = %d, out = %v", code, out)
	}
	if _, ok := out["result"]; !ok {
		t.Fatalf("ListMounts out = %v, want result key", out)
	}
	if code, _ := rpc(t, s, `{"method":"DesktopService.ListMounts","args":[]}`, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token code = %d, want 401", code)
	}
	if code, _ := rpc(t, s, `{"method":"DesktopService.Nope","args":[]}`, "test-token"); code != http.StatusNotFound {
		t.Fatalf("unknown method code = %d, want 404", code)
	}
}

// Method errors surface as 200 {"error": ...} so the bridge can
// rethrow them as CallError (the RPC error semantics).
func TestRPCMethodErrorShape(t *testing.T) {
	s := newTestServer(t)
	// GetLastActiveMount on a fresh DB: either a value or an
	// error, but always the documented envelope.
	code, out := rpc(t, s, `{"method":"DesktopService.Browse","args":["no-such-mount",""]}`, "test-token")
	if code != http.StatusOK {
		t.Fatalf("Browse code = %d", code)
	}
	if _, hasErr := out["error"]; !hasErr {
		if _, hasRes := out["result"]; !hasRes {
			t.Fatalf("Browse out = %v, want error or result", out)
		}
	}
}

func TestCallMethodArgDecoding(t *testing.T) {
	type svc struct{}
	_ = svc{}
	fn := reflect.ValueOf(func(ctx context.Context, a string, b int) (string, error) {
		return a + strings.Repeat("x", b), nil
	})
	got, err := callMethod(context.Background(), fn,
		[]json.RawMessage{json.RawMessage(`"hi"`), json.RawMessage(`3`)})
	if err != nil || got != "hixxx" {
		t.Fatalf("callMethod = %v, %v", got, err)
	}
	if _, err := callMethod(context.Background(), fn, nil); err == nil {
		t.Fatal("missing args: want error")
	}
}

// A panicking DesktopService method must come back as an
// error, not take the core process down.
func TestCallMethodPanicRecovered(t *testing.T) {
	fn := reflect.ValueOf(func() (string, error) { panic("boom") })
	if _, err := callMethod(context.Background(), fn, nil); err == nil ||
		!strings.Contains(err.Error(), "boom") {
		t.Fatalf("callMethod panic: err = %v, want recovered boom", err)
	}
}

// Close must end an open /api/events stream promptly, or
// http.Server.Shutdown waits out its timeout on quit.
func TestCloseEndsEventStream(t *testing.T) {
	s := newTestServer(t)
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/events", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer resp.Body.Close()
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatalf("read connected line: %v", err)
	}
	s.Close()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, resp.Body)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream ended with error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event stream still open 2s after Close")
	}
}

// TestMenuActionQueuedWithoutSubscriber: a menu click
// broadcast while no page is subscribed (reload gap /
// SSE reconnect) is delivered to the next subscriber
// instead of vanishing; exit-request never queues.
func TestMenuActionQueuedWithoutSubscriber(t *testing.T) {
	s := newTestServer(t)
	s.BroadcastShellEventPayload("zydrive:menu-action",
		json.RawMessage(`{"action":"gallery"}`))
	s.BroadcastShellEvent("zydrive:exit-request")

	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.Host = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer test-token")
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(rec, req.WithContext(ctx))
		close(done)
	}()
	// Give the handler a beat to flush the queue, then end
	// the stream and read what it wrote.
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("events handler did not end after cancel")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "event: zydrive:menu-action") ||
		!strings.Contains(body, `"action":"gallery"`) {
		t.Fatalf("queued menu-action not delivered: %q", body)
	}
	if strings.Contains(body, "exit-request") {
		t.Fatalf("exit-request must never queue/replay: %q", body)
	}
}

// TestRPCBodyLimitAndHumanErrors: the body bound carries
// a 50 MB image's base64, and protocol failures answer
// {"error": 人话} JSON (413 named as too-large) instead
// of plain text the shell misreads as 没连上核心.
func TestRPCBodyLimitAndHumanErrors(t *testing.T) {
	// 50 MiB -> base64 length, plus JSON wrapper margin.
	if want := (50<<20+2)/3*4 + 1024; rpcMaxBodyBytes < want {
		t.Fatalf("rpcMaxBodyBytes = %d, want >= %d (50 MB image base64)", rpcMaxBodyBytes, want)
	}
	s := newTestServer(t)

	code, out := rpc(t, s, `{"method":"DesktopService.Nope","args":[]}`, "test-token")
	if code != http.StatusNotFound || out["error"] == nil ||
		!strings.Contains(out["error"].(string), "更新") {
		t.Fatalf("unknown method = %d %v, want 404 human JSON error", code, out)
	}

	code, out = rpc(t, s, `not json`, "test-token")
	if code != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("bad json = %d %v, want 400 JSON error", code, out)
	}

	// One byte over the bound: 413 with the size limit
	// named, in the same JSON shape.
	big := `{"method":"DesktopService.ListMounts","args":["` +
		strings.Repeat("A", rpcMaxBodyBytes) + `"]}`
	code, out = rpc(t, s, big, "test-token")
	if code != http.StatusRequestEntityTooLarge || out["error"] == nil ||
		!strings.Contains(out["error"].(string), "50 MB") {
		t.Fatalf("oversize body = %d %v, want 413 naming 50 MB", code, out)
	}
}
