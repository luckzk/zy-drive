// SPDX-License-Identifier: MPL-2.0
package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/transfer"
)

// --- mock HTTP backends (no real accounts, no real network) ---

// mockDropboxServer speaks just enough Dropbox API v2 for the probe:
// list_folder on the root, plus the OAuth token endpoint used when
// only a refresh token is given. failList makes the probe return 401.
func mockDropboxServer(failList bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-access", "token_type": "bearer", "expires_in": 14400,
			})
		case "/2/files/list_folder":
			if failList {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error_summary": "invalid_access_token/"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entries": []map[string]any{
					{".tag": "folder", "name": "照片", "path_display": "/照片", "path_lower": "/照片", "id": "id:photos"},
					{".tag": "file", "name": "a.txt", "path_display": "/a.txt", "path_lower": "/a.txt", "id": "id:a", "size": 3, "server_modified": "2026-11-24T00:00:00Z"},
				},
				"cursor": "cur-1", "has_more": false,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// mockDriveServer speaks just enough Drive v3 for the probe: the root
// list query "'root' in parents". Any other files query is empty.
func mockDriveServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/drive/v3/files" && r.Method == http.MethodGet {
			q := r.URL.Query().Get("q")
			files := []map[string]any{}
			if strings.Contains(q, "'root' in parents") {
				files = []map[string]any{
					{"id": "id-1", "name": "报告.txt", "mimeType": "text/plain", "size": "5", "modifiedTime": "2026-11-24T00:00:00Z"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"files": files})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

// mockDrimeServer speaks just enough Drime API v1 for the probe:
// GET /drive/file-entries on the root. failList answers 401.
func mockDrimeServer(failList bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/drive/file-entries" && r.Method == http.MethodGet {
			if failList || r.Header.Get("Authorization") != "Bearer test-token" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Unauthenticated."})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": 1001, "name": "照片", "type": "folder", "hash": "hash-1001", "file_size": 0, "parent_id": nil, "workspace_id": 0, "created_at": "2026-11-25T00:00:00.000000Z", "updated_at": "2026-11-25T00:00:00.000000Z"},
					{"id": 1002, "name": "a.txt", "type": "file", "hash": "hash-1002", "file_size": 3, "mime": "text/plain", "parent_id": nil, "workspace_id": 0, "created_at": "2026-11-25T00:00:00.000000Z", "updated_at": "2026-11-25T00:00:00.000000Z"},
				},
				"current_page": 1, "last_page": 1, "total": 2,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func TestAddDrimeMountMockRoundTrip(t *testing.T) {
	srv := mockDrimeServer(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	// Personal access token (the recommended Drime auth): no OAuth,
	// no refresh, never expires.
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "我的 Drime", Provider: domain.ProviderDrime,
		Group: "个人", AccessToken: "test-token", APIBase: srv.URL + "/api/v1",
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(drime): %v", err)
	}
	if m.RootRef != "" {
		t.Fatalf("drime root: RootRef=%q, want \"\"", m.RootRef)
	}
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse drime: %v, %d nodes", err, len(nodes))
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].Group != "个人" {
		t.Fatalf("drime mount after restart: %+v", mounts)
	}
	nodes, err = a2.Browse(ctx, mounts[0].ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse drime after restart: %v, %d nodes", err, len(nodes))
	}
	// A bad token must fail the probe and save nothing.
	a3 := newTestApp(t)
	if _, err := a3.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "坏 Drime", Provider: domain.ProviderDrime,
		AccessToken: "wrong-token", APIBase: srv.URL + "/api/v1",
	}); err == nil {
		t.Fatalf("AddMountWithCredentials(drime, bad token): want an error")
	}
	if mounts := a3.ListMounts(); len(mounts) != 0 {
		t.Fatalf("failed drime probe saved %d mount(s)", len(mounts))
	}
}

// mockGraphServer speaks just enough Microsoft Graph v1.0 for the
// probe: GET /me/drive/items/root/children on the root. failList
// answers 401 (bad token).
func mockGraphServer(failList bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/me/drive/items/root/children" && r.Method == http.MethodGet {
			if failList || r.Header.Get("Authorization") != "Bearer test-token" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "InvalidAuthenticationToken", "message": "Access token is empty or invalid."}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{"id": "id-photos", "name": "照片", "folder": map[string]any{"childCount": 0}, "parentReference": map[string]any{"id": "root", "path": "/drive/root:"}, "lastModifiedDateTime": "2026-11-25T00:00:00Z"},
					{"id": "id-a", "name": "a.txt", "size": 3, "file": map[string]any{"mimeType": "text/plain", "hashes": map[string]any{"sha1Hash": "a9993e364706816aba3e25717850c26c9cd0d89d"}}, "parentReference": map[string]any{"id": "root", "path": "/drive/root:"}, "lastModifiedDateTime": "2026-11-25T00:00:00Z"},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func TestAddOneDriveMountMockRoundTrip(t *testing.T) {
	srv := mockGraphServer(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	// Access token pasted directly (or exchanged from an OAuth code):
	// no refresh token here, the probe just lists the root.
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive,
		Group: "个人", AccessToken: "test-token", APIBase: srv.URL,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(onedrive): %v", err)
	}
	if m.RootRef != "" {
		t.Fatalf("onedrive root: RootRef=%q, want \"\"", m.RootRef)
	}
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse onedrive: %v, %d nodes", err, len(nodes))
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].Group != "个人" {
		t.Fatalf("onedrive mount after restart: %+v", mounts)
	}
	nodes, err = a2.Browse(ctx, mounts[0].ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse onedrive after restart: %v, %d nodes", err, len(nodes))
	}
	// A bad token must fail the probe and save nothing.
	a3 := newTestApp(t)
	if _, err := a3.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "坏 OneDrive", Provider: domain.ProviderOneDrive,
		AccessToken: "wrong-token", APIBase: srv.URL,
	}); err == nil {
		t.Fatalf("AddMountWithCredentials(onedrive, bad token): want an error")
	}
	if mounts := a3.ListMounts(); len(mounts) != 0 {
		t.Fatalf("failed onedrive probe saved %d mount(s)", len(mounts))
	}
}

// mockS3Server speaks just enough S3 ListObjectsV2 for the probe.
// failList answers 403 InvalidAccessKeyId instead.
func mockS3Server(failList bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("list-type") != "2" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if failList {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidAccessKeyId</Code><Message>The AWS Access Key Id you provided does not exist in our records.</Message></Error>`))
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>test-bucket</Name><Prefix></Prefix><KeyCount>2</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated><Contents><Key>hello.txt</Key><LastModified>2026-11-24T00:00:00Z</LastModified><ETag>"abc"</ETag><Size>5</Size><StorageClass>STANDARD</StorageClass></Contents><CommonPrefixes><Prefix>photos/</Prefix></CommonPrefixes></ListBucketResult>`))
	}))
}

