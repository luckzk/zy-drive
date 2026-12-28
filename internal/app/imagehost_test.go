// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// fakeImageHostProvider is an in-memory path provider with the
// ImageHoster half, for the 图床 upload flow.
type fakeImageHostProvider struct {
	files   map[string][]byte
	dirs    map[string]bool
	revoked []string
	// expiryCalls records EnsureImageHostExpiry invocations;
	// expiryErr, when set, makes it fail.
	expiryCalls []string
	expiryErr   error
}

func newFakeImageHostProvider() *fakeImageHostProvider {
	return &fakeImageHostProvider{files: map[string][]byte{}, dirs: map[string]bool{}}
}

func (f *fakeImageHostProvider) List(_ context.Context, _ string) ([]domain.Node, error) {
	return nil, nil
}
func (f *fakeImageHostProvider) Stat(_ context.Context, ref string) (domain.Node, error) {
	if f.dirs[ref] {
		return domain.Node{Ref: ref, IsDir: true}, nil
	}
	if data, ok := f.files[ref]; ok {
		return domain.Node{Ref: ref, Size: int64(len(data))}, nil
	}
	return domain.Node{}, fmt.Errorf("not found: %w", storage.ErrNotFound)
}
func (f *fakeImageHostProvider) OpenRead(_ context.Context, _ string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}
func (f *fakeImageHostProvider) Upload(_ context.Context, ref string, r io.Reader, _ int64) (domain.Node, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return domain.Node{}, err
	}
	f.files[ref] = data
	return domain.Node{Ref: ref, Size: int64(len(data))}, nil
}
func (f *fakeImageHostProvider) Mkdir(_ context.Context, ref string) error {
	f.dirs[ref] = true
	return nil
}
func (f *fakeImageHostProvider) Rename(_ context.Context, _, _ string) error { return nil }
func (f *fakeImageHostProvider) Delete(_ context.Context, _ string) error    { return nil }
func (f *fakeImageHostProvider) Caps() domain.Caps {
	return domain.Caps{SupportsImageHost: true}
}
func (f *fakeImageHostProvider) ImageDirectLink(_ context.Context, ref string) (storage.ImageHostLinks, error) {
	return storage.ImageHostLinks{
		DirectURL: "https://img.example/" + ref,
		ShareURL:  "https://share.example/" + ref,
	}, nil
}

// RevokeShare makes the fake a storage.ShareRevoker too, so the
// history revoke path can run against it.
func (f *fakeImageHostProvider) Share(_ context.Context, ref string) (storage.ShareInfo, error) {
	return storage.ShareInfo{URL: "https://share.example/" + ref}, nil
}
func (f *fakeImageHostProvider) RevokeShare(_ context.Context, ref string) error {
	f.revoked = append(f.revoked, ref)
	return nil
}
func (f *fakeImageHostProvider) EnsureImageHostExpiry(_ context.Context, prefix string, days int) error {
	f.expiryCalls = append(f.expiryCalls, fmt.Sprintf("%s:%d", prefix, days))
	return f.expiryErr
}

func TestUploadImageHost(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 10, 16, 50, 0, 0, time.Local)
	res, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "pasted-image.png", []byte("png-bytes"), 0, now)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	if res.Ref != "ZyDrive图床/2026-12-10/pasted-image.png" || res.URL != "https://img.example/ZyDrive图床/2026-12-10/pasted-image.png" {
		t.Fatalf("ref/url = %q %q", res.Ref, res.URL)
	}
	if !p.dirs["ZyDrive图床"] || !p.dirs["ZyDrive图床/2026-12-10"] {
		t.Fatal("folder was not created")
	}
	// Same name again: timestamp suffix, never overwrite.
	res2, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "pasted-image.png", []byte("other"), 0, now)
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	if res2.Name != "pasted-image-20261210-165000.png" {
		t.Fatalf("second name = %q", res2.Name)
	}
	if string(p.files["ZyDrive图床/2026-12-10/pasted-image.png"]) != "png-bytes" {
		t.Fatal("first file was overwritten")
	}
	// Non-image and empty are refused in plain language.
	if _, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "a.txt", []byte("x"), 0, now); err == nil ||
		!strings.Contains(err.Error(), "只支持图片") {
		t.Fatalf("txt err = %v", err)
	}
	if _, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "a.png", nil, 0, now); err == nil {
		t.Fatal("empty image accepted")
	}
}

