// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// The SharePoint kind is separate from OneDrive so only it
// carries Sites.ReadWrite.All and the organizations tenant;
// the OneDrive entry must stay exactly as it was (personal
// accounts, no Sites scope, no re-consent).
func TestSharePointOAuthEntry(t *testing.T) {
	sp, ok := oauthProviders[domain.ProviderSharePoint]
	if !ok {
		t.Fatal("oauthProviders has no sharepoint entry")
	}
	if !strings.Contains(sp.authEndpoint, "login.microsoftonline.com/organizations/") {
		t.Errorf("sharepoint authEndpoint = %q, want organizations tenant", sp.authEndpoint)
	}
	if !strings.Contains(sp.tokenURL, "login.microsoftonline.com/organizations/") {
		t.Errorf("sharepoint tokenURL = %q, want organizations tenant (refresh must not redeem at common)", sp.tokenURL)
	}
	if !sp.pkce {
		t.Error("sharepoint pkce = false, want true")
	}
	joined := strings.Join(sp.scopes, " ")
	for _, want := range []string{"Files.ReadWrite.All", "Sites.Read.All", "Sites.ReadWrite.All", "offline_access"} {
		if !strings.Contains(joined, want) {
			t.Errorf("sharepoint scopes %q missing %s", joined, want)
		}
	}

	od := oauthProviders[domain.ProviderOneDrive]
	if strings.Contains(strings.Join(od.scopes, " "), "Sites.") {
		t.Errorf("onedrive scopes %v must not carry Sites.*", od.scopes)
	}
	if !strings.Contains(od.authEndpoint, "/common/") || !strings.Contains(od.tokenURL, "/common/") {
		t.Errorf("onedrive endpoints moved: %q %q, want common tenant unchanged", od.authEndpoint, od.tokenURL)
	}
}

// graphPickerMock serves the site/library picker shapes and
// records paths + the Authorization header.
type graphPickerMock struct {
	mu    sync.Mutex
	paths []string
	auth  string
	srv   *httptest.Server
}

func newGraphPickerMock(t *testing.T, status int) *graphPickerMock {
	t.Helper()
	m := &graphPickerMock{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.Path+"?"+r.URL.RawQuery)
		m.auth = r.Header.Get("Authorization")
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "accessDenied", "message": "raw english detail"},
			})
			return
		}
		switch r.URL.Path {
		case "/me/followedSites":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "site1", "displayName": "项目站", "webUrl": "https://contoso.sharepoint.com/sites/proj"},
			}})
		case "/sites/root":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "root1", "displayName": "根站点", "webUrl": "https://contoso.sharepoint.com",
			})
		case "/sites":
			if r.URL.Query().Get("search") == "*" {
				// Tenant search also returns the root site:
				// the picker must dedupe it behind the pinned
				// root card, not list it twice.
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
					map[string]any{"id": "root1", "displayName": "根站点", "webUrl": "https://contoso.sharepoint.com"},
					map[string]any{"id": "site2", "displayName": "搜索站", "webUrl": "https://contoso.sharepoint.com/sites/search"},
				}})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
					map[string]any{"id": "site2", "displayName": "搜索站", "webUrl": "https://contoso.sharepoint.com/sites/search"},
				}})
			}
		case "/sites/site1/drives":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "lib1", "name": "Documents", "driveType": "documentLibrary", "webUrl": "https://contoso.sharepoint.com/sites/proj/Documents"},
				map[string]any{"id": "lib2", "name": "资料", "driveType": "documentLibrary", "webUrl": "https://contoso.sharepoint.com/sites/proj/lib2"},
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.srv.Close)
	old := sharePointGraphBase
	sharePointGraphBase = m.srv.URL
	t.Cleanup(func() { sharePointGraphBase = old })
	return m
}

