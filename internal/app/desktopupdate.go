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

// DesktopUpdateStatus is the download/staging state machine:
// idle → downloading → verifying → staged, or error (Message
// and Error carry the same human wording; Error is set only in
// the error phase).
type DesktopUpdateStatus struct {
	Phase           string `json:"phase"`
	Version         string `json:"version,omitempty"`
	DownloadedBytes int64  `json:"downloadedBytes"`
	TotalBytes      int64  `json:"totalBytes"`
	Percent         int    `json:"percent"`
	Message         string `json:"message,omitempty"`
	Error           string `json:"error,omitempty"`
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

// releaseDownloadClient is the release HTTP client with redirect
// policing: ≤5 hops, https only, GitHub asset hosts only (plus
// the one test host under httptest injection).
func releaseDownloadClient() *http.Client {
	base := releaseHTTPClientFn()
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
	return &st
}

// DesktopUpdateStatus returns the current download/staging state.
func (a *App) DesktopUpdateStatus() *DesktopUpdateStatus {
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
	// Fresh staging dir for this version (drops any half-finished
	// or older staged copy of the same version).
	if err := os.RemoveAll(stagedDir); err != nil {
		a.desktopUpdateMu.Unlock()
		log.Printf("desktop update: clean staging %s: %v", stagedDir, err)
		return nil, fmt.Errorf("清理旧更新暂存失败，已中止更新")
	}
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		a.desktopUpdateMu.Unlock()
		log.Printf("desktop update: mkdir staging %s: %v", stagedDir, err)
		return nil, fmt.Errorf("创建更新暂存目录失败，已中止更新")
	}
	dlCtx, dlCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.desktopUpdate = desktopUpdateState{
		status: DesktopUpdateStatus{
			Phase:      desktopUpdatePhaseDownloading,
			Version:    latest,
			TotalBytes: asset.Size,
			Message:    fmt.Sprintf("正在下载新版 %s…", latest),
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
// log), staging removed; cancellation lands in idle.
func (a *App) runDesktopUpdateDownload(ctx context.Context, done chan struct{}, rel *githubRelease, asset, sumsAsset *githubAsset, stagedDir string) {
	defer close(done)
	latest := rel.version()
	fail := func(human string, raw error) {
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
		_ = os.RemoveAll(stagedDir)
		a.desktopUpdateMu.Lock()
		a.desktopUpdate.status = DesktopUpdateStatus{
			Phase:   desktopUpdatePhaseError,
			Version: latest,
			Message: human,
			Error:   human,
		}
		a.desktopUpdate.running = false
		a.desktopUpdate.cancel = nil
		a.desktopUpdate.stagedDir, a.desktopUpdate.stagedAppPath, a.desktopUpdate.stagedZipPath = "", "", ""
		a.desktopUpdateMu.Unlock()
	}

	// 1. Expected SHA256 first, so a bad zip is caught before
	//    anything is extracted.
	wantHash, err := downloadExpectedHash(ctx, sumsAsset, asset.Name)
	if err != nil {
		fail(err.Error(), err)
		return
	}

	// 2. Stream the zip to staging, hashing as it lands.
	zipPath := filepath.Join(stagedDir, asset.Name)
	gotHash, err := a.downloadDesktopZip(ctx, asset, zipPath)
	if err != nil {
		fail(err.Error(), err)
		return
	}

	// 3. Verify checksum before extracting anything.
	a.setDesktopUpdateStatus(func(st *DesktopUpdateStatus) {
		st.Phase = desktopUpdatePhaseVerifying
		st.Message = "正在校验下载包…"
		st.Percent = 100
	})
	if gotHash != wantHash {
		fail("下载的安装包校验对不上（SHA256 不一致），已中止更新、没有解压。请重新下载；反复对不上就到 GitHub Release 页手动下载",
			fmt.Errorf("sha256 got %s want %s", gotHash, wantHash))
		return
	}

	// 4. Extract with zip-slip / size / entry guards.
	extractDir := filepath.Join(stagedDir, "extracted")
	if err := extractDesktopZip(ctx, zipPath, extractDir); err != nil {
		fail(err.Error(), err)
		return
	}

	// 5. Bundle structure + version must match the Release.
	appPath := filepath.Join(extractDir, "ZyDrive.app")
	if err := verifyStagedBundle(appPath, latest); err != nil {
		fail(err.Error(), err)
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsAsset.BrowserDownloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("下载校验文件失败，已中止更新")
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseDownloadClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("已取消")
		}
		log.Printf("desktop update: checksums download: %v", err)
		return "", fmt.Errorf("下载校验文件失败（连不上 GitHub？），已中止更新")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载校验文件失败：HTTP %d，已中止更新", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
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

// downloadDesktopZip streams the zip to zipPath (via .part),
// updating progress, enforcing the size cap, and returns the
// SHA256 of what landed. Errors are human-worded.
func (a *App) downloadDesktopZip(ctx context.Context, asset *githubAsset, zipPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("下载新版失败，已中止更新")
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseDownloadClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("已取消")
		}
		log.Printf("desktop update: zip download: %v", err)
		return "", fmt.Errorf("下载新版失败（连不上 GitHub？），已中止更新")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载新版失败：HTTP %d，已中止更新", resp.StatusCode)
	}
	if resp.ContentLength > desktopUpdateMaxZipBytes {
		return "", fmt.Errorf("安装包异常大（超过 %d MB），已中止更新", desktopUpdateMaxZipBytes>>20)
	}
	partPath := zipPath + ".part"
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		log.Printf("desktop update: create %s: %v", partPath, err)
		return "", fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	hash := sha256.New()
	var downloaded int64
	buf := make([]byte, 64<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			downloaded += int64(n)
			if downloaded > desktopUpdateMaxZipBytes {
				_ = f.Close()
				_ = os.Remove(partPath)
				return "", fmt.Errorf("安装包异常大（超过 %d MB），已中止更新", desktopUpdateMaxZipBytes>>20)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				_ = os.Remove(partPath)
				log.Printf("desktop update: write %s: %v", partPath, werr)
				return "", fmt.Errorf("写入更新暂存失败（磁盘满了？），已中止更新")
			}
			_, _ = hash.Write(buf[:n])
			d := downloaded
			a.setDesktopUpdateStatus(func(st *DesktopUpdateStatus) {
				st.DownloadedBytes = d
				if st.TotalBytes <= 0 && resp.ContentLength > 0 {
					st.TotalBytes = resp.ContentLength
				}
			})
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = f.Close()
			_ = os.Remove(partPath)
			if ctx.Err() != nil {
				return "", fmt.Errorf("已取消")
			}
			log.Printf("desktop update: zip read: %v", rerr)
			return "", fmt.Errorf("下载新版中断，已中止更新，请重试")
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(partPath)
		log.Printf("desktop update: close %s: %v", partPath, err)
		return "", fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	if err := os.Rename(partPath, zipPath); err != nil {
		_ = os.Remove(partPath)
		log.Printf("desktop update: rename %s: %v", partPath, err)
		return "", fmt.Errorf("写入更新暂存失败，已中止更新")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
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
// quarantine from the new bundle only, and relaunches. Any
// failure after the backup rolls the old bundle back and
// relaunches it; a wait timeout leaves the old version
// untouched. Success removes backup + zip, keeps the log.
func desktopInstallScript(corePID int, stagedApp, destApp, backupApp, zipPath, logPath string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# ZyDrive desktop update installer (generated; do not edit)\n")
	fmt.Fprintf(&b, "exec >>%s 2>&1\n", shellQuote(logPath))
	fmt.Fprintf(&b, "CORE_PID=%d\n", corePID)
	fmt.Fprintf(&b, "STAGED_APP=%s\n", shellQuote(stagedApp))
	fmt.Fprintf(&b, "DEST_APP=%s\n", shellQuote(destApp))
	fmt.Fprintf(&b, "BACKUP_APP=%s\n", shellQuote(backupApp))
	fmt.Fprintf(&b, "ZIP_PATH=%s\n", shellQuote(zipPath))
	b.WriteString(`
log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"; }
log "更新脚本启动，等待旧版 ZyDrive 退出（核心 PID $CORE_PID）…"
if [ ! -d "$STAGED_APP" ]; then
  log "暂存的新版不存在（$STAGED_APP），放弃更新，旧版未动。"
  exit 1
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
  log "等了 120 秒旧版还没退出，放弃更新，旧版未动。请完全退出 ZyDrive 后重新点安装。"
  exit 1
fi
log "旧版已退出，开始替换。"
mkdir -p "$(dirname "$BACKUP_APP")" || { log "创建备份目录失败，放弃更新，旧版未动。"; exit 1; }
rm -rf "$BACKUP_APP"
rollback() {
  log "更新失败（$1）。"
  if [ ! -d "$BACKUP_APP" ]; then
    log "没有旧版备份（原位置本来就没有 ZyDrive.app），保留已装的新版，请手动从「应用程序」打开。"
    exit 1
  fi
  log "回滚旧版…"
  rm -rf "$DEST_APP"
  if mv "$BACKUP_APP" "$DEST_APP"; then
    xattr -dr com.apple.quarantine "$DEST_APP" 2>/dev/null || true
    open "$DEST_APP" || log "旧版回滚后打开失败，请手动从「应用程序」打开 ZyDrive。"
    log "已回滚到旧版。"
  else
    log "回滚也失败了！旧版备份还在 $BACKUP_APP，请手动把它移回 /Applications。"
  fi
  exit 1
}
if [ -d "$DEST_APP" ]; then
  mv "$DEST_APP" "$BACKUP_APP" || { log "备份旧版失败，放弃更新，旧版未动。"; exit 1; }
  log "旧版已备份到 $BACKUP_APP。"
fi
mv "$STAGED_APP" "$DEST_APP" || rollback "新版移入 /Applications 失败"
log "新版已装到 $DEST_APP。"
xattr -dr com.apple.quarantine "$DEST_APP" 2>/dev/null || true
open "$DEST_APP" || rollback "新版打开失败"
rm -rf "$BACKUP_APP" "$ZIP_PATH"
log "更新完成，新版已打开。"
exit 0
`)
	return b.String()
}

// InstallDesktopUpdate launches the detached installer script
// for a staged update and returns immediately. The frontend
// then calls confirmExit(true) so the old app actually exits
// and the script can swap the bundle.
func (a *App) InstallDesktopUpdate(ctx context.Context) error {
	a.desktopUpdateMu.Lock()
	st := a.desktopUpdate
	a.desktopUpdateMu.Unlock()
	if st.status.Phase != desktopUpdatePhaseStaged || st.stagedAppPath == "" {
		return fmt.Errorf("还没有下载好的新版，先下载再安装")
	}
	if reason := a.desktopEnvBlockReason(); reason != "" {
		return fmt.Errorf("%s", reason)
	}
	if info, err := os.Stat(st.stagedAppPath); err != nil || !info.IsDir() {
		log.Printf("desktop update: staged app gone %s: %v", st.stagedAppPath, err)
		return fmt.Errorf("下载好的新版不见了，请重新下载")
	}
	backupApp := filepath.Join(st.stagedDir, "backup", "ZyDrive.app")
	logPath := filepath.Join(st.stagedDir, "update.log")
	scriptPath := filepath.Join(st.stagedDir, "install-update.sh")
	script := desktopInstallScript(os.Getpid(), st.stagedAppPath, "/Applications/ZyDrive.app", backupApp, st.stagedZipPath, logPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		log.Printf("desktop update: write script %s: %v", scriptPath, err)
		return fmt.Errorf("生成安装脚本失败，已中止更新")
	}
	if err := launchUpdateScriptFn(scriptPath); err != nil {
		log.Printf("desktop update: launch script %s: %v", scriptPath, err)
		return fmt.Errorf("启动安装脚本失败，已中止更新")
	}
	log.Printf("desktop update: installer launched for %s (script %s, log %s)", st.status.Version, scriptPath, logPath)
	return nil
}
