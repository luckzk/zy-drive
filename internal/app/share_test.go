// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// share_test.go — the app-layer share + presigned paths (v0.22.0).
// The fake MEGA driver stands in for a Sharer + ShareRevoker +
// Presigner cloud; the local driver stands in for a cloud with
// none of the three, so the "not supported" errors are exercised
// for real instead of asserted against a stub.

// Share mints a fake public link and records it, so RevokeShare
// has something real to delete.
func (f *fakeMegaProvider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	if _, ok := f.files[strings.Trim(ref, "/")]; !ok {
		return storage.ShareInfo{}, fmt.Errorf("fake mega: no such file %q", ref)
	}
	f.shares[strings.Trim(ref, "/")] = true
	return storage.ShareInfo{URL: "https://fake.test/s/" + strings.Trim(ref, "/")}, nil
}

// RevokeShare deletes the recorded link; revoking a file with no
// link is success, like the real drivers.
func (f *fakeMegaProvider) RevokeShare(ctx context.Context, ref string) error {
	delete(f.shares, strings.Trim(ref, "/"))
	return nil
}

// ListShares returns the recorded links (v0.26.0 test double for
// the ShareLister app path): the first file carries an expiry,
// the rest none — so the app's RFC3339 passthrough and its
// empty-means-no-expiry rule are both exercised.
func (f *fakeMegaProvider) ListShares(ctx context.Context) ([]storage.SharedItem, error) {
	if f.failListShares {
		return nil, fmt.Errorf("fake mega: list shares failed")
	}
	var out []storage.SharedItem
	for ref := range f.shares {
		it := storage.SharedItem{Ref: ref, Name: ref, URL: "https://fake.test/s/" + strings.Trim(ref, "/")}
		if ref == "a.txt" {
			it.ExpiresAt = time.Now().Add(24 * time.Hour).Truncate(time.Second)
			// a.txt is the password-protected link (v0.53.0):
			// the app must pass HasPassword through untouched.
			it.HasPassword = true
		}
		out = append(out, it)
	}
	return out, nil
}

// PresignedURL mints a fake direct link expiring in one hour.
func (f *fakeMegaProvider) PresignedURL(ctx context.Context, ref string) (string, time.Time, error) {
	if _, ok := f.files[strings.Trim(ref, "/")]; !ok {
		return "", time.Time{}, fmt.Errorf("fake mega: no such file %q", ref)
	}
	return "https://fake.test/d/" + strings.Trim(ref, "/"), time.Now().Add(time.Hour), nil
}

func TestShareLinkRevokePresignedFakeMega(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsShare: true, SupportsPresignedURL: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	ctx := context.Background()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	link, err := a.ShareLink(ctx, m.ID, "a.txt")
	if err != nil {
		t.Fatalf("ShareLink: %v", err)
	}
	if link.URL != "https://fake.test/s/a.txt" {
		t.Fatalf("ShareLink URL: got %q", link.URL)
	}
	if link.ExpiresAt != "" {
		t.Fatalf("ShareLink ExpiresAt: got %q, want empty (no expiry)", link.ExpiresAt)
	}
	if !link.CanRevoke {
		t.Fatalf("ShareLink CanRevoke: got false, want true")
	}
	if link.RevokeScope != "this" {
		t.Fatalf("ShareLink RevokeScope: got %q, want \"this\" (fake MEGA revokes exactly its own link)", link.RevokeScope)
	}
	if !p.shares["a.txt"] {
		t.Fatalf("ShareLink did not record the link on the provider")
	}
	if err := a.RevokeShare(ctx, m.ID, "a.txt"); err != nil {
		t.Fatalf("RevokeShare: %v", err)
	}
	if p.shares["a.txt"] {
		t.Fatalf("RevokeShare left the link behind")
	}
	// Revoking again is already gone: success, not an error.
	if err := a.RevokeShare(ctx, m.ID, "a.txt"); err != nil {
		t.Fatalf("RevokeShare again: %v", err)
	}
	presigned, err := a.PresignedURL(ctx, m.ID, "a.txt")
	if err != nil {
		t.Fatalf("PresignedURL: %v", err)
	}
	if presigned.URL != "https://fake.test/d/a.txt" {
		t.Fatalf("PresignedURL URL: got %q", presigned.URL)
	}
	if presigned.ExpiresAt == "" {
		t.Fatalf("PresignedURL ExpiresAt: got empty, want a real expiry")
	}
	if exp, err := time.Parse(time.RFC3339, presigned.ExpiresAt); err != nil {
		t.Fatalf("PresignedURL ExpiresAt not RFC3339: %q (%v)", presigned.ExpiresAt, err)
	} else if d := time.Until(exp); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("PresignedURL ExpiresAt %v is not ~1h out", exp)
	}
}

