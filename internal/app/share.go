// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// share.go — share links + presigned URLs (v0.22.0) and the
// share page's list of shared files (v0.26.0).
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
	case domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderDropbox, domain.ProviderPCloud:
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

// anonymousSharePolicyWording recognises a createLink refusal
// that is (almost certainly) the organisation's sharing
// policy, not a broken file: Share / image-host mint only
// anonymous ("Anyone with the link") links, and on
// SharePoint / work-school drives both the tenant and the
// site must allow Anyone links or Graph refuses. The raw
// Graph error stays in the log; the UI gets the likely
// cause and the way out. SharePoint mounts get the policy
// wording on any 403-class refusal (a document library is
// always an organisation tenant, and a bare "没有权限，请
// 检查授权范围" sends the user to re-authorise pointlessly);
// a OneDrive mount only on explicit anonymous/sharing
// signals, so a personal account's ordinary permission
// failure keeps humanCloudError's wording. what is the
// action phrase ("创建分享链接" / "生成图床直链").
func anonymousSharePolicyWording(what string, kind domain.ProviderKind, err error) (string, bool) {
	low := strings.ToLower(err.Error())
	explicit := strings.Contains(low, "anonymous") ||
		strings.Contains(low, "sharingdisabled") ||
		strings.Contains(low, "sharing disabled") ||
		strings.Contains(low, "external sharing")
	forbidden := containsHTTPCode(err.Error(), "403") ||
		strings.Contains(low, "accessdenied") ||
		strings.Contains(low, "access denied") ||
		strings.Contains(low, "notallowed") ||
		strings.Contains(low, "not allowed")
	switch {
	case kind == domain.ProviderSharePoint && (explicit || forbidden):
		return what + "失败：大概率是组织或站点策略不允许「任何人」匿名链接（ZyDrive 的分享只创建匿名链接）。请联系管理员在 SharePoint 管理中心把组织与这个站点的外部分享都开到 Anyone，或改在 SharePoint 网页端创建组织内链接", true
	case kind == domain.ProviderOneDrive && explicit:
		return what + "失败：这个账号不允许匿名分享（工作/学校账号常被管理员禁用外部分享），请联系管理员开启，或改在 OneDrive 网页端创建组织内链接", true
	}
	return "", false
}

// revokeSharePolicyWording is the revoke-side counterpart:
// deleting a link permission can be refused because the
// link was inherited from a parent folder/site (Graph only
// deletes direct grants) or the account may not manage
// sharing on the item. Same kind discipline as above.
func revokeSharePolicyWording(kind domain.ProviderKind, err error) (string, bool) {
	low := strings.ToLower(err.Error())
	explicit := strings.Contains(low, "inherited") ||
		strings.Contains(low, "notallowed") ||
		strings.Contains(low, "not allowed")
	forbidden := containsHTTPCode(err.Error(), "403") ||
		strings.Contains(low, "accessdenied") ||
		strings.Contains(low, "access denied")
	switch {
	case kind == domain.ProviderSharePoint && (explicit || forbidden):
		return "撤销分享链接失败：大概率是这条链接从上级文件夹或站点继承而来、或你的账号没有管理这个文件分享的权限。请到 SharePoint 网页端这个文件的「管理访问」里删除链接，或联系站点管理员", true
	case kind == domain.ProviderOneDrive && explicit:
		return "撤销分享链接失败：大概率是这条链接从上级文件夹继承而来、或账号没有管理分享的权限。请到 OneDrive 网页端这个文件的「管理访问」里删除链接", true
	}
	return "", false
}

