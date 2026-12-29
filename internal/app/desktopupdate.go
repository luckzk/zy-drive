// SPDX-License-Identifier: MPL-2.0
package app

// desktopupdate.go: 桌面版「从 GitHub 更新」。
//
// 流程：CheckDesktopUpdate 查 GitHub 最新 Release →
// StartDesktopUpdate 异步下载 macOS zip（进度可查、可取消），
// SHA256 校验（checksums.txt）+ 安全解压 + 包结构/版本校验后
// 进入 staged → InstallDesktopUpdate 生成独立 sh 脚本并
// detached 启动，脚本等旧版进程退出后备份旧 App、换上新 App、
// 去隔离属性、重新打开；任一步失败回滚备份。Install 本身只
// 启动脚本就返回，真正退出由前端调 confirmExit(true) 触发
// （壳靠 exit-decision 终止，核心不能自己 ConfirmExit，
// 否则壳会把核心重启回来）。
//
// 安全口径：资产 URL 必须是
// https://github.com/luckzk/zy-drive/releases/download/<tag>/<资产名>，
// 下载重定向只允许 https 且 host 在 GitHub 资产域名白名单内；
// 校验不过的 zip 绝不解压、绝不执行。

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/version"
)

// releaseFetchError classifies fetchLatestRelease failures so the
// desktop check can say 连不上 / 限流 / 还没发布 instead of one
// vague message. Error() keeps the original human wording (the
// Agent update path shows it as-is).
type releaseFetchError struct {
	kind string
	msg  string
}

func (e *releaseFetchError) Error() string { return e.msg }

const (
	releaseFetchNetwork   = "network"
	releaseFetchNotFound  = "notfound"
	releaseFetchRateLimit = "ratelimit"
	releaseFetchHTTP      = "http"
	releaseFetchParse     = "parse"
)

func releaseFetchKind(err error) string {
	var fe *releaseFetchError
	if errors.As(err, &fe) {
		return fe.kind
	}
	return ""
}

// DesktopUpdateCheck is CheckDesktopUpdate's result. Available is
// true only when GitHub answered; when false, Message says why
// （连不上 / 限流 / 还没发布） and HasUpdate is false — never
// claim 已是最新 on a failed check. CanInstall means "this
// update can be downloaded and installed in-app right now":
// HasUpdate + desktop zip asset present + running from
// /Applications/ZyDrive.app on darwin/arm64. When HasUpdate but
// not CanInstall, InstallBlockReason says what to fix.
type DesktopUpdateCheck struct {
	CurrentVersion     string `json:"currentVersion"`
	LatestVersion      string `json:"latestVersion,omitempty"`
	HasUpdate          bool   `json:"hasUpdate"`
	Available          bool   `json:"available"`
	URL                string `json:"url,omitempty"`
	Notes              string `json:"notes,omitempty"`
	Message            string `json:"message,omitempty"`
	PublishedAt        string `json:"publishedAt,omitempty"`
	AssetName          string `json:"assetName,omitempty"`
	AssetSize          int64  `json:"assetSize,omitempty"`
	CanInstall         bool   `json:"canInstall"`
	InstallBlockReason string `json:"installBlockReason,omitempty"`
}

// DesktopUpdateResult is the install script's verdict, written
// to updates/last-result.json after the old app exits (success
// or failure). The next launch reads it once (consuming the
// file) and surfaces it in the status so the user sees
// 「已更新到 X」or why the update rolled back, instead of the
// failure vanishing into a log file.
type DesktopUpdateResult struct {
	OK      bool   `json:"ok"`
	Version string `json:"version,omitempty"`
	Message string `json:"message,omitempty"`
	Time    string `json:"time,omitempty"`
}

// DesktopUpdateStatus is the download/staging state machine:
// idle → downloading → verifying → staged, or error (Message
// and Error carry the same human wording; Error is set only in
// the error phase). SpeedBytesPerSec/EtaSeconds are live
// download estimates (0 = unknown yet). LastResult carries the
// previous install's outcome until the user dismisses it in
// the UI / starts another download.
type DesktopUpdateStatus struct {
	Phase            string               `json:"phase"`
	Version          string               `json:"version,omitempty"`
	DownloadedBytes  int64                `json:"downloadedBytes"`
	TotalBytes       int64                `json:"totalBytes"`
	Percent          int                  `json:"percent"`
	SpeedBytesPerSec int64                `json:"speedBytesPerSec,omitempty"`
	EtaSeconds       int64                `json:"etaSeconds,omitempty"`
	Message          string               `json:"message,omitempty"`
	Error            string               `json:"error,omitempty"`
	LastResult       *DesktopUpdateResult `json:"lastResult,omitempty"`
}

const (
	desktopUpdatePhaseIdle        = "idle"
	desktopUpdatePhaseDownloading = "downloading"
	desktopUpdatePhaseVerifying   = "verifying"
	desktopUpdatePhaseStaged      = "staged"
	desktopUpdatePhaseError       = "error"
)

// desktopUpdateState lives on App (desktopUpdateMu guards it).
// Zero value is usable: phase "" reads as idle.
type desktopUpdateState struct {
	status        DesktopUpdateStatus
	cancel        context.CancelFunc
	done          chan struct{} // closed when the download goroutine exits
	running       bool
	installing    bool // one-shot guard: installer already launched
	lastResult    *DesktopUpdateResult
	stagedDir     string // updates/<version>
	stagedAppPath string // stagedDir/extracted/ZyDrive.app
	stagedZipPath string
}

// Test seams: production reads the real runtime / executable.
// Tests override these to simulate darwin/arm64 in /Applications
// (or a Downloads folder, App Translocation, …) on any machine.
var (
	desktopUpdateRuntime    = func() (string, string) { return runtime.GOOS, runtime.GOARCH }
	desktopUpdateExecutable = os.Executable
	// launchUpdateScriptFn starts the generated install script
	// detached; tests replace it to capture instead of running.
	launchUpdateScriptFn = launchUpdateScript
)

const (
	desktopUpdateMaxZipBytes       = 256 << 20
	desktopUpdateMaxExtractedBytes = 1 << 30
	desktopUpdateMaxZipEntries     = 10000
	desktopUpdateNotesRunes        = 4000
)

// DesktopAssetName is the macOS desktop zip in a Release, kept in
// sync with .github/workflows/release-macos.yml.
func DesktopAssetName(ver string) string {
	return fmt.Sprintf("ZyDrive-%s-macos-arm64.zip", ver)
}

var desktopVersionRe = regexp.MustCompile(`^\d+(\.\d+){1,3}$`)

