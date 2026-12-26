// SPDX-License-Identifier: MPL-2.0
// Command zy-drive-desktop: mygo window shell.
//
// Wiring (verified against mygo v0.10.0 docs, docs/bindings.md,
// docs/frontend.md, docs/configuration.md and `go doc`):
//   - mygo.Bind(service) before App.Run; the service is
//     app.DesktopService (internal/app/bind.go), a dedicated type so
//     Bind never sees *App's non-JSON methods (Events, Mount...).
//   - mygo.App.WhenReady opens the window with
//     NewWindow(WindowOptions{URL: "/"}) — URLs without a scheme load
//     the frontend set by mygo.SetFrontend.
//   - SetFrontend(os.DirFS(frontendDir)) serves the built frontend
//     (frontend/dist) at mygo://localhost/; no mygo CLI build step is
//     required to run from the repo.
//   - Menu via mygo.NewMenu + App.SetMenu; tray via mygo.NewTray
//     (after ready). Both are best-effort: a tray failure only logs.
//     The tray icon and the Dock icon come from resources/icon.png
//     (loadAppIcon); a missing icon only means a title-only tray
//     item and a generic Dock icon, never a crash.
//   - App.Run must be called from main(); it blocks until quit.
//
// Fallback: when there is no system webview (mygo.WebViewAvailable
// is false — e.g. a headless Linux VM without WebKitGTK), when the
// frontend is not built, or when App.Run fails, the desktop falls
// back to the dev shell: plain HTTP on 127.0.0.1 serving the
// frontend directory plus /api/health. It never crashes the process
// for a missing webview.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"

	"github.com/luckzk/zy-drive/internal/app"
	"github.com/luckzk/zy-drive/internal/coldstart"
	"github.com/luckzk/zy-drive/internal/version"
)

// exitRequestEvent asks the main window to show the exit
// confirmation dialog: the frontend subscribes with
// mygoEvent('zydrive:exit-request') and answers through the
// ConfirmExit Bind. Declared once here — NewEvent panics on a
// duplicate name — with an empty payload; the frontend reads
// the running sync/transfer counts itself via GetExitSummary.
var exitRequestEvent = mygo.NewEvent[struct{}]("zydrive:exit-request")

// menuActionEvent routes a tray-menu shortcut to a page:
// the frontend subscribes with
// mygoEvent('zydrive:menu-action') and switches on
// payload.action ("search" / "gallery" / "recents" /
// "shares" / "imagehost-records" / "settings") — the same event
// name and payload shape the Swift shell sends through
// coreserver's shell-event payload forwarding, so the
// page has one routing table for both shells. Declared
// once here — NewEvent panics on a duplicate name.
type menuActionPayload struct {
	Action string `json:"action"`
}

var menuActionEvent = mygo.NewEvent[menuActionPayload]("zydrive:menu-action")

// appEvent forwards the in-process EventBus to the frontend
// (v0.22.0): one multiplexed mygo event carrying app.Event —
// the bus itself is single-channel and Type-discriminated, so one
// bridge event preserves that shape instead of one mygo event per
// bus type. The frontend subscribes with
// events.zydriveAppEvent.on(...) and dispatches on ev.type
// ("browse.refreshed" / "browse.error" / "job.done" /
// "job.failed"). Declared once here — NewEvent panics on a
// duplicate name. The pump is started by runMygo (never in
// `mygo generate` mode: there is no window there); it runs for
// the life of the process, like the bus itself, which has no
// Close — there is nothing to unsubscribe from at quit time.
var appEvent = mygo.NewEvent[app.Event]("zydrive:app-event")

