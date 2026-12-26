// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/luckzk/zy-drive/internal/app"
	"net/http"
	"time"
)

// Shell callback channel (plan §4.4, stage 2): the core needs
// native UI only the Swift shell can do (NSOpenPanel pickers,
// open-at-login LaunchAgent). The request rides the page's SSE
// stream as a shell:* event; the injected bridge forwards it to
// the shell via webkit.messageHandlers, and the shell POSTs the
// outcome to /api/shell-result. The core hook blocks on the
// result with ctx cancellation and a timeout, so a dead page or
// shell surfaces as an honest error instead of a hang.

type shellResult struct {
	Paths   []string             `json:"paths"`
	On      *bool                `json:"on"`
	Error   string               `json:"error"`
	Domains []app.FPSystemDomain `json:"domains"`
	Apps    []app.OpenWithApp    `json:"apps"`
}

type shellRequest struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // pick-files | pick-folders | login-get | login-set | fp-domain | open-with-apps
	On   bool   `json:"on,omitempty"`
	// fp-domain payload: the shell main process performs the
	// NSFileProviderManager operation (core is a Helpers/
	// child and cannot — stage 3 compile-Mac finding).
	Cmd         string `json:"cmd,omitempty"`
	DomainID    string `json:"domainID,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	// open-with-apps payload: the file name whose type the
	// shell asks LaunchServices about.
	FileName string `json:"fileName,omitempty"`
}

// RequestShell sends one shell:* request and waits for the
// shell's POST /api/shell-result. Exported for cmd/core hook
// wiring (PickFiles/PickFolders/OpenAtLogin).
func (s *Server) RequestShell(ctx context.Context, kind string, on bool) (shellResult, error) {
	return s.requestShell(ctx, shellRequest{Kind: kind, On: on})
}

func (s *Server) requestShell(ctx context.Context, req shellRequest) (shellResult, error) {
	kind := req.Kind
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return shellResult{}, err
	}
	id := hex.EncodeToString(raw[:])
	ch := make(chan shellResult, 1)
	s.mu.Lock()
	if s.pending == nil {
		s.pending = map[string]chan shellResult{}
	}
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	req.ID = id
	// fp-domain requests can originate before the page has
	// loaded (startup domain re-register): wait for an SSE
	// subscriber instead of broadcasting into the void.
	if kind == "fp-domain" {
		deadline := time.Now().Add(60 * time.Second)
		for {
			s.mu.Lock()
			n := len(s.subs)
			s.mu.Unlock()
			if n > 0 {
				break
			}
			if time.Now().After(deadline) {
				return shellResult{}, fmt.Errorf("等待桌面壳页面连接超时，挂载操作未执行")
			}
			select {
			case <-ctx.Done():
				return shellResult{}, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	s.broadcast(sseEvent{name: "shell:" + kind, data: req})
	timeout := 5 * time.Minute // a human is looking at a panel
	if kind == "login-get" || kind == "login-set" || kind == "open-with-apps" {
		timeout = 15 * time.Second
	}
	if kind == "fp-domain" {
		timeout = 40 * time.Second // shell bridge waits 25s on the system
	}
	select {
	case r := <-ch:
		if r.Error != "" {
			return r, fmt.Errorf("%s", r.Error)
		}
		return r, nil
	case <-ctx.Done():
		return shellResult{}, ctx.Err()
	case <-time.After(timeout):
		return shellResult{}, fmt.Errorf("等待桌面壳响应超时，请重试")
	}
}

// PickFilesHook adapts RequestShell to app.SetPickFilesHook.
// Cancel in the panel returns nil paths, matching mygo.
func (s *Server) PickFilesHook(ctx context.Context) ([]string, error) {
	r, err := s.RequestShell(ctx, "pick-files", false)
	return r.Paths, err
}

// PickFoldersHook adapts RequestShell to app.SetPickFoldersHook.
func (s *Server) PickFoldersHook(ctx context.Context) ([]string, error) {
	r, err := s.RequestShell(ctx, "pick-folders", false)
	return r.Paths, err
}

// LoginHooks adapts RequestShell to app.SetLoginHooks. The
// LaunchAgent itself is managed by the shell (it owns the app
// bundle path); the core only relays.
func (s *Server) LoginHooks() (func() (bool, error), func(bool) error) {
	get := func() (bool, error) {
		r, err := s.RequestShell(context.Background(), "login-get", false)
		if err != nil {
			return false, err
		}
		if r.On == nil {
			return false, fmt.Errorf("桌面壳未返回开机启动状态")
		}
		return *r.On, nil
	}
	set := func(on bool) error {
		_, err := s.RequestShell(context.Background(), "login-set", on)
		return err
	}
	return get, set
}

func (s *Server) handleShellResult(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ID string `json:"id"`
		shellResult
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || body.ID == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	ch, ok := s.pending[body.ID]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown shell request", http.StatusNotFound)
		return
	}
	select {
	case ch <- body.shellResult:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleExitState serves the aggregate exit summary for the
// shell's quit flow (dirty/open mount files + running sync
// jobs + active transfers).
func (s *Server) handleExitState(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.app.ExitSummary())
}

// FPDomainHook adapts requestShell to app.SetFPDomainHook:
// register/remove/rename/list run in the Swift shell's main
// process, the only process NSFileProviderManager accepts.
func (s *Server) FPDomainHook(ctx context.Context, cmd, domainID, displayName string) ([]app.FPSystemDomain, error) {
	r, err := s.requestShell(ctx, shellRequest{
		Kind: "fp-domain", Cmd: cmd, DomainID: domainID, DisplayName: displayName,
	})
	if err != nil {
		return nil, err
	}
	return r.Domains, nil
}

// OpenWithAppsHook adapts requestShell to
// app.SetOpenWithAppsHook: the shell asks LaunchServices
// (NSWorkspace) which apps can open the file's type.
func (s *Server) OpenWithAppsHook(ctx context.Context, fileName string) ([]app.OpenWithApp, error) {
	r, err := s.requestShell(ctx, shellRequest{Kind: "open-with-apps", FileName: fileName})
	if err != nil {
		return nil, err
	}
	return r.Apps, nil
}
