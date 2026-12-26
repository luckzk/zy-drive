// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

// open_with.go — "用其他应用打开" for non-video files (2026-12-26
// user decision: every file drops the old "用系统应用打开" entry;
// video keeps its streaming "用其他播放器打开" submenu, everything
// else gets this one). The submenu lists the apps the OS says can
// open the file's type, default first; picking one downloads the
// file to the preview cache (the async system-open pipeline in
// preview_open.go) and opens the copy with that app.
//
// The app list comes from macOS LaunchServices, which only the
// Swift shell can query (NSWorkspace.urlsForApplications(toOpen:))
// — the core asks through the shell broker hook, the same channel
// as the File Provider domain operations. Without the shell (mygo
// rollback, dev server, Windows/Linux) the list degrades to a
// single "默认应用" entry that opens with the OS default: honest
// and still walkable from the front end, never a dead menu.

type OpenWithApp struct {
	Name      string `json:"name"`
	Path      string `json:"path"` // "" = the OS default app
	IsDefault bool   `json:"isDefault"`
}

func (a *App) SetOpenWithAppsHook(hook func(ctx context.Context, fileName string) ([]OpenWithApp, error)) {
	a.openWithAppsHook = hook
}

// ListOpenWithApps returns the apps that can open a file with
// this name, default first, ZyDrive itself excluded. An empty
// list means the OS knows no app for the type; the frontend
// shows a disabled explanation item instead of dropping the
// entry.
func (a *App) ListOpenWithApps(ctx context.Context, fileName string) ([]OpenWithApp, error) {
	if a.openWithAppsHook == nil {
		return []OpenWithApp{{Name: "默认应用", IsDefault: true}}, nil
	}
	apps, err := a.openWithAppsHook(ctx, fileName)
	if err != nil {
		return nil, fmt.Errorf("app: 查不到能打开这个文件的应用，请重试")
	}
	return normalizeOpenWithApps(apps), nil
}

// normalizeOpenWithApps dedupes by bundle path, drops ZyDrive
// itself (opening a cloud file "with ZyDrive" would loop back
// into the preview), and puts the default app first while
// keeping LaunchServices order for the rest.
func normalizeOpenWithApps(apps []OpenWithApp) []OpenWithApp {
	seen := map[string]bool{}
	out := make([]OpenWithApp, 0, len(apps))
	var def *OpenWithApp
	for _, app := range apps {
		app.Name = strings.TrimSpace(app.Name)
		app.Path = strings.TrimSpace(app.Path)
		if app.Name == "" || app.Path == "" || seen[app.Path] {
			continue
		}
		if isSelfApp(app) {
			continue
		}
		seen[app.Path] = true
		if app.IsDefault && def == nil {
			d := app
			def = &d
			continue
		}
		app.IsDefault = false
		out = append(out, app)
	}
	if def != nil {
		out = append([]OpenWithApp{*def}, out...)
	}
	return out
}

func isSelfApp(app OpenWithApp) bool {
	base := filepath.Base(app.Path)
	return strings.EqualFold(base, "ZyDrive.app") || strings.EqualFold(app.Name, "ZyDrive")
}

// OpenWithApp starts the async download-to-preview-cache and
// opens the copy with the chosen app (appPath "" = OS default).
// Vault files are refused synchronously: a decrypted copy on
// disk for an external app is the plaintext exposure the vault
// rules exist to prevent.
func (a *App) OpenWithApp(ctx context.Context, mountID, ref, name, appPath, appName string) (*SystemOpenResult, error) {
	appPath = strings.TrimSpace(appPath)
	appName = strings.TrimSpace(appName)
	if appName == "" {
		appName = "默认应用"
	}
	if appPath != "" && runtime.GOOS == "darwin" && !strings.HasSuffix(strings.ToLower(appPath), ".app") {
		return nil, fmt.Errorf("app: 这个应用不可用，请换一个应用打开")
	}
	return a.startSystemOpen("openwith", mountID, ref, name, appPath, appName)
}

// openWithCommand builds the OS command that opens path with
// appPath ("" = default app). Pure, so the construction is
// unit-tested without launching anything.
func openWithCommand(goos, path, appPath string) (string, []string) {
	switch goos {
	case "darwin":
		if appPath != "" {
			return "open", []string{"-a", appPath, path}
		}
		return "open", []string{path}
	case "windows":
		return "cmd", []string{"/c", "start", "", path}
	default:
		return "xdg-open", []string{path}
	}
}
