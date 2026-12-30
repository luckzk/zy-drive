// SPDX-License-Identifier: MPL-2.0
package onedrive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// SharePoint is the same driver bound to one document
// library: every drive-scoped call must hang off
// /drives/{driveId}, never /me/drive (that is the account's
// personal drive — listing or quota from there would show
// the wrong files/numbers under the library's name).

func TestDrivePrefixFor(t *testing.T) {
	if got := drivePrefixFor(domain.ProviderOneDrive, ""); got != "/me/drive" {
		t.Errorf("onedrive prefix = %q, want /me/drive", got)
	}
	if got := drivePrefixFor(domain.ProviderSharePoint, "b!abc"); got != "/drives/b%21abc" {
		t.Errorf("sharepoint prefix = %q, want /drives/b%%21abc", got)
	}
}

func TestDisplayPathOfBothDrives(t *testing.T) {
	mk := func(parentPath, name string) driveItem {
		it := driveItem{Name: name}
		it.ParentReference = &struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		}{ID: "p1", Path: parentPath}
		return it
	}
	cases := []struct {
		parentPath, name, want string
	}{
		{"/drive/root:", "a.txt", "a.txt"},
		{"/drive/root:/Photos", "a.txt", "Photos/a.txt"},
		{"/drives/b!xyz/root:", "a.txt", "a.txt"},
		{"/drives/b!xyz/root:/项目/文档", "a.txt", "项目/文档/a.txt"},
	}
	for _, c := range cases {
		if got := displayPathOf(mk(c.parentPath, c.name)); got != c.want {
			t.Errorf("displayPathOf(%q, %q) = %q, want %q", c.parentPath, c.name, got, c.want)
		}
	}
	// The library root itself: name is the library name, the
	// root facet is what marks it — display path is "".
	root := driveItem{Name: "Documents"}
	root.Root = &struct{}{}
	if got := displayPathOf(root); got != "" {
		t.Errorf("displayPathOf(root) = %q, want \"\"", got)
	}
}

func TestSharePointRequiresDriveID(t *testing.T) {
	_, err := New(storage.Config{
		Kind:  domain.ProviderSharePoint,
		Token: "tok",
		Extra: map[string]string{},
	})
	if err == nil || !strings.Contains(err.Error(), "文档库") {
		t.Fatalf("sharepoint without drive_id: err = %v, want plain-language 文档库 error", err)
	}
}

// sharePointMock records request paths and serves the
// minimal Graph shapes List/Quota/Search/Delta need.
type sharePointMock struct {
	mu    sync.Mutex
	paths []string
	srv   *httptest.Server
}

func newSharePointMock(t *testing.T) *sharePointMock {
	t.Helper()
	m := &sharePointMock{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.paths = append(m.paths, r.Method+" "+r.URL.Path)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/drives/lib1" && r.URL.Query().Get("$select") != "":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "lib1",
				"quota": map[string]any{"used": 111, "total": 222, "remaining": 111, "state": "normal"},
			})
		case strings.HasSuffix(r.URL.Path, "/children"):
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{
					"id": "f1", "name": "a.txt", "size": 3,
					"file":            map[string]any{"mimeType": "text/plain"},
					"parentReference": map[string]any{"id": "root", "path": "/drives/lib1/root:"},
				},
			}})
		case strings.Contains(r.URL.Path, "/root/search"):
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{
				map[string]any{
					"id": "f2", "name": "b.txt", "size": 4,
					"file":            map[string]any{"mimeType": "text/plain"},
					"parentReference": map[string]any{"id": "d1", "path": "/drives/lib1/root:/项目"},
				},
			}})
		case strings.HasSuffix(r.URL.Path, "/root/delta"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"@odata.deltaLink": m.srv.URL + "/drives/lib1/root/delta?token=next",
			})
		case strings.HasSuffix(r.URL.Path, "/createLink"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"link":               map[string]any{"webUrl": "https://contoso.sharepoint.com/:t:/s/proj/abc?e=xyz"},
				"expirationDateTime": "2027-01-15T00:00:00Z",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "itemNotFound", "message": "nope"},
			})
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *sharePointMock) provider(t *testing.T) *Provider {
	t.Helper()
	p, err := New(storage.Config{
		Kind:  domain.ProviderSharePoint,
		Token: "tok",
		Extra: map[string]string{"drive_id": "lib1", "api_base": m.srv.URL},
	})
	if err != nil {
		t.Fatalf("New sharepoint: %v", err)
	}
	return p.(*Provider)
}

func (m *sharePointMock) assertNoPersonalDrive(t *testing.T) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.paths {
		if strings.Contains(p, "/me/drive") {
			t.Errorf("sharepoint call went to the personal drive: %s (all: %v)", p, m.paths)
		}
	}
}