func TestListSharePointSitesAndDrives(t *testing.T) {
	m := newGraphPickerMock(t, 0)
	a := newTestApp(t)
	ctx := context.Background()

	// Default view: root pinned first (deduped out of the
	// tenant search), followed shortcut group next, then the
	// rest of the tenant search.
	sites, err := a.ListSharePointSites(ctx, "tok-1", "")
	if err != nil {
		t.Fatalf("ListSharePointSites default: %v", err)
	}
	if len(sites.Sites) != 3 ||
		sites.Sites[0].ID != "root1" || !sites.Sites[0].IsRoot ||
		sites.Sites[1].ID != "site1" || !sites.Sites[1].Followed ||
		sites.Sites[2].ID != "site2" || sites.Sites[2].IsRoot || sites.Sites[2].Followed {
		t.Fatalf("default sites = %+v, want [root1(IsRoot) site1(Followed) site2]", sites.Sites)
	}
	if sites.Truncated || sites.Notice != "" {
		t.Fatalf("default list truncated=%v notice=%q, want complete list", sites.Truncated, sites.Notice)
	}

	sites, err = a.ListSharePointSites(ctx, "tok-1", "搜索")
	if err != nil {
		t.Fatalf("ListSharePointSites search: %v", err)
	}
	if len(sites.Sites) != 1 || sites.Sites[0].ID != "site2" {
		t.Fatalf("search sites = %+v", sites.Sites)
	}

	drives, err := a.ListSharePointDrives(ctx, "tok-1", "site1")
	if err != nil {
		t.Fatalf("ListSharePointDrives: %v", err)
	}
	if len(drives.Drives) != 2 || drives.Drives[0].AlreadyAdded {
		t.Fatalf("drives = %+v, want 2 not-yet-added", drives.Drives)
	}

	m.mu.Lock()
	joined := strings.Join(m.paths, "\n")
	auth := m.auth
	m.mu.Unlock()
	if auth != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want Bearer tok-1", auth)
	}
	for _, want := range []string{"/me/followedSites", "/sites/root", "/sites?search=*", "/sites?search=", "/sites/site1/drives"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing Graph call %q in:\n%s", want, joined)
		}
	}
}

func TestListSharePointHumanErrors(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if _, err := a.ListSharePointSites(ctx, "", ""); err == nil || !strings.Contains(err.Error(), "授权") {
		t.Errorf("empty token err = %v, want plain-language 授权 error", err)
	}
	if _, err := a.ListSharePointDrives(ctx, "tok", ""); err == nil || !strings.Contains(err.Error(), "站点") {
		t.Errorf("empty site err = %v, want plain-language 站点 error", err)
	}

	newGraphPickerMock(t, http.StatusForbidden)
	_, err := a.ListSharePointSites(ctx, "tok", "")
	if err == nil {
		t.Fatal("403 must error")
	}
	if !strings.Contains(err.Error(), "许可证") || !strings.Contains(err.Error(), "重新获取") ||
		!strings.Contains(err.Error(), "工作/学校账号") || strings.Contains(err.Error(), "raw english") {
		t.Errorf("403 err = %q, want human sentence: license/provisioning or policy, 重新获取, work/school account, no raw Graph text", err)
	}

	newGraphPickerMock(t, http.StatusUnauthorized)
	_, err = a.ListSharePointDrives(ctx, "tok", "site1")
	if err == nil || !strings.Contains(err.Error(), "工作/学校") {
		t.Errorf("401 err = %v, want work/school wording", err)
	}
}

// Adding the same library twice is rejected (across
// accounts too), a missing drive_id is a plain-language
// error, and alreadyAdded in the picker reflects the saved
// mount. The save runs SkipProbe against no network: the
// duplicate guard reads persisted config only.
func TestSharePointAddMountDuplicateAndAlreadyAdded(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	in := AddMountInput{
		DisplayName: "项目文档",
		Provider:    domain.ProviderSharePoint,
		AccessToken: "tok-1",
		DriveID:     "lib1",
		SiteID:      "site1",
		SiteName:    "项目站",
		DriveName:   "Documents",
		SkipProbe:   true,
	}
	m, err := a.AddMountWithCredentials(ctx, in)
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if m.RootLabel != "项目站 / Documents" {
		t.Errorf("RootLabel = %q, want 项目站 / Documents", m.RootLabel)
	}
	if m.Caps.SupportsFileProvider != true {
		t.Errorf("sharepoint mount caps must support File Provider: %+v", m.Caps)
	}

	// Same library, second account token: still a duplicate.
	in2 := in
	in2.DisplayName = "项目文档2"
	in2.AccessToken = "tok-other-account"
	if _, err := a.AddMountWithCredentials(ctx, in2); err == nil ||
		!strings.Contains(err.Error(), "已经添加为网盘「项目文档」") {
		t.Errorf("duplicate add err = %v, want 已经添加为网盘「项目文档」", err)
	}

	// Extra-map form of the identity is honoured too.
	in3 := AddMountInput{
		DisplayName: "资料库",
		Provider:    domain.ProviderSharePoint,
		AccessToken: "tok-1",
		Extra:       map[string]string{"drive_id": "lib2", "site_id": "site1", "drive_name": "资料"},
		SkipProbe:   true,
	}
	if _, err := a.AddMountWithCredentials(ctx, in3); err != nil {
		t.Fatalf("AddMountWithCredentials via Extra: %v", err)
	}

	// Missing drive_id: plain language, nothing saved.
	in4 := in
	in4.DisplayName = "没选库"
	in4.DriveID = ""
	if _, err := a.AddMountWithCredentials(ctx, in4); err == nil ||
		!strings.Contains(err.Error(), "还没选文档库") {
		t.Errorf("missing drive_id err = %v, want 还没选文档库", err)
	}

	// Picker marks both saved libraries alreadyAdded.
	newGraphPickerMock(t, 0)
	drives, err := a.ListSharePointDrives(ctx, "tok-1", "site1")
	if err != nil {
		t.Fatalf("ListSharePointDrives: %v", err)
	}
	for _, d := range drives.Drives {
		if !d.AlreadyAdded {
			t.Errorf("drive %s alreadyAdded = false, want true", d.ID)
		}
	}
}