// reopenApp builds a fresh App over the same DB file, with an equal
// (re-derived) secrets store — the closest a test gets to a restart.
func reopenApp(t *testing.T, dbPath string) *App {
	t.Helper()
	db, err := cache.Open(dbPath)
	if err != nil {
		t.Fatalf("cache.Open (reopen): %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a := New(db, storage.Default(), transfer.NewQueue(db))
	a.SetSecrets(testSecretsStore(t))
	if err := a.LoadMounts(); err != nil {
		t.Fatalf("LoadMounts: %v", err)
	}
	return a
}

func TestAddLocalMountRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "照片"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地照片", Provider: domain.ProviderLocal,
		Group: "工作", LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	if m.RootRef != dir || m.Group != "工作" {
		t.Fatalf("mount fields: %+v", m)
	}
	// Real end-to-end browse through the app layer.
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("Browse root: got %d nodes, want 2 (%v)", len(nodes), nodes)
	}
	// "Restart": a fresh App over the same DB still sees the mount,
	// its group, and its real files — no re-adding.
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].DisplayName != "本地照片" || mounts[0].Group != "工作" {
		t.Fatalf("mounts after restart: %+v", mounts)
	}
	nodes, err = a2.Browse(ctx, mounts[0].ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse after restart: %v, %d nodes", err, len(nodes))
	}
}

func TestAddMountProbeFailureNotSaved(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	// Local: a path that does not exist.
	if _, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "不存在", Provider: domain.ProviderLocal,
		LocalPath: filepath.Join(t.TempDir(), "no-such-dir"),
	}); err == nil {
		t.Fatalf("nonexistent local path must fail the probe")
	}
	// Dropbox: 401 from the mock API.
	srv := mockDropboxServer(true)
	defer srv.Close()
	if _, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "坏 Dropbox", Provider: domain.ProviderDropbox,
		AccessToken: "bad-token", APIBase: srv.URL,
	}); err == nil || !strings.Contains(err.Error(), "授权失败") {
		t.Fatalf("bad Dropbox token must fail with a plain-language auth error, got %v", err)
	}
	// S3: 403 InvalidAccessKeyId from the mock.
	s3srv := mockS3Server(true)
	defer s3srv.Close()
	if _, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "坏 S3", Provider: domain.ProviderS3,
		Endpoint: s3srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "bad", SecretKey: "bad", PathStyle: true,
	}); err == nil || !strings.Contains(err.Error(), "S3 拒绝访问") {
		t.Fatalf("bad S3 keys must fail with a plain-language error, got %v", err)
	}
	// Nothing was persisted by any failed probe.
	if got := a.ListMounts(); len(got) != 0 {
		t.Fatalf("failed probes must not save mounts, got %+v", got)
	}
	if persisted, err := a.DB.ListMounts(); err != nil || len(persisted) != 0 {
		t.Fatalf("DB must hold no mounts after failed probes: %v %+v", err, persisted)
	}
}

// TestAddMountSkipProbeSavesUnverified (C, one-page form): saving
// without a probe stores the mount with Verified=false, and a
// later TestMount flips it to true. The probe-gated path still
// refuses a bad config — SkipProbe only skips the probe, never
// the validation.
func TestAddMountSkipProbeSavesUnverified(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "先存后测", Provider: domain.ProviderLocal,
		LocalPath: dir, SkipProbe: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(skipProbe): %v", err)
	}
	if m.Verified {
		t.Fatalf("skip-probe mount must be Verified=false, got %+v", m)
	}
	// Persisted as unverified too (a restart must not "heal" it).
	persisted, err := a.DB.ListMounts()
	if err != nil || len(persisted) != 1 || persisted[0].Mount.Verified {
		t.Fatalf("DB must hold one unverified mount: %v %+v", err, persisted)
	}
	// Re-test from Settings: the path exists, so it passes and the
	// mount becomes verified.
	updated, err := a.TestMount(ctx, m.ID)
	if err != nil {
		t.Fatalf("TestMount: %v", err)
	}
	if !updated.Verified {
		t.Fatalf("TestMount must mark the mount verified, got %+v", updated)
	}
	// A failed re-test changes nothing: the mount stays verified
	// from the pass above (TestMount never un-verifies on failure;
	// it only reports the error).
	if _, err := a.TestMount(ctx, "mnt-does-not-exist"); err == nil {
		t.Fatalf("TestMount on an unknown mount must fail")
	}
}

// TestTestMountConfigProbesWithoutSaving (C): the one-page form's
// "测试连接" validates + probes and persists nothing, good or bad.
func TestTestMountConfigProbesWithoutSaving(t *testing.T) {
	dir := t.TempDir()
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.TestMountConfig(ctx, AddMountInput{
		DisplayName: "本地", Provider: domain.ProviderLocal, LocalPath: dir,
	}); err != nil {
		t.Fatalf("TestMountConfig(existing dir): %v", err)
	}
	if err := a.TestMountConfig(ctx, AddMountInput{
		DisplayName: "不存在", Provider: domain.ProviderLocal,
		LocalPath: filepath.Join(t.TempDir(), "no-such-dir"),
	}); err == nil {
		t.Fatalf("TestMountConfig(missing dir) must fail")
	}
	if got := a.ListMounts(); len(got) != 0 {
		t.Fatalf("TestMountConfig must not save anything, got %+v", got)
	}
}

func TestAddDropboxMountMockRoundTrip(t *testing.T) {
	srv := mockDropboxServer(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	// Refresh-token-only: the probe must refresh against the mock
	// token endpoint before listing.
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "我的 Dropbox", Provider: domain.ProviderDropbox,
		Group: "个人", RefreshToken: "rt-1", ClientID: "cid-1",
		ClientSecret: "csec-1", TokenURL: srv.URL + "/oauth2/token",
		APIBase: srv.URL,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(dropbox): %v", err)
	}
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse dropbox: %v, %d nodes", err, len(nodes))
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].Group != "个人" {
		t.Fatalf("dropbox mount after restart: %+v", mounts)
	}
	nodes, err = a2.Browse(ctx, mounts[0].ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse dropbox after restart: %v, %d nodes", err, len(nodes))
	}
}

func TestAddDriveMountMockRoundTrip(t *testing.T) {
	srv := mockDriveServer()
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "工作 Drive", Provider: domain.ProviderDrive,
		AccessToken: "test-token", APIBase: srv.URL,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(drive): %v", err)
	}
	_ = srv
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 1 || nodes[0].Name != "报告.txt" {
		t.Fatalf("Browse drive: %v, %+v", err, nodes)
	}
	a2 := reopenApp(t, dbPath)
	if mounts := a2.ListMounts(); len(mounts) != 1 {
		t.Fatalf("drive mount after restart: %+v", mounts)
	}
}

func TestAddS3MountMockRoundTrip(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	// S3 root is the provider root (""): the bucket lives in the
	// driver config, never in RootRef — RootRef "test-bucket" used
	// to make Browse list a "test-bucket" folder inside the bucket.
	if m.RootRef != "" || m.RootLabel != "test-bucket" {
		t.Fatalf("s3 root: RootRef=%q RootLabel=%q, want \"\" / \"test-bucket\"", m.RootRef, m.RootLabel)
	}
	nodes, err := a.Browse(ctx, m.ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse s3: %v, %+v", err, nodes)
	}
	a2 := reopenApp(t, dbPath)
	if mounts := a2.ListMounts(); len(mounts) != 1 {
		t.Fatalf("s3 mount after restart: %+v", mounts)
	}
}

// TestS3RootRefWithPrefix keeps the prefix out of RootRef too: the
// driver already scopes every key by its own prefix.
func TestS3RootRefWithPrefix(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	a := newTestApp(t)
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "R2 照片", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		Prefix: "photos/2024", AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3 prefix): %v", err)
	}
	if m.RootRef != "" || m.RootLabel != "test-bucket/photos/2024" {
		t.Fatalf("s3 prefix root: RootRef=%q RootLabel=%q, want \"\" / \"test-bucket/photos/2024\"", m.RootRef, m.RootLabel)
	}
}

