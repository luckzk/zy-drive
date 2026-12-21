// SPDX-License-Identifier: MPL-2.0
package app

// releaseupdate.go: GitHub Release 自动更新代码侧。
//
// Agent：桌面查 luckzk/zy-drive 最新 Release，按 Agent 架构
// （/api/system 的 os/arch）选 linux 资产，下载 + checksums.txt
// SHA256 校验后喂现有 Agent /api/update 切换（校验架构/版本、
// 保留旧版回滚都在 Agent 侧）。手动上传保留作兜底。
//
// 桌面：查官网 https://zydrive.tool.mba/version.json（格式见
// docs/update-channels.md），有新版只提示 + 给下载链接，不做
// 静默自替换。接口不存在/查不到如实报「暂无更新信息」，
// 不假装已是最新。
//
// 未认证 GitHub API 有速率限制（60 次/小时/IP），403/429
// 如实报错，不重试轰炸。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/version"
)

// 可替换端点（测试注入 httptest）。
var (
	githubAPIBase       = "https://api.github.com"
	githubRepo          = "luckzk/zy-drive"
	desktopVersionURL   = "https://zydrive.tool.mba/version.json"
	releaseHTTPClientFn = func() *http.Client { return netproxy.NewClient(120) }
)

// AgentAssetName is the Release asset naming convention, kept
// in sync with .github/workflows/release-macos.yml.
func AgentAssetName(ver, goarch string) string {
	return fmt.Sprintf("zy-drive-agent-%s-linux-%s", ver, goarch)
}

const checksumsAssetName = "checksums.txt"

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

type githubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Assets      []githubAsset `json:"assets"`
}

func (r *githubRelease) version() string {
	return strings.TrimPrefix(strings.TrimSpace(r.TagName), "v")
}

func (r *githubRelease) asset(name string) *githubAsset {
	for i := range r.Assets {
		if r.Assets[i].Name == name {
			return &r.Assets[i]
		}
	}
	return nil
}

// GitHubReleaseInfo is the latest Release summary for the UI.
type GitHubReleaseInfo struct {
	Version     string `json:"version"`
	Tag         string `json:"tag"`
	URL         string `json:"url"`
	PublishedAt string `json:"publishedAt,omitempty"`
}

// AgentGitHubCheck is AgentCheckGitHubUpdate's result.
type AgentGitHubCheck struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion"`
	HasUpdate      bool   `json:"hasUpdate"`
	AssetName      string `json:"assetName,omitempty"`
	ReleaseURL     string `json:"releaseUrl,omitempty"`
}

func fetchLatestRelease(ctx context.Context) (*githubRelease, error) {
	url := githubAPIBase + "/repos/" + githubRepo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseHTTPClientFn().Do(req)
	if err != nil {
		return nil, fmt.Errorf("查 GitHub 最新版失败（网络不通？）：%v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("GitHub 上还没有发布任何 Release，暂时无法从 GitHub 更新，可用手动上传")
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return nil, fmt.Errorf("GitHub 接口限流（未认证每小时 60 次），稍后再试，或用手动上传")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("查 GitHub 最新版失败：HTTP %d", resp.StatusCode)
	}
	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("GitHub 返回看不懂：%v", err)
	}
	if rel.version() == "" {
		return nil, fmt.Errorf("GitHub 最新 Release 没有版本号")
	}
	return &rel, nil
}

// LatestGitHubRelease returns the newest Release summary.
func (a *App) LatestGitHubRelease(ctx context.Context) (*GitHubReleaseInfo, error) {
	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		return nil, err
	}
	return &GitHubReleaseInfo{Version: rel.version(), Tag: rel.TagName, URL: rel.HTMLURL, PublishedAt: rel.PublishedAt}, nil
}