// The re-auth wizard reads the stored binding to preselect the
// original library instead of defaulting to the first drive in
// the list (silent rebind). Unknown mounts error in plain
// language; the wizard then treats the binding as unknown.
func TestGetSharePointBinding(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "项目文档",
		Provider:    domain.ProviderSharePoint,
		AccessToken: "tok-1",
		Extra:       map[string]string{"drive_id": "lib1", "site_id": "site1", "site_name": "项目站", "drive_name": "Documents"},
		SkipProbe:   true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	b, err := a.GetSharePointBinding(m.ID)
	if err != nil {
		t.Fatalf("GetSharePointBinding: %v", err)
	}
	want := SharePointBinding{DriveID: "lib1", SiteID: "site1", SiteName: "项目站", DriveName: "Documents"}
	if b != want {
		t.Errorf("binding = %+v, want %+v", b, want)
	}
	if _, err := a.GetSharePointBinding("no-such-mount"); err == nil ||
		!strings.Contains(err.Error(), "没读到") {
		t.Errorf("unknown mount err = %v, want plain-language 没读到", err)
	}
}

// Pasting only a refresh token must work: the wizard redeems it
// with the chosen app at the organizations token endpoint, then
// lists sites with the access token. The rotated refresh token
// comes back so the save stores the fresh pair.
func TestRefreshSharePointToken(t *testing.T) {
	var gotForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		gotForm = r.Form
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-new", "refresh_token": "rt-rotated", "expires_in": 3600,
		})
	}))
	t.Cleanup(srv.Close)
	old := sharePointRefreshTokenURL
	sharePointRefreshTokenURL = srv.URL
	t.Cleanup(func() { sharePointRefreshTokenURL = old })

	a := newTestApp(t)
	toks, err := a.RefreshSharePointToken(context.Background(), "client-1", "", "rt-pasted", "")
	if err != nil {
		t.Fatalf("RefreshSharePointToken: %v", err)
	}
	if toks.AccessToken != "at-new" || toks.RefreshToken != "rt-rotated" {
		t.Errorf("tokens = %+v, want at-new / rt-rotated", toks)
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("refresh_token") != "rt-pasted" ||
		gotForm.Get("client_id") != "client-1" {
		t.Errorf("token form = %v, want refresh_token grant for client-1", gotForm)
	}
	if _, ok := gotForm["client_secret"]; ok {
		t.Errorf("public client must not send client_secret, form = %v", gotForm)
	}
}

func TestRefreshSharePointTokenHumanErrors(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	if _, err := a.RefreshSharePointToken(ctx, "client-1", "", "  ", ""); err == nil ||
		!strings.Contains(err.Error(), "Refresh Token") {
		t.Errorf("empty refresh token err = %v, want plain-language Refresh Token", err)
	}
	if _, err := a.RefreshSharePointToken(ctx, "", "", "rt-pasted", ""); err == nil ||
		!strings.Contains(err.Error(), "哪个应用") {
		t.Errorf("empty client id err = %v, want plain-language 哪个应用", err)
	}

	// invalid_grant (expired/revoked token, or issued by another
	// app): the wording names both causes, never the raw code.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": "invalid_grant", "error_description": "raw english detail",
		})
	}))
	t.Cleanup(srv.Close)
	old := sharePointRefreshTokenURL
	sharePointRefreshTokenURL = srv.URL
	t.Cleanup(func() { sharePointRefreshTokenURL = old })

	_, err := a.RefreshSharePointToken(ctx, "client-1", "", "rt-dead", "")
	if err == nil {
		t.Fatal("invalid_grant must error")
	}
	if !strings.Contains(err.Error(), "不是当前选的应用发出的") ||
		strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "raw english") {
		t.Errorf("invalid_grant err = %q, want human wording without raw provider text", err)
	}
}