func TestMountConfigRejectsBadS3BucketPrefix(t *testing.T) {
	a := newTestApp(t)
	base := AddMountInput{
		DisplayName: "R2", Provider: domain.ProviderS3,
		Endpoint: "https://example.invalid", Region: "us-east-1",
		Bucket: "test-bucket", AccessKey: "ak-1", SecretKey: "sk-1",
	}
	cases := []struct {
		name   string
		bucket string
		prefix string
		want   string
	}{
		{"bucket with slash", "a/b", "", "不能有 /"},
		{"prefix equals bucket", "test-bucket", "test-bucket", "不能就是桶名本身"},
		{"prefix repeats bucket", "test-bucket", "test-bucket/photos", "不要把桶名再填一遍"},
	}
	for _, c := range cases {
		in := base
		in.Bucket, in.Prefix = c.bucket, c.prefix
		if _, _, err := a.mountConfig(context.Background(), in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: got %v, want error containing %q", c.name, err, c.want)
		}
	}
	in := base
	in.Prefix = "photos/2024"
	if _, _, err := a.mountConfig(context.Background(), in); err != nil {
		t.Fatalf("valid bucket/prefix must pass: %v", err)
	}
}

// TestLoadMountsHealsLegacyS3RootRef simulates the user's existing R2
// mount as saved before the fix (RootRef "test-bucket"): reopening
// the app must rewrite it to "" with the right RootLabel, from the
// stored bucket config, without deleting and re-adding the mount.
func TestLoadMountsHealsLegacyS3RootRef(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	// Corrupt the row the way the pre-fix code saved it.
	persisted, err := a.DB.ListMounts()
	if err != nil || len(persisted) != 1 {
		t.Fatalf("ListMounts: %v %+v", err, persisted)
	}
	legacy := persisted[0].Mount
	legacy.RootRef = "test-bucket"
	legacy.RootLabel = ""
	if err := a.DB.SaveMount(legacy, persisted[0].Config); err != nil {
		t.Fatalf("SaveMount legacy row: %v", err)
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].ID != m.ID {
		t.Fatalf("mounts after restart: %+v", mounts)
	}
	if mounts[0].RootRef != "" || mounts[0].RootLabel != "test-bucket" {
		t.Fatalf("healed root: RootRef=%q RootLabel=%q, want \"\" / \"test-bucket\"", mounts[0].RootRef, mounts[0].RootLabel)
	}
	// The heal wrote back: the DB row itself is fixed, not just the
	// in-memory copy.
	persisted, err = a2.DB.ListMounts()
	if err != nil || len(persisted) != 1 || persisted[0].Mount.RootRef != "" || persisted[0].Mount.RootLabel != "test-bucket" {
		t.Fatalf("DB row after heal: %v %+v", err, persisted)
	}
	// And the healed mount still browses its real root.
	nodes, err := a2.Browse(ctx, mounts[0].ID, "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Browse healed s3: %v, %+v", err, nodes)
	}
}

// TestLoadMountsHealsMissingBuiltinClientID: a Dropbox mount saved
// by the pre-fix one-click builtin flow carries no client_id (the
// wizard sent the builtin ID for the auth link and the code
// exchange but never stored it), so the first token refresh after
// the access token expired failed with invalid_client — the mount
// worked for ~4 hours and then stopped refreshing. LoadMounts must
// fill the builtin ID (and write the corrected row back) so the
// mount heals without re-authorisation; a stored custom Client ID
// is never overwritten.
func TestLoadMountsHealsMissingBuiltinClientID(t *testing.T) {
	var postedClientID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/token":
			_ = r.ParseForm()
			postedClientID = r.Form.Get("client_id")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-access", "token_type": "bearer", "expires_in": 14400,
			})
		case "/2/files/list_folder":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"entries": []any{}, "cursor": "cur-1", "has_more": false,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "Dropbox", Provider: domain.ProviderDropbox,
		APIBase: srv.URL, TokenURL: srv.URL + "/oauth2/token",
		// No access token, only a refresh token — and no ClientID,
		// the way the pre-fix builtin flow saved the mount.
		RefreshToken: "rt-1",
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(dropbox): %v", err)
	}
	// Corrupt the row the way the pre-fix code saved it: drop the
	// client_id the add-time fill just stored.
	persisted, err := a.DB.ListMounts()
	if err != nil || len(persisted) != 1 {
		t.Fatalf("ListMounts: %v %+v", err, persisted)
	}
	cfg := persisted[0].Config
	delete(cfg, "client_id")
	if err := a.DB.SaveMount(persisted[0].Mount, cfg); err != nil {
		t.Fatalf("SaveMount legacy row: %v", err)
	}
	postedClientID = "" // only refreshes after the restart count
	a2 := reopenApp(t, dbPath)
	wantID := a2.BuiltinOAuthClientID(domain.ProviderDropbox)
	if wantID == "" {
		t.Fatal("test setup: no builtin Dropbox client ID")
	}
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].ID != m.ID {
		t.Fatalf("mounts after restart: %+v", mounts)
	}
	// The heal wrote back: the DB row itself carries the builtin ID.
	persisted, err = a2.DB.ListMounts()
	if err != nil || len(persisted) != 1 || persisted[0].Config["client_id"] != wantID {
		t.Fatalf("DB row after heal: %v %+v", err, persisted)
	}
	// And browsing — which must refresh first, since no access
	// token is stored — posts the builtin client_id to the token
	// endpoint instead of an empty one.
	nodes, err := a2.Browse(ctx, mounts[0].ID, "")
	if err != nil {
		t.Fatalf("Browse after heal: %v", err)
	}
	_ = nodes
	if postedClientID != wantID {
		t.Fatalf("refresh posted client_id %q, want builtin %q", postedClientID, wantID)
	}
}

// TestMountEndpointHost: EndpointHost is the display-only host of the
// S3 endpoint (the sidebar picks the R2 vs AWS S3 brand mark from
// it). It is set at add time and recomputed from the stored config
// on every LoadMounts — it is never a column in the mounts table,
// so older rows gain it on restart with no migration.
func TestMountEndpointHost(t *testing.T) {
	if got := endpointHost("https://abc123.r2.cloudflarestorage.com"); got != "abc123.r2.cloudflarestorage.com" {
		t.Fatalf("endpointHost(r2) = %q", got)
	}
	if got := endpointHost("https://s3.ap-northeast-1.amazonaws.com"); got != "s3.ap-northeast-1.amazonaws.com" {
		t.Fatalf("endpointHost(aws) = %q", got)
	}
	if got := endpointHost(""); got != "" {
		t.Fatalf("endpointHost(\"\") = %q", got)
	}
	if got := endpointHost("://bad url"); got != "" {
		t.Fatalf("endpointHost(garbage) = %q", got)
	}
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	// The mock server runs on 127.0.0.1:<port>: the host is parsed,
	// the scheme is dropped, and no credential leaks into the field.
	if m.EndpointHost == "" || !strings.HasPrefix(m.EndpointHost, "127.0.0.1:") {
		t.Fatalf("EndpointHost after add = %q, want 127.0.0.1:<port>", m.EndpointHost)
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].EndpointHost != m.EndpointHost {
		t.Fatalf("EndpointHost after restart = %q, want %q", mounts[0].EndpointHost, m.EndpointHost)
	}
}