// runDesktop starts the mygo window, or the dev shell when mygo
// cannot run here. It blocks until the app quits (mygo) or the
// context is cancelled (dev shell).
func runDesktop(application *app.App, addr string, devShell bool, frontendDir string, ctx context.Context) {
	// `mygo generate` runs main with MYGO_GENERATE set: App.Run then
	// writes the TypeScript client and returns without opening a
	// window — even with no webview. Never take the dev-shell
	// fallback in that mode, or generation hangs forever.
	if os.Getenv("MYGO_GENERATE") != "" {
		if err := runMygo(application, frontendDir, true); err != nil {
			log.Fatalf("desktop: mygo generate: %v", err)
		}
		return
	}
	if !devShell && mygo.WebViewAvailable() {
		if err := runMygo(application, frontendDir, false); err != nil {
			log.Printf("desktop: mygo failed (%v); falling back to dev shell on http://%s", err, addr)
		} else {
			return // App.Run returned cleanly after Quit.
		}
	} else if !devShell {
		log.Printf("desktop: no system webview available; falling back to dev shell on http://%s", addr)
	}
	runDevShell(addr, frontendDir, ctx)
}

// loadAppIcon reads the app icon PNG (the user's green cloud,
// frontend/public/logo.svg exported to PNG) for the macOS menu-bar
// tray icon and the Dock icon. Candidates, in order:
//   - resources/icon.png next to the repo (running from source)
//   - <exe dir>/../Resources/icon.png (inside ZyDrive.app:
//     Contents/MacOS/zy-drive-desktop -> Contents/Resources/)
//   - <exe dir>/icon.png (a bare binary next to its icon)
//
// The PNG is binary and cannot be pushed to the repo — the user
// regenerates it once on their Mac with
// `node scripts/visual-check/export-logo-png.mjs`. Missing icon
// is best-effort only: the tray falls back to a title-only item
// and the Dock keeps its generic icon, never a crash.
func loadAppIcon() ([]byte, error) { return loadIconFile("icon.png") }

// loadTrayIcon reads the menu-bar icon (resources/tray-icon.png,
// 144x102 cloud aspect): the colour cloud on a transparent
// background, NOT a
// template image. The v0.73.6 black-silhouette template render
// showed as a solid white rectangle in the macOS 26 menu bar
// (2026-12-23 user screenshot; the shipped PNG's alpha is the
// cloud shape, so the alpha was being lost/ignored in that
// render path). Colour + transparent has no alpha-tint step to
// go wrong and reads on light and dark bars. The second result
// is kept for the TrayOptions wiring and is always false now.
func loadTrayIcon() ([]byte, bool, error) {
	// No app-icon fallback: substituting icon.png put a white
	// plate square in the menu bar (2026-12-24 user screenshot).
	// Missing tray icon = no tray icon, logged by the caller.
	b, err := loadIconFile("tray-icon.png")
	return b, false, err
}