// followedSites is only reachable through OneDrive for
// Business: an unprovisioned account 403s there even with
// Sites scopes (2026-12-30 real account). It is an optional
// shortcut group now — failing is silent and the default
// list comes from tenant search + root, never gated on it.
func TestListSharePointSitesFollowedSilent(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	mux := http.NewServeMux()
	mux.HandleFunc("/me/followedSites", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "accessDenied", "message": "Access denied"}})
	})
	mux.HandleFunc("/sites/root", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "root1", "displayName": "根站点", "webUrl": "https://contoso.sharepoint.com",
		})
	})
	mux.HandleFunc("/sites", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
			map[string]any{"id": "root1", "displayName": "根站点", "webUrl": "https://contoso.sharepoint.com"},
			map[string]any{"id": "site9", "displayName": "财务站", "webUrl": "https://contoso.sharepoint.com/sites/fin"},
		}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := sharePointGraphBase
	sharePointGraphBase = srv.URL
	defer func() { sharePointGraphBase = old }()

	sites, err := a.ListSharePointSites(ctx, "tok", "")
	if err != nil {
		t.Fatalf("followed 403 must not error the list: %v", err)
	}
	if len(sites.Sites) != 2 || sites.Sites[0].ID != "root1" || !sites.Sites[0].IsRoot ||
		sites.Sites[1].ID != "site9" || sites.Sites[1].Followed {
		t.Fatalf("sites = %+v, want [root1(IsRoot) site9] with no followed group", sites.Sites)
	}
}

// Tenant search refused but root answers: the wizard gets
// the root site plus a plain-language partial-list notice
// (and the paste-a-URL escape), not a dead end.
func TestListSharePointSitesRootOnlyNotice(t *testing.T) {
	a := newTestApp(t)
	mux := http.NewServeMux()
	denied := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "accessDenied", "message": "Access denied"}})
	}
	mux.HandleFunc("/me/followedSites", denied)
	mux.HandleFunc("/sites", denied)
	mux.HandleFunc("/sites/root", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "root1", "displayName": "根站点", "webUrl": "https://contoso.sharepoint.com",
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	old := sharePointGraphBase
	sharePointGraphBase = srv.URL
	defer func() { sharePointGraphBase = old }()

	sites, err := a.ListSharePointSites(context.Background(), "tok", "")
	if err != nil {
		t.Fatalf("root-only list must not error: %v", err)
	}
	if len(sites.Sites) != 1 || !sites.Sites[0].IsRoot ||
		!strings.Contains(sites.Notice, "只列了根站点") || !strings.Contains(sites.Notice, "粘贴站点 URL") {
		t.Fatalf("sites = %+v notice=%q, want root only + partial notice", sites.Sites, sites.Notice)
	}
}

// nextLink is followed to the end; past the cap the list
// reports Truncated instead of silently hiding sites.
func TestListSharePointSitesPaginationAndTruncation(t *testing.T) {
	a := newTestApp(t)
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/me/followedSites", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
	})
	mux.HandleFunc("/sites/root", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/sites", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "p2", "displayName": "第二页站", "webUrl": "https://contoso.sharepoint.com/sites/p2"},
			}})
			return
		}
		if r.URL.Query().Get("search") == "many" {
			value := make([]any, 0, sharePointSiteCap+1)
			for i := 0; i <= sharePointSiteCap; i++ {
				value = append(value, map[string]any{
					"id": "many-" + stringInt(i), "displayName": "站",
					"webUrl": "https://contoso.sharepoint.com/sites/x",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": value})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"value": []any{
				map[string]any{"id": "p1", "displayName": "第一页站", "webUrl": "https://contoso.sharepoint.com/sites/p1"},
			},
			"@odata.nextLink": srv.URL + "/sites?page=2",
		})
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	old := sharePointGraphBase
	sharePointGraphBase = srv.URL
	defer func() { sharePointGraphBase = old }()

	sites, err := a.ListSharePointSites(context.Background(), "tok", "")
	if err != nil || len(sites.Sites) != 2 || sites.Sites[1].ID != "p2" || sites.Truncated {
		t.Fatalf("paginated sites = %+v truncated=%v err=%v, want both pages", sites.Sites, sites.Truncated, err)
	}
	sites, err = a.ListSharePointSites(context.Background(), "tok", "many")
	if err != nil || len(sites.Sites) != sharePointSiteCap || !sites.Truncated {
		t.Fatalf("capped sites len=%d truncated=%v err=%v, want cap + truncated", len(sites.Sites), sites.Truncated, err)
	}
}