func TestUpdateMountRoot(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	// Narrow the mount to a prefix: probe must pass before saving.
	updated, err := a.UpdateMountRoot(ctx, m.ID, "test-bucket", "photos")
	if err != nil {
		t.Fatalf("UpdateMountRoot: %v", err)
	}
	if updated.RootRef != "" || updated.RootLabel != "test-bucket/photos" {
		t.Fatalf("updated root: RootRef=%q RootLabel=%q", updated.RootRef, updated.RootLabel)
	}
	// Persisted across a restart.
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].RootLabel != "test-bucket/photos" {
		t.Fatalf("root after restart: %+v", mounts)
	}
	// A rejected prefix changes nothing.
	if _, err := a2.UpdateMountRoot(ctx, m.ID, "test-bucket", "test-bucket"); err == nil {
		t.Fatalf("prefix == bucket must be rejected")
	}
	if got := a2.ListMounts(); got[0].RootLabel != "test-bucket/photos" {
		t.Fatalf("failed update must not change the mount: %+v", got)
	}
	// Non-S3 mounts cannot use this entry.
	dir := t.TempDir()
	lm, err := a2.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地", Provider: domain.ProviderLocal, LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMount(local): %v", err)
	}
	if _, err := a2.UpdateMountRoot(ctx, lm.ID, "b", ""); err == nil {
		t.Fatalf("UpdateMountRoot on a local mount must be rejected")
	}
}

func TestRemoveMountDeletesLocalRecordsOnly(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "临时", Provider: domain.ProviderLocal, LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMount: %v", err)
	}
	if err := a.RemoveMount(m.ID); err != nil {
		t.Fatalf("RemoveMount: %v", err)
	}
	if got := a.ListMounts(); len(got) != 0 {
		t.Fatalf("mount still listed after remove: %+v", got)
	}
	if persisted, _ := a.DB.ListMounts(); len(persisted) != 0 {
		t.Fatalf("mount row still in DB after remove")
	}
	if err := a.RemoveMount(m.ID); err == nil {
		t.Fatalf("removing an unknown mount must error")
	}
	// The local folder itself is untouched.
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("local folder must survive RemoveMount: %v", err)
	}
}

func TestUpdateMountGroupPersists(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "本地盘", Provider: domain.ProviderLocal,
		Group: "工作", LocalPath: dir,
	})
	if err != nil {
		t.Fatalf("AddMount: %v", err)
	}
	if err := a.UpdateMountGroup(m.ID, "生活"); err != nil {
		t.Fatalf("UpdateMountGroup: %v", err)
	}
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 1 || mounts[0].Group != "生活" {
		t.Fatalf("group after restart: %+v", mounts)
	}
}