func TestUploadImageHostFolderChoice(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 10, 16, 50, 0, 0, time.Local)
	// A user-picked nested folder that does not exist yet is
	// created with its parents; surrounding slashes are dropped.
	res, err := uploadImageHost(context.Background(), "mnt-test", p, "/照片/图床/", "a.png", []byte("x"), 0, now)
	if err != nil {
		t.Fatalf("nested upload: %v", err)
	}
	if res.Ref != "照片/图床/2026-12-10/a.png" || !p.dirs["照片"] || !p.dirs["照片/图床"] || !p.dirs["照片/图床/2026-12-10"] {
		t.Fatalf("ref = %q dirs = %v", res.Ref, p.dirs)
	}
	// Root is a valid choice: bare date folder at the root.
	res, err = uploadImageHost(context.Background(), "mnt-test", p, "", "b.png", []byte("x"), 0, now)
	if err != nil || res.Ref != "2026-12-10/b.png" {
		t.Fatalf("root upload: %v ref = %q", err, res.Ref)
	}
	// ".." and a file as the target are refused in plain language.
	if _, err := uploadImageHost(context.Background(), "mnt-test", p, "../elsewhere", "c.png", []byte("x"), 0, now); err == nil ||
		!strings.Contains(err.Error(), "重新选择文件夹") {
		t.Fatalf("dotdot err = %v", err)
	}
	if _, err := uploadImageHost(context.Background(), "mnt-test", p, "2026-12-10/b.png", "c.png", []byte("x"), 0, now); err == nil ||
		!strings.Contains(err.Error(), "不是文件夹") {
		t.Fatalf("file-target err = %v", err)
	}
}

// v0.72.24 图床链接记录: uploads and right-click mints both
// land in the local history; revoke marks the row 已失效,
// delete removes only the row.
func TestImageHostRecords(t *testing.T) {
	db, err := cache.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.SQL.Close()
	p := newFakeImageHostProvider()
	a := &App{DB: db, mounts: map[string]MountHandle{
		"mnt-1": {
			Mount:    &domain.Mount{ID: "mnt-1", DisplayName: "我的 OneDrive", Provider: domain.ProviderOneDrive},
			Provider: p,
		},
	}}
	ctx := context.Background()

	// Upload path records.
	res, err := a.ImageHostUpload(ctx, "mnt-1", "ZyDrive图床", "a.png",
		base64.StdEncoding.EncodeToString([]byte("png-bytes")), 0)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	// Right-click path records too.
	if _, err := a.ImageHostLink(ctx, "mnt-1", "照片/b.jpg"); err != nil {
		t.Fatalf("link: %v", err)
	}
	// Re-minting the uploaded file refreshes, never duplicates.
	if _, err := a.ImageHostLink(ctx, "mnt-1", res.Ref); err != nil {
		t.Fatalf("re-link: %v", err)
	}

	recs, err := a.ListImageHostRecords()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2: %+v", len(recs), recs)
	}
	var up *ImageHostRecord
	for i := range recs {
		if recs[i].Ref == res.Ref {
			up = &recs[i]
		}
		if recs[i].MountName != "我的 OneDrive" || recs[i].ShareURL == "" || recs[i].URL == "" || recs[i].CreatedAt == "" {
			t.Fatalf("record incomplete: %+v", recs[i])
		}
	}
	if up == nil || up.Name != "a.png" || up.Size != int64(len("png-bytes")) {
		t.Fatalf("upload record = %+v", up)
	}

	// Revoke: provider revoke runs, row stays marked revoked.
	if err := a.RevokeImageHostRecord(ctx, up.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if len(p.revoked) != 1 || p.revoked[0] != res.Ref {
		t.Fatalf("provider revoked = %v", p.revoked)
	}
	recs, _ = a.ListImageHostRecords()
	for _, r := range recs {
		if r.ID == up.ID && !r.Revoked {
			t.Fatal("revoked record not marked")
		}
	}
	// Revoking again is a no-op, not an error.
	if err := a.RevokeImageHostRecord(ctx, up.ID); err != nil {
		t.Fatalf("re-revoke: %v", err)
	}

	// Delete removes only the row.
	if err := a.DeleteImageHostRecord(up.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	recs, _ = a.ListImageHostRecords()
	if len(recs) != 1 {
		t.Fatalf("after delete records = %d, want 1", len(recs))
	}
	if err := a.RevokeImageHostRecord(ctx, "img-gone"); err == nil {
		t.Fatal("revoke of missing record accepted")
	}
}

// TestUploadImageHostExpiry (v0.72.26): an expiring upload
// lands in the expire-<n>d subfolder under the date folder
// (v0.72.28), the lifecycle rule prefix covers that path and is
// ensured first, and a permission failure uploads nothing and
// explains the Admin-key requirement.
func TestUploadImageHostExpiry(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	res, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "a.png", []byte("x"), 7, now)
	if err != nil {
		t.Fatalf("expiry upload: %v", err)
	}
	if res.Ref != "ZyDrive图床/2026-12-11/expire-7d/a.png" || res.ExpireDays != 7 ||
		res.ExpiresAt != "2026-12-18T12:00:00Z" {
		t.Fatalf("res = %+v", res)
	}
	if len(p.expiryCalls) != 1 || p.expiryCalls[0] != "ZyDrive图床/2026-12-11/expire-7d:7" {
		t.Fatalf("expiryCalls = %v", p.expiryCalls)
	}
	// Bad lifetime refused.
	if _, err := uploadImageHost(context.Background(), "mnt-test", p, "ZyDrive图床", "a.png", []byte("x"), 3, now); err == nil ||
		!strings.Contains(err.Error(), "有效期只能选") {
		t.Fatalf("bad days err = %v", err)
	}
	// Permission failure: nothing uploaded, Admin explained.
	p2 := newFakeImageHostProvider()
	p2.expiryErr = fmt.Errorf("%w: AccessDenied", storage.ErrImageHostExpiryPermission)
	if _, err := uploadImageHost(context.Background(), "mnt-test", p2, "ZyDrive图床", "a.png", []byte("x"), 1, now); err == nil ||
		!strings.Contains(err.Error(), "Admin") {
		t.Fatalf("permission err = %v", err)
	}
	if len(p2.files) != 0 {
		t.Fatalf("files uploaded despite expiry failure: %v", p2.files)
	}
}

