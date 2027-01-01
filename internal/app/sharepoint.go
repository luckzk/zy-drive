// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage/oauth"
)

// sharepoint.go — the SharePoint add-mount wizard's site /
// document-library picker (Graph v1.0), plus the library
// identity helpers the save path shares.
//
// Flow: authorize (organizations tenant + Sites scope, see
// oauth.go) → ListSharePointSites (tenant-wide search with the
// root site pinned and followed sites as an optional shortcut
// group, or ResolveSharePointSite from a pasted site URL)
// → ListSharePointDrives (the site's document libraries) →
// pick one → AddMount with provider "sharepoint" and the
// library's drive_id in Extra. The mount then binds to
// /drives/{driveId} in the OneDrive Graph driver.
//
// Errors are plain-language Chinese with no internal IDs and
// no raw Graph English; the raw failure goes to the log.

const sharePointGraphBaseDefault = "https://graph.microsoft.com/v1.0"

// sharePointGraphBase is a var so tests can point the picker
// at an httptest Graph mock.
var sharePointGraphBase = sharePointGraphBaseDefault

// SharePointSite is one site in the picker. IsRoot marks the
// tenant root site (pinned first, never duplicated from the
// search results); Followed marks the optional "我关注的"
// shortcut group (followedSites failing is silent — it is
// only reachable through OneDrive for Business and must
// never gate the wizard, 2026-12-30 real-account 403).
type SharePointSite struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	WebURL      string `json:"webUrl"`
	IsRoot      bool   `json:"isRoot,omitempty"`
	Followed    bool   `json:"followed,omitempty"`
}

// SharePointSiteList is ListSharePointSites' payload.
// Truncated means the tenant has more sites than the picker
// cap and only the first ones are listed — the wizard says
// so and points at server search / pasting a URL instead of
// silently hiding the rest. Notice is a plain-language
// partial-list explanation (e.g. tenant search refused, only
// the root site could be listed).
type SharePointSiteList struct {
	Sites     []SharePointSite `json:"sites"`
	Truncated bool             `json:"truncated,omitempty"`
	Notice    string           `json:"notice,omitempty"`
}

// SharePointResolvedSite is ResolveSharePointSite's payload:
// the site a pasted URL resolved to, plus the document
// library when the URL pointed into one (…/Shared Documents/
// Forms/AllItems.aspx) and it could be matched against the
// site's drives — the wizard then preselects that library.
// Empty DriveID just means pick a library in the next step.
type SharePointResolvedSite struct {
	Site      SharePointSite `json:"site"`
	DriveID   string         `json:"driveId,omitempty"`
	DriveName string         `json:"driveName,omitempty"`
}

// SharePointDrive is one document library in the picker.
// AlreadyAdded marks a library some existing SharePoint
// mount already binds (any account — the same library added
// twice only splits caches), so the wizard greys it out and
// the save-time guard rejects it again.
type SharePointDrive struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	DriveType    string `json:"driveType"`
	WebURL       string `json:"webUrl"`
	AlreadyAdded bool   `json:"alreadyAdded"`
}

// SharePointDriveList is ListSharePointDrives' payload.
type SharePointDriveList struct {
	Drives []SharePointDrive `json:"drives"`
}

// SharePointBinding is the library a saved SharePoint mount is
// bound to right now, read from its stored non-secret config.
// The re-auth wizard needs it to preselect the original library
// (and to confirm an explicit rebind): the Mount the frontend
// holds carries only the display root label, no drive/site ids.
// Empty DriveID means the stored config has no binding recorded;
// the wizard treats that as unknown, never as pick-anything.
type SharePointBinding struct {
	DriveID   string `json:"driveId"`
	SiteID    string `json:"siteId"`
	SiteName  string `json:"siteName"`
	DriveName string `json:"driveName"`
}

// GetSharePointBinding returns mountID's stored library binding.
func (a *App) GetSharePointBinding(mountID string) (SharePointBinding, error) {
	if a.DB == nil {
		return SharePointBinding{}, fmt.Errorf("app: 没读到这个网盘现在绑定的文档库")
	}
	cfg, err := a.persistedConfig(strings.TrimSpace(mountID))
	if err != nil {
		return SharePointBinding{}, fmt.Errorf("app: 没读到这个网盘现在绑定的文档库，它可能已被移除")
	}
	return SharePointBinding{
		DriveID:   strings.TrimSpace(cfg["drive_id"]),
		SiteID:    strings.TrimSpace(cfg["site_id"]),
		SiteName:  strings.TrimSpace(cfg["site_name"]),
		DriveName: strings.TrimSpace(cfg["drive_name"]),
	}, nil
}

// sharePointRefreshTokenURL is the organizations-tenant token
// endpoint a pasted refresh token is redeemed at — the same
// endpoint the driver refreshes at after save (never "common":
// a work/school refresh token does not redeem there for Sites).
// A var so tests can point it at a mock token endpoint.
var sharePointRefreshTokenURL = oauthProviders[domain.ProviderSharePoint].tokenURL

// RefreshSharePointToken redeems a pasted refresh token for an
// access token so the wizard can list sites with it. Without
// this the paste-a-refresh-token path the form advertises was a
// dead end: the picker needs an access token, and only the
// authorization-code flow ever produced one. The redemption is
// the driver's own form refresher (same endpoint, same proxy
// rule, rotated refresh token kept), so a token that redeems
// here is exactly one the saved mount can keep refreshing.
// clientID/clientSecret are the app the wizard currently has
// chosen (builtin one-click or the user's own); a refresh token
// issued by a different app will not redeem, and the error says
// so instead of blaming the token alone.
func (a *App) RefreshSharePointToken(ctx context.Context, clientID, clientSecret, refreshToken, proxyRef string) (OAuthTokens, error) {
	// Same serial lock as saves: redeeming a pasted refresh
	// token rotates it, and a concurrent save/test redeeming
	// the same token could strand one side on a dead token.
	a.mountSaveMu.Lock()
	defer a.mountSaveMu.Unlock()
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return OAuthTokens{}, fmt.Errorf("app: 请先粘贴 Refresh Token，或走授权流程拿 Token")
	}
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return OAuthTokens{}, fmt.Errorf("app: 还不知道用哪个应用换 Token：请先选一键授权，或填应用程序（客户端）ID，再点“测试连接”")
	}
	// A previous save/test may already have redeemed this
	// pasted token into a rotated pair: redeem that instead
	// of hitting invalid_grant on the dead original.
	pendingIn := AddMountInput{Provider: domain.ProviderSharePoint, ClientID: cid, RefreshToken: rt}
	a.applyPendingRotation(&pendingIn)
	rt = pendingIn.RefreshToken
	proxyCfg := a.resolveMountProxyConfig(proxyRef)
	refresher := oauth.FormRefresherWithProxy(sharePointRefreshTokenURL, cid, clientSecret, proxyCfg)
	tok, err := refresher(ctx, rt)
	if err != nil {
		return OAuthTokens{}, humanSharePointRefreshError(err)
	}
	// Remember the rotation against the pasted token too:
	// if the wizard save later fails and retries with the
	// pasted (now redeemed) token, it upgrades instead of
	// hitting invalid_grant.
	a.rememberPendingRotation(domain.ProviderSharePoint, cid, rt, tok.AccessToken, tok.RefreshToken)
	return OAuthTokens{AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken}, nil
}