func TestBeginExchangeOAuth(t *testing.T) {
	a := newTestApp(t)
	// OneDrive offers OAuth now (V0.6.0): Microsoft identity
	// platform, "common" tenant, PKCE S256, no secret for public
	// clients. The authorize URL must carry the PKCE challenge,
	// the Files.ReadWrite.All + offline_access scopes, and no
	// client secret anywhere.
	start, err := a.BeginOAuth(domain.ProviderOneDrive, "cid-od", "")
	if err != nil {
		t.Fatalf("BeginOAuth(onedrive): %v", err)
	}
	for _, want := range []string{
		"login.microsoftonline.com/common/oauth2/v2.0/authorize",
		"client_id=cid-od", "response_type=code", "state=",
		"code_challenge=", "code_challenge_method=S256",
		"Files.ReadWrite.All", "offline_access",
	} {
		if !strings.Contains(start.AuthURL, want) {
			t.Fatalf("onedrive auth URL %q missing %q", start.AuthURL, want)
		}
	}
	if strings.Contains(start.AuthURL, "client_secret") {
		t.Fatalf("onedrive auth URL must not carry a client secret: %q", start.AuthURL)
	}
	// Mock token endpoint: the exchange is a plain form POST and
	// must present the PKCE verifier, not a secret — and the
	// redirect_uri must be the per-flow loopback URI the authorize
	// URL carried, not the old fixed "http://localhost".
	authURL, _ := url.Parse(start.AuthURL)
	wantRedirect := authURL.Query().Get("redirect_uri")
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "code-od" || r.Form.Get("redirect_uri") != wantRedirect {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"missing code_verifier"}`))
			return
		}
		if r.Form.Get("client_secret") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"public client must not send a secret"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "acc-od", "refresh_token": "ref-od",
		})
	}))
	defer tokenSrv.Close()
	tokens, err := a.ExchangeOAuthCode(domain.ProviderOneDrive, "cid-od", "", "code-od", start.State, tokenSrv.URL, "")
	if err != nil {
		t.Fatalf("ExchangeOAuthCode(onedrive): %v", err)
	}
	if tokens.AccessToken != "acc-od" || tokens.RefreshToken != "ref-od" {
		t.Fatalf("onedrive tokens: %+v", tokens)
	}
	// State is single-use: replaying it must fail.
	if _, err := a.ExchangeOAuthCode(domain.ProviderOneDrive, "cid-od", "", "code-od", start.State, tokenSrv.URL, ""); err == nil {
		t.Fatalf("replayed onedrive state must be rejected")
	}
	start, err = a.BeginOAuth(domain.ProviderDropbox, "cid-1", "")
	if err != nil {
		t.Fatalf("BeginOAuth: %v", err)
	}
	for _, want := range []string{
		"dropbox.com/oauth2/authorize", "client_id=cid-1",
		"response_type=code", "token_access_type=offline", "state=",
	} {
		if !strings.Contains(start.AuthURL, want) {
			t.Fatalf("auth URL %q missing %q", start.AuthURL, want)
		}
	}
	if start.State == "" {
		t.Fatalf("empty state")
	}
	// Mock token endpoint: the exchange is a plain form POST. The
	// redirect_uri must be the per-flow loopback URI the authorize
	// URL carried.
	authURL, _ = url.Parse(start.AuthURL)
	wantRedirect = authURL.Query().Get("redirect_uri")
	tokenSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "code-1" || r.Form.Get("redirect_uri") != wantRedirect {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "acc-9", "refresh_token": "ref-9",
		})
	}))
	defer tokenSrv.Close()
	tokens, err = a.ExchangeOAuthCode(domain.ProviderDropbox, "cid-1", "csec-1", "code-1", start.State, tokenSrv.URL, "")
	if err != nil {
		t.Fatalf("ExchangeOAuthCode: %v", err)
	}
	if tokens.AccessToken != "acc-9" || tokens.RefreshToken != "ref-9" {
		t.Fatalf("tokens: %+v", tokens)
	}
	// State is single-use: replaying it must fail.
	if _, err := a.ExchangeOAuthCode(domain.ProviderDropbox, "cid-1", "csec-1", "code-1", start.State, tokenSrv.URL, ""); err == nil {
		t.Fatalf("replayed state must be rejected")
	}
	// Unknown state must fail.
	if _, err := a.ExchangeOAuthCode(domain.ProviderDropbox, "cid-1", "csec-1", "code-1", "nope", tokenSrv.URL, ""); err == nil {
		t.Fatalf("unknown state must be rejected")
	}
}

// TestMountConfigWithoutName (2026-11-25): the wizard's
// in-component test runs right after the token exchange, possibly
// before the user typed a name — a connectivity probe must not
// fail on the missing display name. The name is still required
// at save time (AddMountWithCredentials) and by the wizard's
// Next gating.
func TestMountConfigWithoutName(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	a := newTestApp(t)
	ctx := context.Background()
	if err := a.TestMountConfig(ctx, AddMountInput{
		Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	}); err != nil {
		t.Fatalf("TestMountConfig without a name must probe, not complain about the name: %v", err)
	}
}

// TestAddMountSkipProbeUsesRecentTest (2026-11-25): the wizard
// tests in-component (step 2) and saves in step 3 without probing
// again. A SkipProbe save of the exact config tested minutes ago
// is stored Verified=true; the same save with a changed credential
// is stored Verified=false — the memo keys on the probe inputs,
// never on the display name (renaming after a passed test must
// not void it).
func TestAddMountSkipProbeUsesRecentTest(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	a := newTestApp(t)
	ctx := context.Background()
	base := AddMountInput{
		Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	}
	if err := a.TestMountConfig(ctx, base); err != nil {
		t.Fatalf("TestMountConfig: %v", err)
	}
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: base.Provider,
		Endpoint: base.Endpoint, Region: base.Region, Bucket: base.Bucket,
		AccessKey: base.AccessKey, SecretKey: base.SecretKey, PathStyle: true,
		SkipProbe: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(skipProbe after test): %v", err)
	}
	if !m.Verified {
		t.Fatal("a mount saved right after a passed test must be Verified, without a second probe")
	}
	// A different credential was never tested: unverified.
	m2, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份 2", Provider: base.Provider,
		Endpoint: base.Endpoint, Region: base.Region, Bucket: base.Bucket,
		AccessKey: "ak-OTHER", SecretKey: base.SecretKey, PathStyle: true,
		SkipProbe: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(untested skipProbe): %v", err)
	}
	if m2.Verified {
		t.Fatal("a mount saved without any passed test must stay unverified")
	}
}

// TestUpdateMountCredentials proves the in-place re-authorize (V0.9.0,
// item 3): a new key pair + a new bucket swap in on the SAME mount
// id, the group and the sync job still point at it, the old account's
// cached listings/cursors are cleared, and the change survives a
// restart. A failed probe (or a wrong provider) changes nothing.
func TestUpdateMountCredentials(t *testing.T) {
	srv := mockS3Server(false)
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3,
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket",
		AccessKey: "ak-1", SecretKey: "sk-1", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(s3): %v", err)
	}
	if err := a.UpdateMountGroup(m.ID, "工作"); err != nil {
		t.Fatalf("UpdateMountGroup: %v", err)
	}
	// A sync job and some cached listings/cursors from the old account.
	dstDir := t.TempDir()
	dst, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "本地备份", Provider: domain.ProviderLocal, LocalPath: dstDir,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials(local): %v", err)
	}
	job, err := a.SaveSyncJob(&domain.SyncJob{
		Name: "照片同步", SrcMount: m.ID, SrcRef: "",
		DstMount: dst.ID, DstRef: "", Direction: domain.DirectionCopy,
		RunOn: domain.RunOnLocal,
	})
	if err != nil {
		t.Fatalf("SaveSyncJob: %v", err)
	}
	if err := a.DB.UpsertNodes(m.ID, "", []domain.Node{{Path: "old.txt", Ref: "old.txt", Name: "old.txt"}}); err != nil {
		t.Fatalf("UpsertNodes: %v", err)
	}
	if err := a.DB.SaveCursor(m.ID, "cur-old-account"); err != nil {
		t.Fatalf("SaveCursor: %v", err)
	}

	// Re-authorize: new keys, new bucket, same mount.
	updated, err := a.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: srv.URL, Region: "us-east-1", Bucket: "test-bucket2",
		AccessKey: "ak-2", SecretKey: "sk-2", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("UpdateMountCredentials: %v", err)
	}
	if updated.ID != m.ID {
		t.Fatalf("re-auth changed the mount id: %q -> %q", m.ID, updated.ID)
	}
	if updated.RootLabel != "test-bucket2" || !updated.Verified || updated.Group != "工作" {
		t.Fatalf("updated mount = %+v, want RootLabel test-bucket2, Verified, Group 工作", updated)
	}
	if got := a.ListMounts(); len(got) != 2 {
		t.Fatalf("mounts after re-auth = %d, want 2 (no duplicate)", len(got))
	}
	if jobs := a.ListSyncJobs(); len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].SrcMount != m.ID {
		t.Fatalf("jobs after re-auth = %+v, want the same job still pointing at %s", jobs, m.ID)
	}
	if nodes, _ := a.DB.ListCached(m.ID, ""); len(nodes) != 0 {
		t.Fatalf("cached listings survived re-auth: %+v", nodes)
	}
	if cur, _ := a.DB.LoadCursor(m.ID); cur != "" {
		t.Fatalf("old account's delta cursor survived re-auth: %q", cur)
	}
	creds, found, err := a.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || !found || creds.AccessKey != "ak-2" || creds.SecretKey != "sk-2" {
		t.Fatalf("stored secret after re-auth = %+v found=%v err=%v, want ak-2/sk-2", creds, found, err)
	}
	// Survives a restart with the new credentials.
	a2 := reopenApp(t, dbPath)
	mounts := a2.ListMounts()
	if len(mounts) != 2 {
		t.Fatalf("mounts after restart = %d, want 2", len(mounts))
	}
	var got *domain.Mount
	for _, mm := range mounts {
		if mm.ID == m.ID {
			got = mm
		}
	}
	if got == nil || got.RootLabel != "test-bucket2" || got.Group != "工作" {
		t.Fatalf("mount after restart = %+v, want test-bucket2 / 工作", got)
	}
	creds, _, err = a2.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || creds.AccessKey != "ak-2" {
		t.Fatalf("secret after restart = %+v err=%v", creds, err)
	}

	// A failed probe changes nothing: dead endpoint, same input shape.
	if _, err := a2.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderS3, Group: "工作",
		Endpoint: "http://127.0.0.1:1", Region: "us-east-1", Bucket: "test-bucket3",
		AccessKey: "ak-3", SecretKey: "sk-3", PathStyle: true,
	}); err == nil {
		t.Fatal("re-auth against a dead endpoint must fail")
	}
	if mounts := a2.ListMounts(); len(mounts) != 2 {
		t.Fatalf("mounts after failed re-auth = %d", len(mounts))
	} else {
		for _, mm := range mounts {
			if mm.ID == m.ID && mm.RootLabel != "test-bucket2" {
				t.Fatalf("failed re-auth changed the mount: %+v", mm)
			}
		}
	}
	creds, _, err = a2.decryptMountCreds(secretIDFor(m.ID))
	if err != nil || creds.AccessKey != "ak-2" {
		t.Fatalf("secret after failed re-auth = %+v err=%v, want ak-2", creds, err)
	}
	// Wrong provider kind is rejected outright.
	if _, err := a2.UpdateMountCredentials(ctx, m.ID, AddMountInput{
		DisplayName: "R2 备份", Provider: domain.ProviderDropbox, AccessToken: "x",
	}); err == nil {
		t.Fatal("re-auth with a different provider kind must be rejected")
	}
	// Local mounts have no credentials to update.
	if _, err := a2.UpdateMountCredentials(ctx, dst.ID, AddMountInput{
		DisplayName: "本地备份", Provider: domain.ProviderLocal, LocalPath: dstDir,
	}); err == nil {
		t.Fatal("re-auth on a local mount must be rejected")
	}
}

// TestBeginExchangeOAuthBoxPcloud pins the Box/pCloud OAuth
// shape (v0.9.1): fixed loopback ports (Box 57103, pCloud
// 57104 — the redirect URI must match exactly), no PKCE
// challenge and no verifier on the exchange (the Client Secret
// is the authentication), Box scope root_readwrite, pCloud no
// scope parameter at all, pCloud EU authorize endpoint on
// region "eu", and pCloud's dropped state tolerated when the
// single pending flow is a pCloud flow.
func TestBeginExchangeOAuthBoxPcloud(t *testing.T) {
	a := newTestApp(t)
	// --- Box: fixed port, scope, no PKCE. ---
	start, err := a.BeginOAuth(domain.ProviderBox, "cid-box", "")
	if err != nil {
		t.Fatalf("BeginOAuth(box): %v", err)
	}
	authURL, _ := url.Parse(start.AuthURL)
	if authURL.Host != "account.box.com" || !strings.HasPrefix(authURL.Path, "/api/oauth2/authorize") {
		t.Fatalf("box auth URL host/path: %q", start.AuthURL)
	}
	if got := authURL.Query().Get("redirect_uri"); got != "http://localhost:57103" {
		t.Fatalf("box redirect_uri: got %q, want http://localhost:57103", got)
	}
	if got := authURL.Query().Get("scope"); got != "root_readwrite" {
		t.Fatalf("box scope: got %q, want root_readwrite", got)
	}
	if authURL.Query().Get("code_challenge") != "" {
		t.Fatalf("box auth URL must not carry a PKCE challenge: %q", start.AuthURL)
	}
	// The fixed port is really bound: occupying it first must
	// fail plainly (no silent random-port fallback — the
	// provider would reject any other URI). The first flow is
	// cancelled first so it frees the port.
	a.CancelOAuth(start.State)
	occupy, err := net.Listen("tcp", "127.0.0.1:57103")
	if err != nil {
		t.Fatalf("cannot occupy 57103 to test the bind failure: %v", err)
	}
	_, err = a.BeginOAuth(domain.ProviderBox, "cid-box", "")
	_ = occupy.Close()
	if err == nil || !strings.Contains(err.Error(), "57103") {
		t.Fatalf("BeginOAuth(box) with 57103 occupied: got %v, want an error naming the port", err)
	}
	// Start a fresh Box flow for the exchange test below.
	start, err = a.BeginOAuth(domain.ProviderBox, "cid-box", "")
	if err != nil {
		t.Fatalf("BeginOAuth(box) again: %v", err)
	}
	authURL, _ = url.Parse(start.AuthURL)
	// --- Box exchange: secret required, verifier rejected. ---
	wantRedirect := authURL.Query().Get("redirect_uri")
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("code") != "code-box" || r.Form.Get("redirect_uri") != wantRedirect {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("client_secret") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"missing client_secret"}`))
			return
		}
		if r.Form.Get("code_verifier") != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","error_description":"unexpected code_verifier"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "acc-box", "refresh_token": "ref-box",
		})
	}))
	defer tokenSrv.Close()
	tokens, err := a.ExchangeOAuthCode(domain.ProviderBox, "cid-box", "csec-box", "code-box", start.State, tokenSrv.URL, "")
	if err != nil {
		t.Fatalf("ExchangeOAuthCode(box): %v", err)
	}
	if tokens.AccessToken != "acc-box" || tokens.RefreshToken != "ref-box" {
		t.Fatalf("box tokens: %+v", tokens)
	}
	// --- pCloud US ("auto"): fixed port, no scope, no PKCE. ---
	start, err = a.BeginOAuth(domain.ProviderPCloud, "cid-pc", "auto")
	if err != nil {
		t.Fatalf("BeginOAuth(pcloud auto): %v", err)
	}
	authURL, _ = url.Parse(start.AuthURL)
	if authURL.Host != "my.pcloud.com" || !strings.HasPrefix(authURL.Path, "/oauth2/authorize") {
		t.Fatalf("pcloud auto auth URL: %q", start.AuthURL)
	}
	if got := authURL.Query().Get("redirect_uri"); got != "http://localhost:57104" {
		t.Fatalf("pcloud redirect_uri: got %q, want http://localhost:57104", got)
	}
	if _, ok := authURL.Query()["scope"]; ok {
		t.Fatalf("pcloud auth URL must not carry a scope: %q", start.AuthURL)
	}
	if authURL.Query().Get("code_challenge") != "" {
		t.Fatalf("pcloud auth URL must not carry a PKCE challenge: %q", start.AuthURL)
	}
	// A fixed port admits only one pending flow at a time: the
	// auto flow is cancelled before the EU flow starts.
	a.CancelOAuth(start.State)
	// --- pCloud EU: the authorize endpoint switches host. ---
	euStart, err := a.BeginOAuth(domain.ProviderPCloud, "cid-pc", "eu")
	if err != nil {
		t.Fatalf("BeginOAuth(pcloud eu): %v", err)
	}
	euAuthURL, _ := url.Parse(euStart.AuthURL)
	if euAuthURL.Host != "e.pcloud.com" {
		t.Fatalf("pcloud eu auth URL host: got %q, want e.pcloud.com", euAuthURL.Host)
	}
	// The EU flow remembers its region (the exchange picks the
	// EU token endpoint from it).
	oauthMu.Lock()
	region := oauthStates[euStart.State].region
	oauthMu.Unlock()
	if region != "eu" {
		t.Fatalf("pcloud eu flow region: got %q, want eu", region)
	}
	a.CancelOAuth(euStart.State)
	// --- pCloud drops state: a stateless callback to the sole
	// pending pCloud flow must still land the code. ---
	start, err = a.BeginOAuth(domain.ProviderPCloud, "cid-pc", "auto")
	if err != nil {
		t.Fatalf("BeginOAuth(pcloud auto) again: %v", err)
	}
	authURL, _ = url.Parse(start.AuthURL)
	redirect := authURL.Query().Get("redirect_uri")
	resp, err := http.Get(redirect + "/?code=code-pc")
	if err != nil {
		t.Fatalf("stateless callback GET: %v", err)
	}
	_ = resp.Body.Close()
	res, err := a.PollOAuthCallback(start.State)
	if err != nil {
		t.Fatalf("PollOAuthCallback(pcloud): %v", err)
	}
	if res.Status != "done" || res.Code != "code-pc" {
		t.Fatalf("stateless pcloud callback: got %+v, want done/code-pc", res)
	}
	// --- A stateless callback must NOT land on a non-pCloud
	// flow: with only a Dropbox flow pending, it gets the error
	// page and the flow stays waiting. ---
	dbStart, err := a.BeginOAuth(domain.ProviderDropbox, "cid-db", "")
	if err != nil {
		t.Fatalf("BeginOAuth(dropbox): %v", err)
	}
	dbAuthURL, _ := url.Parse(dbStart.AuthURL)
	dbRedirect := dbAuthURL.Query().Get("redirect_uri")
	resp, err = http.Get(dbRedirect + "/?code=code-db")
	if err != nil {
		t.Fatalf("stateless dropbox callback GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("stateless dropbox callback: got HTTP %d, want 400", resp.StatusCode)
	}
	res, err = a.PollOAuthCallback(dbStart.State)
	if err != nil {
		t.Fatalf("PollOAuthCallback(dropbox): %v", err)
	}
	if res.Status != "waiting" {
		t.Fatalf("stateless dropbox callback: got %+v, want waiting", res)
	}
	a.CancelOAuth(dbStart.State)
}