func loadIconFile(name string) ([]byte, error) {
	// Bundle Resources first; the cwd-relative resources/ path is
	// a dev-only last resort and must never shadow the shipped
	// icon (2026-12-24 menu-bar white-plate screenshot).
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "..", "Resources", name),
			filepath.Join(dir, name),
		)
	}
	candidates = append(candidates, filepath.Join("resources", name))
	var lastErr error
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil {
			return b, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

func runMygo(application *app.App, frontendDir string, generate bool) error {
	if !generate {
		if _, err := os.Stat(filepath.Join(frontendDir, "index.html")); err != nil {
			return fmt.Errorf("mygo: frontend not built at %s (run: npm run build in frontend/)", frontendDir)
		}
	}
	mygo.SetFrontend(os.DirFS(frontendDir))
	mygo.App.SetName("ZyDrive")
	mygo.App.SetVersion(version.AppVersion)
	// Open-at-login goes through mygo (login item on macOS 13+,
	// launch agent on macOS 12, XDG autostart on Linux, Run entry on
	// Windows). internal/app stays mygo-free: these hooks are the
	// only bridge, and without them the setting reports unavailable.
	application.SetLoginHooks(
		func() (bool, error) { return mygo.App.OpenAtLogin(), nil },
		func(on bool) error { return mygo.App.SetOpenAtLogin(on) },
	)
	// File picker (v0.15.0): the native open-file dialog, as a
	// sheet of the calling window on macOS. internal/app stays
	// mygo-free — this hook is the only bridge, same shape as the
	// login hooks above. Dialog.Open blocks until the user
	// answers; bound methods run on their own goroutines, so the
	// UI thread is never held.
	application.SetPickFilesHook(func(ctx context.Context) ([]string, error) {
		return mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:   mygo.CallerWindow(ctx),
			Title:    "选择要上传的文件",
			Multiple: true,
		})
	})
	// Folder picker (v0.32.0): same hook shape, Directory: true
	// (mygo v0.10.0 OpenDialogOptions) so the native dialog
	// selects folders instead of files. The returned paths go
	// through the same UploadFiles walk as a dropped folder.
	application.SetPickFoldersHook(func(ctx context.Context) ([]string, error) {
		return mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:    mygo.CallerWindow(ctx),
			Title:     "选择要上传的文件夹",
			Directory: true,
			Multiple:  true,
		})
	})
	mygo.Bind(application.BindService())
	// EventBus -> mygo bridge (v0.22.0): without this pump the
	// bus publishes to nobody — Browse's background refresh and
	// the sync runner's completion events had no subscriber, so
	// the file list never updated itself after a refresh. The
	// pump forwards every bus event to the single app-event mygo
	// event (Broadcast: every window hears it; there is only the
	// main window). A Broadcast failure only means no window is
	// listening yet — the cache already holds the fresh listing,
	// so the next Browse still shows it; the failure is logged,
	// never fatal. Skipped in generate mode: `mygo generate`
	// runs main only to emit the TypeScript client, and a pump
	// goroutine there would be dead weight.
	if !generate {
		go func() {
			for ev := range application.Events().Subscribe() {
				if err := appEvent.Broadcast(ev); err != nil {
					log.Printf("desktop: app-event: %v", err)
				}
			}
		}()
	}
	// Exit confirmation: the hook ConfirmExit calls
	// back into when the user chose "直接退出" in the dialog.
	application.SetQuitHook(func() { mygo.App.Quit() })

	// File preview (v0.9.1): the loopback preview proxy is served
	// as the "zydrive-preview" custom scheme, not http://127.0.0.1
	// — the frontend loads from mygo://localhost/ and a plain-http
	// subresource from it is mixed content the webview may refuse.
	// Schemes must be registered before the windows that use them
	// are created, so this sits before WhenReady. A failure here
	// only disables proxy previews (direct URLs still work).
	if err := mygo.Protocol.HandleFunc("zydrive-preview", application.PreviewHandler().ServeHTTP); err != nil {
		log.Printf("desktop: preview scheme: %v (proxy previews unavailable)", err)
	}

	var mainWin *mygo.Window
	// emitExitRequest asks the frontend to show the exit dialog
	// (the same event both intercept points use, so the frontend
	// needs no second subscription). Callers decide first whether
	// the exit is interceptable at all — this only sends.
	emitExitRequest := func() {
		if err := exitRequestEvent.Emit(mainWin, struct{}{}); err != nil {
			log.Printf("desktop: exit-request: %v", err)
		}
	}
	// Dock icon: inside a packaged .app bundle, do NOT set it at
	// runtime — the bundle's AppIcon.icns is authoritative and
	// renders correctly on macOS 14 and 26 alike. A runtime
	// Dock.SetIcon gets wrapped in a rounded plate and zoomed/
	// cropped by macOS 26 (2026-12-23 user screenshot: white
	// plate cropped away, only the green cloud left). Only a
	// bare binary run from source (no bundle, no icns) sets the
	// Dock icon from icon.png, keeping the dev experience.
	// Menu-bar icon: the colour cloud on transparency
	// (tray-icon.png, not a template). Both are best-effort: on a machine without
	// resources/icon.png the app still runs — the tray shows its
	// title only, the Dock keeps the generic icon.
	inAppBundle := false
	if exe, err := os.Executable(); err == nil {
		inAppBundle = strings.Contains(filepath.ToSlash(exe), ".app/Contents/MacOS/")
	}
	var iconPNG []byte
	if !inAppBundle {
		var iconErr error
		iconPNG, iconErr = loadAppIcon()
		if iconErr != nil {
			log.Printf("desktop: no app icon found (run: node scripts/visual-check/export-logo-png.mjs): %v", iconErr)
		}
	}
	trayPNG, trayIsTemplate, trayErr := loadTrayIcon()
	if trayErr != nil {
		log.Printf("desktop: no tray icon found: %v", trayErr)
	}
	mygo.App.WhenReady(func() {
		mygo.App.SetMenu(buildMenu())
		if iconPNG != nil {
			// Dock.SetIcon is a no-op off macOS (mygo v0.10.0).
			if err := mygo.App.Dock.SetIcon(iconPNG); err != nil {
				log.Printf("desktop: dock icon: %v", err)
			}
		}
		// Tray menu (menu-bar full version, mygo rollback
		// route): static shortcuts only. mygo v0.10.0 has
		// no menu-will-open callback — Tray.OnClick fires
		// only when NO menu is attached, and while
		// Tray.SetMenu can replace the menu, nothing tells
		// us the menu is about to open, so the live status
		// zone (running jobs, speeds, expired drives,
		// recent 图床 links) cannot be pulled fresh at
		// open time here; rebuilding on a timer would poll
		// every Agent forever and could swap the menu
		// under the user's cursor. Clipboard image upload
		// is likewise not wired on this route (no result
		// feedback channel from a tray click). Both live
		// in the Swift shell's menu, fed by
		// /api/menu-status. What syncs here: the same
		// page shortcuts, routed through the same
		// zydrive:menu-action payload the Swift shell
		// sends, plus 显示主窗口 / 退出 as before.
		emitMenuAction := func(action string) {
			mygo.App.Show()
			if mainWin == nil || mainWin.IsDestroyed() {
				return
			}
			if err := menuActionEvent.Emit(mainWin, menuActionPayload{Action: action}); err != nil {
				log.Printf("desktop: menu-action %s: %v", action, err)
			}
		}
		shortcut := func(label, action string) *mygo.MenuItem {
			return &mygo.MenuItem{Label: label, Click: func(*mygo.MenuItem, *mygo.Window) {
				emitMenuAction(action)
			}}
		}
		if _, err := mygo.NewTray(mygo.TrayOptions{
			ID:   "zy-drive",
			Icon: trayPNG,
			// Colour cloud: never template (see loadTrayIcon).
			IconIsTemplate: trayIsTemplate,
			// No Title: menu bar shows the icon only (user
			// 2026-12-19). ToolTip still names the app on hover.
			ToolTip: "ZyDrive",
			Menu: mygo.NewMenu([]*mygo.MenuItem{
				{Label: "显示主窗口", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Show() }},
				mygo.Separator(),
				shortcut("搜索", "search"),
				shortcut("画廊", "gallery"),
				shortcut("最近文件", "recents"),
				shortcut("分享", "shares"),
				shortcut("图床记录", "imagehost-records"),
				mygo.Separator(),
				shortcut("设置", "settings"),
				mygo.Separator(),
				{Label: "退出", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
			}),
		}); err != nil {
			log.Printf("desktop: tray unavailable: %v", err)
		}
		winURL := "/"
		if coldstart.Enabled() {
			winURL = "/?coldstart=1"
		}
		mainWin = mygo.NewWindow(mygo.WindowOptions{
			Title: "ZyDrive", URL: winURL,
			Width: 1280, Height: 800, MinWidth: 960, MinHeight: 600,
			StateKey: "main",
		})
		// Red-X close: the window is destroyed before
		// OnBeforeQuit ever runs — close() -> destroy() ->
		// lastWindowClosed -> OnWindowAllClosed -> Quit() — so by
		// the time OnBeforeQuit fires there is no window left to
		// ask, and the quit sails through with dirty files
		// unasked. Intercept here instead, while the window is
		// still alive: PreventDefault keeps it open and the same
		// exit-request event asks the frontend (which reuses its
		// "nothing running, quit at once" fast path, so a clean
		// close costs the user nothing). A confirmed exit
		// (ExitConfirmed, set by ConfirmExit(true) before the
		// quit hook runs) passes straight through — otherwise
		// the Quit that follows the user's "直接退出" would close
		// the window, trip OnClose again and pop the dialog a
		// second time instead of quitting. Session ending needs
		// no check here: CloseEvent carries no SessionEnding
		// field, and mygo ignores PreventDefault then anyway
		// (see Window.OnClose, window.go:2100).
		coldstart.Mark("window-created")
		mainWin.OnClose(func(e *mygo.CloseEvent) {
			if application.ExitConfirmed() {
				return
			}
			e.PreventDefault()
			emitExitRequest()
		})
	})
	mygo.App.OnWindowAllClosed(func() { mygo.App.Quit() })
	// Exit confirmation: intercept Quit, ask the frontend, and
	// only quit on the user's word. The frontend shows the
	// dialog (running sync/transfer counts from GetExitSummary)
	// and answers through the ConfirmExit Bind.
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		// 系统登出/关机不可取消，直接放行；已确认的退出也不
		// 再拦，否则 ConfirmExit(true) 触发的第二次 Quit 会
		// 被自己的拦截挡下。
		if e.SessionEnding || application.ExitConfirmed() {
			return
		}
		// 没有可问的主窗口（还没打开，或窗口已被 OnClose 拦不住
		// 的路径销毁——系统登出/关机时 PreventDefault 无效，
		// 见 mainWin.OnClose 的注释）：问无可问，直接放行。
		// 点红叉不再走这里：OnClose 在窗口销毁前就拦下了。
		if mainWin == nil || mainWin.IsDestroyed() {
			return
		}
		e.PreventDefault()
		emitExitRequest()
	})
	return mygo.App.Run()
}

