// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// preview_open.go — the "用其他应用打开" / reveal tier of file
// preview (v0.9.1; open-with-app list added 2026-12-26, replacing
// the old default-app-only "用系统应用打开"). The file is first
// downloaded to the preview cache (preview_cache.go — the cloud
// original is never touched, the copy is read-only), then opened
// with the app the user picked (`open -a <App>` on macOS, the OS
// default when no app was picked; `cmd /c start` on Windows,
// `xdg-open` on Linux — see open_with.go).
// "在 Finder/资源管理器中显示" reveals the cached copy: macOS
// `open -R` (selects the file), Windows `explorer /select,`
// (selects it), Linux `xdg-open` on the parent folder (no
// select support there — it opens the folder).
//
// Both are ASYNC: the RPC validates and returns immediately,
// the download runs in the background, and progress / done /
// failed arrive as system-open events for the Toast. The old
// synchronous form held one RPC open for the whole download —
// a big file outlived the webview's fetch timeout (~1 minute)
// and the frontend misreported it as "未能连接到桌面后端" even
// though the backend was fine. Repeat clicks on the same file
// join the in-flight download instead of starting a second
// one. Progress rides the event bus + one updating Toast
// rather than the transfer capsule: capsule rows are persisted
// transfers with pause/retry/resume semantics, and a preview
// copy is none of those.

// SystemOpenResult is the immediate return of OpenWithApp
// / RevealInFinder: the background download has started (or was
// already running). Completion arrives as an event.
type SystemOpenResult struct {
	Started bool   `json:"started"`
	Already bool   `json:"already"`
	Name    string `json:"name"`
}

// RevealInFinder is OpenWithApp's sibling: same async
// download, then shows the cached copy in the file manager.
func (a *App) RevealInFinder(ctx context.Context, mountID, ref, name string) (*SystemOpenResult, error) {
	return a.startSystemOpen("reveal", mountID, ref, name, "", "")
}

// startSystemOpen validates synchronously (vault / unknown
// mount fail at once, in the RPC) and launches the background
// download. The background context is detached from the RPC:
// the fetch that started it returns immediately, and its
// cancellation must not kill the download.
func (a *App) startSystemOpen(action, mountID, ref, name, appPath, appName string) (*SystemOpenResult, error) {
	if isVaultMountID(mountID) {
		return nil, fmt.Errorf("app: 保险库文件不能用其他应用打开，请用应用内预览，或先下载到本地再打开")
	}
	if _, ok := a.Mount(mountID); !ok {
		return nil, errUnknownMount
	}
	if strings.TrimSpace(name) == "" {
		name = "这个文件"
	}
	// The key doubles as the Toast identity: the frontend
	// constructs the same string to put up the loading Toast
	// before the RPC returns, and progress/done/failed events
	// update that same Toast in place.
	key := action + ":" + mountID + ":" + ref
	if action == "openwith" {
		// Same file, different app = a different job (the
		// preview cache serialises the download itself); the
		// frontend constructs the same key for its Toast.
		key += ":" + appPath
	}
	a.sysOpenMu.Lock()
	if a.sysOpenJobs == nil {
		a.sysOpenJobs = map[string]bool{}
	}
	if a.sysOpenJobs[key] {
		a.sysOpenMu.Unlock()
		return &SystemOpenResult{Started: false, Already: true, Name: name}, nil
	}
	a.sysOpenJobs[key] = true
	a.sysOpenMu.Unlock()
	go a.runSystemOpen(action, key, mountID, ref, name, appPath, appName)
	return &SystemOpenResult{Started: true, Already: false, Name: name}, nil
}