func stringInt(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestParseSharePointSiteURL(t *testing.T) {
	cases := []struct {
		raw      string
		host     string
		segments string
		baseLen  int
		errPart  string
	}{
		{"https://contoso.sharepoint.com/sites/proj", "contoso.sharepoint.com", "sites/proj", 2, ""},
		{"https://contoso.sharepoint.com/teams/team1/", "contoso.sharepoint.com", "teams/team1", 2, ""},
		{"https://contoso.sharepoint.com", "contoso.sharepoint.com", "", 0, ""},
		{"https://contoso.sharepoint.com/", "contoso.sharepoint.com", "", 0, ""},
		{"contoso.sharepoint.com/sites/proj", "contoso.sharepoint.com", "sites/proj", 2, ""},
		{"https://contoso-my.sharepoint.com/personal/u_contoso_com/Documents", "contoso-my.sharepoint.com", "personal/u_contoso_com/Documents", 2, ""},
		{"https://contoso.sharepoint.cn/sites/proj", "contoso.sharepoint.cn", "sites/proj", 2, ""},
		{"https://contoso.sharepoint.com/sites/proj/Shared%20Documents/Forms/AllItems.aspx", "contoso.sharepoint.com", "sites/proj/Shared Documents", 2, ""},
		{"https://contoso.sharepoint.com/:f:/r/sites/proj/Shared%20Documents", "contoso.sharepoint.com", "sites/proj/Shared Documents", 2, ""},
		{"https://contoso.sharepoint.com/sites/proj/_layouts/15/onedrive.aspx?id=%2Fsites%2Fproj%2FShared%20Documents", "contoso.sharepoint.com", "sites/proj/Shared Documents", 2, ""},
		// Teams/Outlook 分享链接（不透明 token）：明确报错，
		// 绝不静默回退根站点（2026-12-30 审计）。
		{"https://contoso.sharepoint.com/:f:/g/personal/u_contoso_com/Eabc123?e=xyz", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/:w:/s/proj/Eabc123?e=xyz", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/:f:/t/team1/Eabc123", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/:x:/g/sites/proj/Eabc123", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/:f:/r/", "", "", 0, "分享链接"},
		// 粘残/拼错的分享链接与双重编码：解析层明确报错，
		// 不许候选走查落到根站点（2026-12-31 审计）。
		{"https://contoso.sharepoint.com/:f/g/personal/u_contoso_com/Eabc123", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/f:/g/personal/u_contoso_com/Eabc123", "", "", 0, "分享链接"},
		{"https://contoso.sharepoint.com/%252Fsites%252Fproj", "", "", 0, "不像一个完整"},
		{"https://example.com/sites/proj", "", "", 0, "不是 SharePoint 地址"},
		{"https://contoso-admin.sharepoint.com/", "", "", 0, "管理中心"},
		{"https://contoso.sharepoint.com/sites", "", "", 0, "缺少站点名"},
		{"", "", "", 0, "不像一个完整"},
		{"ftp://contoso.sharepoint.com/sites/proj", "", "", 0, "不像一个完整"},
	}
	for _, tc := range cases {
		host, segments, baseLen, err := parseSharePointSiteURL(tc.raw)
		if tc.errPart != "" {
			if err == nil || !strings.Contains(err.Error(), tc.errPart) {
				t.Errorf("parse %q err = %v, want containing %q", tc.raw, err, tc.errPart)
			}
			continue
		}
		if err != nil || host != tc.host || strings.Join(segments, "/") != tc.segments || baseLen != tc.baseLen {
			t.Errorf("parse %q = %q %v base=%d err=%v, want %q %q base=%d",
				tc.raw, host, segments, baseLen, err, tc.host, tc.segments, tc.baseLen)
		}
	}
}

// resolveMock serves get-by-path for the URL forms the
// wizard accepts; unknown paths 404 like Graph does for a
// library/folder path that is not a site.
func resolveMock(t *testing.T) *graphPickerMock {
	t.Helper()
	m := &graphPickerMock{}
	site := func(w http.ResponseWriter, id, name, webURL string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "displayName": name, "webUrl": webURL})
	}
	drives := func(w http.ResponseWriter, libWebURL string) {
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
			map[string]any{"id": "lib1", "name": "Documents", "driveType": "documentLibrary", "webUrl": libWebURL},
			map[string]any{"id": "lib2", "name": "资料", "driveType": "documentLibrary", "webUrl": libWebURL + "-2"},
		}})
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.paths = append(m.paths, r.URL.Path)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/sites/contoso.sharepoint.com:/sites/proj":
			site(w, "proj1", "项目站", "https://contoso.sharepoint.com/sites/proj")
		case "/sites/contoso.sharepoint.com:/teams/team1":
			site(w, "team1", "团队站", "https://contoso.sharepoint.com/teams/team1")
		case "/sites/contoso.sharepoint.com:/sites/proj/sub":
			site(w, "sub1", "子站点", "https://contoso.sharepoint.com/sites/proj/sub")
		case "/sites/contoso.sharepoint.com:/sites/private":
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "accessDenied", "message": "raw english"}})
		case "/sites/root":
			site(w, "root1", "根站点", "https://contoso.sharepoint.com")
		case "/sites/proj1/drives", "/sites/sub1/drives":
			drives(w, "https://contoso.sharepoint.com/sites/proj/Shared Documents")
		case "/sites/root1/drives":
			drives(w, "https://contoso.sharepoint.com/Shared Documents")
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "itemNotFound", "message": "raw english"}})
		}
	}))
	t.Cleanup(m.srv.Close)
	old := sharePointGraphBase
	sharePointGraphBase = m.srv.URL
	t.Cleanup(func() { sharePointGraphBase = old })
	return m
}

