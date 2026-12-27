// SPDX-License-Identifier: MPL-2.0
// Package coreserver is the local HTTP interface of the Go
// core in the Swift-shell architecture (docs/swift-shell-plan.md):
// reflection RPC over app.DesktopService (same method names and
// positional-arg shape as the mygo bind client, so the frontend
// needs no changes), SSE event push, static frontend hosting
// and the preview proxy. Loopback only, bearer-token auth.
package coreserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/version"
)

// Server serves the core interface. Construct with New, run
// with ListenAndServe or mount Handler() in tests.
type Server struct {
	app      *app.App
	svc      *app.DesktopService
	events   *app.EventBus
	preview  http.Handler
	frontend http.Handler // may be nil (API only)
	token    string
	methods  map[string]reflect.Value

	mu      sync.Mutex
	subs    map[chan sseEvent]struct{}
	pending map[string]chan shellResult

	done      chan struct{}
	closeOnce sync.Once
}

type sseEvent struct {
	name string
	data any
}

// Options wires a Server. Token empty disables auth (tests and
// explicit local dev only; cmd/core always sets one).
type Options struct {
	FrontendDir string // built frontend (dist); "" = API only
	Token       string
}

// New builds a Server over the app's DesktopService.
func New(application *app.App, opts Options) *Server {
	s := &Server{
		app:     application,
		svc:     application.BindService(),
		events:  application.Events(),
		preview: application.PreviewHandler(),
		token:   opts.Token,
		methods: map[string]reflect.Value{},
		subs:    map[chan sseEvent]struct{}{},
		done:    make(chan struct{}),
	}
	if opts.FrontendDir != "" {
		s.frontend = http.FileServer(http.Dir(opts.FrontendDir))
	}
	v := reflect.ValueOf(s.svc)
	t := v.Type()
	for i := 0; i < t.NumMethod(); i++ {
		s.methods[t.Method(i).Name] = v.Method(i)
	}
	// Pump the app EventBus into SSE subscribers for the life
	// of the server (the bus has no Close, same as desktop).
	go func() {
		for ev := range s.events.Subscribe() {
			s.broadcast(sseEvent{name: "zydrive:app-event", data: ev})
		}
	}()
	return s
}

// Close ends every open SSE stream. Call it before
// http.Server.Shutdown: the page holds /api/events open for
// the life of the window, and Shutdown would otherwise wait
// out its full timeout on that connection before the core
// can flush mounts/cache and exit (quit felt like a 10s hang,
// and the shell's SIGKILL safety net could fire first).
func (s *Server) Close() {
	s.closeOnce.Do(func() { close(s.done) })
}

// MethodCount reports how many DesktopService methods are
// exposed (plan §4.1: all of them).
func (s *Server) MethodCount() int { return len(s.methods) }

// BroadcastShellEvent pushes a shell-originated event (e.g.
// zydrive:exit-request) to SSE subscribers.
func (s *Server) BroadcastShellEvent(name string) {
	s.broadcast(sseEvent{name: name, data: struct{}{}})
}

// BroadcastShellEventPayload is BroadcastShellEvent with a
// payload (e.g. zydrive:menu-action carrying {"action":
// "gallery"}): the payload becomes the SSE data verbatim.
func (s *Server) BroadcastShellEventPayload(name string, payload json.RawMessage) {
	s.broadcast(sseEvent{name: name, data: payload})
}

func (s *Server) broadcast(ev sseEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- ev:
		default: // slow consumer drops, same as EventBus
		}
	}
}

// Handler returns the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.Handle("/api/rpc", s.auth(http.HandlerFunc(s.handleRPC)))
	mux.Handle("/api/events", s.auth(http.HandlerFunc(s.handleEvents)))
	mux.Handle("/api/menu-status", s.auth(http.HandlerFunc(s.handleMenuStatus)))
	mux.Handle("/api/menu-image-host", s.auth(http.HandlerFunc(s.handleMenuImageHost)))
	mux.Handle("/api/menu-action", s.auth(http.HandlerFunc(s.handleMenuAction)))
	mux.Handle("/api/shell-event", s.auth(http.HandlerFunc(s.handleShellEvent)))
	mux.Handle("/api/shell-result", s.auth(http.HandlerFunc(s.handleShellResult)))
	mux.Handle("/api/exit-state", s.auth(http.HandlerFunc(s.handleExitState)))
	mux.Handle("/api/preview/", s.auth(http.StripPrefix("/api/preview", s.preview)))
	if s.frontend != nil {
		mux.Handle("/", s.frontend)
	}
	return s.hostGuard(mux)
}

