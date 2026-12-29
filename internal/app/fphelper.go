// SPDX-License-Identifier: MPL-2.0
package app

// fphelper.go — resident File Provider helper (2026-12-18,
// user order; architecture P3 brought forward).
//
// The mount backend (fpapi server + change-feed polling +
// descriptor) moves out of the desktop process into a small
// login-item daemon (cmd/fphelper, shipped as
// Contents/Helpers/zydrive-fpdaemon) so Finder mounts keep
// downloading/uploading/refreshing after the desktop quits.
//
// Registration choice: LaunchAgent plist in
// ~/Library/LaunchAgents, NOT SMAppService. Without a paid
// Apple account (self-signed/ad-hoc distribution, arch §8)
// SMAppService registration is unreliable — it wants a
// properly signed bundle and surfaces in Login Items with
// the developer name; a user LaunchAgent works ad-hoc,
// survives app updates (plist points into the bundle), and
// launchd gives RunAtLoad + KeepAlive crash restart with
// ThrottleInterval against crash loops.
//
// Coordination: the helper writes <configDir>/fp-helper.json
// (0600: pid, control port, fpapi port, version, control
// token) and serves a loopback control API (health /
// reload / shutdown). The desktop probes it at startup:
// healthy + version match → desktop runs NO embedded
// fpapi/feed (helper is the mount truth); missing or stale
// → desktop (re)installs and starts it; any failure →
// desktop falls back to the embedded runtime and the
// Settings page says so honestly. Domain register/remove
// still happens in the desktop main process (bridge —
// verified 2026-12-17 only the containing app can); the
// helper only signals, best effort.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/version"
)

const (
	fpHelperSettingKey = "fp_helper_enabled"
	fpHelperLabel      = "com.luckzk.zy-drive.fphelper"
	fpHelperBinary     = "zydrive-fpdaemon"
	fpHelperStateFile  = "fp-helper.json"
)

// FPHelperStatus is the Settings-page view of the resident
// helper. Mode is "helper" (daemon owns the mount backend),
// "embedded" (desktop process owns it) or "off" (no FP
// domain on, nothing running). StateText is the human word;
// it must reflect reality, never the desired state.
type FPHelperStatus struct {
	Enabled   bool   `json:"enabled"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Version   string `json:"version,omitempty"`
	Mode      string `json:"mode"`
	StateText string `json:"stateText"`
}

// fpHelperState is <configDir>/fp-helper.json, written by
// the helper (0600, carries the control token — a secret,
// never logged).
type fpHelperState struct {
	PID       int       `json:"pid"`
	Port      int       `json:"port"`   // control API port
	FPPort    int       `json:"fpPort"` // fpapi port (descriptor)
	Version   string    `json:"version"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"startedAt"`
}

// SetConfigDir records the config directory (desktop and
// helper entry points). The helper state file, LaunchAgent
// arguments and the token-refresh lock all live under it.
func (a *App) SetConfigDir(dir string) { a.configDir = dir }

// fpHelperEnabled reads the setting; default ON. Rationale:
// the whole point of a Finder mount is that it behaves like
// the official clients — closing the app must not break
// Finder. The daemon only runs while at least one FP domain
// is on, so users who never enable a mount pay nothing.
func (a *App) fpHelperEnabled() bool {
	if a.DB == nil {
		return true
	}
	v, ok, err := a.DB.GetSetting(fpHelperSettingKey)
	if err != nil || !ok {
		return true
	}
	return v != "0"
}

func (a *App) fpHelperStatePath() string {
	if a.configDir == "" {
		return ""
	}
	return filepath.Join(a.configDir, fpHelperStateFile)
}

func (a *App) readFPHelperState() *fpHelperState {
	p := a.fpHelperStatePath()
	if p == "" {
		return nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var st fpHelperState
	if json.Unmarshal(raw, &st) != nil || st.Port == 0 {
		return nil
	}
	return &st
}

// fpHelperBinaryPath locates the daemon binary inside the
// app bundle (Contents/Helpers/), with an env override for
// development and tests.
func fpHelperBinaryPath() (string, error) {
	if p := os.Getenv("ZYDRIVE_FP_HELPER_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("常驻组件不存在（%s）", p)
	}
	if exe, err := os.Executable(); err == nil {
		for _, cand := range []string{
			filepath.Join(filepath.Dir(exe), "..", "Helpers", fpHelperBinary),
			filepath.Join(filepath.Dir(exe), fpHelperBinary),
		} {
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
		}
	}
	if p, err := exec.LookPath(fpHelperBinary); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("找不到常驻组件（%s），请用含挂载组件的安装包重新安装 ZyDrive", fpHelperBinary)
}

func fpHelperPlistPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", fpHelperLabel+".plist")
}

// fpHelperPlist renders the LaunchAgent. KeepAlive only on
// unsuccessful exit (a clean shutdown via the Settings
// switch stays down until next login/bootstrap), throttled
// to one restart per 10s against crash loops.
func fpHelperPlist(bin, configDir, logPath string) string {
	esc := func(s string) string {
		r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		return r.Replace(s)
	}
	// Only a dev-tagged desktop passes the dev Pro unlock to
	// the helper (same devOverride gate as ProEntitled);
	// release builds never write it into the plist, and a
	// release helper would ignore it anyway (prodev_nodev.go).
	env := ""
	if devOverride() {
		env = "\n\t<key>EnvironmentVariables</key>\n\t<dict>\n\t\t<key>ZYDRIVE_PRO_DEV</key>\n\t\t<string>1</string>\n\t</dict>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>--config-dir</string>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>%s
</dict>
</plist>
`, fpHelperLabel, esc(bin), esc(configDir), esc(logPath), esc(logPath), env)
}