func TestSharePointListQuotaSearchDeltaPaths(t *testing.T) {
	m := newSharePointMock(t)
	p := m.provider(t)
	ctx := context.Background()

	nodes, err := p.List(ctx, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Ref != "a.txt" {
		t.Fatalf("List nodes = %+v, want [a.txt]", nodes)
	}

	used, total, err := p.Quota(ctx)
	if err != nil {
		t.Fatalf("Quota: %v", err)
	}
	if used != 111 || total != 222 {
		t.Fatalf("Quota = %d/%d, want the library's 111/222", used, total)
	}
	if rem, state, err := p.QuotaRemaining(ctx); err != nil || rem != 111 || state != "normal" {
		t.Fatalf("QuotaRemaining = %d %q %v, want 111 normal", rem, state, err)
	}

	found, err := p.Search(ctx, "b")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(found) != 1 || found[0].Ref != "项目/b.txt" {
		t.Fatalf("Search nodes = %+v, want ref 项目/b.txt (no drive id in path)", found)
	}

	// Delta bootstrap: token=latest on the library root,
	// cursor is the returned deltaLink verbatim.
	_, cursor, err := p.Delta(ctx, "")
	if err != nil {
		t.Fatalf("Delta: %v", err)
	}
	if !strings.Contains(cursor, "/drives/lib1/root/delta") {
		t.Fatalf("delta cursor = %q, want a library deltaLink", cursor)
	}

	m.assertNoPersonalDrive(t)
	m.mu.Lock()
	joined := strings.Join(m.paths, "\n")
	m.mu.Unlock()
	for _, want := range []string{
		"GET /drives/lib1/items/root/children",
		"GET /drives/lib1",
		"GET /drives/lib1/root/search(q='b')",
		"GET /drives/lib1/root/delta",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing call %q in:\n%s", want, joined)
		}
	}
}

// TestSharePointCapsDifferOnlyInTrash pins the one honest
// capability difference: Graph v1.0 has no recycle-bin
// surface for a document library (restore is OneDrive
// Personal only), so SharePoint reports no trash list
// while delete still lands in the site recycle bin.
// Share / revoke / image host stay on — they are
// policy-gated at runtime, not absent.
func TestSharePointCapsDifferOnlyInTrash(t *testing.T) {
	m := newSharePointMock(t)
	sp := m.provider(t).Caps()
	od, err := New(storage.Config{Kind: domain.ProviderOneDrive, Token: "tok", Extra: map[string]string{}})
	if err != nil {
		t.Fatalf("New onedrive: %v", err)
	}
	want := od.Caps()
	want.SupportsTrashList = false
	if !reflect.DeepEqual(sp, want) {
		t.Errorf("sharepoint caps %+v != onedrive caps minus trash %+v", sp, want)
	}
	if !sp.SupportsFileProvider || !sp.SupportsDelta || !sp.DeleteToTrash {
		t.Errorf("sharepoint caps missing FP/delta/delete-to-trash: %+v", sp)
	}
	if !sp.SupportsShare || !sp.SupportsRevokeShare || !sp.SupportsImageHost {
		t.Errorf("sharepoint share/revoke/image-host must stay on (policy-gated, not absent): %+v", sp)
	}
}

// TestSharePointTrashRefusedPlainly: every trash operation
// refuses before any Graph call, in plain language naming
// the SharePoint web recycle bin as the way out — the
// personal-only endpoints must never be aimed at a
// document library.
func TestSharePointTrashRefusedPlainly(t *testing.T) {
	m := newSharePointMock(t)
	p := m.provider(t)
	ctx := context.Background()
	if _, err := p.ListTrash(ctx); err == nil || !strings.Contains(err.Error(), "站点回收站") {
		t.Errorf("ListTrash err = %v, want plain 站点回收站 refusal", err)
	}
	if _, err := p.RestoreTrash(ctx, "f1"); err == nil || !strings.Contains(err.Error(), "站点回收站") {
		t.Errorf("RestoreTrash err = %v, want plain 站点回收站 refusal", err)
	}
	if err := p.DeleteTrashForever(ctx, "f1"); err == nil || !strings.Contains(err.Error(), "站点回收站") {
		t.Errorf("DeleteTrashForever err = %v, want plain 站点回收站 refusal", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.paths) != 0 {
		t.Errorf("trash refusal still called Graph: %v", m.paths)
	}
}

// TestSharePointShareExpiryPassedThrough: a tenant Anyone
// -link expiry policy surfaces as expirationDateTime on
// the createLink permission; Share must pass it through
// instead of reporting a permanent link.
func TestSharePointShareExpiryPassedThrough(t *testing.T) {
	m := newSharePointMock(t)
	p := m.provider(t)
	ctx := context.Background()
	if _, err := p.List(ctx, ""); err != nil {
		t.Fatalf("List: %v", err)
	}
	info, err := p.Share(ctx, "a.txt")
	if err != nil {
		t.Fatalf("Share: %v", err)
	}
	if info.ExpiresAt.Format("2006-01-02") != "2027-01-15" {
		t.Errorf("Share ExpiresAt = %v, want the tenant-policy expiry 2027-01-15", info.ExpiresAt)
	}
	m.assertNoPersonalDrive(t)
}
