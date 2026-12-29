// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/version"
)

func fpHelperTestApp(t *testing.T) *App {
	t.Helper()
	dir := t.TempDir()
	db, err := cache.Open(filepath.Join(dir, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := New(db, nil, nil)
	a.SetConfigDir(dir)
	return a
}

func TestFPHelperSettingDefaultOn(t *testing.T) {
	a := fpHelperTestApp(t)
	if !a.fpHelperEnabled() {
		t.Fatal("default must be on")
	}
	if err := a.SetFPHelperEnabled(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if a.fpHelperEnabled() {
		t.Fatal("switch off not persisted")
	}
	st := a.GetFPHelperStatus()
	if st.Enabled || st.Mode != "embedded" || !strings.Contains(st.StateText, "已关闭") {
		t.Fatalf("off status = %+v", st)
	}
	// On with no FP domain: records setting, starts nothing.
	if err := a.SetFPHelperEnabled(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	st = a.GetFPHelperStatus()
	if !st.Enabled || st.Running || !strings.Contains(st.StateText, "未运行") {
		t.Fatalf("idle status = %+v", st)
	}
}

func TestFPHelperPlist(t *testing.T) {
	p := fpHelperPlist("/Applications/ZyDrive.app/Contents/Helpers/zydrive-fpdaemon",
		"/Users/x/.config/zy-drive", "/Users/x/.config/zy-drive/logs/fp-helper.log")
	for _, want := range []string{fpHelperLabel, "RunAtLoad", "KeepAlive", "SuccessfulExit",
		"ThrottleInterval", "--config-dir", "zydrive-fpdaemon"} {
		if !strings.Contains(p, want) {
			t.Fatalf("plist missing %q:\n%s", want, p)
		}
	}
}

// fakeHelper serves the control API like the real daemon.
func fakeHelper(t *testing.T, a *App, ver string) *fpHelperState {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": ver})
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	st := &fpHelperState{PID: 4242, Port: ln.Addr().(*net.TCPAddr).Port,
		FPPort: 12345, Version: ver, Token: "test-token"}
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(a.fpHelperStatePath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestFPHelperProbeAndStatus(t *testing.T) {
	a := fpHelperTestApp(t)
	if a.probeFPHelper() != nil {
		t.Fatal("no state file must probe nil")
	}
	fakeHelper(t, a, version.AppVersion)
	live := a.probeFPHelper()
	if live == nil || live.Version != version.AppVersion {
		t.Fatalf("probe = %+v", live)
	}
	st := a.GetFPHelperStatus()
	if !st.Running || st.Mode != "helper" || !strings.Contains(st.StateText, "运行中") {
		t.Fatalf("running status = %+v", st)
	}
	// ensure: healthy matching helper → external, no install.
	if !a.ensureFPHelper() || !a.fpExternal {
		t.Fatal("ensure must adopt healthy helper")
	}
	// Desktop shutdown must not stop external backend.
	a.ShutdownFileProvider()
	if a.probeFPHelper() == nil {
		t.Fatal("helper must survive desktop shutdown")
	}
}

func TestFPHelperVersionMismatchFallsBack(t *testing.T) {
	a := fpHelperTestApp(t)
	fakeHelper(t, a, "0.0.1-old")
	// Binary does not exist in test env → install fails →
	// embedded fallback, never external with stale helper.
	t.Setenv("ZYDRIVE_FP_HELPER_BIN", filepath.Join(t.TempDir(), "missing"))
	if a.ensureFPHelper() {
		t.Fatal("stale helper + failed install must fall back")
	}
	if a.fpExternal {
		t.Fatal("fpExternal must stay false on fallback")
	}
}

func TestFPHelperDisabledNeverEnsures(t *testing.T) {
	a := fpHelperTestApp(t)
	_ = a.DB.SetSetting(fpHelperSettingKey, "0")
	fakeHelper(t, a, version.AppVersion)
	if a.ensureFPHelper() {
		t.Fatal("disabled switch must not adopt helper")
	}
}

// Helper lifecycle (2026-12-29): runs only while a mount
// is on; last mount off → exit after grace once no
// transfer is in flight, never mid-save.
func TestFPHelperIdleExitDecision(t *testing.T) {
	a := fpHelperTestApp(t)
	now := time.Now()
	// No domains: first sighting starts the idle clock.
	exit, since, waiting := a.fpHelperShouldExit(now, time.Time{})
	if exit || since.IsZero() || waiting != 0 {
		t.Fatalf("first idle sighting = exit=%v since=%v waiting=%d", exit, since, waiting)
	}
	// Inside grace: stay.
	if exit, _, _ := a.fpHelperShouldExit(now.Add(fpHelperIdleGrace/2), since); exit {
		t.Fatal("exited inside grace")
	}
	// Past grace, nothing in flight: exit.
	if exit, _, _ := a.fpHelperShouldExit(now.Add(fpHelperIdleGrace+time.Second), since); !exit {
		t.Fatal("did not exit past grace with no mount on")
	}
	// In-flight transfer holds the exit open.
	if err := a.DB.InsertFPStagingTask(&cache.FPStagingTask{
		TaskID: "t-run", DomainID: "dom-1", ItemID: "f-1",
		Direction: "upload", State: "running"}); err != nil {
		t.Fatal(err)
	}
	exit, _, waiting = a.fpHelperShouldExit(now.Add(fpHelperIdleGrace+time.Second), since)
	if exit || waiting != 1 {
		t.Fatalf("in-flight transfer: exit=%v waiting=%d, want held open", exit, waiting)
	}
	// A mount on clears the idle clock and stays.
	if err := a.DB.UpsertFPDomain(&cache.FPDomain{DomainID: "dom-1",
		MountID: "mnt-1", DisplayName: "工作", State: "on", Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	exit, since, _ = a.fpHelperShouldExit(now.Add(time.Hour), since)
	if exit || !since.IsZero() {
		t.Fatalf("mount on: exit=%v since=%v, want stay + clock cleared", exit, since)
	}
	// Reload with everything off and no runtime: no-op,
	// no panic (feeds/descriptor handled when a runtime
	// exists).
	if err := a.DB.UpsertFPDomain(&cache.FPDomain{DomainID: "dom-1",
		MountID: "mnt-1", DisplayName: "工作", State: "off", Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	if err := a.ReloadFPDomains(); err != nil {
		t.Fatalf("all-off reload: %v", err)
	}
	// Live helper with no mount on says it is exiting, not
	// that mounts are usable.
	fakeHelper(t, a, version.AppVersion)
	st := a.GetFPHelperStatus()
	if !st.Running || !strings.Contains(st.StateText, "自动退出") {
		t.Fatalf("idle live status = %+v", st)
	}
}

// The daemon loop itself exits when started with no mount
// on (login-item RunAtLoad with mounts off must not leave
// a resident process behind).
func TestRunFPHelperExitsWithNoMountOn(t *testing.T) {
	a := fpHelperTestApp(t)
	oldCheck, oldGrace := fpHelperCheckInterval, fpHelperIdleGrace
	fpHelperCheckInterval, fpHelperIdleGrace = 10*time.Millisecond, 30*time.Millisecond
	defer func() { fpHelperCheckInterval, fpHelperIdleGrace = oldCheck, oldGrace }()
	done := make(chan error, 1)
	go func() { done <- a.RunFPHelper(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunFPHelper: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not idle-exit with no mount on")
	}
	if _, err := os.Stat(a.fpHelperStatePath()); !os.IsNotExist(err) {
		t.Fatal("state file left behind after idle exit")
	}
}