func TestListSharesFakeMega(t *testing.T) {
	resetFakeMegaFileOps(t)
	fakeMegaCaps = domain.Caps{CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsShare: true, SupportsShareList: true}
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	ctx := context.Background()
	if _, err := p.Upload(ctx, "a.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := p.Upload(ctx, "b.txt", strings.NewReader("v1"), 2); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := a.ShareLink(ctx, m.ID, "a.txt"); err != nil {
		t.Fatalf("ShareLink a.txt: %v", err)
	}
	if _, err := a.ShareLink(ctx, m.ID, "b.txt"); err != nil {
		t.Fatalf("ShareLink b.txt: %v", err)
	}
	items, err := a.ListShares(ctx, m.ID)
	if err != nil {
		t.Fatalf("ListShares: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("ListShares: got %d items, want 2", len(items))
	}
	byRef := map[string]SharedFile{}
	for _, it := range items {
		byRef[it.Ref] = it
	}
	if byRef["a.txt"].URL != "https://fake.test/s/a.txt" {
		t.Fatalf("a.txt URL: got %q", byRef["a.txt"].URL)
	}
	if byRef["a.txt"].ExpiresAt == "" {
		t.Fatalf("a.txt ExpiresAt: got empty, want the expiry the provider reported")
	}
	if !byRef["a.txt"].HasPassword {
		t.Fatalf("a.txt HasPassword: got false, want true (the provider reported a password link)")
	}
	if byRef["b.txt"].HasPassword {
		t.Fatalf("b.txt HasPassword: got true, want false (no password reported)")
	}
	if exp, err := time.Parse(time.RFC3339, byRef["a.txt"].ExpiresAt); err != nil {
		t.Fatalf("a.txt ExpiresAt not RFC3339: %q (%v)", byRef["a.txt"].ExpiresAt, err)
	} else if d := time.Until(exp); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("a.txt ExpiresAt %v is not ~24h out", exp)
	}
	if byRef["b.txt"].URL != "https://fake.test/s/b.txt" {
		t.Fatalf("b.txt URL: got %q", byRef["b.txt"].URL)
	}
	if byRef["b.txt"].ExpiresAt != "" {
		t.Fatalf("b.txt ExpiresAt: got %q, want empty (no expiry)", byRef["b.txt"].ExpiresAt)
	}
}

func TestListSharesUnsupportedLocal(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	// The local driver implements no ShareLister: the list must
	// fail with a plain-language "not supported".
	if _, err := a.ListShares(ctx, domain.LocalMountID); err == nil || !strings.Contains(err.Error(), "不支持列出已分享文件") {
		t.Fatalf("ListShares on local: got err %v, want '不支持列出已分享文件'", err)
	}
}

// TestListSharesFailureIsHumanLanguage: a list failure must reach
// the UI as one plain-language sentence, never the raw provider
// error (no "fake mega", no "storage:" op name).
func TestListSharesFailureIsHumanLanguage(t *testing.T) {
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	p := fakeMegaProviderOf(t, a, m.ID)
	p.failListShares = true
	ctx := context.Background()
	_, err := a.ListShares(ctx, m.ID)
	if err == nil {
		t.Fatal("ListShares with a failing provider must fail")
	}
	if !strings.Contains(err.Error(), "列出已分享文件失败") {
		t.Fatalf("ListShares error: got %q, want it to start with the human action", err.Error())
	}
	for _, raw := range []string{"fake mega", "storage:"} {
		if strings.Contains(err.Error(), raw) {
			t.Fatalf("ListShares error echoes raw text %q: %q", raw, err.Error())
		}
	}
}

func TestSharePresignedUnsupportedLocal(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	// The local driver implements neither Sharer nor Presigner:
	// every one of the three methods must fail with a
	// plain-language "not supported", never a half-built result.
	if _, err := a.ShareLink(ctx, domain.LocalMountID, "x.txt"); err == nil || !strings.Contains(err.Error(), "不支持分享链接") {
		t.Fatalf("ShareLink on local: got err %v, want '不支持分享链接'", err)
	}
	if err := a.RevokeShare(ctx, domain.LocalMountID, "x.txt"); err == nil || !strings.Contains(err.Error(), "不支持分享链接") {
		t.Fatalf("RevokeShare on local: got err %v, want '不支持分享链接'", err)
	}
	if _, err := a.PresignedURL(ctx, domain.LocalMountID, "x.txt"); err == nil || !strings.Contains(err.Error(), "不支持预签名链接") {
		t.Fatalf("PresignedURL on local: got err %v, want '不支持预签名链接'", err)
	}
}