// launchctl is indirected for tests.
var launchctlRun = func(args ...string) error {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func launchctlDomain() string {
	return "gui/" + strconv.Itoa(os.Getuid())
}

// installFPHelper writes/refreshes the LaunchAgent plist
// and (re)starts the daemon. On non-macOS (dev/tests) it
// spawns the binary detached instead — same state file and
// control API, no launchd.
func (a *App) installFPHelper() error {
	bin, err := fpHelperBinaryPath()
	if err != nil {
		return err
	}
	if a.configDir == "" {
		return fmt.Errorf("配置目录未知，常驻组件装不了")
	}
	if runtime.GOOS != "darwin" {
		cmd := exec.Command(bin, "--config-dir", a.configDir)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Start(); err != nil {
			return err
		}
		return cmd.Process.Release()
	}
	logDir := filepath.Join(a.configDir, "logs")
	_ = os.MkdirAll(logDir, 0o700)
	plist := fpHelperPlist(bin, a.configDir, filepath.Join(logDir, "fp-helper.log"))
	path := fpHelperPlistPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	old, _ := os.ReadFile(path)
	if string(old) != plist {
		if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
			return err
		}
	}
	// bootout first so a stale binary/plist is replaced;
	// ignore its error (not loaded yet is the common case).
	_ = launchctlRun("bootout", launchctlDomain()+"/"+fpHelperLabel)
	if err := launchctlRun("bootstrap", launchctlDomain(), path); err != nil {
		// Already bootstrapped (plist unchanged): kickstart.
		return launchctlRun("kickstart", "-k", launchctlDomain()+"/"+fpHelperLabel)
	}
	return nil
}

// fpHelperControl calls the helper control API.
func fpHelperControl(st *fpHelperState, method, path string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method,
		fmt.Sprintf("http://127.0.0.1:%d%s", st.Port, path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+st.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("helper %s: HTTP %d", path, resp.StatusCode)
	}
	return body, nil
}

// probeFPHelper returns the live helper state when the
// control API answers health, else nil.
func (a *App) probeFPHelper() *fpHelperState {
	st := a.readFPHelperState()
	if st == nil {
		return nil
	}
	if _, err := fpHelperControl(st, http.MethodGet, "/health", 2*time.Second); err != nil {
		return nil
	}
	return st
}