// --- fake MEGA driver for the restart round-trip tests (v0.9.3) ---
//
// Password login always succeeds and exports the session id from
// fakeMegaExportSID. Session login succeeds, unless
// fakeMegaSessionErr is set — then it fails with that error (the
// tests use the ErrSessionExpired wrap, like the real adapter).
// The factory is registered into the shared default registry once
// (later Register calls panic and are recovered, keeping the first
// factory); behaviour is driven by the package-level vars, and the
// tests in this package run sequentially, so this is safe.
//
// v0.10.0: the fake also has an in-memory filesystem (files map)
// so the file-operations tests can exercise Delete/Rename/Move
// against it: List/Stat derive children from the stored keys,
// OpenRead fails for refs in fakeMegaFailRead (a copy of them
// fails, so a move must not delete the source), and Caps() is
// driven by fakeMegaCaps (zero by default, preserving the old
// behaviour for the restart tests).

var (
	fakeMegaSessionErr error
	fakeMegaExportSID  = "test-session-id"
	fakeMegaCaps       domain.Caps
	fakeMegaFailRead   map[string]bool
	// fakeMegaFailDelete makes Delete fail for the listed refs
	// (raw "mega: delete ..." error), so the move/copy
	// delete-source path can be exercised without losing the file.
	fakeMegaFailDelete map[string]bool
)