// bundlePathFromExecutable derives the .app bundle from an
// executable inside it:
// /Applications/ZyDrive.app/Contents/Helpers/zydrive-core or
// /Applications/ZyDrive.app/Contents/MacOS/<主程序>.
func bundlePathFromExecutable(exe string) (string, bool) {
	parts := strings.Split(filepath.Clean(exe), "/")
	for i := 1; i+1 < len(parts); i++ {
		if parts[i] == "Contents" && strings.HasSuffix(parts[i-1], ".app") &&
			(parts[i+1] == "MacOS" || parts[i+1] == "Helpers") {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}

// desktopInstallBlockReason returns "" when an in-app install can
// replace the running bundle, else the human reason it cannot.
func desktopInstallBlockReason(goos, goarch, exe string) string {
	if goos != "darwin" {
		return "应用内更新只支持 macOS，这台机器请到 GitHub Release 页手动下载"
	}
	if goarch != "arm64" {
		return "ZyDrive 的 macOS 包只支持 Apple Silicon（arm64），这台 Mac 装不了"
	}
	if strings.Contains(exe, "AppTranslocation") {
		return "ZyDrive 还在临时位置运行（还没正式安装），请先把它移到「应用程序」文件夹，再从那里打开更新"
	}
	bundle, ok := bundlePathFromExecutable(exe)
	if !ok {
		return "当前运行的不是打包好的 ZyDrive.app，无法在应用内更新"
	}
	if filepath.Base(bundle) != "ZyDrive.app" {
		return "应用名不是 ZyDrive.app，请改回 ZyDrive.app 并放在「应用程序」文件夹里再更新"
	}
	if filepath.Dir(bundle) != "/Applications" {
		return fmt.Sprintf("请先把 ZyDrive 移到「应用程序」文件夹，再从那里打开更新（现在在 %s）", filepath.Dir(bundle))
	}
	return ""
}

func (a *App) desktopEnvBlockReason() string {
	// Official Pro builds (license manager registered) must not
	// self-replace with the public GitHub zip: that package has
	// no Pro module, installing it would silently drop Pro
	// activation. Pro updates ship through the official
	// channel (docs/update-channels.md).
	if currentLicenseManager() != nil {
		return "这是官方 Pro 包，GitHub 上的是公开版（不含 Pro 激活），装了会丢 Pro；Pro 包请走官网/Portal 更新"
	}
	goos, goarch := desktopUpdateRuntime()
	exe, err := desktopUpdateExecutable()
	if err != nil {
		log.Printf("desktop update: os.Executable: %v", err)
		if goos != "darwin" || goarch != "arm64" {
			return desktopInstallBlockReason(goos, goarch, "")
		}
		return "找不到当前程序的位置，无法在应用内更新"
	}
	return desktopInstallBlockReason(goos, goarch, exe)
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// checkFromRelease builds the check result from a fetched
// Release (shared by Check and Start so both judge identically).
func (a *App) checkFromRelease(rel *githubRelease) *DesktopUpdateCheck {
	latest := rel.version()
	out := &DesktopUpdateCheck{
		CurrentVersion: version.AppVersion,
		LatestVersion:  latest,
		Available:      true,
		URL:            rel.HTMLURL,
		Notes:          truncateRunes(strings.TrimSpace(rel.Body), desktopUpdateNotesRunes),
		PublishedAt:    rel.PublishedAt,
		HasUpdate:      compareVersions(latest, version.AppVersion) > 0,
	}
	assetName := DesktopAssetName(latest)
	if asset := rel.asset(assetName); asset != nil {
		out.AssetName = asset.Name
		out.AssetSize = asset.Size
	}
	if !out.HasUpdate {
		out.Message = "已是最新版"
		return out
	}
	out.Message = fmt.Sprintf("有新版 %s", latest)
	if out.AssetName == "" {
		out.InstallBlockReason = fmt.Sprintf("最新版 %s 的 Release 里没有 macOS 安装包（%s），暂时无法在应用内更新，可到 GitHub Release 页看看", latest, assetName)
		return out
	}
	if asset := rel.asset(assetName); asset != nil {
		if err := validateReleaseAssetURL(asset.BrowserDownloadURL, rel.TagName, asset.Name); err != nil {
			log.Printf("desktop update: check asset URL %q rejected: %v", asset.BrowserDownloadURL, err)
			out.InstallBlockReason = "最新版的下载地址不对（不是 GitHub Release 资产），已中止应用内更新，可到 GitHub Release 页手动下载"
			return out
		}
	}
	if reason := a.desktopEnvBlockReason(); reason != "" {
		out.InstallBlockReason = reason
		return out
	}
	out.CanInstall = true
	return out
}

// CheckDesktopUpdate queries the latest GitHub Release. It never
// fails hard: Available=false + a specific Message when GitHub
// cannot be reached / rate-limits / has no Release yet.
func (a *App) CheckDesktopUpdate(ctx context.Context) *DesktopUpdateCheck {
	a.consumeDesktopUpdateResult()
	out := &DesktopUpdateCheck{CurrentVersion: version.AppVersion}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		log.Printf("desktop update: check: %v", err)
		switch releaseFetchKind(err) {
		case releaseFetchRateLimit:
			out.Message = "GitHub 接口限流了（未认证每小时 60 次），稍后再试"
		case releaseFetchNotFound:
			out.Message = "GitHub 上还没有发布任何 Release"
		case releaseFetchNetwork:
			out.Message = "连不上 GitHub，检查网络或代理后再试"
		default:
			out.Message = "查 GitHub 最新版失败，稍后再试"
		}
		return out
	}
	return a.checkFromRelease(rel)
}

// --- URL safety -------------------------------------------------

// releaseTestHost is the httptest host when githubAPIBase has
// been swapped away from production (tests only). Production
// validation is never loosened: with the real API base this
// returns "".
func releaseTestHost() string {
	u, err := url.Parse(githubAPIBase)
	if err != nil || u.Host == "" || u.Host == "api.github.com" {
		return ""
	}
	return u.Host
}

// validateReleaseAssetURL requires the exact GitHub Release
// download URL for this repo/tag/asset. A swapped-in test API
// base additionally allows that one test host (http allowed,
// same path shape) so httptest flows exercise the same code.
func validateReleaseAssetURL(rawURL, tag, assetName string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("下载地址看不懂，已中止更新")
	}
	wantPath := "/" + githubRepo + "/releases/download/" + tag + "/" + assetName
	if u.Path != wantPath {
		return fmt.Errorf("下载地址不是预期的 Release 资产（%s），已中止更新", assetName)
	}
	if u.Host == "github.com" {
		if u.Scheme != "https" {
			return fmt.Errorf("下载地址不是 https，已中止更新")
		}
		return nil
	}
	if testHost := releaseTestHost(); testHost != "" && u.Host == testHost &&
		(u.Scheme == "http" || u.Scheme == "https") {
		return nil
	}
	return fmt.Errorf("下载地址不在 github.com，已中止更新")
}

var releaseRedirectHosts = map[string]bool{
	"github.com":                           true,
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

// releaseDownloadClient is the asset-download HTTP client (no
// whole-request timeout — see releaseAssetClient) with redirect
// policing: ≤5 hops, https only, GitHub asset hosts only (plus
// the one test host under httptest injection).
func releaseDownloadClient() *http.Client {
	base := releaseAssetClient()
	client := *base
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("下载重定向次数太多，已中止")
		}
		if testHost := releaseTestHost(); testHost != "" && req.URL.Host == testHost &&
			(req.URL.Scheme == "http" || req.URL.Scheme == "https") {
			return nil
		}
		if req.URL.Scheme != "https" || !releaseRedirectHosts[req.URL.Host] {
			return fmt.Errorf("下载被重定向到不认识的地址（%s），已中止", req.URL.Host)
		}
		return nil
	}
	return &client
}

// --- staging ----------------------------------------------------

// desktopUpdatesRoot is where update staging lives:
// <configDir>/updates, or the user cache dir when no config dir
// was set (tests, odd entry points).
func (a *App) desktopUpdatesRoot() (string, error) {
	if a.configDir != "" {
		return filepath.Join(a.configDir, "updates"), nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "zy-drive", "updates"), nil
}

