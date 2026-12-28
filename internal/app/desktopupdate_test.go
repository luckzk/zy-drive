// SPDX-License-Identifier: MPL-2.0
package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/version"
)

// fakeDesktopEnv pins the runtime/executable seams.
func fakeDesktopEnv(t *testing.T, goos, goarch, exe string) {
	t.Helper()
	oldRuntime, oldExe := desktopUpdateRuntime, desktopUpdateExecutable
	desktopUpdateRuntime = func() (string, string) { return goos, goarch }
	desktopUpdateExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { desktopUpdateRuntime, desktopUpdateExecutable = oldRuntime, oldExe })
}

func fakeInstalledEnv(t *testing.T) {
	t.Helper()
	fakeDesktopEnv(t, "darwin", "arm64", "/Applications/ZyDrive.app/Contents/Helpers/zydrive-core")
}

type fakeReleaseServer struct {
	zipDownloads atomic.Int64
	release      chan struct{}
}

// serveFakeRelease stands up an httptest GitHub: latest-release
// JSON plus asset downloads at the real Release URL path shape
// (so URL validation runs for real against the test host).
// files maps asset name → body; custom overrides a download
// handler per asset name. assetSizes overrides reported sizes.
func serveFakeRelease(t *testing.T, relVersion, body string, files map[string][]byte, custom map[string]http.HandlerFunc, assetSizes map[string]int64) *fakeReleaseServer {
	t.Helper()
	fr := &fakeReleaseServer{release: make(chan struct{})}
	tag := "v" + relVersion
	downloadPrefix := "/" + githubRepo + "/releases/download/" + tag + "/"
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/"+githubRepo+"/releases/latest":
			type asset struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
				Size int64  `json:"size"`
			}
			var assets []asset
			names := map[string]bool{}
			for name := range files {
				names[name] = true
			}
			for name := range custom {
				names[name] = true
			}
			for name := range names {
				size := int64(len(files[name]))
				if s, ok := assetSizes[name]; ok {
					size = s
				}
				assets = append(assets, asset{name, srvURL + downloadPrefix + name, size})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     tag,
				"html_url":     "https://github.com/" + githubRepo + "/releases/tag/" + tag,
				"published_at": "2026-12-28T00:00:00Z",
				"body":         body,
				"assets":       assets,
			})
		case strings.HasPrefix(r.URL.Path, downloadPrefix):
			name := strings.TrimPrefix(r.URL.Path, downloadPrefix)
			if strings.HasSuffix(name, ".zip") {
				fr.zipDownloads.Add(1)
			}
			if h, ok := custom[name]; ok {
				h(w, r)
				return
			}
			data, ok := files[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case strings.HasPrefix(r.URL.Path, "/real/"):
			data, ok := files[strings.TrimPrefix(r.URL.Path, "/real/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	oldBase, oldFn := githubAPIBase, releaseHTTPClientFn
	githubAPIBase = srv.URL
	releaseHTTPClientFn = func() *http.Client { return srv.Client() }
	t.Cleanup(func() {
		close(fr.release)
		githubAPIBase, releaseHTTPClientFn = oldBase, oldFn
		srv.Close()
	})
	return fr
}

func plistXML(bundleVersion string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>ZyDrive</string>
<key>CFBundleShortVersionString</key><string>` + bundleVersion + `</string>
</dict></plist>`
}

type zipEntry struct {
	body string
	mode os.FileMode
}

// fakeBundleZip builds a minimal but structurally complete
// ZyDrive.app zip at bundleVersion.
func fakeBundleZip(t *testing.T, bundleVersion string, extra map[string]zipEntry) []byte {
	t.Helper()
	entries := map[string]zipEntry{
		"ZyDrive.app/Contents/Info.plist":                                            {plistXML(bundleVersion), 0o644},
		"ZyDrive.app/Contents/MacOS/ZyDrive":                                         {"fake-main", 0o755},
		"ZyDrive.app/Contents/Helpers/zydrive-core":                                  {"fake-core", 0o755},
		"ZyDrive.app/Contents/Helpers/zydrive-fpdaemon":                              {"fake-fpdaemon", 0o755},
		"ZyDrive.app/Contents/Helpers/zydrive-fphelper":                              {"fake-fphelper", 0o755},
		"ZyDrive.app/Contents/PlugIns/ZyDriveFileProvider.appex/Contents/Info.plist": {plistXML(bundleVersion), 0o644},
		"ZyDrive.app/Contents/Resources/main-link":                                   {"../MacOS/ZyDrive", os.ModeSymlink | 0o777},
	}
	for k, v := range extra {
		entries[k] = v
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, e := range entries {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(e.mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func checksumsFor(name string, data []byte) []byte {
	sum := sha256.Sum256(data)
	return []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), name))
}

func waitUpdatePhase(t *testing.T, a *App, want ...string) *DesktopUpdateStatus {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st := a.DesktopUpdateStatus()
		for _, w := range want {
			if st.Phase == w {
				return st
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := a.DesktopUpdateStatus()
	t.Fatalf("phase never became %v, last=%+v", want, st)
	return st
}

func TestDesktopInstallBlockReason(t *testing.T) {
	cases := []struct {
		name       string
		goos       string
		goarch     string
		exe        string
		wantReason string // substring; "" means installable
	}{
		{"applications core", "darwin", "arm64", "/Applications/ZyDrive.app/Contents/Helpers/zydrive-core", ""},
		{"applications main", "darwin", "arm64", "/Applications/ZyDrive.app/Contents/MacOS/ZyDrive", ""},
		{"downloads", "darwin", "arm64", "/Users/zy/Downloads/ZyDrive.app/Contents/Helpers/zydrive-core", "移到「应用程序」"},
		{"translocation", "darwin", "arm64", "/private/var/folders/ab/T/AppTranslocation/XYZ/d/ZyDrive.app/Contents/Helpers/zydrive-core", "临时位置"},
		{"not a bundle", "darwin", "arm64", "/Users/zy/dev/zy-drive/zydrive-core", "不是打包好的"},
		{"renamed app", "darwin", "arm64", "/Applications/MyDrive.app/Contents/Helpers/zydrive-core", "改回 ZyDrive.app"},
		{"linux", "linux", "amd64", "/usr/local/bin/zydrive-core", "只支持 macOS"},
		{"intel mac", "darwin", "amd64", "/Applications/ZyDrive.app/Contents/Helpers/zydrive-core", "Apple Silicon"},
	}
	for _, c := range cases {
		got := desktopInstallBlockReason(c.goos, c.goarch, c.exe)
		if c.wantReason == "" && got != "" {
			t.Errorf("%s: reason=%q want installable", c.name, got)
		}
		if c.wantReason != "" && !strings.Contains(got, c.wantReason) {
			t.Errorf("%s: reason=%q want contains %q", c.name, got, c.wantReason)
		}
	}
}

func TestValidateReleaseAssetURL(t *testing.T) {
	// Production API base: only the exact github.com URL passes.
	if githubAPIBase != "https://api.github.com" {
		t.Fatalf("githubAPIBase leaked from another test: %s", githubAPIBase)
	}
	good := "https://github.com/luckzk/zy-drive/releases/download/v99.0.0/ZyDrive-99.0.0-macos-arm64.zip"
	if err := validateReleaseAssetURL(good, "v99.0.0", "ZyDrive-99.0.0-macos-arm64.zip"); err != nil {
		t.Fatalf("good URL rejected: %v", err)
	}
	bad := []struct{ name, url string }{
		{"evil host", "https://evil.example/luckzk/zy-drive/releases/download/v99.0.0/ZyDrive-99.0.0-macos-arm64.zip"},
		{"wrong repo", "https://github.com/someone/else/releases/download/v99.0.0/ZyDrive-99.0.0-macos-arm64.zip"},
		{"wrong tag", "https://github.com/luckzk/zy-drive/releases/download/v98.0.0/ZyDrive-99.0.0-macos-arm64.zip"},
		{"wrong asset", "https://github.com/luckzk/zy-drive/releases/download/v99.0.0/other.zip"},
		{"http", "http://github.com/luckzk/zy-drive/releases/download/v99.0.0/ZyDrive-99.0.0-macos-arm64.zip"},
		{"subdomain trick", "https://github.com.evil.example/luckzk/zy-drive/releases/download/v99.0.0/ZyDrive-99.0.0-macos-arm64.zip"},
	}
	for _, b := range bad {
		if err := validateReleaseAssetURL(b.url, "v99.0.0", "ZyDrive-99.0.0-macos-arm64.zip"); err == nil {
			t.Errorf("%s: accepted %s", b.name, b.url)
		}
	}
}

func TestCheckDesktopUpdateAlreadyLatestAndNotes(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, version.AppVersion, nil)
	serveFakeRelease(t, version.AppVersion, strings.Repeat("更", 5000), map[string][]byte{
		DesktopAssetName(version.AppVersion): zipData,
		checksumsAssetName:                   checksumsFor(DesktopAssetName(version.AppVersion), zipData),
	}, nil, nil)
	out := (&App{}).CheckDesktopUpdate(context.Background())
	if !out.Available || out.HasUpdate || out.Message != "已是最新版" || out.CanInstall {
		t.Fatalf("out=%+v", out)
	}
	if len([]rune(out.Notes)) != desktopUpdateNotesRunes {
		t.Fatalf("notes runes=%d want %d", len([]rune(out.Notes)), desktopUpdateNotesRunes)
	}
	if out.PublishedAt != "2026-12-28T00:00:00Z" || out.AssetName == "" || out.AssetSize != int64(len(zipData)) {
		t.Fatalf("out=%+v", out)
	}
}

func TestCheckDesktopUpdateNetworkAndRateLimit(t *testing.T) {
	fakeInstalledEnv(t)
	// Rate limited.
	mockGitHub(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	out := (&App{}).CheckDesktopUpdate(context.Background())
	if out.Available || out.HasUpdate || !strings.Contains(out.Message, "限流") {
		t.Fatalf("rate limit out=%+v", out)
	}
	// Unreachable: point at a closed server.
	srv := httptest.NewServer(http.NotFoundHandler())
	deadURL := srv.URL
	srv.Close()
	oldBase := githubAPIBase
	githubAPIBase = deadURL
	defer func() { githubAPIBase = oldBase }()
	out = (&App{}).CheckDesktopUpdate(context.Background())
	if out.Available || out.HasUpdate || !strings.Contains(out.Message, "连不上 GitHub") {
		t.Fatalf("network out=%+v", out)
	}
	if strings.Contains(out.Message, "已是最新") || strings.Contains(out.Message, "暂无更新信息") {
		t.Fatalf("vague/false message: %q", out.Message)
	}
}

func TestCheckDesktopUpdateAssetMissing(t *testing.T) {
	fakeInstalledEnv(t)
	serveFakeRelease(t, "99.0.0", "notes", map[string][]byte{
		"zy-drive-agent-99.0.0-linux-amd64": []byte("agent"),
		checksumsAssetName:                  []byte(""),
	}, nil, nil)
	out := (&App{}).CheckDesktopUpdate(context.Background())
	if !out.Available || !out.HasUpdate || out.CanInstall ||
		!strings.Contains(out.InstallBlockReason, "没有 macOS 安装包") {
		t.Fatalf("out=%+v", out)
	}
	// Start refuses with the same reason.
	if _, err := (&App{configDir: t.TempDir()}).StartDesktopUpdate(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "没有 macOS 安装包") {
		t.Fatalf("start err=%v", err)
	}
}

func TestDesktopUpdateFullFlow(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	// Zip served through a same-host redirect (GitHub redirects
	// asset downloads to its storage hosts; the allowlist must
	// let legitimate hops through).
	fr := serveFakeRelease(t, "99.0.0", "新版说明", map[string][]byte{
		assetName:          zipData,
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, map[string]http.HandlerFunc{
		assetName: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/real/"+assetName, http.StatusFound)
		},
	}, nil)

	app := &App{configDir: t.TempDir()}
	if st := app.DesktopUpdateStatus(); st.Phase != "idle" {
		t.Fatalf("zero status=%+v", st)
	}
	if err := app.InstallDesktopUpdate(context.Background()); err == nil {
		t.Fatal("install before staged accepted")
	}
	st, err := app.StartDesktopUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != "downloading" && st.Phase != "verifying" && st.Phase != "staged" {
		t.Fatalf("start status=%+v", st)
	}
	st = waitUpdatePhase(t, app, "staged", "error")
	if st.Phase != "staged" || st.Version != "99.0.0" || st.Percent != 100 {
		t.Fatalf("staged status=%+v", st)
	}
	stagedApp := filepath.Join(app.configDir, "updates", "99.0.0", "extracted", "ZyDrive.app")
	core := filepath.Join(stagedApp, "Contents", "Helpers", "zydrive-core")
	info, err := os.Stat(core)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("staged core info=%v err=%v", info, err)
	}
	link := filepath.Join(stagedApp, "Contents", "Resources", "main-link")
	if dest, err := os.Readlink(link); err != nil || dest != "../MacOS/ZyDrive" {
		t.Fatalf("symlink dest=%q err=%v", dest, err)
	}

	// Repeat Start on the staged version: no re-download.
	st, err = app.StartDesktopUpdate(context.Background())
	if err != nil || st.Phase != "staged" {
		t.Fatalf("repeat start st=%+v err=%v", st, err)
	}
	if got := fr.zipDownloads.Load(); got != 1 {
		t.Fatalf("zip downloads=%d want 1", got)
	}

	// Install launches the generated script (captured, not run).
	var launched string
	oldLaunch := launchUpdateScriptFn
	launchUpdateScriptFn = func(p string) error { launched = p; return nil }
	t.Cleanup(func() { launchUpdateScriptFn = oldLaunch })
	if err := app.InstallDesktopUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(launched)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"backup/ZyDrive.app", "rollback()", `xattr -dr com.apple.quarantine "$DEST_APP"`,
		`open "$DEST_APP"`, "120", `pgrep -f "$DEST_APP/Contents/MacOS/"`,
		"rm -rf \"$BACKUP_APP\" \"$ZIP_PATH\"",
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("script missing %q\n%s", want, script)
		}
	}
}

func TestDesktopUpdateChecksumMismatchAborts(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		assetName:          zipData,
		checksumsAssetName: []byte(strings.Repeat("0", 64) + "  " + assetName + "\n"),
	}, nil, nil)
	app := &App{configDir: t.TempDir()}
	if _, err := app.StartDesktopUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitUpdatePhase(t, app, "error", "staged")
	if st.Phase != "error" || !strings.Contains(st.Error, "校验对不上") {
		t.Fatalf("status=%+v", st)
	}
	if _, err := os.Stat(filepath.Join(app.configDir, "updates", "99.0.0")); !os.IsNotExist(err) {
		t.Fatalf("staging not removed, stat err=%v", err)
	}
}

func TestDesktopUpdateBundleVersionMismatch(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, "98.0.0", nil) // bundle older than Release
	assetName := DesktopAssetName("99.0.0")
	serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		assetName:          zipData,
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, nil, nil)
	app := &App{configDir: t.TempDir()}
	if _, err := app.StartDesktopUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitUpdatePhase(t, app, "error", "staged")
	if st.Phase != "error" || !strings.Contains(st.Error, "对不上") {
		t.Fatalf("status=%+v", st)
	}
	if _, err := os.Stat(filepath.Join(app.configDir, "updates", "99.0.0")); !os.IsNotExist(err) {
		t.Fatalf("staging not removed, stat err=%v", err)
	}
}

func TestExtractDesktopZipSlip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "evil.zip")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"../evil.txt":                     "pwned",
		"ZyDrive.app/Contents/Info.plist": plistXML("99.0.0"),
	} {
		w, _ := zw.Create(name)
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "extracted")
	if err := extractDesktopZip(context.Background(), zipPath, dest); err == nil ||
		!strings.Contains(err.Error(), "不安全的路径") {
		t.Fatalf("extract err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.txt")); !os.IsNotExist(err) {
		t.Fatalf("zip-slip wrote outside dest")
	}
	// Absolute symlink target is rejected too.
	buf.Reset()
	zw = zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "ZyDrive.app/Contents/Resources/link"}
	hdr.SetMode(os.ModeSymlink | 0o777)
	w, _ := zw.CreateHeader(hdr)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = zw.Close()
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := extractDesktopZip(context.Background(), zipPath, dest); err == nil ||
		!strings.Contains(err.Error(), "不安全的链接") {
		t.Fatalf("symlink extract err=%v", err)
	}
}

func TestDesktopUpdateCancelDeletesPartial(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	var fr *fakeReleaseServer
	fr = serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, map[string]http.HandlerFunc{
		assetName: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(10<<20))
			_, _ = w.Write(zipData[:100])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-fr.release:
			}
		},
	}, map[string]int64{assetName: 10 << 20})

	app := &App{configDir: t.TempDir()}
	st, err := app.StartDesktopUpdate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != "downloading" {
		t.Fatalf("start status=%+v", st)
	}
	// Second Start while running returns current status.
	st2, err := app.StartDesktopUpdate(context.Background())
	if err != nil || st2.Phase != "downloading" {
		t.Fatalf("second start st=%+v err=%v", st2, err)
	}
	st = app.CancelDesktopUpdate()
	if st.Phase != "idle" {
		t.Fatalf("after cancel status=%+v", st)
	}
	if _, err := os.Stat(filepath.Join(app.configDir, "updates", "99.0.0")); !os.IsNotExist(err) {
		t.Fatalf("partial staging not removed, stat err=%v", err)
	}
}

func TestDesktopUpdateRedirectToEvilHostRejected(t *testing.T) {
	fakeInstalledEnv(t)
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, map[string]http.HandlerFunc{
		assetName: func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example/payload.zip", http.StatusFound)
		},
	}, map[string]int64{assetName: int64(len(zipData))})
	app := &App{configDir: t.TempDir()}
	if _, err := app.StartDesktopUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := waitUpdatePhase(t, app, "error", "staged")
	if st.Phase != "error" || !strings.Contains(st.Error, "下载新版失败") {
		t.Fatalf("status=%+v", st)
	}
}

func TestDesktopInstallScriptQuoting(t *testing.T) {
	evil := "/tmp/sta ged/$(rm -rf ~)/it's.app"
	script := desktopInstallScript(4242, evil, "/Applications/ZyDrive.app",
		"/tmp/up dates/backup/ZyDrive.app", "/tmp/up dates/a.zip", "/tmp/up dates/update.log")
	if !strings.Contains(script, `STAGED_APP='/tmp/sta ged/$(rm -rf ~)/it'\''s.app'`) {
		t.Fatalf("staged path not safely quoted:\n%s", script)
	}
	if strings.Contains(script, "\nSTAGED_APP=/tmp") || strings.Contains(script, "CORE_PID=$") {
		t.Fatalf("unquoted interpolation:\n%s", script)
	}
	if !strings.Contains(script, "CORE_PID=4242") {
		t.Fatalf("pid missing:\n%s", script)
	}
	for _, want := range []string{
		`mv "$DEST_APP" "$BACKUP_APP"`, `mv "$STAGED_APP" "$DEST_APP"`,
		`xattr -dr com.apple.quarantine "$DEST_APP"`, `open "$DEST_APP"`,
		"rollback", "旧版未动",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q", want)
		}
	}
}