// TestShareLinkFailureIsHumanLanguage: a share failure must reach
// the UI as one plain-language sentence, never the raw provider
// error (no "fake mega", no "storage:" op name). The raw error
// still goes to the log — that half is covered by the log.Printf
// calls in share.go, not asserted here.
func TestShareLinkFailureIsHumanLanguage(t *testing.T) {
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	ctx := context.Background()
	_, err := a.ShareLink(ctx, m.ID, "gone.txt")
	if err == nil {
		t.Fatal("ShareLink of a missing file must fail")
	}
	if !strings.Contains(err.Error(), "创建分享链接失败") {
		t.Fatalf("ShareLink error: got %q, want it to start with the human action", err.Error())
	}
	for _, raw := range []string{"fake mega", "storage:", "no such file"} {
		if strings.Contains(err.Error(), raw) {
			t.Fatalf("ShareLink error echoes raw text %q: %q", raw, err.Error())
		}
	}
}

// TestPresignedURLMissingFileIsHumanLanguage: presigning a file
// that no longer exists must fail with the human "not found"
// wording, not a bare provider error — and must not mint a link
// that would open to a 404.
func TestPresignedURLMissingFileIsHumanLanguage(t *testing.T) {
	a := newTestApp(t)
	registerFakeMega(t)
	m := addFakeMegaMount(t, a)
	ctx := context.Background()
	_, err := a.PresignedURL(ctx, m.ID, "gone.txt")
	if err == nil {
		t.Fatal("PresignedURL of a missing file must fail, not mint a dead link")
	}
	if !strings.Contains(err.Error(), "生成预签名链接失败：找不到这个位置") {
		t.Fatalf("PresignedURL error: got %q, want the human not-found wording", err.Error())
	}
}

// TestAnonymousSharePolicyWording: a SharePoint createLink
// refusal reads as the organisation sharing policy with a
// way out, while a personal OneDrive ordinary 403 keeps
// the generic permission wording (no organisation blame),
// and an explicit anonymous-sharing refusal on OneDrive
// still gets the policy wording.
func TestAnonymousSharePolicyWording(t *testing.T) {
	raw := fmt.Errorf("storage: sharepoint.Share: graph api 403 (accessDenied): raw english")
	wording, ok := anonymousSharePolicyWording("创建分享链接", domain.ProviderSharePoint, raw)
	if !ok || !strings.Contains(wording, "组织或站点策略") || !strings.Contains(wording, "Anyone") || strings.Contains(wording, "raw english") {
		t.Errorf("sharepoint 403 wording = %q ok=%v", wording, ok)
	}
	if _, ok := anonymousSharePolicyWording("创建分享链接", domain.ProviderOneDrive, raw); ok {
		t.Error("onedrive bare 403 must not blame organisation policy")
	}
	explicit := fmt.Errorf("storage: onedrive.Share: graph api 400 (invalidRequest): Anonymous link support may be disabled by an administrator")
	wording, ok = anonymousSharePolicyWording("生成图床直链", domain.ProviderOneDrive, explicit)
	if !ok || !strings.Contains(wording, "不允许匿名分享") {
		t.Errorf("onedrive explicit wording = %q ok=%v", wording, ok)
	}
	if _, ok := anonymousSharePolicyWording("创建分享链接", domain.ProviderSharePoint, fmt.Errorf("graph api 404 (itemNotFound): gone")); ok {
		t.Error("sharepoint 404 must not read as sharing policy")
	}
}

// TestRevokeSharePolicyWording: same kind discipline on the
// revoke side (inherited link / no manage permission).
func TestRevokeSharePolicyWording(t *testing.T) {
	raw := fmt.Errorf("storage: sharepoint.RevokeShare: graph api 403 (notAllowed): raw english")
	wording, ok := revokeSharePolicyWording(domain.ProviderSharePoint, raw)
	if !ok || !strings.Contains(wording, "管理访问") || strings.Contains(wording, "raw english") {
		t.Errorf("sharepoint revoke wording = %q ok=%v", wording, ok)
	}
	if _, ok := revokeSharePolicyWording(domain.ProviderOneDrive, fmt.Errorf("graph api 403 (accessDenied): x")); ok {
		t.Error("onedrive bare 403 revoke must keep generic wording")
	}
}