func (a *App) desktopUpdateSnapshot() *DesktopUpdateStatus {
	a.desktopUpdateMu.Lock()
	defer a.desktopUpdateMu.Unlock()
	return a.desktopUpdateSnapshotLocked()
}

func (a *App) desktopUpdateSnapshotLocked() *DesktopUpdateStatus {
	st := a.desktopUpdate.status
	if st.Phase == "" {
		st.Phase = desktopUpdatePhaseIdle
	}
	st.LastResult = a.desktopUpdate.lastResult
	return &st
}

// desktopUpdateResultPath is where the install script leaves
// its verdict: <updates>/last-result.json (outside the
// per-version staging dir so staging cleanup can't eat it).
func (a *App) desktopUpdateResultPath() (string, error) {
	root, err := a.desktopUpdatesRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "last-result.json"), nil
}

// consumeDesktopUpdateResult reads + deletes the install
// script's result file if present, caching it for the status.
// Consuming on read is what makes it show once: the about page
// is the only status reader, so first read = user is looking
// at the update UI; the cached copy stays for this session
// until dismissed (frontend) or a new download starts, and
// never reappears on the next launch.
func (a *App) consumeDesktopUpdateResult() {
	path, err := a.desktopUpdateResultPath()
	if err != nil {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return // no result waiting (the normal case)
	}
	_ = os.Remove(path)
	var res DesktopUpdateResult
	if err := json.Unmarshal(data, &res); err != nil || res.Message == "" {
		log.Printf("desktop update: unreadable last-result %s: %v", path, err)
		return
	}
	log.Printf("desktop update: first open after install, last install result ok=%v version=%s: %s", res.OK, res.Version, res.Message)
	a.desktopUpdateMu.Lock()
	a.desktopUpdate.lastResult = &res
	a.desktopUpdateMu.Unlock()
}

// DesktopUpdateStatus returns the current download/staging state.
func (a *App) DesktopUpdateStatus() *DesktopUpdateStatus {
	a.consumeDesktopUpdateResult()
	return a.desktopUpdateSnapshot()
}

// StartDesktopUpdate re-fetches the latest Release (no frontend
// input is trusted), then downloads + verifies + stages the
// desktop zip asynchronously. Poll DesktopUpdateStatus.
func (a *App) StartDesktopUpdate(ctx context.Context) (*DesktopUpdateStatus, error) {
	a.desktopUpdateMu.Lock()
	if a.desktopUpdate.running {
		st := a.desktopUpdateSnapshotLocked()
		a.desktopUpdateMu.Unlock()
		return st, nil
	}
	a.desktopUpdateMu.Unlock()

	fetchCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	rel, err := fetchLatestRelease(fetchCtx)
	cancel()
	if err != nil {
		log.Printf("desktop update: start fetch: %v", err)
		switch releaseFetchKind(err) {
		case releaseFetchRateLimit:
			return nil, fmt.Errorf("GitHub 接口限流了（未认证每小时 60 次），稍后再试")
		case releaseFetchNetwork:
			return nil, fmt.Errorf("连不上 GitHub，检查网络或代理后再试")
		case releaseFetchNotFound:
			return nil, fmt.Errorf("GitHub 上还没有发布任何 Release")
		default:
			return nil, fmt.Errorf("查 GitHub 最新版失败，稍后再试")
		}
	}
	check := a.checkFromRelease(rel)
	if !check.HasUpdate {
		return nil, fmt.Errorf("已是最新版（%s），不用更新", check.CurrentVersion)
	}
	if !check.CanInstall {
		return nil, fmt.Errorf("%s", check.InstallBlockReason)
	}
	latest := rel.version()
	if !desktopVersionRe.MatchString(latest) {
		return nil, fmt.Errorf("最新版版本号 %q 格式不对，已中止更新", latest)
	}
	asset := rel.asset(check.AssetName)
	if err := validateReleaseAssetURL(asset.BrowserDownloadURL, rel.TagName, asset.Name); err != nil {
		log.Printf("desktop update: asset URL %q rejected: %v", asset.BrowserDownloadURL, err)
		return nil, err
	}
	// Checksums source: checksums.txt, falling back to the
	// per-asset .sha256 file. One of them must exist and carry
	// this zip's hash — no hash, no install.
	sumsAsset := rel.asset(checksumsAssetName)
	if sumsAsset == nil {
		sumsAsset = rel.asset(asset.Name + ".sha256")
	}
	if sumsAsset == nil {
		return nil, fmt.Errorf("最新版 %s 的 Release 里没有校验文件（checksums.txt），无法确认下载完整性，已中止更新", latest)
	}
	if err := validateReleaseAssetURL(sumsAsset.BrowserDownloadURL, rel.TagName, sumsAsset.Name); err != nil {
		log.Printf("desktop update: checksums URL %q rejected: %v", sumsAsset.BrowserDownloadURL, err)
		return nil, err
	}

	root, err := a.desktopUpdatesRoot()
	if err != nil {
		log.Printf("desktop update: updates root: %v", err)
		return nil, fmt.Errorf("找不到放更新包的位置，已中止更新")
	}
	stagedDir := filepath.Join(root, latest)

	a.desktopUpdateMu.Lock()
	if a.desktopUpdate.running { // lost a race with another Start
		st := a.desktopUpdateSnapshotLocked()
		a.desktopUpdateMu.Unlock()
		return st, nil
	}
	if a.desktopUpdate.status.Phase == desktopUpdatePhaseStaged &&
		a.desktopUpdate.status.Version == latest &&
		a.desktopUpdate.stagedDir == stagedDir {
		st := a.desktopUpdateSnapshotLocked()
		a.desktopUpdateMu.Unlock()
		return st, nil
	}
	// A staged older version is superseded by this download.
	if old := a.desktopUpdate.stagedDir; old != "" && old != stagedDir {
		_ = os.RemoveAll(old)
	}
	// Clean the staging dir but KEEP a resumable partial
	// download (<asset>.part + .meta) from a previous failed
	// attempt of this same version: retrying continues with a
	// Range request instead of starting over. Everything else
	// (extracted bundle, zip, backup, scripts) is stale.
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		a.desktopUpdateMu.Unlock()
		log.Printf("desktop update: mkdir staging %s: %v", stagedDir, err)
		return nil, fmt.Errorf("创建更新暂存目录失败，已中止更新")
	}
	partName := asset.Name + ".part"
	if entries, err := os.ReadDir(stagedDir); err == nil {
		for _, e := range entries {
			if e.Name() == partName || e.Name() == partName+".meta" {
				continue
			}
			_ = os.RemoveAll(filepath.Join(stagedDir, e.Name()))
		}
	}
	var resumedBytes int64
	if info, err := os.Stat(filepath.Join(stagedDir, partName)); err == nil {
		resumedBytes = info.Size()
	}
	dlCtx, dlCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	startMsg := fmt.Sprintf("正在下载新版 %s…", latest)
	if resumedBytes > 0 {
		startMsg = fmt.Sprintf("继续下载新版 %s（接着上次的进度）…", latest)
	}
	a.desktopUpdate = desktopUpdateState{
		status: DesktopUpdateStatus{
			Phase:           desktopUpdatePhaseDownloading,
			Version:         latest,
			DownloadedBytes: resumedBytes,
			TotalBytes:      asset.Size,
			Message:         startMsg,
		},
		cancel:  dlCancel,
		done:    done,
		running: true,
	}
	st := a.desktopUpdateSnapshotLocked()
	a.desktopUpdateMu.Unlock()

	go a.runDesktopUpdateDownload(dlCtx, done, rel, asset, sumsAsset, stagedDir)
	return st, nil
}