// compareVersions: -1/0/1 for dotted numeric versions.
func compareVersions(x, y string) int {
	px, py := strings.Split(x, "."), strings.Split(y, ".")
	for i := 0; i < len(px) || i < len(py); i++ {
		var a, b int
		if i < len(px) {
			a, _ = strconv.Atoi(px[i])
		}
		if i < len(py) {
			b, _ = strconv.Atoi(py[i])
		}
		if a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	return 0
}

func (a *App) agentGitHubTarget(ctx context.Context, id string) (*githubRelease, *githubAsset, string, error) {
	sys, err := a.AgentSystem(ctx, id)
	if err != nil {
		return nil, nil, "", err
	}
	if sys.OS != "linux" {
		return nil, nil, "", fmt.Errorf("这台 Agent 是 %s/%s，GitHub Release 只提供 linux 版，请手动上传", sys.OS, sys.Arch)
	}
	if sys.Arch != "amd64" && sys.Arch != "arm64" {
		return nil, nil, "", fmt.Errorf("这台 Agent 架构 %s 没有对应的 Release 资产，请手动上传", sys.Arch)
	}
	rel, err := fetchLatestRelease(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	name := AgentAssetName(rel.version(), sys.Arch)
	asset := rel.asset(name)
	if asset == nil {
		return nil, nil, "", fmt.Errorf("最新版 %s 的 Release 里没有 %s 这个资产，请手动上传", rel.version(), name)
	}
	return rel, asset, sys.AgentVersion, nil
}

// AgentCheckGitHubUpdate reports whether a newer Agent is on
// GitHub for this Agent's architecture.
func (a *App) AgentCheckGitHubUpdate(ctx context.Context, id string) (*AgentGitHubCheck, error) {
	rel, asset, current, err := a.agentGitHubTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	return &AgentGitHubCheck{
		CurrentVersion: current,
		LatestVersion:  rel.version(),
		HasUpdate:      compareVersions(rel.version(), current) > 0,
		AssetName:      asset.Name,
		ReleaseURL:     rel.HTMLURL,
	}, nil
}

func downloadAsset(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseHTTPClientFn().Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载失败（网络不通？）：%v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("下载中断：%v", err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("下载文件异常大（超过 %d 字节），已中止", limit)
	}
	return body, nil
}

// parseChecksums reads sha256sum format: "<hex>  <name>" lines.
func parseChecksums(data []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			out[strings.TrimPrefix(fields[1], "*")] = strings.ToLower(fields[0])
		}
	}
	return out
}

// AgentUpdateFromGitHub downloads the matching linux Agent
// asset from the latest Release, verifies its SHA256 against
// checksums.txt, then feeds the existing Agent /api/update.
func (a *App) AgentUpdateFromGitHub(ctx context.Context, id string) (*agentapi.UpdateResponse, error) {
	ag, c, err := a.dashboardClient(ctx, id)
	if err != nil {
		return nil, err
	}
	rel, asset, _, err := a.agentGitHubTarget(ctx, id)
	if err != nil {
		return nil, err
	}
	sumsAsset := rel.asset(checksumsAssetName)
	if sumsAsset == nil {
		return nil, fmt.Errorf("最新版 %s 的 Release 里没有 %s，无法校验下载完整性，已中止（可用手动上传）", rel.version(), checksumsAssetName)
	}
	sumsData, err := downloadAsset(ctx, sumsAsset.BrowserDownloadURL, 1<<20)
	if err != nil {
		return nil, err
	}
	want := parseChecksums(sumsData)[asset.Name]
	if want == "" {
		return nil, fmt.Errorf("%s 里没有 %s 的校验值，已中止", checksumsAssetName, asset.Name)
	}
	binary, err := downloadAsset(ctx, asset.BrowserDownloadURL, 256<<20)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(binary)
	if hex.EncodeToString(sum[:]) != want {
		return nil, fmt.Errorf("下载的 %s 校验对不上（SHA256 不一致），已中止更新", asset.Name)
	}
	resp, err := c.Update(ctx, rel.version(), bytes.NewReader(binary))
	if err != nil {
		return nil, fmt.Errorf("%s", humanAgentError(ag, err))
	}
	return resp, nil
}

// DesktopUpdateCheck is CheckDesktopUpdate's result. Available
// is false when version.json cannot be fetched — the UI must
// say 暂无更新信息， never 已是最新.
type DesktopUpdateCheck struct {
	CurrentVersion string `json:"currentVersion"`
	LatestVersion  string `json:"latestVersion,omitempty"`
	HasUpdate      bool   `json:"hasUpdate"`
	Available      bool   `json:"available"`
	URL            string `json:"url,omitempty"`
	Notes          string `json:"notes,omitempty"`
	Message        string `json:"message,omitempty"`
}

// desktopVersionFile is https://zydrive.tool.mba/version.json:
// {"version":"0.74.0","url":"https://…/ZyDrive-….zip","notes":"…"}
type desktopVersionFile struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Notes   string `json:"notes"`
}

// CheckDesktopUpdate queries the official version.json.
func (a *App) CheckDesktopUpdate(ctx context.Context) *DesktopUpdateCheck {
	out := &DesktopUpdateCheck{CurrentVersion: version.AppVersion}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, desktopVersionURL, nil)
	if err != nil {
		out.Message = "暂无更新信息"
		return out
	}
	req.Header.Set("User-Agent", "ZyDrive/"+version.AppVersion)
	resp, err := releaseHTTPClientFn().Do(req)
	if err != nil {
		out.Message = "暂无更新信息（官网连不上）"
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		out.Message = "暂无更新信息"
		return out
	}
	var vf desktopVersionFile
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&vf); err != nil || vf.Version == "" {
		out.Message = "暂无更新信息"
		return out
	}
	out.Available = true
	out.LatestVersion = strings.TrimPrefix(vf.Version, "v")
	out.URL = vf.URL
	out.Notes = vf.Notes
	out.HasUpdate = compareVersions(out.LatestVersion, out.CurrentVersion) > 0
	if out.HasUpdate {
		out.Message = fmt.Sprintf("有新版 %s", out.LatestVersion)
	} else {
		out.Message = "已是最新版"
	}
	return out
}