// humanSharePointRefreshError maps a refresh-token redemption
// failure to plain language. The raw provider code stays in the
// log; the user gets what to do next.
func humanSharePointRefreshError(err error) error {
	log.Printf("sharepoint: refresh token redemption failed: %v", err)
	msg := err.Error()
	if m := proxyKindRe.FindStringSubmatch(msg); m != nil {
		switch kind, addr := m[1], m[2]; kind {
		case "proxy-down":
			if addr != "" {
				return fmt.Errorf("app: 连不上本机代理（%s）：请检查代理软件是否在运行、端口是否正确，恢复后再点“测试连接”", addr)
			}
			return fmt.Errorf("app: 连不上本机代理：请检查代理软件是否在运行、端口是否正确，恢复后再点“测试连接”")
		case "proxy-target":
			return fmt.Errorf("app: 代理已连上，但通过代理连不上微软的 Token 接口：请检查代理节点或规则，之后再点“测试连接”")
		case "direct":
			return fmt.Errorf("app: 直连微软的 Token 接口被挡：请在设置 → 网络里打开代理（跟随系统代理，或手动填代理地址），保存后再点“测试连接”")
		}
	}
	switch {
	case strings.Contains(msg, "invalid_grant"):
		return fmt.Errorf("app: 这个 Refresh Token 换不出 Access Token：它可能已过期或被撤销，或者不是当前选的应用发出的。请确认应用没选错（官方一键应用 / 自己的应用要和发这个 Token 的一致），或走上面的授权流程重新拿")
	case strings.Contains(msg, "invalid_client"), strings.Contains(msg, "unauthorized_client"):
		return fmt.Errorf("app: Client ID 不对（或这个应用被删了）：请检查一键授权用的官方应用，或改用“自己的应用”填对 Client ID 再试")
	case strings.Contains(msg, "client_secret"):
		return fmt.Errorf("app: 这个应用需要 Client Secret 才能换 Token：请改用“自己的应用”，勾上“这个应用需要 Client Secret”填好再点“测试连接”")
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "connection"), strings.Contains(msg, "network"), strings.Contains(msg, "no such host"):
		return fmt.Errorf("app: 连不上微软的 Token 接口（网络问题）：请检查网络或代理设置（设置 → 网络）后再点“测试连接”")
	default:
		return fmt.Errorf("app: 用 Refresh Token 换 Access Token 失败：请确认 Token 没粘错、应用没选错，或走上面的授权流程重新拿")
	}
}

// sharePointField reads one library-identity value from the
// wizard input: the explicit field wins, the generic Extra
// map (drive_id / site_id / site_name / drive_name) is the
// fallback.
func sharePointField(in AddMountInput, key, explicit string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	return strings.TrimSpace(in.Extra[key])
}

func sharePointDriveID(in AddMountInput) string {
	return sharePointField(in, "drive_id", in.DriveID)
}

// sharePointRootLabel is the Settings display root of a
// SharePoint mount: "站点名 / 文档库名", whichever parts are
// known.
func sharePointRootLabel(siteName, driveName string) string {
	siteName = strings.TrimSpace(siteName)
	driveName = strings.TrimSpace(driveName)
	switch {
	case siteName != "" && driveName != "":
		return siteName + " / " + driveName
	case driveName != "":
		return driveName
	default:
		return siteName
	}
}

// existingSharePointDrives maps drive_id → mount display
// name for every existing SharePoint mount (persisted rows
// are the truth; in-memory handles cover DB-less use — but
// the in-memory handle carries no config map, so a DB-less
// mount's drive_id is unknown there and cannot collide;
// that matches how much the Drime guard can see without a
// DB, minus the workspace id it keeps on the Mount).
func (a *App) existingSharePointDrives(excludeID string) map[string]string {
	out := map[string]string{}
	if a.DB != nil {
		if persisted, err := a.DB.ListMounts(); err == nil {
			for _, pm := range persisted {
				if pm.Mount.ID == excludeID || pm.Mount.Provider != domain.ProviderSharePoint {
					continue
				}
				if id := strings.TrimSpace(pm.Config["drive_id"]); id != "" {
					out[id] = pm.Mount.DisplayName
				}
			}
			return out
		}
	}
	return out
}

// checkSharePointDriveFree rejects adding (or re-authorizing
// onto) a document library another SharePoint mount already
// binds — across accounts too: the same library under a
// second account is the same files, and two mounts of it
// only split caches and confuse sync. A missing drive_id is
// not this guard's error (mountConfig words it); excludeID
// is the mount being re-authorized ("" on add).
func (a *App) checkSharePointDriveFree(in AddMountInput, excludeID string) error {
	if in.Provider != domain.ProviderSharePoint {
		return nil
	}
	driveID := sharePointDriveID(in)
	if driveID == "" {
		return nil
	}
	if name, ok := a.existingSharePointDrives(excludeID)[driveID]; ok {
		label := sharePointField(in, "drive_name", in.DriveName)
		if label == "" {
			label = "这个文档库"
		} else {
			label = "文档库「" + label + "」"
		}
		return fmt.Errorf("app: %s已经添加为网盘「%s」了，不能重复添加", label, name)
	}
	return nil
}