type fakeMegaEntry struct {
	name    string
	isDir   bool
	content []byte
}

type fakeMegaVersion struct {
	versionID string
	content   []byte
}

type fakeMegaProvider struct {
	storage.Provider // embedded nil; only overridden methods are called
	exportSessionID  string
	files            map[string]fakeMegaEntry
	// versions: ref -> older contents, oldest first. Upload pushes
	// the overwritten bytes here, so Versions/Restore have
	// something real to return (v0.12.0 test double for the
	// Versioner + Copier app paths).
	versions  map[string][]fakeMegaVersion
	copyCalls int
	// shares tracks share links by ref, so Share / RevokeShare
	// have something real to record (v0.22.0 test double for the
	// Sharer + ShareRevoker app paths).
	shares map[string]bool
	// failListShares makes ListShares fail (v0.26.0 test double
	// for the ShareLister app path).
	failListShares bool
}

func newFakeMegaProvider(sid string) *fakeMegaProvider {
	return &fakeMegaProvider{exportSessionID: sid, files: map[string]fakeMegaEntry{}, versions: map[string][]fakeMegaVersion{}, shares: map[string]bool{}}
}

func fakeMegaParent(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i]
	}
	return ""
}

func (f *fakeMegaProvider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	ref = strings.Trim(ref, "/")
	var out []domain.Node
	for key, e := range f.files {
		if fakeMegaParent(key) != ref {
			continue
		}
		out = append(out, domain.Node{Ref: key, Path: "/" + key, Name: e.name, IsDir: e.isDir, Size: int64(len(e.content))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *fakeMegaProvider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return domain.Node{Ref: "", Path: "/", Name: "", IsDir: true}, nil
	}
	if e, ok := f.files[ref]; ok {
		return domain.Node{Ref: ref, Path: "/" + ref, Name: e.name, IsDir: e.isDir, Size: int64(len(e.content))}, nil
	}
	// Implicit directory: exists when it has children.
	for key := range f.files {
		if strings.HasPrefix(key, ref+"/") {
			return domain.Node{Ref: ref, Path: "/" + ref, Name: path.Base(ref), IsDir: true}, nil
		}
	}
	return domain.Node{}, fmt.Errorf("mega: no such file %q", ref)
}

func (f *fakeMegaProvider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	ref = strings.Trim(ref, "/")
	if fakeMegaFailRead[ref] {
		return nil, fmt.Errorf("mega: read %q failed (test fault)", ref)
	}
	e, ok := f.files[ref]
	if !ok || e.isDir {
		return nil, fmt.Errorf("mega: no such file %q", ref)
	}
	return io.NopCloser(bytes.NewReader(e.content)), nil
}

func (f *fakeMegaProvider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return domain.Node{}, fmt.Errorf("mega: cannot upload to the root")
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	// Overwriting pushes the old bytes to the version history.
	if old, ok := f.files[ref]; ok && !old.isDir {
		f.versions[ref] = append(f.versions[ref], fakeMegaVersion{
			versionID: fmt.Sprintf("v%d", len(f.versions[ref])+1), content: old.content,
		})
	}
	f.files[ref] = fakeMegaEntry{name: path.Base(ref), content: b}
	return domain.Node{Ref: ref, Path: "/" + ref, Name: path.Base(ref), Size: int64(len(b))}, nil
}

// Versions returns the saved pre-overwrite contents of a file,
// oldest first; each node carries Extra["versionId"].
func (f *fakeMegaProvider) Versions(ctx context.Context, ref string) ([]domain.Node, error) {
	ref = strings.Trim(ref, "/")
	if _, err := f.Stat(ctx, ref); err != nil {
		return nil, err
	}
	out := make([]domain.Node, 0, len(f.versions[ref]))
	for _, v := range f.versions[ref] {
		out = append(out, domain.Node{
			Ref: ref, Path: "/" + ref, Name: path.Base(ref),
			Size:  int64(len(v.content)),
			Extra: map[string]string{"versionId": v.versionID},
		})
	}
	return out, nil
}

// Restore makes one saved version the current content (and the
// old head becomes a version itself, so a restore is undoable).
func (f *fakeMegaProvider) Restore(ctx context.Context, ref, versionID string) error {
	ref = strings.Trim(ref, "/")
	e, ok := f.files[ref]
	if !ok || e.isDir {
		return fmt.Errorf("mega: no such file %q", ref)
	}
	for _, v := range f.versions[ref] {
		if v.versionID == versionID {
			f.versions[ref] = append(f.versions[ref], fakeMegaVersion{
				versionID: fmt.Sprintf("v%d", len(f.versions[ref])+1), content: e.content,
			})
			f.files[ref] = fakeMegaEntry{name: e.name, content: v.content}
			return nil
		}
	}
	return fmt.Errorf("mega: no such version %q for %q", versionID, ref)
}

// Copy duplicates a file server-side (no OpenRead involved) and
// counts calls, so the transfer tests can prove the Copier path
// was taken instead of the streaming fallback.
func (f *fakeMegaProvider) Copy(ctx context.Context, src, dst string) error {
	src = strings.Trim(src, "/")
	dst = strings.Trim(dst, "/")
	e, ok := f.files[src]
	if !ok || e.isDir {
		return fmt.Errorf("mega: no such file %q", src)
	}
	f.copyCalls++
	f.files[dst] = fakeMegaEntry{name: path.Base(dst), content: e.content}
	return nil
}

func (f *fakeMegaProvider) Mkdir(ctx context.Context, ref string) error {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return fmt.Errorf("mega: cannot mkdir the root")
	}
	f.files[ref] = fakeMegaEntry{name: path.Base(ref), isDir: true}
	return nil
}

func (f *fakeMegaProvider) Rename(ctx context.Context, src, dst string) error {
	src = strings.Trim(src, "/")
	dst = strings.Trim(dst, "/")
	if src == "" || dst == "" || src == dst {
		return fmt.Errorf("mega: invalid rename %q -> %q", src, dst)
	}
	if _, err := f.Stat(ctx, src); err != nil {
		return err
	}
	// Move the entry and, for a directory, its whole subtree.
	moved := map[string]fakeMegaEntry{}
	for key, e := range f.files {
		if key == src || strings.HasPrefix(key, src+"/") {
			moved[strings.Replace(key, src, dst, 1)] = e
		}
	}
	for key := range f.files {
		if key == src || strings.HasPrefix(key, src+"/") {
			delete(f.files, key)
		}
	}
	for key, e := range moved {
		if key == dst {
			e.name = path.Base(dst)
		}
		f.files[key] = e
	}
	return nil
}

func (f *fakeMegaProvider) Delete(ctx context.Context, ref string) error {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return fmt.Errorf("mega: cannot delete the root")
	}
	if fakeMegaFailDelete[ref] {
		return fmt.Errorf("mega: delete %q failed: 403 Forbidden (test fault)", ref)
	}
	if _, err := f.Stat(ctx, ref); err != nil {
		return err
	}
	for key := range f.files {
		if key == ref || strings.HasPrefix(key, ref+"/") {
			delete(f.files, key)
		}
	}
	return nil
}

