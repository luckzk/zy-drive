// SPDX-License-Identifier: MPL-2.0
package player

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ipc_test.go — the IPC client against a fake mpv: a Unix
// socket server that speaks mpv's real JSON line protocol.
// Request/response shapes below are copied from real mpv
// traffic ({"request_id":1,"error":"success","data":...} and
// {"event":"file-loaded"}).

// fakeMpv is a scriptable mpv stand-in for IPC tests. The
// handler answers each command; the test can also push events
// into the client with Emit.
type fakeMpv struct {
	t        *testing.T
	ln       net.Listener
	sockPath string
	conn     net.Conn
	mu       sync.Mutex
	seen     [][]any // commands received, in order
	// handler, when set, answers a command (cmd name, args)
	// with (data, error-string). Default: success, data nil.
	handler func(cmd string, args []any) (any, string)
	done    chan struct{}
}

func startFakeMpv(t *testing.T) *fakeMpv {
	t.Helper()
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "mpv.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeMpv{t: t, ln: ln, sockPath: sockPath, done: make(chan struct{})}
	go f.serve()
	t.Cleanup(func() {
		close(f.done)
		_ = ln.Close()
		if f.conn != nil {
			_ = f.conn.Close()
		}
	})
	return f
}

func (f *fakeMpv) serve() {
	conn, err := f.ln.Accept()
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conn = conn
	f.mu.Unlock()
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		select {
		case <-f.done:
			return
		default:
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		cmdArr, _ := msg["command"].([]any)
		if len(cmdArr) == 0 {
			continue
		}
		cmd, _ := cmdArr[0].(string)
		f.mu.Lock()
		f.seen = append(f.seen, cmdArr)
		handler := f.handler
		f.mu.Unlock()
		var data any
		errStr := "success"
		if handler != nil {
			data, errStr = handler(cmd, cmdArr[1:])
		}
		resp := map[string]any{"request_id": msg["request_id"], "error": errStr}
		if data != nil {
			resp["data"] = data
		}
		b, _ := json.Marshal(resp)
		if _, err := conn.Write(append(b, '\n')); err != nil {
			return
		}
	}
}

// Emit sends one event object to the client.
func (f *fakeMpv) Emit(ev map[string]any) {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn == nil {
		return
	}
	b, _ := json.Marshal(ev)
	_, _ = conn.Write(append(b, '\n'))
}

// Seen returns the commands received so far (copied).
func (f *fakeMpv) Seen() [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]any, len(f.seen))
	copy(out, f.seen)
	return out
}

func TestIPCCommandResponse(t *testing.T) {
	f := startFakeMpv(t)
	f.handler = func(cmd string, args []any) (any, string) {
		if cmd == "get_property" && len(args) > 0 && args[0] == "duration" {
			return float64(120.5), "success"
		}
		return nil, "success"
	}
	c, err := dialIPC(f.sockPath, nil)
	if err != nil {
		t.Fatalf("dialIPC: %v", err)
	}
	defer c.Close()
	v, err := c.GetProperty("duration")
	if err != nil {
		t.Fatalf("GetProperty: %v", err)
	}
	if v != float64(120.5) {
		t.Fatalf("GetProperty(duration) = %v, want 120.5", v)
	}
	// A second, concurrent command must get its own response.
	done := make(chan error, 1)
	go func() {
		_, err := c.GetProperty("pause")
		done <- err
	}()
	if _, err := c.GetProperty("time-pos"); err != nil {
		t.Fatalf("GetProperty(time-pos): %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("concurrent GetProperty: %v", err)
	}
	seen := f.Seen()
	if len(seen) != 3 {
		t.Fatalf("seen %d commands, want 3: %v", len(seen), seen)
	}
}

func TestIPCErrorResponse(t *testing.T) {
	f := startFakeMpv(t)
	f.handler = func(cmd string, args []any) (any, string) {
		return nil, "property unavailable"
	}
	c, err := dialIPC(f.sockPath, nil)
	if err != nil {
		t.Fatalf("dialIPC: %v", err)
	}
	defer c.Close()
	if _, err := c.GetProperty("no-such-property"); err == nil {
		t.Fatalf("GetProperty should have failed")
	} else if got := fmt.Sprint(err); !strings.Contains(got, "property unavailable") {
		t.Fatalf("error = %q, want it to mention 'property unavailable'", got)
	}
}

func TestIPCEventDispatch(t *testing.T) {
	f := startFakeMpv(t)
	events := make(chan map[string]any, 8)
	c, err := dialIPC(f.sockPath, func(ev map[string]any) { events <- ev })
	if err != nil {
		t.Fatalf("dialIPC: %v", err)
	}
	defer c.Close()
	// Confirm the connection first: an Emit before Accept is
	// silently dropped (the server has no conn yet).
	if _, err := c.GetProperty("pause"); err != nil {
		t.Fatalf("GetProperty: %v", err)
	}
	// An event must not be mistaken for a command response,
	// and a command issued while events flow must still get
	// its own response.
	go func() {
		f.Emit(map[string]any{"event": "file-loaded"})
		f.Emit(map[string]any{"event": "property-change", "id": float64(2), "name": "pause", "data": true})
	}()
	if _, err := c.GetProperty("pause"); err != nil {
		t.Fatalf("GetProperty: %v", err)
	}
	timeout := time.After(2 * time.Second)
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case ev := <-events:
			got[ev["event"].(string)] = true
		case <-timeout:
			t.Fatalf("timed out waiting for events, got %v", got)
		}
	}
	if !got["file-loaded"] || !got["property-change"] {
		t.Fatalf("events = %v, want file-loaded + property-change", got)
	}
}

func TestIPCCommandTimeout(t *testing.T) {
	f := startFakeMpv(t)
	// Never answer: the handler blocks forever. The client
	// must give up after ipcCommandTimeout, not hang.
	f.handler = func(cmd string, args []any) (any, string) {
		<-f.done
		return nil, "success"
	}
	c, err := dialIPC(f.sockPath, nil)
	if err != nil {
		t.Fatalf("dialIPC: %v", err)
	}
	defer c.Close()
	start := time.Now()
	_, err = c.GetProperty("duration")
	if err == nil {
		t.Fatalf("GetProperty should have timed out")
	}
	elapsed := time.Since(start)
	if elapsed < ipcCommandTimeout || elapsed > ipcCommandTimeout+2*time.Second {
		t.Fatalf("timeout after %v, want ~%v", elapsed, ipcCommandTimeout)
	}
	if !strings.Contains(fmt.Sprint(err), "超时") {
		t.Fatalf("error = %q, want it to mention 超时", err)
	}
}

func TestIPCDialMissingSocket(t *testing.T) {
	if _, err := dialIPC(filepath.Join(t.TempDir(), "nope.sock"), nil); err == nil {
		t.Fatalf("dialIPC should fail on a missing socket")
	}
}

func TestIPCCloseUnblocksPending(t *testing.T) {
	f := startFakeMpv(t)
	f.handler = func(cmd string, args []any) (any, string) {
		<-f.done
		return nil, "success"
	}
	c, err := dialIPC(f.sockPath, nil)
	if err != nil {
		t.Fatalf("dialIPC: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.GetProperty("duration")
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	_ = c.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("pending command should fail after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("pending command did not return after Close")
	}
}