// validateSharePointDriveBelongsToSite is the save-time
// backstop against a site_id/drive_id mismatched binding
// (wizard race, 2026-12-31 audit): when the input carries a
// site and a drive, the drive must appear in that site's
// library list or the save is refused in plain language.
//
// Fail-closed (2026-12-31 audit): a list failure used to
// wave the save through to the root probe, which only probes
// the drive root — a mismatched library probes fine and
// lands. The common case is the wizard sitting open until
// the access token expires while the refresh token is still
// good, exactly when the old check was absent. So: refresh
// with the refresh token first (rotated tokens written back
// into the input so the save persists the fresh pair), then
// verify; a verification that still cannot run refuses the
// save with the cause in plain language (expired auth /
// network / rate limit) instead of guessing. The check
// travels through the mount's own proxy choice, like the
// driver will — a per-mount proxy user must not silently
// skip (or mis-route) it. No site recorded: nothing to
// verify against here — the wizard's own consistency guard
// and the root probe still gate the save. No tokens at all
// is mountConfig's error to word.
func (a *App) validateSharePointDriveBelongsToSite(ctx context.Context, in *AddMountInput) error {
	if in.Provider != domain.ProviderSharePoint {
		return nil
	}
	driveID := sharePointDriveID(*in)
	siteID := sharePointField(*in, "site_id", in.SiteID)
	if driveID == "" || siteID == "" {
		return nil
	}
	if in.SkipProbe {
		// Explicit save-unverified (one-page form): no network
		// check of any kind gates it, and the mount is stored
		// Verified=false. The SharePoint wizard never sets
		// this — its save always verifies here first.
		return nil
	}
	if strings.TrimSpace(in.AccessToken) == "" && strings.TrimSpace(in.RefreshToken) == "" {
		return nil
	}
	// A previous failed save may already have redeemed this
	// refresh token; upgrade to the rotated pair first.
	a.applyPendingRotation(in)
	proxyCfg := a.resolveMountProxyConfig(in.ProxyRef)
	var list SharePointDriveList
	var err error
	hadAccessToken := strings.TrimSpace(in.AccessToken) != ""
	if hadAccessToken {
		list, err = a.listSharePointDrives(ctx, strings.TrimSpace(in.AccessToken), siteID, proxyCfg)
	}
	// Redeem the refresh token ONLY when there is no access
	// token or Graph said it is expired (401). Redeeming on
	// any list failure (403/404/429/network) rotates the
	// refresh token for nothing, risks losing the rotation
	// when the save then fails, and lets a redemption error
	// mask the real cause (site gone / no permission). Those
	// failures are worded as themselves below.
	expired := false
	if err != nil {
		var ge *graphError
		expired = errors.As(err, &ge) && ge.status == http.StatusUnauthorized
	}
	if (!hadAccessToken || expired) && strings.TrimSpace(in.RefreshToken) != "" {
		oldRefreshToken := strings.TrimSpace(in.RefreshToken)
		if rerr := a.refreshSharePointTokensForSave(ctx, in, proxyCfg); rerr != nil {
			return rerr
		}
		// The rotation must survive whatever happens next
		// (mismatch refusal, probe failure, persist
		// failure): the frontend still holds the old token,
		// so remember the pair against it for the retry.
		a.rememberPendingRotation(domain.ProviderSharePoint, in.ClientID, oldRefreshToken, in.AccessToken, in.RefreshToken)
		list, err = a.listSharePointDrives(ctx, strings.TrimSpace(in.AccessToken), siteID, proxyCfg)
	}
	if err != nil {
		log.Printf("sharepoint: 保存前校验文档库归属失败，拒绝保存: %v", err)
		return humanSharePointValidateError(err, tokenScopes(strings.TrimSpace(in.AccessToken)))
	}
	for _, d := range list.Drives {
		if d.ID == driveID {
			return nil
		}
	}
	siteName := sharePointField(*in, "site_name", in.SiteName)
	if siteName == "" {
		siteName = "选的站点"
	}
	return fmt.Errorf("app: 选的文档库不在站点「%s」下面，站点和文档库对不上，没有保存。请回选文档库步重新选一个再保存", siteName)
}

// refreshSharePointTokensForSave redeems the input's refresh
// token at the organizations endpoint through the mount's
// proxy and writes the fresh pair back into the input, so
// the save that follows persists the rotated refresh token
// (redeeming without keeping the rotation would strand the
// saved mount on a dead refresh token). The client id falls
// back to the builtin app, matching mountConfig.
func (a *App) refreshSharePointTokensForSave(ctx context.Context, in *AddMountInput, proxyCfg netproxy.Config) error {
	clientID := strings.TrimSpace(in.ClientID)
	if clientID == "" {
		clientID = a.BuiltinOAuthClientID(domain.ProviderSharePoint)
	}
	tokenURL := strings.TrimSpace(in.TokenURL)
	if tokenURL == "" {
		tokenURL = sharePointRefreshTokenURL
	}
	refresher := oauth.FormRefresherWithProxy(tokenURL, clientID, in.ClientSecret, proxyCfg)
	tok, err := refresher(ctx, strings.TrimSpace(in.RefreshToken))
	if err != nil {
		msg := humanSharePointRefreshError(err).Error()
		msg = strings.TrimPrefix(msg, "app: ")
		// Per-mount proxy choice does not read the global
		// setting: pointing a direct/per-mount-proxy user at
		// 设置 → 网络 sends them to change something that
		// cannot affect this save.
		switch strings.TrimSpace(in.ProxyRef) {
		case "direct":
			msg = strings.ReplaceAll(msg,
				"请在设置 → 网络里打开代理（跟随系统代理，或手动填代理地址），保存后再点“测试连接”",
				"这个网盘选的是直连：请检查网络，或回授权步把这个网盘的代理改成跟随全局/选一个代理，再重新保存")
			msg = strings.ReplaceAll(msg,
				"请检查网络或代理设置（设置 → 网络）后再点“测试连接”",
				"这个网盘选的是直连：请检查网络，或回授权步改这个网盘的代理选择，再重新保存")
		case "":
			// Follows the global setting: the original
			// wording is the right way out.
		default:
			msg = strings.ReplaceAll(msg,
				"请在设置 → 网络里打开代理（跟随系统代理，或手动填代理地址），保存后再点“测试连接”",
				"这个网盘选的是单独的代理：请检查那个代理，或回授权步改这个网盘的代理选择，再重新保存")
			msg = strings.ReplaceAll(msg,
				"请检查网络或代理设置（设置 → 网络）后再点“测试连接”",
				"请检查这个网盘选的代理，再重新保存")
		}
		msg = strings.ReplaceAll(msg, "，保存后再点“测试连接”", "，再重新保存")
		msg = strings.ReplaceAll(msg, "后再点“测试连接”", "后重新保存")
		msg = strings.ReplaceAll(msg, "再点“测试连接”", "再重新保存")
		msg = strings.ReplaceAll(msg, "点“测试连接”", "重新保存")
		msg = strings.ReplaceAll(msg, "保存后重新保存", "重新保存")
		msg = strings.ReplaceAll(msg, "再重新保存", "重新保存")
		return fmt.Errorf("app: 保存前没能校验文档库归属：%s", msg)
	}
	in.AccessToken = tok.AccessToken
	if strings.TrimSpace(tok.RefreshToken) != "" {
		in.RefreshToken = tok.RefreshToken
	}
	return nil
}

