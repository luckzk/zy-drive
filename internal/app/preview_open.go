// SPDX-License-Identifier: MPL-2.0
package app

import (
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
		err := openErr
		log.Printf("preview: %s mount=%s ref=%s path=%s: %v", action, mountID, logRef(mountID, ref), path, err)
		a.Events().Publish(Event{
			Type: EventSystemOpenFailed, MountID: mountID, JobID: key,
			Message: fmt.Sprintf("「%s」%s失败：%s", name, verb, humanCloudError(verb+"这个文件", "", err)),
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

func openWithAppFile(path, appPath string) error {
	name, args := openWithCommand(runtime.GOOS, path, appPath)
	return exec.Command(name, args...).Start()
}

func revealInFinder(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", path).Start()
	case "windows":
		return exec.Command("explorer", "/select,"+path).Start()
	default:
		return exec.Command("xdg-open", filepath.Dir(path)).Start()
	}
}