func buildMenu() *mygo.Menu {
	return mygo.NewMenu([]*mygo.MenuItem{
		{Role: mygo.RoleAppMenu},
		{Label: "文件", Submenu: []*mygo.MenuItem{
			{Role: mygo.RoleReload},
			mygo.Separator(),
			{Role: mygo.RoleClose},
		}},
		{Role: mygo.RoleEditMenu},
		{Label: "视图", Submenu: []*mygo.MenuItem{
			{Role: mygo.RoleReload},
			{Role: mygo.RoleToggleDevTools},
			mygo.Separator(),
			{Role: mygo.RoleZoomIn},
			{Role: mygo.RoleZoomOut},
			{Role: mygo.RoleResetZoom},
			mygo.Separator(),
			{Role: mygo.RoleToggleFullScreen},
		}},
		{Role: mygo.RoleWindow},
	})
}

// runDevShell serves the frontend over plain HTTP (the pre-mygo
// behaviour). Used with --dev-shell, or as the mygo fallback.
func runDevShell(addr, frontendDir string, ctx context.Context) {
	if _, err := os.Stat(frontendDir); os.IsNotExist(err) {
		frontendDir = "frontend"
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir(frontendDir)))
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"ok":true,"version":%q}`, version.AppVersion)
	})

	log.Printf("zy-drive desktop %s — dev shell on http://%s", version.AppVersion, addr)
	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("desktop: http: %v", err)
		}
	}()
	<-ctx.Done()
	_ = srv.Shutdown(context.Background())
	log.Println("desktop: stopped")
}