// ShareLink creates a public share link for one file. Only mounts
// whose driver implements storage.Sharer offer this
// (Caps.SupportsShare); anything else gets a plain-language
// "not supported" instead of a half-built link.
func (a *App) ShareLink(ctx context.Context, mountID, ref string) (ShareLink, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: ShareLink mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return ShareLink{}, fmt.Errorf("app: %s", humanCloudError("创建分享链接", providerKindOf(a, mountID), err))
	}
	s, ok := p.(storage.Sharer)
	if !ok {
		return ShareLink{}, fmt.Errorf("app: 这个网盘不支持分享链接")
	}
	info, err := s.Share(ctx, ref)
	if err != nil {
		log.Printf("share: ShareLink mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		if strings.Contains(err.Error(), "cannot share a folder") {
			return ShareLink{}, fmt.Errorf("app: 创建分享链接失败：这个网盘只能分享文件，文件夹不能分享")
		}
		if wording, ok := anonymousSharePolicyWording("创建分享链接", providerKindOf(a, mountID), err); ok {
			return ShareLink{}, fmt.Errorf("app: %s", wording)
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
		log.Printf("share: RevokeShare mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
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
		log.Printf("share: RevokeShare mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		if wording, ok := revokeSharePolicyWording(providerKindOf(a, mountID), err); ok {
			return fmt.Errorf("app: %s", wording)
		}
		return fmt.Errorf("app: %s", humanCloudError("撤销分享链接", providerKindOf(a, mountID), err))
	}
	// 图床 history rows for this file die with the share
	// (v0.72.24); marking is best-effort, the revoke already
	// succeeded either way.
	if a.DB != nil {
		if err := a.DB.MarkImageHostLinkRevoked(mountID, ref); err != nil {
			log.Printf("share: mark image host revoked mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		}
	}
	return nil
}

// SharedFile is one listed share for the share page (v0.26.0):
// the file or folder a public link points at, the link itself,
// and the real expiry when the provider reports one ("" = the
// provider reported no expiry — the UI must say "有效期未知",
// never assert "长期有效"). Ref is the driver-native ref, so the
// page can pass it back to RevokeShare or Browse.
type SharedFile struct {
	Ref       string `json:"ref"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt,omitempty"` // RFC3339, "" = no expiry reported
	IsDir     bool   `json:"isDir"`
	// HasPassword (v0.53.0): the link needs a password to open.
	// False means "not reported" — only Dropbox reports it;
	// pCloud's list API has no password field at all.
	HasPassword bool `json:"hasPassword,omitempty"`
}

// ListShares lists every shared link on one mount. Only mounts
// whose driver implements storage.ShareLister offer this
// (Caps.SupportsShareList — Dropbox and pCloud only); anything
// else gets a plain-language "not supported" instead of a
// half-built list. Failures are reported in plain language only:
// the raw provider error is logged and the UI gets
// humanCloudError's wording, never the raw English text.
func (a *App) ListShares(ctx context.Context, mountID string) ([]SharedFile, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: ListShares mount=%s: %v", mountID, err)
		return nil, fmt.Errorf("app: %s", humanCloudError("列出已分享文件", providerKindOf(a, mountID), err))
	}
	l, ok := p.(storage.ShareLister)
	if !ok {
		return nil, fmt.Errorf("app: 这个网盘不支持列出已分享文件")
	}
	items, err := l.ListShares(ctx)
	if err != nil {
		log.Printf("share: ListShares mount=%s: %v", mountID, err)
		return nil, fmt.Errorf("app: %s", humanCloudError("列出已分享文件", providerKindOf(a, mountID), err))
	}
	out := make([]SharedFile, 0, len(items))
	for _, it := range items {
		sf := SharedFile{Ref: it.Ref, Name: it.Name, URL: it.URL, IsDir: it.IsDir, HasPassword: it.HasPassword}
		if !it.ExpiresAt.IsZero() {
			sf.ExpiresAt = it.ExpiresAt.Format(time.RFC3339)
		}
		out = append(out, sf)
	}
	return out, nil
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
		log.Printf("share: PresignedURL mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	pr, ok := p.(storage.Presigner)
	if !ok {
		return PresignedLink{}, fmt.Errorf("app: 这个网盘不支持预签名链接")
	}
	if _, err := p.Stat(ctx, ref); err != nil {
		log.Printf("share: PresignedURL stat mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	u, exp, err := pr.PresignedURL(ctx, ref)
	if err != nil {
		log.Printf("share: PresignedURL mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return PresignedLink{}, fmt.Errorf("app: %s", humanCloudError("生成预签名链接", providerKindOf(a, mountID), err))
	}
	out := PresignedLink{URL: u}
	if !exp.IsZero() {
		out.ExpiresAt = exp.Format(time.RFC3339)
	}
	return out, nil
}

// ImageHostLink is the 图床 result (v0.72.19, OneDrive pilot):
// a direct content URL that embeds in <img>/Markdown. The file
// is publicly reachable by anyone holding the URL until the
// share is revoked (RevokeShare, same as any share link).
type ImageHostLink struct {
	URL       string `json:"url"`
	ShareURL  string `json:"shareUrl,omitempty"`
	CanRevoke bool   `json:"canRevoke"`
}

// ImageHostLink mints a direct image-hosting URL for one file.
// Only mounts whose driver implements storage.ImageHoster offer
// this (Caps.SupportsImageHost — OneDrive only in the pilot).
// The common failure is a work/school tenant forbidding
// anonymous links; that gets its own plain-language wording
// instead of the generic cloud error.
func (a *App) ImageHostLink(ctx context.Context, mountID, ref string) (ImageHostLink, error) {
	p, err := a.ProviderFor(mountID)
	if err != nil {
		log.Printf("share: ImageHostLink mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		return ImageHostLink{}, fmt.Errorf("app: %s", humanCloudError("生成图床直链", providerKindOf(a, mountID), err))
	}
	h, ok := p.(storage.ImageHoster)
	if !ok {
		return ImageHostLink{}, fmt.Errorf("app: 这个网盘还不支持图床直链")
	}
	links, err := h.ImageDirectLink(ctx, ref)
	if err != nil {
		log.Printf("share: ImageHostLink mount=%s ref=%s: %v", mountID, logRef(mountID, ref), err)
		if errors.Is(err, storage.ErrImageHostNeedsPublicDomain) {
			return ImageHostLink{}, fmt.Errorf("app: 这个 S3/R2 网盘还没填公开访问域名：编辑这个网盘，填上绑定的自定义域名或 pub-xxx.r2.dev 地址（桶需开启公开访问，建议单独建一个桶放图床）")
		}
		if wording, ok := anonymousSharePolicyWording("生成图床直链", providerKindOf(a, mountID), err); ok {
			return ImageHostLink{}, fmt.Errorf("app: %s。图床直链需要任何人可查看的链接，也可以换一个网盘做图床", wording)
		}
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "anonymous") || strings.Contains(low, "sharingdisabled") ||
			strings.Contains(low, "not allowed") || strings.Contains(low, "accessdenied") {
			return ImageHostLink{}, fmt.Errorf("app: 生成图床直链失败：这个账号不允许匿名分享（工作/学校账号常被管理员禁用），图床直链需要任何人可查看的链接")
		}
		return ImageHostLink{}, fmt.Errorf("app: %s", humanCloudError("生成图床直链", providerKindOf(a, mountID), err))
	}
	out := ImageHostLink{URL: links.DirectURL, ShareURL: links.ShareURL}
	if _, ok := p.(storage.ShareRevoker); ok {
		out.CanRevoke = true
	}
	// History (v0.72.24): right-click mints are recorded too.
	// Name/size are best-effort — a failed Stat never blocks
	// handing back the link that was just minted.
	name, size := path.Base(ref), int64(-1)
	if node, serr := p.Stat(ctx, ref); serr == nil {
		if node.Name != "" {
			name = node.Name
		}
		size = node.Size
	}
	a.recordImageHostLink(mountID, ref, name, size, links.DirectURL, links.ShareURL, 0, "")
	return out, nil
}