// CancelDesktopUpdate cancels an in-flight download/verify,
// deletes the partial staging, and returns to idle. It waits
// (bounded) for the goroutine to finish cleaning up so the
// returned status is truthful.
func (a *App) CancelDesktopUpdate() *DesktopUpdateStatus {
	a.desktopUpdateMu.Lock()
	cancel, done, running := a.desktopUpdate.cancel, a.desktopUpdate.done, a.desktopUpdate.running
	a.desktopUpdateMu.Unlock()
	if !running || cancel == nil {
		return a.desktopUpdateSnapshot()
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		log.Printf("desktop update: cancel wait timed out")
	}
	return a.desktopUpdateSnapshot()
}

func (a *App) setDesktopUpdateStatus(mut func(*DesktopUpdateStatus)) {
	a.desktopUpdateMu.Lock()
	defer a.desktopUpdateMu.Unlock()
	mut(&a.desktopUpdate.status)
	if a.desktopUpdate.status.TotalBytes > 0 {
		p := int(a.desktopUpdate.status.DownloadedBytes * 100 / a.desktopUpdate.status.TotalBytes)
		if p > 100 {
			p = 100
		}
		a.desktopUpdate.status.Percent = p
	}
}

// runDesktopUpdateDownload is the async pipeline. Every failure
// lands in phase=error with human wording (raw error to the
// log); cancellation lands in idle. Partial-download policy:
// a FAILED download keeps the .part file so retrying resumes
// with Range; a user CANCEL deletes the partial (the UI copy
// says 已取消下载 and the next download starts fresh); a
// checksum/extract/bundle failure deletes everything (the
// bytes are proven bad, resuming onto them is pointless).
func (a *App) runDesktopUpdateDownload(ctx context.Context, done chan struct{}, rel *githubRelease, asset, sumsAsset *githubAsset, stagedDir string) {
	defer close(done)
	latest := rel.version()
	fail := func(human string, raw error, keepPart bool) {
		if ctx.Err() != nil {
			log.Printf("desktop update: %s cancelled: %v", latest, raw)
			_ = os.RemoveAll(stagedDir)
			a.desktopUpdateMu.Lock()
			a.desktopUpdate.status = DesktopUpdateStatus{Phase: desktopUpdatePhaseIdle}
			a.desktopUpdate.running = false
			a.desktopUpdate.cancel = nil
			a.desktopUpdate.stagedDir, a.desktopUpdate.stagedAppPath, a.desktopUpdate.stagedZipPath = "", "", ""
			a.desktopUpdateMu.Unlock()
			return
		}
		log.Printf("desktop update: %s failed: %s (%v)", latest, human, raw)
		if keepPart {
			// Keep <asset>.part + .meta for Range resume; drop
			// anything downstream of the download itself.
			_ = os.RemoveAll(filepath.Join(stagedDir, "extracted"))
			_ = os.Remove(filepath.Join(stagedDir, asset.Name))
		} else {
			_ = os.RemoveAll(stagedDir)
		}
		a.desktopUpdateMu.Lock()
		a.desktopUpdate.status = DesktopUpdateStatus{
			Phase:   desktopUpdatePhaseError,
			Version: latest,
			Message: human,
			Error:   human,
		}
		a.desktopUpdate.running = false
		a.desktopUpdate.cancel = nil
		a.desktopUpdate.stagedAppPath, a.desktopUpdate.stagedZipPath = "", ""
		if keepPart {
			// Remember the dir so a newer version superseding
			// this one still cleans the orphan partial up.
			a.desktopUpdate.stagedDir = stagedDir
		} else {
			a.desktopUpdate.stagedDir = ""
		}
		a.desktopUpdateMu.Unlock()
	}

	// 1. Expected SHA256 first, so a bad zip is caught before
	//    anything is extracted. (Failure here keeps any .part
	//    from a previous attempt — it may still be resumable.)
	wantHash, err := downloadExpectedHash(ctx, sumsAsset, asset.Name)
	if err != nil {
		fail(err.Error(), err, true)
		return
	}

	// 2. Stream the zip to staging, hashing as it lands.
	zipPath := filepath.Join(stagedDir, asset.Name)
	gotHash, keepPart, err := a.downloadDesktopZip(ctx, asset, zipPath)
	if err != nil {
		fail(err.Error(), err, keepPart)
		return
	}

	// 3. Verify checksum before extracting anything.
	a.setDesktopUpdateStatus(func(st *DesktopUpdateStatus) {
		st.Phase = desktopUpdatePhaseVerifying
		st.Message = "正在校验下载包…"
		st.Percent = 100
		st.SpeedBytesPerSec = 0
		st.EtaSeconds = 0
	})
	if gotHash != wantHash {
		fail("下载的安装包校验对不上（SHA256 不一致），已中止更新、没有解压。请重新下载；反复对不上就到 GitHub Release 页手动下载",
			fmt.Errorf("sha256 got %s want %s", gotHash, wantHash), false)
		return
	}

	// 4. Extract with zip-slip / size / entry guards.
	extractDir := filepath.Join(stagedDir, "extracted")
	if err := extractDesktopZip(ctx, zipPath, extractDir); err != nil {
		fail(err.Error(), err, false)
		return
	}

	// 5. Bundle structure + version must match the Release.
	appPath := filepath.Join(extractDir, "ZyDrive.app")
	if err := verifyStagedBundle(appPath, latest); err != nil {
		fail(err.Error(), err, false)
		return
	}

	a.desktopUpdateMu.Lock()
	a.desktopUpdate.status = DesktopUpdateStatus{
		Phase:           desktopUpdatePhaseStaged,
		Version:         latest,
		DownloadedBytes: asset.Size,
		TotalBytes:      asset.Size,
		Percent:         100,
		Message:         fmt.Sprintf("新版 %s 已下载并校验好，可以安装了", latest),
	}
	a.desktopUpdate.running = false
	a.desktopUpdate.cancel = nil
	a.desktopUpdate.stagedDir = stagedDir
	a.desktopUpdate.stagedAppPath = appPath
	a.desktopUpdate.stagedZipPath = zipPath
	a.desktopUpdateMu.Unlock()
	log.Printf("desktop update: %s staged at %s", latest, stagedDir)
}

