// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// share.go — share links + presigned URLs (v0.22.0).
//
// The Inspector offers these only where Caps says so
// (SupportsShare / SupportsPresignedURL), and the backend
// re-checks the interface here — a mount whose driver lost the
// implementation reports "not supported" instead of failing
// halfway through. Sharing and revoking are separate
// capabilities on purpose: a driver can mint links without any
// "delete the link" call (MEGA), and then the UI shows the link
// with a note that it can only be removed from that cloud's own
// web UI, never a dead revoke button.
//
// Failures are reported in plain language only: the raw provider
// error is logged (log.Printf) and the UI gets
// humanCloudError's wording, never the raw English text with its
// operation names and HTTP codes.

// ShareLink is the Inspector's share result: the public URL, the
// real expiry when the provider reports one ("" = the provider
// reported no expiry — the UI must say "有效期未知", never
// assert "长期有效"), and whether this app can revoke the link
// again.
type ShareLink struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt,omitempty"` // RFC3339, "" = no expiry reported
	CanRevoke bool   `json:"canRevoke"`
	// RevokeScope tells the UI how wide a revoke is, so the
	// confirm copy can be honest: "all" means revoking deletes
	// every share link on this file, not just the one shown here
	// (OneDrive/Dropbox/pCloud cannot address a single link);
	// "this" means only this file's own link is removed
	// (Drive/Box/Drime).
	RevokeScope string `json:"revokeScope,omitempty"` // "all" or "this"
}

// revokeScopeFor reports how wide a revoke is for one provider
// kind (see ShareLink.RevokeScope).
func revokeScopeFor(kind domain.ProviderKind) string {
	switch kind {
	case domain.ProviderOneDrive, domain.ProviderDropbox, domain.ProviderPCloud:
		return "all"
	default:
		return "this"
	}
}

// PresignedLink is a short-lived direct download URL the user can
// copy out of the app. ExpiresAt is always set: a Presigner must
// report a real expiry, so the UI never invents one.
type PresignedLink struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt,omitempty"` // RFC3339
}

// ShareLink creates a public share link for one file. Only mounts
// whose driver implements storage.Sharer offer this
// (Caps.SupportsShare); anything else gets a plain-language
// "not supported" instead of a half-built link.
func (a *App) ShareLink(ctx context.Context, mountID, ref string) (ShareLink, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: ShareLink mount=%s ref=%s: %v", mountID, ref, err)
		return ShareLink{}, fmt.Errorf("app: %s", humanCloudError("创建分享链接", providerKindOf(a, mountID), err))
	}
	s, ok := p.(storage.Sharer)
	if !ok {
		return ShareLink{}, fmt.Errorf("app: 这个网盘不支持分享链接")
	}
	info, err := s.Share(ctx, ref)
	if err != nil {
		log.Printf("share: ShareLink mount=%s ref=%s: %v", mountID, ref, err)
		if strings.Contains(err.Error(), "cannot share a folder") {
			return ShareLink{}, fmt.Errorf("app: 创建分享链接失败：这个网盘只能分享文件，文件夹不能分享")
		}
		return ShareLink{}, fmt.Errorf("app: %s", humanCloudError("创建分享链接", providerKindOf(a, mountID), err))
	}
	out := ShareLink{URL: info.URL}
	if _, ok := p.(storage.ShareRevoker); ok {
		out.CanRevoke = true
	}
	if !info.ExpiresAt.IsZero() {
		out.ExpiresAt = info.ExpiresAt.Format(time.RFC3339)
	}
	out.RevokeScope = revokeScopeFor(providerKindOf(a, mountID))
	return out, nil
}

// RevokeShare deletes the share link for one file. It distinguishes
// three cases, because the UI shows a different message for each:
// the mount cannot share at all, it can share but the link can
// only be removed from the cloud's own web UI, or it can revoke
// here and the revoke itself failed.
func (a *App) RevokeShare(ctx context.Context, mountID, ref string) error {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: RevokeShare mount=%s ref=%s: %v", mountID, ref, err)
		return fmt.Errorf("app: %s", humanCloudError("撤销分享链接", providerKindOf(a, mountID), err))
	}
	if _, ok := p.(storage.Sharer); !ok {
		return fmt.Errorf("app: 这个网盘不支持分享链接")
	}
	r, ok := p.(storage.ShareRevoker)
	if !ok {
		return fmt.Errorf("app: 这个网盘的分享链接创建后无法从这里撤销，请到该网盘官网的分享管理里删除")
	}
	if err := r.RevokeShare(ctx, ref); err != nil {
		log.Printf("share: RevokeShare mount=%s ref=%s: %v", mountID, ref, err)
		return fmt.Errorf("app: %s", humanCloudError("撤销分享链接", providerKindOf(a, mountID), err))
	}
	return nil
}

// PresignedURL mints a short-lived direct download URL for one
// file, with its real expiry. Only mounts whose driver implements
// storage.Presigner offer this (Caps.SupportsPresignedURL — S3/R2
// only); a cloud whose only short-lived URL is a preview-internal
// one with no API-reported expiry is honestly excluded.
//
// The object is Stat'ed first: presigning is purely local
// signing, so without the check a file deleted after the
// Inspector opened would still mint a link that opens to a 404.
func (a *App) PresignedURL(ctx context.Context, mountID, ref string) (PresignedLink, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: PresignedURL mount=%s ref=%s: %v", mountID, ref, err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	pr, ok := p.(storage.Presigner)
	if !ok {
		return PresignedLink{}, fmt.Errorf("app: 这个网盘不支持预签名链接")
	}
	if _, err := p.Stat(ctx, ref); err != nil {
		log.Printf("share: PresignedURL stat mount=%s ref=%s: %v", mountID, ref, err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	u, exp, err := pr.PresignedURL(ctx, ref)
	if err != nil {
		log.Printf("share: PresignedURL mount=%s ref=%s: %v", mountID, ref, err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	out := PresignedLink{URL: u}
	if !exp.IsZero() {
		out.ExpiresAt = exp.Format(time.RFC3339)
	}
	return out, nil
}