// ensureFPHelper makes the resident helper the mount
// backend owner. Returns true when the helper is running a
// matching version and answering health; false means the
// caller must run the embedded runtime. A version mismatch
// (app updated, old daemon still resident) triggers a
// reinstall+restart — domains and placeholders are the
// system's, untouched by the swap.
func (a *App) ensureFPHelper() bool {
	if !a.fpHelperEnabled() || a.fpHelperProc {
		return false
	}
	if st := a.probeFPHelper(); st != nil && st.Version == version.AppVersion {
		a.fpExternal = true
		return true
	} else if st != nil {
		log.Printf("fp-helper: version %s != app %s, restarting helper", st.Version, version.AppVersion)
		_, _ = fpHelperControl(st, http.MethodPost, "/shutdown", 2*time.Second)
	}
	if err := a.installFPHelper(); err != nil {
		log.Printf("fp-helper: install/start failed, embedded fallback: %v", err)
		a.fpExternal = false
		return false
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st := a.probeFPHelper(); st != nil && st.Version == version.AppVersion {
			a.fpExternal = true
			log.Printf("fp-helper: running (pid %d, version %s), desktop embedded runtime off", st.PID, st.Version)
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	log.Printf("fp-helper: no healthy helper after start, embedded fallback")
	a.fpExternal = false
	return false
}

// reloadFPHelper asks the helper to re-sync feeds and the
// descriptor after a domain change made by the desktop.
// If the helper is gone (it idle-exits when the last mount
// is switched off, and a re-enable can race that exit) but
// a mount is on, it is restarted once and the reload
// retried — the desktop must never sit in external mode
// pointing at a dead helper, and ensureFPHelper's probe
// keeps this from ever double-running.
func (a *App) reloadFPHelper() {
	st := a.probeFPHelper()
	if st != nil {
		if _, err := fpHelperControl(st, http.MethodPost, "/reload", 10*time.Second); err == nil {
			return
		} else {
			log.Printf("fp-helper: reload: %v", err)
		}
	}
	if !a.fpAnyDomainOn() {
		return // nothing to serve; the helper may stay down
	}
	if a.ensureFPHelper() {
		if st := a.probeFPHelper(); st != nil {
			if _, err := fpHelperControl(st, http.MethodPost, "/reload", 10*time.Second); err != nil {
				log.Printf("fp-helper: reload after restart: %v", err)
			}
		}
	}
}

// fpAnyDomainOn reports whether any FP domain is not off.
func (a *App) fpAnyDomainOn() bool {
	if a.DB == nil {
		return false
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return false
	}
	for _, d := range domains {
		if d.State != "off" {
			return true
		}
	}
	return false
}

// stopFPHelper stops the daemon and removes the LaunchAgent
// (Settings switch off / uninstall path). Domains stay
// registered; the embedded runtime takes over if the caller
// starts it.
func (a *App) stopFPHelper() {
	if st := a.readFPHelperState(); st != nil {
		_, _ = fpHelperControl(st, http.MethodPost, "/shutdown", 3*time.Second)
	}
	if runtime.GOOS == "darwin" {
		_ = launchctlRun("bootout", launchctlDomain()+"/"+fpHelperLabel)
		_ = os.Remove(fpHelperPlistPath())
	}
	if p := a.fpHelperStatePath(); p != "" {
		_ = os.Remove(p)
	}
	a.fpExternal = false
}

// fpHelperLiveModeText distinguishes a current helper
// from a stale one left running by an older app version:
// the status page used to report any answering helper as
// plain 运行中， so a downgraded daemon (old fixes missing)
// was invisible and the user had no cue to restart the
// app to update it (2026-12-25 audit).
func fpHelperLiveModeText(liveVersion string) (mode, stateText string) {
	if liveVersion != version.AppVersion {
		return "helper_outdated", fmt.Sprintf(
			"常驻组件还是旧版本 %s（应用 %s），重启 ZyDrive 会自动更新它；更新前挂载按旧版本运行",
			liveVersion, version.AppVersion)
	}
	return "helper", fmt.Sprintf("运行中（版本 %s）· ZyDrive 退出后挂载照常可用", liveVersion)
}

// GetFPHelperStatus reports the resident helper truthfully
// for the Settings page.
func (a *App) GetFPHelperStatus() FPHelperStatus {
	st := FPHelperStatus{Enabled: a.fpHelperEnabled(), Mode: "off"}
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat(fpHelperPlistPath()); err == nil {
			st.Installed = true
		}
	}
	anyOn := false
	if a.DB != nil {
		if domains, err := a.DB.ListFPDomains(); err == nil {
			for _, d := range domains {
				if d.State != "off" {
					anyOn = true
				}
			}
		}
	}
	if live := a.probeFPHelper(); live != nil {
		st.Running = true
		st.Installed = true
		st.Version = live.Version
		st.Mode, st.StateText = fpHelperLiveModeText(live.Version)
		if !anyOn {
			// Still up but serving nothing: it idle-exits
			// once in-flight transfers finish. Say so
			// instead of implying mounts are live.
			st.StateText = "运行中 · 没有网盘开启 Finder 挂载，传输结束后自动退出"
		}
		return st
	}
	switch {
	case !st.Enabled:
		st.Mode = "embedded"
		st.StateText = "已关闭 · 挂载后台随 ZyDrive 运行，退出应用后 Finder 里文件暂时打不开"
	case !anyOn:
		st.StateText = "未运行 · 开启某个网盘的 Finder 挂载后自动启动"
	case a.fp != nil:
		st.Mode = "embedded"
		st.StateText = "未运行 · 当前由 ZyDrive 本体托管挂载（常驻组件没起来，重启应用会重试）"
	default:
		st.StateText = "未运行"
	}
	return st
}

// SetFPHelperEnabled flips the resident-helper switch.
// On: install+start (when a domain is on) and stop the
// embedded runtime. Off: stop the daemon, remove the
// LaunchAgent, and take the mount backend back into the
// desktop process.
func (a *App) SetFPHelperEnabled(ctx context.Context, enabled bool) error {
	if a.DB == nil {
		return fmt.Errorf("app: 本地数据库还没初始化")
	}
	v := "0"
	if enabled {
		v = "1"
	}
	if err := a.DB.SetSetting(fpHelperSettingKey, v); err != nil {
		return err
	}
	if !enabled {
		a.stopFPHelper()
		return a.InitFileProvider()
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	anyOn := false
	for _, d := range domains {
		if d.State != "off" {
			anyOn = true
		}
	}
	if !anyOn {
		return nil // starts when the first mount is enabled
	}
	if a.ensureFPHelper() {
		a.ShutdownEmbeddedFileProvider()
		a.reloadFPHelper()
		return nil
	}
	return fmt.Errorf("常驻组件没能启动，挂载继续由 ZyDrive 本体托管；请确认安装包完整后重试")
}

// ShutdownEmbeddedFileProvider stops the in-process runtime
// (helper took over, or desktop exit in embedded mode).
func (a *App) ShutdownEmbeddedFileProvider() {
	a.fpMu.Lock()
	rt := a.fp
	a.fp = nil
	a.fpMu.Unlock()
	if rt == nil {
		return
	}
	rt.feed.StopAll()
	rt.server.Close()
}

// --- helper-process side ---------------------------------

// RunFPHelper is the daemon main loop (cmd/fphelper): start
// the mount backend, serve the control API, publish the
// state file, block until ctx ends or /shutdown arrives.
// Only FP-enabled mounts are loaded (LoadFPMounts) — a
// hung unrelated mount must not wedge the daemon.
func (a *App) RunFPHelper(ctx context.Context) error {
	a.fpHelperProc = true
	if err := a.LoadFPMounts(); err != nil {
		log.Printf("fp-helper: load mounts: %v", err)
	}
	if err := a.InitFileProvider(); err != nil {
		return err
	}
	a.fpMu.Lock()
	rt := a.fp
	a.fpMu.Unlock()
	fpPort := 0
	if rt != nil {
		fpPort = rt.server.Port()
	}
	token := newFPToken()
	mux := http.NewServeMux()
	shutdown := make(chan struct{})
	var shutdownOnce = make(chan struct{}, 1)
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/health", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "version": version.AppVersion, "pid": os.Getpid(), "fpPort": fpPort,
		})
	}))
	checkNow := make(chan struct{}, 1)
	mux.HandleFunc("/reload", auth(func(w http.ResponseWriter, r *http.Request) {
		if err := a.ReloadFPDomains(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		select {
		case checkNow <- struct{}{}:
		default:
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	mux.HandleFunc("/shutdown", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		select {
		case shutdownOnce <- struct{}{}:
			close(shutdown)
		default:
		}
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	st := fpHelperState{
		PID: os.Getpid(), Port: ln.Addr().(*net.TCPAddr).Port,
		FPPort: fpPort, Version: version.AppVersion, Token: token,
		StartedAt: time.Now().UTC(),
	}
	if p := a.fpHelperStatePath(); p != "" {
		if raw, err := json.Marshal(st); err == nil {
			tmp := p + ".tmp"
			if os.WriteFile(tmp, raw, 0o600) == nil {
				_ = os.Rename(tmp, p)
			}
		}
	}
	log.Printf("fp-helper: up (pid %d, version %s, fpapi port %d)", st.PID, st.Version, fpPort)

	// Lifecycle: the helper runs only while a mount is on
	// (Settings wording). Turning the last mount off stops
	// the feeds via ReloadFPDomains; the process then exits
	// after a short grace (absorbing an off→on toggle)
	// once no transfer is in flight — never mid-save. A
	// periodic reload still self-heals missed desktop
	// notifications, and the switch being turned off
	// elsewhere exits as before. Clean exit + launchd
	// KeepAlive(SuccessfulExit=false) means it stays down
	// until the next mount is enabled or next login.
	check := time.NewTicker(fpHelperCheckInterval)
	defer check.Stop()
	reloadTick := time.NewTicker(5 * time.Minute)
	defer reloadTick.Stop()
	var idleSince time.Time
	waitingLogged := false
	evaluate := func() bool {
		exit, since, waiting := a.fpHelperShouldExit(time.Now(), idleSince)
		if since.IsZero() {
			waitingLogged = false
		} else if idleSince.IsZero() {
			log.Printf("fp-helper: no mount on, exiting after in-flight transfers finish")
		}
		idleSince = since
		if waiting > 0 && !waitingLogged {
			log.Printf("fp-helper: %d transfer(s) still in flight, waiting before exit", waiting)
			waitingLogged = true
		}
		if exit {
			if !a.fpHelperEnabled() {
				log.Printf("fp-helper: switch off, exiting")
			} else {
				log.Printf("fp-helper: no mount on, exiting")
			}
		}
		return exit
	}
	if evaluate() {
		goto done
	}
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-shutdown:
			break loop
		case <-checkNow:
			if evaluate() {
				break loop
			}
		case <-check.C:
			if evaluate() {
				break loop
			}
		case <-reloadTick.C:
			_ = a.ReloadFPDomains()
			if evaluate() {
				break loop
			}
		}
	}
done:
	_ = srv.Close()
	a.ShutdownEmbeddedFileProvider()
	if p := a.fpHelperStatePath(); p != "" {
		// Only remove our own state file.
		if cur := a.readFPHelperState(); cur != nil && cur.PID == os.Getpid() {
			_ = os.Remove(p)
		}
	}
	return nil
}

// fpHelperCheckInterval / fpHelperIdleGrace pace the
// helper's idle exit (vars so tests can shrink them).
var (
	fpHelperCheckInterval = 5 * time.Second
	fpHelperIdleGrace     = 10 * time.Second
)

// fpHelperShouldExit decides the helper's idle exit:
// switch off → exit; any mount on → stay (idle clock
// cleared); all mounts off → exit once the grace has
// passed and no transfer is in flight. waiting reports
// the in-flight count holding the exit open.
func (a *App) fpHelperShouldExit(now, idleSince time.Time) (exit bool, since time.Time, waiting int) {
	if !a.fpHelperEnabled() {
		return true, idleSince, 0
	}
	if a.fpAnyDomainOn() {
		return false, time.Time{}, 0
	}
	if idleSince.IsZero() {
		return false, now, 0
	}
	if now.Sub(idleSince) < fpHelperIdleGrace {
		return false, idleSince, 0
	}
	if a.DB != nil {
		if n, err := a.DB.CountFPRunningTransfers(); err == nil && n > 0 {
			return false, idleSince, n
		}
	}
	return true, idleSince, 0
}

// ReloadFPDomains re-syncs the running backend with the DB:
// start feeds for newly-on domains, stop removed/off ones,
// rewrite the descriptor, signal Finder. Helper side; also
// safe in embedded mode.
func (a *App) ReloadFPDomains() error {
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	anyOn := false
	for _, d := range domains {
		if d.State != "off" {
			anyOn = true
		}
	}
	if !anyOn {
		// Last mount switched off: stop every discoverer
		// (the old early return left the final mount's
		// change-feed polling running in the helper
		// forever) and rewrite the descriptor with no
		// domains. The helper process itself idle-exits
		// from RunFPHelper once transfers drain.
		a.fpMu.Lock()
		rt := a.fp
		a.fpMu.Unlock()
		if rt != nil {
			rt.feed.StopAll()
			if err := a.writeFPDescriptor(rt); err != nil {
				log.Printf("fp: write descriptor: %v", err)
			}
		}
		return nil
	}
	// Mounts may have been added/re-authorised since start.
	if a.fpHelperProc {
		if err := a.LoadFPMounts(); err != nil {
			log.Printf("fp-helper: reload mounts: %v", err)
		}
	}
	rt, err := a.fpRuntime()
	if err != nil {
		return err
	}
	for _, d := range domains {
		if d.State == "off" {
			rt.feed.Stop(d.MountID)
			continue
		}
		rt.feed.Start(d.MountID)
	}
	if err := a.writeFPDescriptor(rt); err != nil {
		log.Printf("fp: write descriptor: %v", err)
	}
	for _, d := range domains {
		if d.State != "off" {
			a.fpSignalEnumerator(rt, d.DomainID)
		}
	}
	return nil
}

// LoadFPMounts loads only mounts with an FP domain on (the
// helper's mount set), each with the standard per-mount
// timeout. Already-loaded mounts are skipped.
func (a *App) LoadFPMounts() error {
	if a.DB == nil {
		return nil
	}
	domains, err := a.DB.ListFPDomains()
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, d := range domains {
		if d.State != "off" {
			want[d.MountID] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		return err
	}
	for _, pm := range persisted {
		if !want[pm.Mount.ID] {
			continue
		}
		if h, ok := a.Mount(pm.Mount.ID); ok && h.Provider != nil {
			continue
		}
		// Same per-account serialisation as the desktop load
		// (accountlock.go): a timed-out build keeps the lock
		// until it truly ends, so the next same-account mount
		// waits — bounded, then listed failed rather than
		// building concurrently against the shared token.
		releaseAccount, ok := acquireAccountLock(
			a.mountAccountLockKey(pm.Mount, pm.Config), mountLoadTimeoutPerMount)
		if !ok {
			m := *pm.Mount
			m.Status = domain.MountError
			m.LoadError = "加载超时：同账号的另一个网盘还没加载完，请稍后点“重试”"
			a.setHandle(m.ID, MountHandle{Mount: &m})
			continue
		}
		handle, release := a.loadPersistedMountWithTimeout(pm, mountLoadTimeoutPerMount, releaseAccount)
		a.setHandle(pm.Mount.ID, handle)
		release()
	}
	return nil
}