func TestStartDesktopUpdateBlockedEnvAndNoUpdate(t *testing.T) {
	// Running from Downloads: check reports update + reason,
	// Start refuses with the reason.
	fakeDesktopEnv(t, "darwin", "arm64", "/Users/zy/Downloads/ZyDrive.app/Contents/Helpers/zydrive-core")
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		assetName:          zipData,
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, nil, nil)
	app := &App{configDir: t.TempDir()}
	out := app.CheckDesktopUpdate(context.Background())
	if !out.HasUpdate || out.CanInstall || !strings.Contains(out.InstallBlockReason, "移到「应用程序」") {
		t.Fatalf("check=%+v", out)
	}
	if _, err := app.StartDesktopUpdate(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "移到「应用程序」") {
		t.Fatalf("start err=%v", err)
	}
}

// Official Pro builds must not self-replace with the public
// GitHub zip (no Pro module inside — installing it would drop
// Pro activation silently).
func TestDesktopUpdateBlockedOnProBuild(t *testing.T) {
	fakeInstalledEnv(t)
	RegisterLicenseManager(&fakeLicenseManager{status: ProStatus{State: ProStateActive, Entitled: true}})
	t.Cleanup(func() { RegisterLicenseManager(nil) })
	zipData := fakeBundleZip(t, "99.0.0", nil)
	assetName := DesktopAssetName("99.0.0")
	serveFakeRelease(t, "99.0.0", "", map[string][]byte{
		assetName:          zipData,
		checksumsAssetName: checksumsFor(assetName, zipData),
	}, nil, nil)
	app := &App{configDir: t.TempDir()}
	out := app.CheckDesktopUpdate(context.Background())
	if !out.HasUpdate || out.CanInstall || !strings.Contains(out.InstallBlockReason, "Pro") {
		t.Fatalf("check=%+v", out)
	}
	if _, err := app.StartDesktopUpdate(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "Pro") {
		t.Fatalf("start err=%v", err)
	}
}