// TestImageHostUploadPrechecks: oversize base64 is
// refused before decoding with the 50 MB limit named,
// and an auth-expired target drive is refused by name
// before any provider work.
func TestImageHostUploadPrechecks(t *testing.T) {
	a := newTestApp(t)
	a.setHandle("mnt-exp", MountHandle{Mount: &domain.Mount{
		ID: "mnt-exp", DisplayName: "过期图床盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountAuthExpired, Caps: domain.Caps{SupportsImageHost: true},
	}})
	_, err := a.ImageHostUpload(context.Background(), "mnt-exp", "", "a.png",
		base64.StdEncoding.EncodeToString([]byte("png")), 0)
	if err == nil || !strings.Contains(err.Error(), "「过期图床盘」的授权已过期") {
		t.Fatalf("expired target err = %v, want named auth-expired", err)
	}

	a.setHandle("mnt-ok", MountHandle{Mount: &domain.Mount{
		ID: "mnt-ok", DisplayName: "健康图床盘", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK, Caps: domain.Caps{SupportsImageHost: true},
	}})
	_, err = a.ImageHostUpload(context.Background(), "mnt-ok", "", "a.png",
		strings.Repeat("A", imageHostMaxBase64Len+4), 0)
	if err == nil || !strings.Contains(err.Error(), "超过 50 MB") {
		t.Fatalf("oversize err = %v, want 50 MB limit named", err)
	}
}

// TestClaimImageHostRefConcurrentSameName: two claims
// for one name (same-second clipboard uploads) get
// different refs — the second stamps instead of racing
// the first onto the same cloud path — and a released
// claim frees the plain name again.
func TestClaimImageHostRefConcurrentSameName(t *testing.T) {
	p := newFakeImageHostProvider()
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.Local)
	ref1, release1, err := claimImageHostRef(context.Background(), "mnt-test", p, "图床", "截图.png", now)
	if err != nil {
		t.Fatalf("claim 1: %v", err)
	}
	ref2, release2, err := claimImageHostRef(context.Background(), "mnt-test", p, "图床", "截图.png", now)
	if err != nil {
		t.Fatalf("claim 2: %v", err)
	}
	if ref1 == ref2 {
		t.Fatalf("concurrent same-name claims both got %q", ref1)
	}
	if ref1 != "图床/截图.png" || !strings.Contains(ref2, "20261228-110000") {
		t.Fatalf("claims = %q, %q; want plain then timestamped", ref1, ref2)
	}
	release2()
	release1()
	ref3, release3, err := claimImageHostRef(context.Background(), "mnt-test", p, "图床", "截图.png", now)
	if err != nil {
		t.Fatalf("claim 3: %v", err)
	}
	defer release3()
	if ref3 != ref1 {
		t.Fatalf("claim after release = %q, want plain name %q again", ref3, ref1)
	}
}