// downloadExpectedHash fetches checksums.txt (or the .sha256
// fallback) and returns the expected lowercase hex SHA256 for
// assetName. Errors are already human-worded.
func downloadExpectedHash(ctx context.Context, sumsAsset *githubAsset, assetName string) (string, error) {
	ctx, watchdog := newIdleWatchdog(ctx, releaseDownloadIdleTimeout)
	defer watchdog.stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsAsset.BrowserDownloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("下载校验文件失败，已中止更新")
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseDownloadClient().Do(req)
	if err != nil {
		if ctx.Err() != nil && !watchdog.stalled() {
			return "", fmt.Errorf("已取消")
		}
		log.Printf("desktop update: checksums download: %v", err)
		return "", fmt.Errorf("下载校验文件失败（连不上 GitHub？），已中止更新")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载校验文件失败：HTTP %d，已中止更新", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(&idleProgressReader{r: resp.Body, w: watchdog}, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return "", fmt.Errorf("校验文件下载中断或异常大，已中止更新")
	}
	if sumsAsset.Name == checksumsAssetName {
		want := parseChecksums(data)[assetName]
		if want == "" {
			return "", fmt.Errorf("校验文件里没有 %s 的校验值，已中止更新", assetName)
		}
		return want, nil
	}
	// <asset>.sha256: "<hex>  <name>" or a bare hex digest.
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("校验文件看不懂，已中止更新")
	}
	return strings.ToLower(fields[0]), nil
}

// desktopPartMeta is the sidecar next to a partial download
// (<asset>.part.meta): it pins which asset/version the partial
// bytes belong to and the ETag they came from, so a resume can
// send If-Range and never splice bytes from a re-uploaded
// asset onto an old partial. A .part without a matching meta
// is untrusted and discarded.
type desktopPartMeta struct {
	Asset string `json:"asset"` // asset name embeds the version
	ETag  string `json:"etag,omitempty"`
	Total int64  `json:"total,omitempty"`
}

// resumablePart returns the trusted partial size + ETag for
// zipPath's .part, or 0 when there is nothing safe to resume
// (missing/mismatched meta, oversize, already-complete handled
// by the caller). Untrusted partials are deleted.
func resumablePart(asset *githubAsset, zipPath string) (int64, string) {
	partPath := zipPath + ".part"
	info, err := os.Stat(partPath)
	if err != nil || info.Size() <= 0 {
		return 0, ""
	}
	discard := func() (int64, string) {
		_ = os.Remove(partPath)
		_ = os.Remove(partPath + ".meta")
		return 0, ""
	}
	data, err := os.ReadFile(partPath + ".meta")
	if err != nil {
		return discard()
	}
	var meta desktopPartMeta
	if err := json.Unmarshal(data, &meta); err != nil ||
		meta.Asset != asset.Name ||
		(meta.Total > 0 && asset.Size > 0 && meta.Total != asset.Size) {
		return discard()
	}
	if info.Size() > desktopUpdateMaxZipBytes ||
		(asset.Size > 0 && info.Size() > asset.Size) {
		return discard()
	}
	return info.Size(), meta.ETag
}

func writePartMeta(partPath string, meta desktopPartMeta) {
	data, err := json.Marshal(meta)
	if err != nil {
		return
	}
	_ = os.WriteFile(partPath+".meta", data, 0o644)
}

// hashExistingPart feeds the already-downloaded prefix into
// hash (resume still verifies the WHOLE package's SHA256).
func hashExistingPart(partPath string, hash io.Writer) error {
	f, err := os.Open(partPath)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(hash, f)
	return err
}

// parseContentRangeStart extracts the start offset from a
// "bytes <start>-<end>/<total>" Content-Range header.
func parseContentRangeStart(h string) (int64, bool) {
	h = strings.TrimSpace(strings.TrimPrefix(h, "bytes "))
	dash := strings.IndexByte(h, '-')
	if dash <= 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(h[:dash], 10, 64)
	return n, err == nil
}

// downloadDesktopZip streams the zip to zipPath (via .part),
// updating progress (bytes + speed + ETA), enforcing the size
// cap, and returns the SHA256 of the whole package. There is
// no whole-download timeout — only the no-progress watchdog
// (releaseDownloadIdleTimeout without a single byte). A
// previous failed attempt's .part is resumed with
// Range/If-Range; a server that ignores Range (200), answers
// 416, or changed the ETag falls back to a fresh download.
// keepPart tells the caller whether the partial may stay for
// the next retry (network failure: yes; proven-bad bytes or
// disk failure: no). Errors are human-worded.
func (a *App) downloadDesktopZip(ctx context.Context, asset *githubAsset, zipPath string) (string, bool, error) {
	partPath := zipPath + ".part"
	existing, etag := resumablePart(asset, zipPath)

	// Already fully downloaded by a previous attempt that died
	// before the rename: just hash + promote, no network.
	if existing > 0 && asset.Size > 0 && existing == asset.Size {
		hash := sha256.New()
		if err := hashExistingPart(partPath, hash); err != nil {
			log.Printf("desktop update: hash existing part: %v", err)
			_ = os.Remove(partPath)
			_ = os.Remove(partPath + ".meta")
			return "", false, fmt.Errorf("读取上次下载的半成品失败，已中止更新，请重试")
		}
		if err := os.Rename(partPath, zipPath); err != nil {
			log.Printf("desktop update: rename %s: %v", partPath, err)
			return "", true, fmt.Errorf("写入更新暂存失败，已中止更新")
		}
		_ = os.Remove(partPath + ".meta")
		return hex.EncodeToString(hash.Sum(nil)), false, nil
	}

	// At most two requests: the resume attempt, plus one fresh
	// retry when the server rejects the Range (416 / wrong
	// Content-Range / ETag changed under a 206).
	for attempt := 0; attempt < 2; attempt++ {
		hash, keepPart, retryFresh, err := a.downloadDesktopZipOnce(ctx, asset, zipPath, existing, etag)
		if err == nil {
			return hash, false, nil
		}
		if retryFresh && existing > 0 && ctx.Err() == nil {
			log.Printf("desktop update: resume rejected (%v), restarting download from scratch", err)
			_ = os.Remove(partPath)
			_ = os.Remove(partPath + ".meta")
			existing, etag = 0, ""
			continue
		}
		return "", keepPart, err
	}
	return "", false, fmt.Errorf("下载新版失败，已中止更新，请重试")
}