// humanSharePointValidateError words a save-time ownership
// check failure by cause, with the way out (re-authorize /
// check network or proxy / wait out the rate limit). The
// save is refused — never waved through unverified.
func humanSharePointValidateError(err error, scopes []string) error {
	msg := humanSharePointErrorScopes("保存前校验文档库归属", err, scopes).Error()
	msg = strings.ReplaceAll(msg, "点“重新获取”", "回选文档库步点“重新获取”")
	return fmt.Errorf("%s。没有保存，处理好后再保存", strings.TrimSuffix(msg, "。"))
}

// graphError is a Graph failure with its HTTP status and
// error code kept for the plain-language mapping; the raw
// message only ever reaches the log.
type graphError struct {
	status int
	code   string
	msg    string
}

func (e *graphError) Error() string {
	return fmt.Sprintf("graph api %d (%s): %s", e.status, e.code, e.msg)
}

// humanSharePointError maps a picker failure to plain
// language. what names the step ("拉取站点列表" /
// "拉取文档库列表"). Personal accounts, missing admin
// consent and no-permission are the expected failure modes
// of this flow, so each gets its own sentence instead of a
// generic retry.
// tokenScopes extracts the scp claim (scope names only,
// never the token) for diagnostics: a 403 with Sites.* in
// scp means the endpoint/account refused; without it the
// consent never granted Sites at all. Non-JWT tokens
// (mocks, opaque) return nil.
func tokenScopes(accessToken string) []string {
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims struct {
		Scp string `json:"scp"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Scp == "" {
		return nil
	}
	return strings.Fields(claims.Scp)
}

func hasSitesScope(scopes []string) bool {
	for _, sc := range scopes {
		if strings.HasPrefix(sc, "Sites.") {
			return true
		}
	}
	return false
}

func humanSharePointError(what string, err error) error {
	return humanSharePointErrorScopes(what, err, nil)
}

func humanSharePointErrorScopes(what string, err error, scopes []string) error {
	log.Printf("sharepoint: %s: %v", what, err)
	var ge *graphError
	if errors.As(err, &ge) {
		switch ge.status {
		case http.StatusUnauthorized:
			return fmt.Errorf("app: %s失败：授权已过期或无效，请重新授权。SharePoint 只支持工作/学校账号，个人 Microsoft 账号用不了", what)
		case http.StatusForbidden:
			if scopes != nil && !hasSitesScope(scopes) {
				return fmt.Errorf("app: %s失败：这次授权里没拿到 Sites 权限（同意时被组织策略挡下或应用没配这个权限）。请管理员在 Entra 管理中心为这个应用授予 Sites.Read.All 与 Sites.ReadWrite.All 的管理员同意，再重新授权；个人 Microsoft 账号没有 SharePoint，须用工作/学校账号。", what)
			}
			return fmt.Errorf("app: %s失败：微软拒绝了这个账号访问 SharePoint。常见原因：账号没有 SharePoint 许可证或还没开通 OneDrive/SharePoint、组织策略拦截。请先在网页打开 SharePoint 确认这个账号能进，管理员确认许可证与 Sites 权限同意后点“重新获取”；个人 Microsoft 账号没有 SharePoint，须用工作/学校账号。", what)
		case http.StatusNotFound:
			return fmt.Errorf("app: %s失败：找不到这个站点，它可能已被删除或你无权访问，请重新选站点", what)
		case http.StatusTooManyRequests:
			return fmt.Errorf("app: %s失败：对方限流了，请等一会儿再试", what)
		case http.StatusBadRequest:
			return fmt.Errorf("app: %s失败：这个账号拉不到 SharePoint 站点。SharePoint 只支持工作/学校账号，请确认用的是组织账号授权", what)
		}
	}
	msg := err.Error()
	if strings.Contains(msg, "no such host") || strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "Client.Timeout") {
		return fmt.Errorf("app: %s失败：网络不通，请检查网络或代理设置后再试", what)
	}
	return fmt.Errorf("app: %s失败，请重试", what)
}

// sharePointGraphGet GETs one Graph collection, following
// @odata.nextLink to the end (a partial site/library list
// would hide the one the user wants), and decodes each page
// into pages via the caller's shape. The access token is
// used for this call only: never logged, never persisted.
// It travels through the global proxy setting — the picker
// runs before the mount (and its per-mount proxy) exists.
func sharePointGraphGet(ctx context.Context, accessToken, firstURL string, decode func(page []byte) (next string, err error)) error {
	return sharePointGraphGetProxy(ctx, accessToken, firstURL, netproxy.Current(), decode)
}

// sharePointGraphGetProxy is sharePointGraphGet through an
// explicit proxy config — the save-time ownership check
// must travel the mount's own proxy, not the global one.
func sharePointGraphGetProxy(ctx context.Context, accessToken, firstURL string, proxyCfg netproxy.Config, decode func(page []byte) (next string, err error)) error {
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: netproxy.TransportOrShared(proxyCfg),
	}
	u := firstURL
	for u != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var eb struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(body, &eb)
			msg := eb.Error.Message
			if msg == "" {
				msg = strings.TrimSpace(string(body))
			}
			endpoint := u
			if parsed, perr := url.Parse(u); perr == nil {
				endpoint = parsed.Path
				if q := parsed.Query().Get("search"); q != "" {
					endpoint += "?search=" + q
				}
			}
			log.Printf("sharepoint: graph %s -> %d (%s): %s", endpoint, resp.StatusCode, eb.Error.Code, msg)
			return &graphError{status: resp.StatusCode, code: eb.Error.Code, msg: msg}
		}
		next, err := decode(body)
		if err != nil {
			return err
		}
		u = next
	}
	return nil
}

// sharePointSiteCap bounds one picker list. A tenant can
// have thousands of sites; following nextLink forever would
// hang the wizard, and silently stopping would hide sites.
// So the fetch stops at the cap, reports Truncated, and the
// wizard tells the user to server-search by name or paste a
// site URL — completeness is slowed/explained, never faked.
const sharePointSiteCap = 500

type sharePointSiteJSON struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Name        string `json:"name"`
	WebURL      string `json:"webUrl"`
}

func (v sharePointSiteJSON) site() SharePointSite {
	name := v.DisplayName
	if name == "" {
		name = v.Name
	}
	return SharePointSite{ID: v.ID, DisplayName: name, WebURL: v.WebURL}
}

// fetchSharePointSites GETs one Graph site collection,
// following @odata.nextLink until the cap. truncated reports
// that more pages (or a bigger page) existed past the cap.
func fetchSharePointSites(ctx context.Context, accessToken, firstURL string) (sites []SharePointSite, truncated bool, err error) {
	err = sharePointGraphGet(ctx, accessToken, firstURL, func(page []byte) (string, error) {
		var resp struct {
			Value    []sharePointSiteJSON `json:"value"`
			NextLink string               `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return "", err
		}
		for _, v := range resp.Value {
			if v.ID != "" {
				sites = append(sites, v.site())
			}
		}
		if len(sites) >= sharePointSiteCap {
			truncated = resp.NextLink != "" || len(sites) > sharePointSiteCap
			sites = sites[:sharePointSiteCap]
			return "", nil
		}
		return resp.NextLink, nil
	})
	return sites, truncated, err
}

