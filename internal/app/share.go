// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"fmt"
	"time"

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

// ShareLink is the Inspector's share result: the public URL, the
// real expiry when the provider reports one ("" = the link does
// not expire), and whether this app can revoke the link again.
type ShareLink struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt,omitempty"` // RFC3339, "" = no expiry
	CanRevoke bool   `json:"canRevoke"`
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
		return ShareLink{}, err
	}
	s, ok := p.(storage.Sharer)
	if !ok {
		return ShareLink{}, fmt.Errorf("app: 这个网盘不支持分享链接")
	}
	info, err := s.Share(ctx, ref)
	if err != nil {
		return ShareLink{}, fmt.Errorf("app: 创建分享链接失败：%w", err)
	}
	out := ShareLink{URL: info.URL}
	if _, ok := p.(storage.ShareRevoker); ok {
		out.CanRevoke = true
	}
	if !info.ExpiresAt.IsZero() {
		out.ExpiresAt = info.ExpiresAt.Format(time.RFC3339)
	}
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
		return err
	}
	if _, ok := p.(storage.Sharer); !ok {
		return fmt.Errorf("app: 这个网盘不支持分享链接")
	}
	r, ok := p.(storage.ShareRevoker)
	if !ok {
		return fmt.Errorf("app: 这个网盘的分享链接创建后无法从这里撤销，请到该网盘官网的分享管理里删除")
	}
	if err := r.RevokeShare(ctx, ref); err != nil {
		return fmt.Errorf("app: 撤销分享链接失败：%w", err)
	}
	return nil
}

// PresignedURL mints a short-lived direct download URL for one
// file, with its real expiry. Only mounts whose driver implements
// storage.Presigner offer this (Caps.SupportsPresignedURL — S3/R2
// only); a cloud whose only short-lived URL is a preview-internal
// one with no API-reported expiry is honestly excluded.
func (a *App) PresignedURL(ctx context.Context, mountID, ref string) (PresignedLink, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		return PresignedLink{}, err
	}
	pr, ok := p.(storage.Presigner)
	if !ok {
		return PresignedLink{}, fmt.Errorf("app: 这个网盘不支持预签名链接")
	}
	u, exp, err := pr.PresignedURL(ctx, ref)
	if err != nil {
		return PresignedLink{}, fmt.Errorf("app: 生成预签名链接失败：%w", err)
	}
	out := PresignedLink{URL: u}
	if !exp.IsZero() {
		out.ExpiresAt = exp.Format(time.RFC3339)
	}
	return out, nil
}