func TestResolveSharePointSite(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	resolveMock(t)

	cases := []struct {
		url     string
		siteID  string
		driveID string
		isRoot  bool
	}{
		{"https://contoso.sharepoint.com/sites/proj", "proj1", "", false},
		{"https://contoso.sharepoint.com/teams/team1", "team1", "", false},
		{"https://contoso.sharepoint.com", "root1", "", true},
		{"https://contoso.sharepoint.com/", "root1", "", true},
		// Document-library URL: falls back to the site and
		// locates the library drive.
		{"https://contoso.sharepoint.com/sites/proj/Shared%20Documents/Forms/AllItems.aspx", "proj1", "lib1", false},
		{"https://contoso.sharepoint.com/sites/proj/Documents", "proj1", "lib1", false},
		{"https://contoso.sharepoint.com/sites/proj/Shared%20Documents/子文件夹", "proj1", "lib1", false},
		// Subsite library URL resolves the subsite, not the parent.
		{"https://contoso.sharepoint.com/sites/proj/sub/Shared%20Documents", "sub1", "lib1", false},
		// Root-site library URL.
		{"https://contoso.sharepoint.com/Shared%20Documents/Forms/AllItems.aspx", "root1", "lib1", true},
		// Sharing link + ?id= deep link.
		{"https://contoso.sharepoint.com/:f:/r/sites/proj/Shared%20Documents", "proj1", "lib1", false},
		{"https://contoso.sharepoint.com/sites/proj/_layouts/15/onedrive.aspx?id=%2Fsites%2Fproj%2FShared%20Documents", "proj1", "lib1", false},
	}
	for _, tc := range cases {
		got, err := a.ResolveSharePointSite(ctx, "tok", tc.url)
		if err != nil {
			t.Errorf("resolve %q: %v", tc.url, err)
			continue
		}
		if got.Site.ID != tc.siteID || got.DriveID != tc.driveID || got.Site.IsRoot != tc.isRoot {
			t.Errorf("resolve %q = %+v, want site=%s drive=%s root=%v", tc.url, got, tc.siteID, tc.driveID, tc.isRoot)
		}
	}
}