func (f *fakeMegaProvider) Caps() domain.Caps { return fakeMegaCaps }

func (f *fakeMegaProvider) ExportSession(ctx context.Context) (string, string, error) {
	return f.exportSessionID, base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")), nil
}

func fakeMegaFactory(cfg storage.Config) (storage.Provider, error) {
	if sid := cfg.Extra["mega_session_id"]; sid != "" {
		if fakeMegaSessionErr != nil {
			return nil, fakeMegaSessionErr
		}
		return newFakeMegaProvider(sid), nil
	}
	if cfg.Extra["mega_email"] == "" || cfg.Extra["mega_password"] == "" {
		return nil, fmt.Errorf("mega: email + password are required (or a saved session)")
	}
	return newFakeMegaProvider(fakeMegaExportSID), nil
}

func registerFakeMega(t *testing.T) {
	t.Helper()
	reg := storage.Default()
	func() {
		defer func() { _ = recover() }()
		reg.Register(domain.ProviderMega, fakeMegaFactory)
	}()
}

func addFakeMegaMount(t *testing.T, app *App) *domain.Mount {
	return addFakeMegaMountAs(t, app, "mega-test")
}

func addFakeMegaMountAs(t *testing.T, app *App, name string) *domain.Mount {
	t.Helper()
	m, err := app.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName:  name,
		Provider:     domain.ProviderMega,
		MegaEmail:    "a@example.com",
		MegaPassword: "secret",
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	return m
}

func TestMegaMountSurvivesRestart(t *testing.T) {
	fakeMegaSessionErr = nil
	fakeMegaExportSID = "test-session-id"
	dbPath := filepath.Join(t.TempDir(), "app.db")
	app1 := newTestAppWithDB(t, dbPath)
	registerFakeMega(t)
	m := addFakeMegaMount(t, app1)
	// Fresh App on the same DB file, as after a restart.
	app2 := reopenApp(t, dbPath)
	got := app2.ListMounts()
	if len(got) != 1 {
		t.Fatalf("want 1 mount after restart, got %d", len(got))
	}
	if got[0].Status != domain.MountOK {
		t.Fatalf("status = %q, want ok", got[0].Status)
	}
	if _, err := app2.ProviderFor(m.ID); err != nil {
		t.Fatalf("ProviderFor: %v", err)
	}
}

func TestLoadMountsMegaSessionFailureMarksAuthExpired(t *testing.T) {
	fakeMegaExportSID = "test-session-id"
	// Password login succeeds and exports the session; the
	// restart-time session login fails with the sentinel, like the
	// real adapter does when MEGA rejects the stored session.
	fakeMegaSessionErr = fmt.Errorf("mega: saved session expired or invalid, re-login required: %w", storage.ErrSessionExpired)
	dbPath := filepath.Join(t.TempDir(), "app.db")
	app1 := newTestAppWithDB(t, dbPath)
	registerFakeMega(t)
	m := addFakeMegaMount(t, app1)
	app2 := reopenApp(t, dbPath)
	got := app2.ListMounts()
	if len(got) != 1 {
		t.Fatalf("want 1 mount after restart, got %d", len(got))
	}
	if got[0].Status != domain.MountAuthExpired {
		t.Fatalf("status = %q, want auth_expired", got[0].Status)
	}
	_, err := app2.ProviderFor(m.ID)
	if err == nil {
		t.Fatal("ProviderFor should fail for an expired mount")
	}
	if !strings.Contains(err.Error(), "重新授权") {
		t.Fatalf("error should point at re-auth, got: %v", err)
	}
}

// ProviderFor failures are shown verbatim in the UI (browse error
// box, quota line): they must name the drive by DisplayName and
// never carry the internal mount ID (2026-12-25 screenshot:
// mount "mnt-…" 的授权已过期).
func TestProviderForErrorsNameTheDriveNotTheID(t *testing.T) {
	a := newTestApp(t)
	a.mounts["mnt-abc123"] = MountHandle{Mount: &domain.Mount{
		ID: "mnt-abc123", DisplayName: "zk-dropbox",
		Provider: domain.ProviderDropbox, Status: domain.MountAuthExpired,
	}}
	_, err := a.ProviderFor("mnt-abc123")
	if err == nil || !strings.Contains(err.Error(), "「zk-dropbox」的授权已过期") {
		t.Fatalf("auth-expired error should name the drive, got %v", err)
	}
	if strings.Contains(err.Error(), "mnt-abc123") {
		t.Fatalf("auth-expired error leaks mount ID: %v", err)
	}

	a.mounts["mnt-def456"] = MountHandle{Mount: &domain.Mount{
		ID: "mnt-def456", DisplayName: "没加载上的盘",
		Provider: domain.ProviderDrive, Status: domain.MountError,
	}}
	_, err = a.ProviderFor("mnt-def456")
	if err == nil || !strings.Contains(err.Error(), "「没加载上的盘」未能加载") || strings.Contains(err.Error(), "mnt-def456") {
		t.Fatalf("unloadable error should name the drive, got %v", err)
	}

	// No display name: neutral phrase, still no ID.
	a.mounts["mnt-ghi789"] = MountHandle{Mount: &domain.Mount{
		ID: "mnt-ghi789", Provider: domain.ProviderDrive, Status: domain.MountAuthExpired,
	}}
	_, err = a.ProviderFor("mnt-ghi789")
	if err == nil || !strings.Contains(err.Error(), "这个网盘的授权已过期") || strings.Contains(err.Error(), "mnt-ghi789") {
		t.Fatalf("nameless mount should use the neutral phrase, got %v", err)
	}

	// Unknown mount: plain language, no ID echo.
	_, err = a.ProviderFor("mnt-nope")
	if err == nil || !strings.Contains(err.Error(), "找不到这个网盘") || strings.Contains(err.Error(), "mnt-nope") {
		t.Fatalf("unknown mount error should be plain language, got %v", err)
	}
}
