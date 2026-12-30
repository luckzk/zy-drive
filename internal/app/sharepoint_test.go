// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	for _, want := range []string{"Files.ReadWrite.All", "Sites.ReadWrite.All", "offline_access"} {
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
		case "/sites":
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{"id": "site2", "displayName": "搜索站", "webUrl": "https://contoso.sharepoint.com/sites/search"},
			}})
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

	sites, err := a.ListSharePointSites(ctx, "tok-1", "")
	if err != nil {
		t.Fatalf("ListSharePointSites followed: %v", err)
	}
	if len(sites.Sites) != 1 || sites.Sites[0].DisplayName != "项目站" || sites.Sites[0].ID != "site1" {
		t.Fatalf("followed sites = %+v", sites.Sites)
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
	for _, want := range []string{"/me/followedSites", "/sites?search=", "/sites/site1/drives"} {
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
	if !strings.Contains(err.Error(), "管理员") || strings.Contains(err.Error(), "raw english") {
		t.Errorf("403 err = %q, want human admin-consent wording without raw Graph text", err)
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