func TestResolveSharePointSiteErrors(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	m := resolveMock(t)

	cases := []struct{ url, want string }{
		{"https://example.com/sites/proj", "不是 SharePoint 地址"},
		{"https://contoso.sharepoint.com/sites", "缺少站点名"},
		{"", "不像一个完整"},
		{"https://contoso.sharepoint.com/sites/nope", "找不到这个站点"},
		{"https://contoso.sharepoint.com/sites/private", "没有这个站点的访问权限"},
		// Another tenant's root must not resolve to this
		// tenant's root via the /sites/root alias.
		{"https://other.sharepoint.com/", "找不到这个站点"},
		// 分享链接不回退根站点：报错说清请粘贴站点/文档库
		// 地址（2026-12-30 审计，旧行为一路下一步加错盘）。
		{"https://contoso.sharepoint.com/:f:/g/personal/u_contoso_com/Eabc123?e=xyz", "分享链接"},
		{"https://contoso.sharepoint.com/:w:/s/proj/Eabc123?e=xyz", "分享链接"},
		// 畸形路径不回退根站点：/foo/bar 不是站点也不是根
		// 站点文档库，明确报找不到（旧行为静默打开根站点）。
		{"https://contoso.sharepoint.com/foo/bar", "找不到这个站点"},
		{"https://contoso.sharepoint.com/foo", "找不到这个站点"},
		{"https://contoso.sharepoint.com/:f/g/personal/u_contoso_com/Eabc123", "分享链接"},
		{"https://contoso.sharepoint.com/%252Fsites%252Fproj", "不像一个完整"},
	}
	for _, tc := range cases {
		_, err := a.ResolveSharePointSite(ctx, "tok", tc.url)
		if err == nil || !strings.Contains(err.Error(), tc.want) ||
			strings.Contains(err.Error(), "raw english") {
			t.Errorf("resolve %q err = %v, want human %q without raw Graph text", tc.url, err, tc.want)
		}
	}
	// 403 stops at the site: no fallback that lands the user
	// on a parent/root site they did not paste.
	m.mu.Lock()
	joined := strings.Join(m.paths, "\n")
	m.mu.Unlock()
	if strings.Contains(joined, "/sites/contoso.sharepoint.com:/sites/private/") {
		t.Errorf("private resolve walked past the site path:\n%s", joined)
	}
	if _, err := a.ResolveSharePointSite(ctx, "", "https://contoso.sharepoint.com/sites/proj"); err == nil ||
		!strings.Contains(err.Error(), "授权") {
		t.Errorf("empty token err = %v, want 授权 wording", err)
	}
	// 分享链接在解析层就拦下：一次 Graph 都不打，更不会
	// 走到根站点候选。
	m.mu.Lock()
	m.paths = nil
	m.mu.Unlock()
	if _, err := a.ResolveSharePointSite(ctx, "tok",
		"https://contoso.sharepoint.com/:f:/g/personal/u_contoso_com/Eabc123?e=xyz"); err == nil ||
		!strings.Contains(err.Error(), "分享链接") ||
		!strings.Contains(err.Error(), "站点或文档库") {
		t.Errorf("sharing link err = %v, want 分享链接 guidance", err)
	}
	m.mu.Lock()
	paths := append([]string(nil), m.paths...)
	m.mu.Unlock()
	if len(paths) != 0 {
		t.Errorf("sharing link reached Graph (root fallback risk): %v", paths)
	}
}

func TestTokenScopes(t *testing.T) {
	// header.payload.sig with scp claim; only scope names out.
	payload := "eyJzY3AiOiJGaWxlcy5SZWFkV3JpdGUuQWxsIFNpdGVzLlJlYWQuQWxsIn0"
	scopes := tokenScopes("h." + payload + ".s")
	if !hasSitesScope(scopes) || len(scopes) != 2 {
		t.Errorf("scopes = %v, want Files+Sites", scopes)
	}
	if tokenScopes("opaque") != nil {
		t.Error("opaque token must yield nil scopes")
	}
}

func TestValidateSharePointDriveBelongsToSite(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	resolveMock(t) // /sites/proj1/drives → lib1, lib2

	base := AddMountInput{
		Provider:    domain.ProviderSharePoint,
		AccessToken: "tok",
		Extra:       map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &base); err != nil {
		t.Errorf("matching drive rejected: %v", err)
	}
	// 竞态错配：drive 不在这个站点下面，保存前明确拒绝。
	mismatch := base
	mismatch.Extra = map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "other-site-lib"}
	err := a.validateSharePointDriveBelongsToSite(ctx, &mismatch)
	if err == nil || !strings.Contains(err.Error(), "对不上") || strings.Contains(err.Error(), "other-site-lib") {
		t.Errorf("mismatch err = %v, want human 对不上 without internal id", err)
	}
	// 没 token / 没 site 记录时无从校验，不拦（向导一致性
	// 守卫 + 根探针仍在）。
	noToken := base
	noToken.AccessToken = ""
	noToken.Extra = map[string]string{"site_id": "proj1", "drive_id": "other-site-lib"}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &noToken); err != nil {
		t.Errorf("no-token should skip validation: %v", err)
	}
}

// validateMock serves drives by bearer token: "old" is an
// expired access token (401), "new"/"tok" list lib1+lib2,
// "limited" is rate-limited (429). The token endpoint
// redeems rt-old → new/rt-new and rejects anything else.
func validateMock(t *testing.T) {
	t.Helper()
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer old":
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "InvalidAuthenticationToken", "message": "raw english"}})
		case "Bearer limited":
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "tooManyRequests", "message": "raw english"}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "lib1", "name": "Documents", "driveType": "documentLibrary", "webUrl": "https://contoso.sharepoint.com/sites/proj/Shared Documents"},
				map[string]any{"id": "lib2", "name": "资料", "driveType": "documentLibrary", "webUrl": "https://contoso.sharepoint.com/sites/proj/资料"},
			}})
		}
	}))
	t.Cleanup(graph.Close)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if r.Form.Get("refresh_token") != "rt-old" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new", "refresh_token": "rt-new", "expires_in": 3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)
	oldBase, oldTokenURL := sharePointGraphBase, sharePointRefreshTokenURL
	sharePointGraphBase, sharePointRefreshTokenURL = graph.URL, tokenSrv.URL
	t.Cleanup(func() { sharePointGraphBase, sharePointRefreshTokenURL = oldBase, oldTokenURL })
}

