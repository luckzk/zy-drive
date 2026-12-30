// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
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
// oauth.go) → ListSharePointSites (followed sites, or search)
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

// SharePointSite is one site in the picker.
type SharePointSite struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	WebURL      string `json:"webUrl"`
}

// SharePointSiteList is ListSharePointSites' payload.
type SharePointSiteList struct {
	Sites []SharePointSite `json:"sites"`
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
	rt := strings.TrimSpace(refreshToken)
	if rt == "" {
		return OAuthTokens{}, fmt.Errorf("app: 请先粘贴 Refresh Token，或走授权流程拿 Token")
	}
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		return OAuthTokens{}, fmt.Errorf("app: 还不知道用哪个应用换 Token：请先选一键授权，或填应用程序（客户端）ID，再点“测试连接”")
	}
	proxyCfg := a.resolveMountProxyConfig(proxyRef)
	refresher := oauth.FormRefresherWithProxy(sharePointRefreshTokenURL, cid, clientSecret, proxyCfg)
	tok, err := refresher(ctx, rt)
	if err != nil {
		return OAuthTokens{}, humanSharePointRefreshError(err)
	}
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
func humanSharePointError(what string, err error) error {
	log.Printf("sharepoint: %s: %v", what, err)
	var ge *graphError
	if errors.As(err, &ge) {
		switch ge.status {
		case http.StatusUnauthorized:
			return fmt.Errorf("app: %s失败：授权已过期或无效，请重新授权。SharePoint 只支持工作/学校账号，个人 Microsoft 账号用不了", what)
		case http.StatusForbidden:
			return fmt.Errorf("app: %s失败：这个账号没有权限。可能是组织管理员还没同意 SharePoint 权限（Sites.ReadWrite.All），或账号无权访问这些站点，请联系管理员同意后重试", what)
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
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: netproxy.TransportOrShared(netproxy.Current()),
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

// ListSharePointSites lists the sites the token can see for
// the add-mount wizard: an empty search is the sites the
// user follows (GET /me/followedSites — the ones they
// actually work in), a non-empty search queries the tenant
// (GET /sites?search=).
func (a *App) ListSharePointSites(ctx context.Context, accessToken, search string) (SharePointSiteList, error) {
	if strings.TrimSpace(accessToken) == "" {
		return SharePointSiteList{}, fmt.Errorf("app: 请先完成 SharePoint 授权，才能拉站点列表")
	}
	base := strings.TrimSuffix(sharePointGraphBase, "/")
	var u string
	if q := strings.TrimSpace(search); q != "" {
		u = base + "/sites?search=" + url.QueryEscape(q) + "&$select=" + url.QueryEscape("id,displayName,webUrl")
	} else {
		u = base + "/me/followedSites?$select=" + url.QueryEscape("id,displayName,webUrl")
	}
	out := SharePointSiteList{Sites: []SharePointSite{}}
	err := sharePointGraphGet(ctx, accessToken, u, func(page []byte) (string, error) {
		var resp struct {
			Value []struct {
				ID          string `json:"id"`
				DisplayName string `json:"displayName"`
				Name        string `json:"name"`
				WebURL      string `json:"webUrl"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return "", err
		}
		for _, v := range resp.Value {
			name := v.DisplayName
			if name == "" {
				name = v.Name
			}
			out.Sites = append(out.Sites, SharePointSite{ID: v.ID, DisplayName: name, WebURL: v.WebURL})
		}
		return resp.NextLink, nil
	})
	if err != nil {
		return SharePointSiteList{}, humanSharePointError("拉取站点列表", err)
	}
	return out, nil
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
	base := strings.TrimSuffix(sharePointGraphBase, "/")
	u := base + "/sites/" + url.PathEscape(strings.TrimSpace(siteID)) + "/drives?$select=" +
		url.QueryEscape("id,name,driveType,webUrl")
	existing := a.existingSharePointDrives("")
	out := SharePointDriveList{Drives: []SharePointDrive{}}
	err := sharePointGraphGet(ctx, accessToken, u, func(page []byte) (string, error) {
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
		return SharePointDriveList{}, humanSharePointError("拉取文档库列表", err)
	}
	return out, nil
}