// fetchSharePointSite GETs one site resource (root, or
// resolved by hostname + server-relative path).
func fetchSharePointSite(ctx context.Context, accessToken, u string) (SharePointSite, error) {
	var site SharePointSite
	err := sharePointGraphGet(ctx, accessToken, u, func(page []byte) (string, error) {
		var v sharePointSiteJSON
		if err := json.Unmarshal(page, &v); err != nil {
			return "", err
		}
		site = v.site()
		return "", nil
	})
	if err == nil && site.ID == "" {
		err = &graphError{status: http.StatusNotFound, code: "itemNotFound", msg: "site response had no id"}
	}
	return site, err
}

func graphDenied(err error) bool {
	var ge *graphError
	return errors.As(err, &ge) && (ge.status == http.StatusForbidden || ge.status == http.StatusNotFound)
}

// mergeSharePointSites orders the default picker list: root
// site pinned first, then the followed shortcut group, then
// the tenant-search rest — each site exactly once (root and
// followed sites also appear in search results; showing them
// twice only confuses the pick).
func mergeSharePointSites(root *SharePointSite, followed, all []SharePointSite) []SharePointSite {
	seen := map[string]bool{}
	out := []SharePointSite{}
	add := func(site SharePointSite) {
		if site.ID == "" || seen[site.ID] {
			return
		}
		seen[site.ID] = true
		out = append(out, site)
	}
	if root != nil {
		r := *root
		r.IsRoot = true
		r.Followed = false
		add(r)
	}
	for _, site := range followed {
		site.Followed = true
		site.IsRoot = false
		add(site)
	}
	for _, site := range all {
		site.IsRoot = false
		site.Followed = false
		add(site)
	}
	return out
}

func dedupeSharePointSites(in []SharePointSite) []SharePointSite {
	seen := map[string]bool{}
	out := []SharePointSite{}
	for _, site := range in {
		if site.ID == "" || seen[site.ID] {
			continue
		}
		seen[site.ID] = true
		out = append(out, site)
	}
	return out
}

// ListSharePointSites lists the sites the token can see for
// the add-mount wizard.
//
// Empty search (the default view and the authorization-step
// connection test): tenant-wide search (GET /sites?search=*,
// nextLink followed to the cap) with the root site
// (GET /sites/root) pinned first and followed sites
// (GET /me/followedSites) as an optional shortcut group.
// followedSites is only reachable through OneDrive for
// Business — an unprovisioned account gets a bare 403 there
// even with Sites scopes consented (2026-12-30) — so it is
// best-effort only: failing/empty is silent, never an error,
// never a gate. If tenant search itself is refused but the
// root site answers, the wizard still gets the root (plus
// any followed sites) with a Notice saying the list is
// partial and a URL can be pasted instead.
//
// Keyword search goes to the server (GET /sites?search=q)
// so a truncated tenant list never hides a match; the
// wizard additionally filters the already-loaded list
// locally while typing. A refused keyword search falls back
// to tenant search filtered locally, then to the root site.
func (a *App) ListSharePointSites(ctx context.Context, accessToken, search string) (SharePointSiteList, error) {
	if strings.TrimSpace(accessToken) == "" {
		return SharePointSiteList{}, fmt.Errorf("app: 请先完成 SharePoint 授权，才能拉站点列表")
	}
	scopes := tokenScopes(accessToken)
	q := strings.TrimSpace(search)
	log.Printf("sharepoint: 拉取站点列表 search=%q token_scopes=%v", q, scopes)
	base := strings.TrimSuffix(sharePointGraphBase, "/")
	sel := "&$select=" + url.QueryEscape("id,displayName,webUrl")
	rootURL := base + "/sites/root?$select=" + url.QueryEscape("id,displayName,webUrl")

	if q != "" {
		sites, truncated, err := fetchSharePointSites(ctx, accessToken, base+"/sites?search="+url.QueryEscape(q)+sel)
		if err != nil && graphDenied(err) {
			log.Printf("sharepoint: 站点搜索被拒，回退全租户搜索本地过滤: %v", err)
			var all []SharePointSite
			all, truncated, err = fetchSharePointSites(ctx, accessToken, base+"/sites?search=*"+sel)
			if err == nil {
				sites = nil
				for _, site := range all {
					if strings.Contains(strings.ToLower(site.DisplayName+" "+site.WebURL), strings.ToLower(q)) {
						sites = append(sites, site)
					}
				}
			}
		}
		if err != nil && graphDenied(err) {
			log.Printf("sharepoint: 站点搜索也被拒，回退根站点: %v", err)
			root, rerr := fetchSharePointSite(ctx, accessToken, rootURL)
			if rerr == nil {
				out := SharePointSiteList{Sites: []SharePointSite{},
					Notice: "按名字搜索没拉到，下面只列了根站点；找不到的站点可以粘贴站点 URL 直达。"}
				if strings.Contains(strings.ToLower(root.DisplayName+" "+root.WebURL), strings.ToLower(q)) {
					root.IsRoot = true
					out.Sites = []SharePointSite{root}
				}
				return out, nil
			}
		}
		if err != nil {
			return SharePointSiteList{}, humanSharePointErrorScopes("拉取站点列表", err, scopes)
		}
		return SharePointSiteList{Sites: dedupeSharePointSites(sites), Truncated: truncated}, nil
	}

	// Default view: the three sources are independent, fetch
	// them in parallel (same token; each is one Graph GET
	// chain). followedSites failure is silent by design.
	type sitesResult struct {
		sites     []SharePointSite
		truncated bool
		err       error
	}
	type siteResult struct {
		site SharePointSite
		err  error
	}
	allCh := make(chan sitesResult, 1)
	rootCh := make(chan siteResult, 1)
	followedCh := make(chan sitesResult, 1)
	go func() {
		sites, truncated, err := fetchSharePointSites(ctx, accessToken, base+"/sites?search=*"+sel)
		allCh <- sitesResult{sites, truncated, err}
	}()
	go func() {
		site, err := fetchSharePointSite(ctx, accessToken, rootURL)
		rootCh <- siteResult{site, err}
	}()
	go func() {
		sites, _, err := fetchSharePointSites(ctx, accessToken,
			base+"/me/followedSites?$select="+url.QueryEscape("id,displayName,webUrl"))
		followedCh <- sitesResult{sites: sites, err: err}
	}()
	all := <-allCh
	root := <-rootCh
	followed := <-followedCh
	if followed.err != nil {
		// Silent: no ODfB provisioning / no license / empty
		// follow list must not block picking a site.
		log.Printf("sharepoint: followedSites 拉不到（静默跳过关注分组）: %v", followed.err)
		followed.sites = nil
	}
	var rootPtr *SharePointSite
	if root.err == nil {
		rootPtr = &root.site
	} else {
		log.Printf("sharepoint: 根站点拉不到: %v", root.err)
	}
	if all.err != nil {
		if rootPtr == nil && len(followed.sites) == 0 {
			return SharePointSiteList{}, humanSharePointErrorScopes("拉取站点列表", all.err, scopes)
		}
		log.Printf("sharepoint: 全租户搜索失败，只列根站点/关注站点: %v", all.err)
		return SharePointSiteList{
			Sites:  mergeSharePointSites(rootPtr, followed.sites, nil),
			Notice: "全租户站点列表没拉到，下面只列了根站点和你关注的站点；找不到的站点可以粘贴站点 URL 直达，或点“重新获取”再试。",
		}, nil
	}
	return SharePointSiteList{
		Sites:     mergeSharePointSites(rootPtr, followed.sites, all.sites),
		Truncated: all.truncated,
	}, nil
}