// AT 过期 + RT 有效是向导久停的最常见情形：校验必须先用
// RT 换新 AT 再校验，错配照样拦下，轮换的 RT 回填输入
// 供保存落盘；匹配的库正常放行（不误拒）。
func TestValidateSharePointExpiredAccessTokenRefreshes(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	validateMock(t)

	mismatch := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "other-site-lib"},
	}
	err := a.validateSharePointDriveBelongsToSite(ctx, &mismatch)
	if err == nil || !strings.Contains(err.Error(), "对不上") {
		t.Errorf("expired-AT mismatch err = %v, want 对不上 rejection after refresh", err)
	}
	if mismatch.AccessToken != "new" || mismatch.RefreshToken != "rt-new" {
		t.Errorf("tokens not written back: AT=%q RT=%q, want new/rt-new", mismatch.AccessToken, mismatch.RefreshToken)
	}

	match := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &match); err != nil {
		t.Errorf("expired-AT matching drive rejected after refresh: %v", err)
	}

	// 只粘 RT（无 AT）：同样先换 AT 再校验。
	rtOnly := AddMountInput{
		Provider: domain.ProviderSharePoint, RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "drive_id": "other-site-lib"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &rtOnly); err == nil ||
		!strings.Contains(err.Error(), "对不上") {
		t.Errorf("RT-only mismatch err = %v, want 对不上 rejection", err)
	}
}

// 校验跑不起来时 fail-closed：无 RT 的过期 AT、限流、RT
// 本身失效都拒绝保存并人话分因，不再放行探针。
func TestValidateSharePointFailClosed(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	validateMock(t)

	expired := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old",
		Extra: map[string]string{"site_id": "proj1", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &expired); err == nil ||
		!strings.Contains(err.Error(), "授权已过期") || !strings.Contains(err.Error(), "没有保存") {
		t.Errorf("expired no-RT err = %v, want 授权已过期 + 没有保存", err)
	}

	limited := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "limited",
		Extra: map[string]string{"site_id": "proj1", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &limited); err == nil ||
		!strings.Contains(err.Error(), "限流") || !strings.Contains(err.Error(), "没有保存") {
		t.Errorf("429 err = %v, want 限流 + 没有保存", err)
	}

	deadRT := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", RefreshToken: "rt-dead",
		Extra: map[string]string{"site_id": "proj1", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &deadRT); err == nil ||
		!strings.Contains(err.Error(), "Refresh Token") || strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("dead RT err = %v, want human Refresh Token wording, no raw code", err)
	}
}

// 校验走每盘代理：图接口直连只会 401，代理入口才给列表。
// 设了每盘代理的用户校验必须经代理生效，不静默跳过。
func TestValidateSharePointUsesMountProxy(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	validateMock(t)
	// 非回环目标：回环地址按设计绕过代理，代理永远看不到
	// 请求。代理入口直接应答列表，目标主机不会被真拨号。
	sharePointGraphBase = "http://graph.example.test"

	var mu sync.Mutex
	var proxied []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.URL.String())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
			map[string]any{"id": "lib1", "name": "Documents", "driveType": "documentLibrary", "webUrl": "https://contoso.sharepoint.com/sites/proj/Shared Documents"},
		}})
	}))
	t.Cleanup(proxySrv.Close)
	proxyAddr := strings.TrimPrefix(proxySrv.URL, "http://")
	entry, err := a.SaveProxy(ProxyEntry{Name: "校验代理", Type: "http", Addr: proxyAddr})
	if err != nil {
		t.Fatalf("SaveProxy: %v", err)
	}

	in := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", ProxyRef: entry.ID,
		Extra: map[string]string{"site_id": "proj1", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &in); err != nil {
		t.Errorf("validation through mount proxy rejected: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(proxied) == 0 || !strings.Contains(proxied[0], "/sites/proj1/drives") {
		t.Errorf("proxy saw %v, want the drives list request through the mount proxy", proxied)
	}
}