// downloadDesktopZipOnce is one HTTP attempt. retryFresh=true
// means the resume was rejected in a way a from-scratch retry
// fixes (416, mismatched Content-Range, ETag changed).
func (a *App) downloadDesktopZipOnce(ctx context.Context, asset *githubAsset, zipPath string, existing int64, etag string) (string, bool, bool, error) {
	partPath := zipPath + ".part"
	wctx, watchdog := newIdleWatchdog(ctx, releaseDownloadIdleTimeout)
	defer watchdog.stop()
	req, err := http.NewRequestWithContext(wctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return "", existing > 0, false, fmt.Errorf("下载新版失败，已中止更新")
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	if existing > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existing))
		if etag != "" {
			req.Header.Set("If-Range", etag)
		}
	}
	resp, err := releaseDownloadClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, false, fmt.Errorf("已取消")
		}
		if watchdog.stalled() {
			return "", true, false, fmt.Errorf("下载长时间没进展（%s 没收到数据），已暂停。已下载的部分保留着，点重试会接着下", releaseDownloadIdleTimeout)
		}
		log.Printf("desktop update: zip download: %v", err)
		return "", true, false, fmt.Errorf("下载新版失败（连不上 GitHub？），已下载的部分保留着，点重试会接着下")
	}
	defer resp.Body.Close()

	resume := false
	switch {
	case existing > 0 && resp.StatusCode == http.StatusPartialContent:
		start, ok := parseContentRangeStart(resp.Header.Get("Content-Range"))
		if !ok || start != existing {
			return "", false, true, fmt.Errorf("服务器续传位置对不上")
		}
		if etag != "" {
			if got := resp.Header.Get("ETag"); got != "" && got != etag {
				return "", false, true, fmt.Errorf("安装包在服务器上变了")
			}
		}
		resume = true
	case existing > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return "", false, true, fmt.Errorf("服务器不接受续传位置")
	case resp.StatusCode == http.StatusOK:
		// Fresh download, or the server ignored Range / If-Range
		// mismatched: either way the body is the whole package.
		existing = 0
	default:
		return "", true, false, fmt.Errorf("下载新版失败：HTTP %d，已下载的部分保留着，点重试会接着下", resp.StatusCode)
	}

	total := asset.Size
	if total <= 0 && resp.ContentLength > 0 {
		total = existing + resp.ContentLength
	}
	if total > desktopUpdateMaxZipBytes {
		_ = os.Remove(partPath)
		_ = os.Remove(partPath + ".meta")
		return "", false, false, fmt.Errorf("安装包异常大（超过 %d MB），已中止更新", desktopUpdateMaxZipBytes>>20)
	}
	// Pin the meta before streaming so even a hard kill leaves
	// a resumable, identifiable partial behind.
	respETag := resp.Header.Get("ETag")
	if respETag == "" {
		respETag = etag
	}
	writePartMeta(partPath, desktopPartMeta{Asset: asset.Name, ETag: respETag, Total: total})

	hash := sha256.New()
	if resume {
		if err := hashExistingPart(partPath, hash); err != nil {
			log.Printf("desktop update: hash existing part: %v", err)
			return "", false, true, fmt.Errorf("读取上次下载的半成品失败")
		}
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if resume {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(partPath, flags, 0o644)
	if err != nil {
		log.Printf("desktop update: create %s: %v", partPath, err)
		return "", false, false, fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	downloaded := existing
	buf := make([]byte, 64<<10)
	// Speed estimate: EMA over >=500ms windows so the number
	// doesn't jitter per chunk.
	var speed float64
	lastSampleAt := time.Now()
	lastSampleBytes := downloaded
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			watchdog.progress()
			downloaded += int64(n)
			if downloaded > desktopUpdateMaxZipBytes {
				_ = f.Close()
				_ = os.Remove(partPath)
				_ = os.Remove(partPath + ".meta")
				return "", false, false, fmt.Errorf("安装包异常大（超过 %d MB），已中止更新", desktopUpdateMaxZipBytes>>20)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				log.Printf("desktop update: write %s: %v", partPath, werr)
				return "", false, false, fmt.Errorf("写入更新暂存失败（磁盘满了？），已中止更新")
			}
			_, _ = hash.Write(buf[:n])
			now := time.Now()
			if dt := now.Sub(lastSampleAt); dt >= 500*time.Millisecond {
				inst := float64(downloaded-lastSampleBytes) / dt.Seconds()
				if speed == 0 {
					speed = inst
				} else {
					speed = speed*0.7 + inst*0.3
				}
				lastSampleAt, lastSampleBytes = now, downloaded
			}
			d, sp := downloaded, int64(speed)
			var eta int64
			if speed > 0 && total > downloaded {
				eta = int64(float64(total-downloaded) / speed)
			}
			a.setDesktopUpdateStatus(func(st *DesktopUpdateStatus) {
				st.DownloadedBytes = d
				if total > 0 {
					st.TotalBytes = total
				}
				st.SpeedBytesPerSec = sp
				st.EtaSeconds = eta
			})
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = f.Close()
			if ctx.Err() != nil {
				return "", false, false, fmt.Errorf("已取消")
			}
			if watchdog.stalled() {
				return "", true, false, fmt.Errorf("下载长时间没进展（%s 没收到数据），已暂停。已下载的部分保留着，点重试会接着下", releaseDownloadIdleTimeout)
			}
			log.Printf("desktop update: zip read: %v", rerr)
			return "", true, false, fmt.Errorf("下载新版中断，已下载的部分保留着，点重试会接着下")
		}
	}
	if err := f.Close(); err != nil {
		log.Printf("desktop update: close %s: %v", partPath, err)
		return "", true, false, fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	if total > 0 && downloaded < total {
		// Clean EOF but short: server/proxy closed early.
		return "", true, false, fmt.Errorf("下载新版中断（只下到一部分），已下载的部分保留着，点重试会接着下")
	}
	if err := os.Rename(partPath, zipPath); err != nil {
		log.Printf("desktop update: rename %s: %v", partPath, err)
		return "", true, false, fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	_ = os.Remove(partPath + ".meta")
	return hex.EncodeToString(hash.Sum(nil)), false, false, nil
}

// extractDesktopZip unzips into destDir with zip-slip, entry
// count, total-size and symlink-escape guards, preserving
// executable bits and symlinks. Errors are human-worded.
func extractDesktopZip(ctx context.Context, zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		log.Printf("desktop update: open zip %s: %v", zipPath, err)
		return fmt.Errorf("安装包解不开（可能下载损坏），已中止更新")
	}
	defer r.Close()
	if len(r.File) > desktopUpdateMaxZipEntries {
		return fmt.Errorf("安装包里文件异常多，已中止更新")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("创建更新暂存目录失败，已中止更新")
	}
	var total int64
	for _, entry := range r.File {
		if ctx.Err() != nil {
			return fmt.Errorf("已取消")
		}
		name := entry.Name
		if name == "" || strings.HasPrefix(name, "/") {
			return fmt.Errorf("安装包里有不安全的路径，已中止更新")
		}
		target := filepath.Join(destDir, filepath.FromSlash(name))
		rel, err := filepath.Rel(destDir, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			log.Printf("desktop update: zip-slip entry %q rejected", name)
			return fmt.Errorf("安装包里有不安全的路径，已中止更新")
		}
		mode := entry.Mode()
		switch {
		case entry.FileInfo().IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("解压安装包失败，已中止更新")
			}
		case mode&os.ModeSymlink != 0:
			linkTarget, err := readZipEntry(entry, 4096)
			if err != nil {
				return fmt.Errorf("解压安装包失败，已中止更新")
			}
			dest := strings.TrimSpace(string(linkTarget))
			if dest == "" || filepath.IsAbs(dest) {
				return fmt.Errorf("安装包里有不安全的链接，已中止更新")
			}
			resolved := filepath.Join(filepath.Dir(target), dest)
			rel, err := filepath.Rel(destDir, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				log.Printf("desktop update: symlink escape %q -> %q rejected", name, dest)
				return fmt.Errorf("安装包里有不安全的链接，已中止更新")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("解压安装包失败，已中止更新")
			}
			_ = os.Remove(target)
			if err := os.Symlink(dest, target); err != nil {
				log.Printf("desktop update: symlink %s: %v", target, err)
				return fmt.Errorf("解压安装包失败，已中止更新")
			}
		case mode.IsRegular():
			total += int64(entry.UncompressedSize64)
			if total > desktopUpdateMaxExtractedBytes {
				return fmt.Errorf("安装包解压后异常大，已中止更新")
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("解压安装包失败，已中止更新")
			}
			if err := writeZipEntry(ctx, entry, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("安装包里有不认识的文件类型，已中止更新")
		}
	}
	return nil
}

func readZipEntry(entry *zip.File, limit int64) ([]byte, error) {
	rc, err := entry.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, limit))
}

