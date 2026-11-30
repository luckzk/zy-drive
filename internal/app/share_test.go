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