// runSystemOpen is the background half: download to the preview
// cache with throttled progress events, then open/reveal and
// report done, or report the human failure. It always clears
// the dedupe key, success or failure.
func (a *App) runSystemOpen(action, key, mountID, ref, name, appPath, appName string) {
	defer func() {
		a.sysOpenMu.Lock()
		delete(a.sysOpenJobs, key)
		a.sysOpenMu.Unlock()
	}()
	verb := "打开"
	if action == "reveal" {
		verb = "在文件管理器中显示"
	}
	lastPct := -1
	var lastAt time.Time
	onProgress := func(done, total int64) {
		if total <= 0 {
			return
		}
		pct := int(done * 100 / total)
		// Throttle: at most one event per 5% step, and never
		// more than one per second — the Toast updates in
		// place, it must not flicker through every chunk.
		if pct < lastPct+5 && time.Since(lastAt) < time.Second {
			return
		}
		if pct == lastPct {
			return
		}
		lastPct = pct
		lastAt = time.Now()
		a.Events().Publish(Event{
			Type: EventSystemOpenProgress, MountID: mountID, JobID: key,
			Message: fmt.Sprintf("正在下载「%s」… %d%%，下完自动%s", name, pct, verb),
		})
	}
	path, err := a.previewCacheEnsureProgress(context.Background(), mountID, ref, onProgress)
	if err != nil {
		msg := strings.TrimPrefix(err.Error(), "app: ")
		a.Events().Publish(Event{
			Type: EventSystemOpenFailed, MountID: mountID, JobID: key,
			Message: fmt.Sprintf("「%s」%s失败：%s", name, verb, msg),
		})
		return
	}
	var openErr error
	if action == "reveal" {
		fn := a.revealInFinderFn
		if fn == nil {
			fn = revealInFinder
		}
		openErr = fn(path)
	} else {
		fn := a.openWithAppFn
		if fn == nil {
			fn = openWithAppFile
		}
		openErr = fn(path, appPath)
	}
	if openErr != nil {
		// The launcher's own error (exit status, its stderr)
		// goes to the log only; the user gets the plain reason
		// and the next step, naming the app they picked.
		log.Printf("preview: %s mount=%s ref=%s path=%s: %v", action, mountID, logRef(mountID, ref), path, openErr)
		msg := fmt.Sprintf("没能在文件管理器中显示「%s」，请重试。", name)
		if action != "reveal" {
			msg = fmt.Sprintf("用 %s 打开「%s」失败：这个应用没能打开它，可能不支持这种文件，或者应用已损坏，请换一个应用再试。", appName, name)
		}
		a.Events().Publish(Event{
			Type: EventSystemOpenFailed, MountID: mountID, JobID: key, Message: msg,
		})
		return
	}
	doneMsg := fmt.Sprintf("已用 %s 打开「%s」。", appName, name)
	if action == "reveal" {
		doneMsg = fmt.Sprintf("已在文件管理器中打开「%s」所在位置。", name)
	}
	a.Events().Publish(Event{
		Type: EventSystemOpenDone, MountID: mountID, JobID: key, Message: doneMsg,
	})
}

// openLaunchTimeout bounds the launcher wait. `open` /
// `xdg-open` / `cmd /c start` hand off and return in well
// under a second when they work; one that hangs is wedged, and
// waiting forever would leave the loading Toast up forever too.
const openLaunchTimeout = 30 * time.Second

// runLauncher runs a hand-off command and WAITS for its exit
// code: Start() alone reported "已用 X 打开" for apps that then
// refused the file (the failure lived and died in the launcher
// process nobody waited on). stderr rides along in the error
// for the log; it never reaches the user verbatim.
func runLauncher(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), openLaunchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func openWithAppFile(path, appPath string) error {
	name, args := openWithCommand(runtime.GOOS, path, appPath)
	return runLauncher(name, args...)
}

func revealInFinder(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return runLauncher("open", "-R", path)
	case "windows":
		// explorer.exe exits 1 even when the select worked —
		// its exit code says nothing, so this one is Start-only
		// by necessity, not by oversight.
		return exec.Command("explorer", "/select,"+path).Start()
	default:
		return runLauncher("xdg-open", filepath.Dir(path))
	}
}