func writeZipEntry(ctx context.Context, entry *zip.File, target string) error {
	rc, err := entry.Open()
	if err != nil {
		log.Printf("desktop update: open entry %s: %v", entry.Name, err)
		return fmt.Errorf("解压安装包失败，已中止更新")
	}
	defer rc.Close()
	perm := entry.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		log.Printf("desktop update: create %s: %v", target, err)
		return fmt.Errorf("解压安装包失败，已中止更新")
	}
	// Bounded copy: UncompressedSize64 can lie, so cap the
	// actual bytes written per entry as well.
	_, copyErr := io.Copy(f, io.LimitReader(&ctxReader{ctx: ctx, r: rc}, desktopUpdateMaxExtractedBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(target)
		if ctx.Err() != nil {
			return fmt.Errorf("已取消")
		}
		log.Printf("desktop update: extract %s: %v", entry.Name, copyErr)
		return fmt.Errorf("解压安装包失败，已中止更新")
	}
	if closeErr != nil {
		_ = os.Remove(target)
		return fmt.Errorf("解压安装包失败，已中止更新")
	}
	// OpenFile perm is masked by umask; restore exec bits exactly.
	if err := os.Chmod(target, perm); err != nil {
		log.Printf("desktop update: chmod %s: %v", target, err)
		return fmt.Errorf("解压安装包失败，已中止更新")
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

var plistStringRe = func(key string) *regexp.Regexp {
	return regexp.MustCompile(`<key>` + regexp.QuoteMeta(key) + `</key>\s*<string>([^<]*)</string>`)
}

func plistValue(plistPath, key string) (string, error) {
	data, err := os.ReadFile(plistPath)
	if err != nil {
		return "", err
	}
	m := plistStringRe(key).FindSubmatch(data)
	if m == nil {
		return "", fmt.Errorf("%s missing in %s", key, plistPath)
	}
	return strings.TrimSpace(string(m[1])), nil
}

// verifyStagedBundle checks the extracted ZyDrive.app is
// complete and really is the target version (app + appex
// Info.plist, main executable, core/fpdaemon/fphelper present
// and executable). Errors are human-worded.
func verifyStagedBundle(appPath, wantVersion string) error {
	contents := filepath.Join(appPath, "Contents")
	appVersion, err := plistValue(filepath.Join(contents, "Info.plist"), "CFBundleShortVersionString")
	if err != nil {
		log.Printf("desktop update: staged bundle plist: %v", err)
		return fmt.Errorf("安装包里找不到 ZyDrive.app 或版本信息，已中止更新")
	}
	if appVersion != wantVersion {
		return fmt.Errorf("安装包版本是 %s，和要更新的 %s 对不上，已中止更新", appVersion, wantVersion)
	}
	appexPlist := filepath.Join(contents, "PlugIns", "ZyDriveFileProvider.appex", "Contents", "Info.plist")
	appexVersion, err := plistValue(appexPlist, "CFBundleShortVersionString")
	if err != nil {
		log.Printf("desktop update: staged appex plist: %v", err)
		return fmt.Errorf("安装包缺 File Provider 扩展，已中止更新")
	}
	if appexVersion != wantVersion {
		return fmt.Errorf("安装包扩展版本是 %s，和要更新的 %s 对不上，已中止更新", appexVersion, wantVersion)
	}
	mainExec, err := plistValue(filepath.Join(contents, "Info.plist"), "CFBundleExecutable")
	if err != nil || mainExec == "" || strings.Contains(mainExec, "/") {
		mainExec = "ZyDrive"
	}
	required := []struct{ path, what string }{
		{filepath.Join(contents, "MacOS", mainExec), "主程序"},
		{filepath.Join(contents, "Helpers", "zydrive-core"), "核心程序"},
		{filepath.Join(contents, "Helpers", "zydrive-fpdaemon"), "挂载后台"},
		{filepath.Join(contents, "Helpers", "zydrive-fphelper"), "挂载小助手"},
	}
	for _, req := range required {
		info, err := os.Stat(req.path)
		if err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			log.Printf("desktop update: staged bundle missing/non-exec %s (%v)", req.path, err)
			return fmt.Errorf("安装包缺%s或不可执行，包不完整，已中止更新", req.what)
		}
	}
	return nil
}

// --- install ----------------------------------------------------

// shellQuote single-quotes s for POSIX sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// desktopInstallScript renders the detached installer. It waits
// for the old app to exit (core PID gone and nothing running
// from the destination bundle's MacOS dir, 120s), backs the old
// bundle up into staging, moves the new one in, strips
// quarantine from the new bundle only, and relaunches.
//
// Failure policy: EVERY failure path tries to (re)open the old
// version — if it is still running `open` just focuses it, if
// it already exited this brings it back, so the user is never
// left with no app and no explanation. After launching the new
// version the script waits until its process is actually alive
// (pgrep on the bundle's MacOS dir, seen twice a few seconds
// apart) before deleting the backup; a new version that never
// comes up (or dies immediately) rolls back to the backup and
// relaunches the old one. The verdict (success or failure, in
// plain words) is written to resultPath as JSON; the next
// launch surfaces it in the about page (see
// consumeDesktopUpdateResult).
func desktopInstallScript(corePID int, stagedApp, destApp, backupApp, zipPath, logPath, resultPath, newVersion string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# ZyDrive desktop update installer (generated; do not edit)\n")
	fmt.Fprintf(&b, "exec >>%s 2>&1\n", shellQuote(logPath))
	fmt.Fprintf(&b, "CORE_PID=%d\n", corePID)
	fmt.Fprintf(&b, "STAGED_APP=%s\n", shellQuote(stagedApp))
	fmt.Fprintf(&b, "DEST_APP=%s\n", shellQuote(destApp))
	fmt.Fprintf(&b, "BACKUP_APP=%s\n", shellQuote(backupApp))
	fmt.Fprintf(&b, "ZIP_PATH=%s\n", shellQuote(zipPath))
	fmt.Fprintf(&b, "RESULT_PATH=%s\n", shellQuote(resultPath))
	fmt.Fprintf(&b, "NEW_VERSION=%s\n", shellQuote(newVersion))
	b.WriteString(`
log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"; }
# write_result <true|false> <message>: verdict for the next
# launch's about page. Messages are fixed strings from this
# script (no quotes/backslashes), version is digits+dots.
write_result() {
  mkdir -p "$(dirname "$RESULT_PATH")" 2>/dev/null || true
  printf '{"ok":%s,"version":"%s","message":"%s","time":"%s"}\n' \
    "$1" "$NEW_VERSION" "$2" "$(date '+%Y-%m-%dT%H:%M:%S%z')" > "$RESULT_PATH" \
    || log "结果文件写入失败（$RESULT_PATH）。"
}
# reopen_old: bring the old version back (or just focus it if
# it never exited). Harmless when there is nothing to open.
reopen_old() {
  if [ -d "$DEST_APP" ]; then
    open "$DEST_APP" || log "重新打开旧版失败，请手动从「应用程序」打开 ZyDrive。"
  fi
}
# fail_early <message>: failure before the bundle swap; the old
# version is untouched on disk, just make sure it is running.
fail_early() {
  log "$1"
  write_result false "$1"
  reopen_old
  exit 1
}
log "更新脚本启动，等待旧版 ZyDrive 退出（核心 PID $CORE_PID）…"
if [ ! -d "$STAGED_APP" ]; then
  fail_early "更新没装上：下载好的新版不见了，旧版未动。请重新下载更新。"
fi
WAITED=0
while [ "$WAITED" -lt 120 ]; do
  CORE_GONE=1
  if kill -0 "$CORE_PID" 2>/dev/null; then CORE_GONE=0; fi
  MACOS_RUNNING=0
  if pgrep -f "$DEST_APP/Contents/MacOS/" >/dev/null 2>&1; then MACOS_RUNNING=1; fi
  if [ "$CORE_GONE" = 1 ] && [ "$MACOS_RUNNING" = 0 ]; then break; fi
  sleep 1
  WAITED=$((WAITED + 1))
done
if [ "$WAITED" -ge 120 ]; then
  fail_early "更新没装上：等了 120 秒旧版还没退出，已放弃替换，旧版未动。请完全退出 ZyDrive 后重新点安装。"
fi
log "旧版已退出，开始替换。"
mkdir -p "$(dirname "$BACKUP_APP")" || fail_early "更新没装上：创建备份目录失败，旧版未动。"
rm -rf "$BACKUP_APP"
rollback() {
  log "更新失败（$1）。"
  if [ ! -d "$BACKUP_APP" ]; then
    # Nothing was there before, so nothing to roll back to;
    # keep whatever is installed and say so plainly.
    write_result false "更新没装上：$1。原来位置没有旧版可回滚，请手动从「应用程序」打开 ZyDrive，必要时到 GitHub 重新下载。"
    reopen_old
    exit 1
  fi
  log "回滚旧版…"
  rm -rf "$DEST_APP"
  if mv "$BACKUP_APP" "$DEST_APP"; then
    xattr -dr com.apple.quarantine "$DEST_APP" 2>/dev/null || true
    write_result false "更新没装上：$1。已自动恢复到旧版，可以稍后重新下载更新。"
    reopen_old
    log "已回滚到旧版。"
  else
    write_result false "更新没装上：$1，回滚也失败了。旧版备份还在更新暂存目录里，请手动把它移回「应用程序」，或到 GitHub 重新下载。"
    log "回滚也失败了！旧版备份还在 $BACKUP_APP，请手动把它移回 /Applications。"
  fi
  exit 1
}
if [ -d "$DEST_APP" ]; then
  mv "$DEST_APP" "$BACKUP_APP" || fail_early "更新没装上：备份旧版失败，旧版未动。"
  log "旧版已备份到 $BACKUP_APP。"
fi
mv "$STAGED_APP" "$DEST_APP" || rollback "新版移入「应用程序」失败"
log "新版已装到 $DEST_APP。"
xattr -dr com.apple.quarantine "$DEST_APP" 2>/dev/null || true
open "$DEST_APP" || rollback "新版打开失败"
# open returning success only means LaunchServices accepted
# it — the app may still crash on startup. The backup is
# deleted only after the new process is seen alive twice,
# a few seconds apart; never coming up rolls back.
log "新版已启动，确认进程存活…"
ALIVE=0
WAITED=0
while [ "$WAITED" -lt 30 ]; do
  if pgrep -f "$DEST_APP/Contents/MacOS/" >/dev/null 2>&1; then ALIVE=1; break; fi
  sleep 1
  WAITED=$((WAITED + 1))
done
if [ "$ALIVE" = 1 ]; then
  sleep 3
  if pgrep -f "$DEST_APP/Contents/MacOS/" >/dev/null 2>&1; then
    rm -rf "$BACKUP_APP" "$ZIP_PATH"
    write_result true "已更新到 $NEW_VERSION。"
    log "更新完成，新版进程存活，备份已清理。"
    exit 0
  fi
  log "新版进程起来后又退出了。"
fi
rollback "新版打开后没能正常启动"
`)
	return b.String()
}

// InstallDesktopUpdate launches the detached installer script
// for a staged update and returns immediately. The frontend
// then calls confirmExit(true) so the old app actually exits
// and the script can swap the bundle. One-shot: once an
// installer has been launched, a second call is refused (a
// double-click must not spawn two scripts racing to swap the
// bundle); a launch failure releases the guard so the user
// can retry.
func (a *App) InstallDesktopUpdate(ctx context.Context) error {
	log.Printf("desktop update: install requested (restart-and-update confirmed)")
	// Claim the one-shot guard atomically with the staged check.
	a.desktopUpdateMu.Lock()
	if a.desktopUpdate.installing {
		a.desktopUpdateMu.Unlock()
		return fmt.Errorf("更新已经在安装中了，正在重启，不要重复点")
	}
	st := a.desktopUpdate
	if st.status.Phase != desktopUpdatePhaseStaged || st.stagedAppPath == "" {
		a.desktopUpdateMu.Unlock()
		return fmt.Errorf("还没有下载好的新版，先下载再安装")
	}
	a.desktopUpdate.installing = true
	a.desktopUpdateMu.Unlock()
	releaseGuard := func() {
		a.desktopUpdateMu.Lock()
		a.desktopUpdate.installing = false
		a.desktopUpdateMu.Unlock()
	}

	if reason := a.desktopEnvBlockReason(); reason != "" {
		releaseGuard()
		return fmt.Errorf("%s", reason)
	}
	if info, err := os.Stat(st.stagedAppPath); err != nil || !info.IsDir() {
		releaseGuard()
		log.Printf("desktop update: staged app gone %s: %v", st.stagedAppPath, err)
		return fmt.Errorf("下载好的新版不见了，请重新下载")
	}
	resultPath, err := a.desktopUpdateResultPath()
	if err != nil {
		releaseGuard()
		log.Printf("desktop update: result path: %v", err)
		return fmt.Errorf("找不到放更新结果的位置，已中止更新")
	}
	backupApp := filepath.Join(st.stagedDir, "backup", "ZyDrive.app")
	logPath := filepath.Join(st.stagedDir, "update.log")
	scriptPath := filepath.Join(st.stagedDir, "install-update.sh")
	script := desktopInstallScript(os.Getpid(), st.stagedAppPath, "/Applications/ZyDrive.app", backupApp, st.stagedZipPath, logPath, resultPath, st.status.Version)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		releaseGuard()
		log.Printf("desktop update: write script %s: %v", scriptPath, err)
		return fmt.Errorf("生成安装脚本失败，已中止更新")
	}
	// Clear the PREVIOUS install's verdict (cached copy + any
	// unconsumed result file) before launching: from here on,
	// a lastResult in the status can only be THIS attempt's.
	// Without this, the frontend's exit watchdog polling for
	// this attempt's verdict finds the old one still cached
	// and re-reports it as if this install had just failed.
	a.desktopUpdateMu.Lock()
	a.desktopUpdate.lastResult = nil
	a.desktopUpdateMu.Unlock()
	_ = os.Remove(resultPath)
	if err := launchUpdateScriptFn(scriptPath); err != nil {
		releaseGuard()
		log.Printf("desktop update: launch script %s: %v", scriptPath, err)
		return fmt.Errorf("启动安装脚本失败，已中止更新")
	}
	log.Printf("desktop update: installer launched for %s (script %s, log %s)", st.status.Version, scriptPath, logPath)
	return nil
}