// sharePointHostSuffixes are the SharePoint host suffixes a
// pasted site URL may carry (global, 21Vianet China, US
// Gov, DoD, Germany). Anything else is "不是 SharePoint
// 地址" — resolving an arbitrary host through Graph would
// only produce a confusing 404.
var sharePointHostSuffixes = []string{
	".sharepoint.com", ".sharepoint.cn", ".sharepoint.us",
	".sharepoint.de", ".sharepoint-mil.us",
}

// parseSharePointSiteURL splits a pasted site URL into its
// hostname and decoded server-relative path segments.
// baseLen is the managed-path length that must remain a
// site candidate (2 for /sites/<名>, /teams/<名>,
// /personal/<用户>; 0 for the root site). Sharing links
// that carry the real path (/:f:/r/…) are unwrapped, opaque
// sharing tokens (/:f:/g/…, /:w:/s/…) error out instead of
// falling back to the root site; library view suffixes
// (…/Forms/AllItems.aspx, …/_layouts/15/…, SitePages) and
// the ?id=/?RootFolder= deep-link parameters are unwrapped
// here; the caller then tries candidate paths from longest
// down to baseLen, so a document-library or folder URL
// falls back to its site.
func parseSharePointSiteURL(raw string) (host string, segments []string, baseLen int, err error) {
	formatErr := fmt.Errorf("app: 解析站点链接失败：这不像一个完整的 SharePoint 站点链接。请打开 SharePoint 站点，复制浏览器地址栏的链接粘贴进来，例如 https://你的组织.sharepoint.com/sites/项目组")
	text := strings.Trim(strings.TrimSpace(raw), "<>\"'")
	if text == "" {
		return "", nil, 0, formatErr
	}
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	u, perr := url.Parse(text)
	if perr != nil || u.Host == "" {
		return "", nil, 0, formatErr
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", nil, 0, formatErr
	}
	if u.User != nil || (u.Port() != "" && u.Port() != "443" && u.Port() != "80") {
		return "", nil, 0, formatErr
	}
	host = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	isSharePoint := false
	for _, suffix := range sharePointHostSuffixes {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			isSharePoint = true
			break
		}
	}
	if !isSharePoint {
		return "", nil, 0, fmt.Errorf("app: 解析站点链接失败：这不是 SharePoint 地址（站点域名应以 .sharepoint.com 结尾）。请打开 SharePoint 站点后复制浏览器地址栏的链接再粘贴")
	}
	if strings.HasSuffix(strings.Split(host, ".")[0], "-admin") {
		return "", nil, 0, fmt.Errorf("app: 解析站点链接失败：这是 SharePoint 管理中心地址，不是站点。请打开要添加的站点本身，复制它的链接")
	}

	path := u.EscapedPath()
	// Modern library/folder links carry the real path in
	// ?id= or ?RootFolder= while the path itself is a view
	// page (…/Forms/AllItems.aspx, …/_layouts/15/onedrive.aspx).
	for _, key := range []string{"id", "RootFolder"} {
		if v := strings.TrimSpace(u.Query().Get(key)); strings.HasPrefix(v, "/") {
			path = (&url.URL{Path: v}).EscapedPath()
			break
		}
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		decoded, derr := url.PathUnescape(seg)
		if derr != nil {
			return "", nil, 0, formatErr
		}
		// A decoded segment still carrying a slash is a
		// double-encoded path (%252Fsites%252F…): it names no
		// site, and letting the candidate walk chew through it
		// used to land on the root site silently.
		if strings.ContainsAny(decoded, `/\`) ||
			strings.Contains(strings.ToLower(decoded), "%2f") ||
			strings.Contains(strings.ToLower(decoded), "%5c") {
			return "", nil, 0, formatErr
		}
		segments = append(segments, decoded)
	}
	// Sharing links: /:f:/r/sites/<名>/… (also :w: :x: :s: …)
	// carries the real site path after /r/ and unwraps below.
	// Every other sharing form — Teams/Outlook copy-link
	// /:f:/g/…, /:w:/s/…, /:f:/t/… — is an opaque token: the
	// site is not in the link. It must error plainly here;
	// letting it fall through made the candidate walk land on
	// the tenant root site, and clicking through added the
	// root library as the drive (2026-12-30 audit).
	if len(segments) >= 1 && len(segments[0]) == 3 &&
		segments[0][0] == ':' && segments[0][2] == ':' {
		if len(segments) < 3 || !strings.EqualFold(segments[1], "r") {
			return "", nil, 0, fmt.Errorf("app: 解析站点链接失败：这是文件或文件夹的分享链接，链接里看不出它属于哪个站点，不能直接拿来添加。请在浏览器打开这个链接，进到站点或文档库页面后，复制浏览器地址栏的地址再粘贴（应像 https://你的组织.sharepoint.com/sites/项目组），或在列表里选站点")
		}
		segments = segments[2:]
	}
	// A first segment still carrying a colon is a mangled
	// sharing link (missing a colon, truncated paste): site
	// names never contain one. Error plainly instead of
	// walking candidates down to the root site.
	if len(segments) >= 1 && strings.Contains(segments[0], ":") {
		return "", nil, 0, fmt.Errorf("app: 解析站点链接失败：这像是一个没粘贴完整的分享链接，链接里看不出它属于哪个站点，不能直接拿来添加。请在浏览器打开站点或文档库页面，复制浏览器地址栏的完整地址再粘贴（应像 https://你的组织.sharepoint.com/sites/项目组），或在列表里选站点")
	}
	// View-page containers are never part of a site path.
	for i, seg := range segments {
		switch strings.ToLower(seg) {
		case "forms", "_layouts", "_catalogs", "sitepages":
			segments = segments[:i]
		}
		if i >= len(segments) {
			break
		}
	}
	// A trailing page (default.aspx, Home.aspx) is not a site.
	if n := len(segments); n > 0 && strings.HasSuffix(strings.ToLower(segments[n-1]), ".aspx") {
		segments = segments[:n-1]
	}
	if len(segments) > 0 {
		switch strings.ToLower(segments[0]) {
		case "sites", "teams", "personal", "portals":
			if len(segments) < 2 {
				return "", nil, 0, fmt.Errorf("app: 解析站点链接失败：链接里缺少站点名（应像 https://你的组织.sharepoint.com/sites/项目组）。请打开站点本身再复制完整链接")
			}
			baseLen = 2
		}
	}
	return host, segments, baseLen, nil
}

// sharePointCandidateLengths lists the path lengths to try
// as a site, longest first down to the managed-path base.
// Deep folder URLs would otherwise cost one Graph call per
// level; past 7 attempts the base site is tried directly
// (landing on the parent site still lets the user pick the
// library, and the resolved site name is shown).
func sharePointCandidateLengths(total, baseLen int) []int {
	var out []int
	for n := total; n >= baseLen; n-- {
		out = append(out, n)
		if len(out) == 7 && n > baseLen {
			out = append(out, baseLen)
			break
		}
	}
	return out
}

func escapePathSegments(segments []string) string {
	parts := make([]string, len(segments))
	for i, seg := range segments {
		parts[i] = url.PathEscape(seg)
	}
	return "/" + strings.Join(parts, "/")
}

// matchSharePointDrive finds the document library a URL's
// remaining path points into: the first remaining segment
// against each drive's webUrl tail or name, with the
// default-library alias (URL "Shared Documents" vs drive
// name "Documents", and vice versa).
func matchSharePointDrive(drives []SharePointDrive, remaining []string) (SharePointDrive, bool) {
	if len(remaining) == 0 {
		return SharePointDrive{}, false
	}
	want := strings.ToLower(strings.TrimSpace(remaining[0]))
	alias := map[string]string{"shared documents": "documents", "documents": "shared documents"}
	for _, drive := range drives {
		candidates := []string{strings.ToLower(strings.TrimSpace(drive.Name))}
		if u, err := url.Parse(drive.WebURL); err == nil {
			segs := strings.Split(strings.Trim(u.Path, "/"), "/")
			if len(segs) > 0 {
				if decoded, derr := url.PathUnescape(segs[len(segs)-1]); derr == nil {
					candidates = append(candidates, strings.ToLower(decoded))
				}
			}
		}
		for _, cand := range candidates {
			if cand != "" && (cand == want || alias[cand] == want) {
				return drive, true
			}
		}
	}
	return SharePointDrive{}, false
}

// ResolveSharePointSite resolves a pasted site URL to its
// site (Graph GET /sites/{hostname}:/{server-relative-path},
// Sites.Read.All delegated — the documented get-by-path
// form). Document-library / folder / view URLs fall back
// level by level to the containing site, and when the
// leftover path names a library it is matched to a drive
// so the wizard can preselect it. Failures are split by
// cause in plain language: malformed link, not a SharePoint
// address, site not found (404), no permission (403 —
// private sites require membership), expired auth (401).
func (a *App) ResolveSharePointSite(ctx context.Context, accessToken, siteURL string) (SharePointResolvedSite, error) {
	if strings.TrimSpace(accessToken) == "" {
		return SharePointResolvedSite{}, fmt.Errorf("app: 请先完成 SharePoint 授权，再粘贴站点链接")
	}
	host, segments, baseLen, err := parseSharePointSiteURL(siteURL)
	if err != nil {
		return SharePointResolvedSite{}, err
	}
	scopes := tokenScopes(accessToken)
	base := strings.TrimSuffix(sharePointGraphBase, "/")
	sel := "?$select=" + url.QueryEscape("id,displayName,webUrl")
	log.Printf("sharepoint: 解析站点链接 host=%s path=/%s token_scopes=%v",
		host, strings.Join(segments, "/"), scopes)

	var lastErr error
	for _, n := range sharePointCandidateLengths(len(segments), baseLen) {
		// Root site: the get-by-path form with an empty
		// relative path; /sites/root is the documented
		// tenant-root alias and is tried last, with the
		// returned hostname checked so another tenant's
		// root URL cannot silently resolve to this one.
		endpoints := []string{base + "/sites/" + host + ":" + escapePathSegments(segments[:n]) + sel}
		if n == 0 {
			endpoints = []string{
				base + "/sites/" + host + ":/" + sel,
				base + "/sites/" + host + ":" + sel,
				base + "/sites/root" + sel,
			}
		}
		for _, endpoint := range endpoints {
			site, ferr := fetchSharePointSite(ctx, accessToken, endpoint)
			if ferr == nil {
				if u, uerr := url.Parse(site.WebURL); uerr == nil && u.Host != "" &&
					!strings.EqualFold(u.Hostname(), host) {
					ferr = &graphError{status: http.StatusNotFound, code: "itemNotFound",
						msg: "resolved site hostname differs from pasted URL"}
				} else {
					site.IsRoot = n == 0
					resolved := SharePointResolvedSite{Site: site}
					if remaining := segments[n:]; len(remaining) > 0 {
						drives, derr := a.ListSharePointDrives(ctx, accessToken, site.ID)
						matched := false
						if derr == nil {
							if drive, ok := matchSharePointDrive(drives.Drives, remaining); ok {
								resolved.DriveID = drive.ID
								resolved.DriveName = drive.Name
								matched = true
							}
						} else {
							log.Printf("sharepoint: 链接解析到站点后拉文档库定位失败（选库步再拉）: %v", derr)
						}
						// Landing on the ROOT site with a
						// non-empty pasted path is only honest
						// when that path names one of the root
						// site's libraries (…/Shared Documents).
						// Anything else (/foo/bar, a truncated or
						// mistyped paste) resolved to no site at
						// all — silently opening the root site
						// added the wrong drive (2026-12-31
						// audit). Only a true root URL (no path)
						// opens the root site unconditionally.
						if n == 0 && !matched {
							return SharePointResolvedSite{}, humanResolveSharePointError(
								&graphError{status: http.StatusNotFound, code: "itemNotFound",
									msg: "pasted path matches no site or root library"}, scopes)
						}
					}
					return resolved, nil
				}
			}
			lastErr = ferr
			var ge *graphError
			if errors.As(ferr, &ge) && (ge.status == http.StatusNotFound || ge.status == http.StatusBadRequest) {
				continue // not a site at this level / form: fall back
			}
			// 401/403/429/network: a shorter path would mask
			// the real cause (e.g. landing on the parent
			// site of a private subsite the user cannot see).
			return SharePointResolvedSite{}, humanResolveSharePointError(ferr, scopes)
		}
	}
	return SharePointResolvedSite{}, humanResolveSharePointError(lastErr, scopes)
}

// humanResolveSharePointError words a pasted-URL failure by
// cause. The raw Graph text stays in the log.
func humanResolveSharePointError(err error, scopes []string) error {
	log.Printf("sharepoint: 解析站点链接失败: %v", err)
	var ge *graphError
	if errors.As(err, &ge) {
		switch ge.status {
		case http.StatusNotFound, http.StatusBadRequest:
			return fmt.Errorf("app: 解析站点链接失败：找不到这个站点，它可能已被删除、链接拼写不对，或不是当前授权账号所在组织的站点。私有站点须是成员才能访问；确认链接和账号后再试")
		case http.StatusForbidden:
			if scopes != nil && !hasSitesScope(scopes) {
				return fmt.Errorf("app: 解析站点链接失败：这次授权里没拿到 Sites 权限。请管理员为这个应用授予 Sites.Read.All 与 Sites.ReadWrite.All 的管理员同意，再回上一步重新授权")
			}
			return fmt.Errorf("app: 解析站点链接失败：当前账号没有这个站点的访问权限。私有站点须是成员（或被单独共享）才能打开，请找站点管理员加权限，或换一个有权限的账号授权")
		case http.StatusUnauthorized:
			return fmt.Errorf("app: 解析站点链接失败：授权已过期或无效，请回上一步重新授权。SharePoint 只支持工作/学校账号，个人 Microsoft 账号用不了")
		case http.StatusTooManyRequests:
			return fmt.Errorf("app: 解析站点链接失败：对方限流了，请等一会儿再试")
		}
	}
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "no such host") || strings.Contains(msg, "connection refused") ||
			strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "deadline exceeded") ||
			strings.Contains(msg, "Client.Timeout") {
			return fmt.Errorf("app: 解析站点链接失败：网络不通，请检查网络或代理设置后再试")
		}
	}
	return fmt.Errorf("app: 解析站点链接失败，请确认链接完整后重试")
}

// ListSharePointDrives lists one site's document libraries
// (GET /sites/{siteId}/drives), marking libraries an
// existing SharePoint mount already binds.
func (a *App) ListSharePointDrives(ctx context.Context, accessToken, siteID string) (SharePointDriveList, error) {
	if strings.TrimSpace(accessToken) == "" {
		return SharePointDriveList{}, fmt.Errorf("app: 请先完成 SharePoint 授权，才能拉文档库列表")
	}
	if strings.TrimSpace(siteID) == "" {
		return SharePointDriveList{}, fmt.Errorf("app: 请先选一个站点，再选文档库")
	}
	out, err := a.listSharePointDrives(ctx, accessToken, siteID, netproxy.Current())
	if err != nil {
		return SharePointDriveList{}, humanSharePointError("拉取文档库列表", err)
	}
	return out, nil
}

// listSharePointDrives is ListSharePointDrives with an
// explicit proxy and the raw Graph error kept, for the
// save-time ownership check (which words failures itself
// and must use the mount's proxy).
func (a *App) listSharePointDrives(ctx context.Context, accessToken, siteID string, proxyCfg netproxy.Config) (SharePointDriveList, error) {
	base := strings.TrimSuffix(sharePointGraphBase, "/")
	u := base + "/sites/" + url.PathEscape(strings.TrimSpace(siteID)) + "/drives?$select=" +
		url.QueryEscape("id,name,driveType,webUrl")
	existing := a.existingSharePointDrives("")
	out := SharePointDriveList{Drives: []SharePointDrive{}}
	err := sharePointGraphGetProxy(ctx, accessToken, u, proxyCfg, func(page []byte) (string, error) {
		var resp struct {
			Value []struct {
				ID        string `json:"id"`
				Name      string `json:"name"`
				DriveType string `json:"driveType"`
				WebURL    string `json:"webUrl"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return "", err
		}
		for _, v := range resp.Value {
			_, added := existing[v.ID]
			out.Drives = append(out.Drives, SharePointDrive{
				ID: v.ID, Name: v.Name, DriveType: v.DriveType,
				WebURL: v.WebURL, AlreadyAdded: added,
			})
		}
		return resp.NextLink, nil
	})
	if err != nil {
		return SharePointDriveList{}, err
	}
	return out, nil
}