// hostGuard rejects non-loopback Host headers (DNS rebinding).
func (s *Server) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
		if host != "127.0.0.1" && host != "localhost" && host != "[::1]" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" {
			// Header only (stage 2): the bridge reads SSE via
			// fetch-stream so the token never rides a URL.
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"ok":true,"version":%q,"methods":%d,"shell":"swift-shell","core":"zydrive-core"}`, version.AppVersion, len(s.methods))
}

type rpcRequest struct {
	Method string            `json:"method"`
	Args   []json.RawMessage `json:"args"`
}

var (
	ctxType = reflect.TypeOf((*context.Context)(nil)).Elem()
	errType = reflect.TypeOf((*error)(nil)).Elem()
)

// handleRPC dispatches {"method":"DesktopService.X","args":[...]}
// to the DesktopService method of that name. A method error is
// a 200 {"error": "..."} (the bridge rethrows it as CallError,
// matching mygo bind semantics); protocol problems are 4xx.
func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := strings.TrimPrefix(req.Method, "DesktopService.")
	fn, ok := s.methods[name]
	if !ok {
		http.Error(w, "unknown method "+req.Method, http.StatusNotFound)
		return
	}
	result, err := callMethod(r.Context(), fn, req.Args)
	if name == "ConfirmExit" && err == nil && len(req.Args) == 1 {
		// The shell's quit flow waits on the page dialog's
		// decision: quit=true also stops the core via the quit
		// hook, quit=false must release the shell's wait.
		var quit bool
		if json.Unmarshal(req.Args[0], &quit) == nil {
			s.broadcast(sseEvent{name: "shell:exit-decision", data: map[string]any{"quit": quit}})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		// Argument decode/arity is a protocol error (400);
		// a method's own error stays 200 {"error":...} so the
		// bridge rethrows it as CallError with the human copy.
		var ae *argError
		if errors.As(err, &ae) {
			w.WriteHeader(http.StatusBadRequest)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
}

// argError marks argument decode/arity problems (protocol
// layer, HTTP 400) as opposed to a method's own error.
type argError struct{ msg string }

func (e *argError) Error() string { return e.msg }

// callMethod invokes fn with JSON-decoded positional args,
// injecting ctx when the first parameter is context.Context.
// Return shapes: (), (error), (T), (T, error).
func callMethod(ctx context.Context, fn reflect.Value, rawArgs []json.RawMessage) (result any, err error) {
	// A panicking method must surface as a CallError, not kill
	// the core (the shell would restart it, but every in-flight
	// transfer/sync in this process dies with it).
	defer func() {
		if r := recover(); r != nil {
			result, err = nil, fmt.Errorf("method panic: %v", r)
		}
	}()
	t := fn.Type()
	in := make([]reflect.Value, 0, t.NumIn())
	argIdx := 0
	for i := 0; i < t.NumIn(); i++ {
		pt := t.In(i)
		if i == 0 && pt == ctxType {
			in = append(in, reflect.ValueOf(ctx))
			continue
		}
		if argIdx >= len(rawArgs) {
			return nil, &argError{fmt.Sprintf("missing argument %d", argIdx)}
		}
		v := reflect.New(pt)
		if err := json.Unmarshal(rawArgs[argIdx], v.Interface()); err != nil {
			return nil, &argError{fmt.Sprintf("argument %d: %v", argIdx, err)}
		}
		in = append(in, v.Elem())
		argIdx++
	}
	if argIdx != len(rawArgs) {
		return nil, &argError{fmt.Sprintf("too many arguments: got %d", len(rawArgs))}
	}
	out := fn.Call(in)
	switch len(out) {
	case 0:
		return nil, nil
	case 1:
		if t.Out(0) == errType {
			if !out[0].IsNil() {
				return nil, out[0].Interface().(error)
			}
			return nil, nil
		}
		return out[0].Interface(), nil
	case 2:
		if !out[1].IsNil() {
			return nil, out[1].Interface().(error)
		}
		return out[0].Interface(), nil
	default:
		return nil, fmt.Errorf("unsupported return shape (%d values)", len(out))
	}
}

// handleEvents streams SSE: zydrive:app-event from the EventBus
// plus shell-originated events broadcast via BroadcastShellEvent.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan sseEvent, 64)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fmt.Fprintf(w, ": connected\n\n")
	fl.Flush()
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprintf(w, ": heartbeat\n\n")
			fl.Flush()
		case ev := <-ch:
			data, err := json.Marshal(ev.data)
			if err != nil {
				log.Printf("coreserver: marshal event %s: %v", ev.name, err)
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, data)
			fl.Flush()
		}
	}
}

// handleMenuStatus serves GET /api/menu-status: the
// native menu bar's one-pull aggregate (app.MenuBarStatus),
// fetched each time the menu opens. The app layer bounds
// the whole aggregation (Agent round-trips and the FP
// broker wait alike), merges concurrent pulls, and
// reuses a completed pull for a couple of seconds, so
// this never hangs the menu on an unreachable Agent.
//
// ?light=1 serves the badge-poll shape instead —
// {version, expiredMounts} from loaded mounts only, no
// Agent/FP/图床 work at all.
func (s *Server) handleMenuStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if light := r.URL.Query().Get("light"); light == "1" || light == "true" {
		_ = json.NewEncoder(w).Encode(s.app.MenuBarStatusLight())
		return
	}
	_ = json.NewEncoder(w).Encode(s.app.MenuBarStatus(r.Context()))
}

// handleMenuImageHost serves GET /api/menu-image-host:
// just the configured 图床 target
// {configured, mountId, mountName, folder}, so the
// clipboard-upload path never waits behind a full menu
// aggregation to learn where the image goes.
func (s *Server) handleMenuImageHost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.app.MenuBarImageHostTarget())
}

// handleMenuAction serves POST /api/menu-action, the menu
// bar's two direct actions (everything else routes
// through the page via shell-event payloads):
//
//	{"action":"run-job","jobId":"..."}  start one job now
//	{"action":"pause-all"}              pause every running job
//
// The reply is always 200 {"ok":bool, "paused":n?,
// "unknown":n?, "error":"人话"} — the shell shows error
// verbatim, so it carries the app layer's human copy
// with the internal "app: " prefix stripped (never a job
// ID, Agent address, or raw network error). pause-all
// reports paused (newly paused) and unknown (state could
// not be fetched, not attempted) separately, and ok is
// false whenever anything failed or is unknown, so the
// shell cannot claim everything paused over an unknown
// remainder. Only a malformed body is 400.
func (s *Server) handleMenuAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Action string `json:"action"`
		JobID  string `json:"jobId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	reply := func(ok bool, paused, unknown *int, err error) {
		out := map[string]any{"ok": ok}
		if paused != nil {
			out["paused"] = *paused
		}
		if unknown != nil {
			out["unknown"] = *unknown
		}
		if err != nil {
			out["error"] = strings.TrimPrefix(err.Error(), "app: ")
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	switch body.Action {
	case "run-job":
		if body.JobID == "" {
			reply(false, nil, nil, fmt.Errorf("没有指定要运行的任务"))
			return
		}
		err := s.app.RunSyncJobByID(r.Context(), body.JobID)
		reply(err == nil, nil, nil, err)
	case "pause-all":
		paused, unknown, err := s.app.PauseAllSyncJobs(r.Context())
		reply(err == nil, &paused, &unknown, err)
	default:
		reply(false, nil, nil, fmt.Errorf("这个菜单操作不对，请更新 ZyDrive 后重试"))
	}
}

// handleShellEvent accepts {"name":"zydrive:exit-request"}
// from the shell and rebroadcasts it to SSE subscribers
// (the page). An optional "payload" (any JSON value) is
// forwarded as the event data verbatim — the menu bar's
// zydrive:menu-action routing rides this; without a
// payload the data stays {} exactly as before, so
// exit-request does not regress.
func (s *Server) handleShellEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name    string          `json:"name"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if len(body.Payload) > 0 {
		s.BroadcastShellEventPayload(body.Name, body.Payload)
	} else {
		s.BroadcastShellEvent(body.Name)
	}
	w.WriteHeader(http.StatusNoContent)
}
