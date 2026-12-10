// SPDX-License-Identifier: MPL-2.0
// Package domain holds the core models. It depends on no other internal
// package: every other package may depend on domain, never the reverse.
// If a model starts importing a driver or UI package, the extensibility
// of the whole project breaks at the root.
package domain

import "time"

// ProviderKind identifies a cloud backend. Vendor names are only allowed
// in driver directories, account settings pages and capability tables;
// sync, transfer and generic UI must never branch on these values.
type ProviderKind string

const (
	ProviderS3       ProviderKind = "s3"
	ProviderDropbox  ProviderKind = "dropbox"
	ProviderDrive    ProviderKind = "drive"
	ProviderOneDrive ProviderKind = "onedrive"
	ProviderDrime    ProviderKind = "drime"
	// ProviderBox is Box, OAuth 2.0 + REST, v0.9.1.
	ProviderBox ProviderKind = "box"
	// ProviderPCloud is pCloud, OAuth 2.0 + REST (US/EU data
	// centers), v0.9.1.
	ProviderPCloud ProviderKind = "pcloud"
	// ProviderMega is MEGA, encrypted private protocol via the
	// go-mega client library, email+password login, v0.9.1.
	ProviderMega ProviderKind = "mega"
	// ProviderCloud189 is China Telecom Cloud Drive （天翼云盘）,
	// reverse-engineered PC-client protocol (QR-code login first,
	// password login as backup), v0.57.0. No official open API.
	ProviderCloud189 ProviderKind = "cloud189"
	// ProviderLocal is a folder on this machine ("local://..."). It is
	// not a cloud; it only ever runs on the desktop itself.
	ProviderLocal ProviderKind = "local"
	// Reserved for later read-only import (write capabilities all off).
	ProviderFacebook  ProviderKind = "facebook"
	ProviderInstagram ProviderKind = "instagram"
)

// Label is the one human name for a provider kind, shared by
// every place that shows it ("Google Drive", not "drive").
// The frontend has the same table (frontend/src/lib/format.ts,
// providerLabel) — keep the two in sync. Unknown kinds fall
// back to the raw kind string instead of inventing a name.
func (p ProviderKind) Label() string {
	switch p {
	case ProviderS3:
		return "S3/R2"
	case ProviderDropbox:
		return "Dropbox"
	case ProviderDrive:
		return "Google Drive"
	case ProviderOneDrive:
		return "OneDrive"
	case ProviderDrime:
		return "Drime"
	case ProviderBox:
		return "Box"
	case ProviderPCloud:
		return "pCloud"
	case ProviderMega:
		return "MEGA"
	case ProviderCloud189:
		return "天翼云盘"
	case ProviderLocal:
		return "本地文件夹"
	case ProviderFacebook:
		return "Facebook"
	case ProviderInstagram:
		return "Instagram"
	default:
		return string(p)
	}
}

// MountStatus is the health of one mount as shown in the sidebar.
type MountStatus string

const (
	MountOK          MountStatus = "ok"
	MountAuthExpired MountStatus = "auth_expired"
	MountOffline     MountStatus = "offline"
	MountError       MountStatus = "error"
)

// Mount is one account of one cloud as shown in the left sidebar, e.g.
// "工作 Drive". The UI is organised by Mount, not by vendor: one account
// may expose several mounts (e.g. two S3 buckets as two entries).
type Mount struct {
	ID          string       `json:"id"`
	DisplayName string       `json:"displayName"`
	Provider    ProviderKind `json:"provider"`
	AccountID   string       `json:"accountId"` // credential reference, never a secret
	// RootRef is the driver ref of the mount root, as the browse/sync/
	// upload code consumes it: "" (provider root) for S3, Dropbox
	// and Drive, the absolute path for local mounts. It is never a
	// bucket name: S3's driver takes the bucket from its own config,
	// so a bucket here would make the root list "bucket/" inside the
	// bucket instead of the bucket itself (fixed 2026-11-25).
	RootRef string `json:"rootRef"`
	// RootLabel is the display root shown in Settings ("bucket" or
	// "bucket/prefix" for S3, the absolute path for local, "" for
	// Dropbox/Drive). Display only: no browse/sync/upload code may
	// use it as a ref.
	RootLabel string `json:"rootLabel,omitempty"`
	// WorkspaceLabel names the Drime workspace this mount is bound
	// to, derived from the stored non-secret config — "个人空间"
	// when no workspace id was given (workspace 0), "工作区 8762"
	// otherwise. Display only, and it is also the scope the quota
	// numbers belong to: the Drime quota endpoint is workspace-
	// scoped (GET /user/space-usage?workspaceId=N), so the sidebar
	// shows this label next to the quota — a number without its
	// workspace is how a team-workspace mount ends up looking like
	// an account total (fixed 2026-11-25). "" for non-Drime mounts.
	WorkspaceLabel string `json:"workspaceLabel,omitempty"`
	// FamilyCloud marks a 189 mount that serves the family cloud
	// (Phase 7): a second mount of the same account, signed with
	// the family session keys. Display only — the driver reads
	// the cloud type from the stored non-secret config
	// (cloud189_cloud_type=family); the flag is filled from that
	// same config on load so the UI can gate family-only
	// actions (sidebar "添加家庭云" hides on family mounts,
	// the file menu shows "转存到个人云…" only on them).
	// FamilySourceMountID is the personal 189 mount this family
	// mount was created from (same account): the "转存到个人云"
	// destination. "" on personal mounts.
	FamilyCloud         bool   `json:"familyCloud,omitempty"`
	FamilySourceMountID string `json:"familySourceMountId,omitempty"`
	// EndpointHost is the host of the S3-compatible endpoint
	// (e.g. "<account>.r2.cloudflarestorage.com"), derived from the
	// stored non-secret config. Display only: the sidebar uses it
	// to pick the R2 (Cloudflare) or AWS S3 brand mark. It is the
	// public endpoint URL, never a credential.
	EndpointHost string `json:"endpointHost,omitempty"`
	// Group is the sidebar group this mount belongs to (2026-11-24
	// decision). "" means "未分组". Groups are display-only: they
	// never affect tokens, caches or sync.
	Group string `json:"group,omitempty"`
	// SortOrder is the mount's position inside its group (v0.11.0,
	// sidebar drag-sort): 0-based, dense 0..n-1 per group. Only
	// meaningful inside a group; ListMounts orders by it.
	SortOrder int         `json:"sortOrder"`
	Caps      Caps        `json:"caps"`
	Status    MountStatus `json:"status"`
	// LoadError is why the last load (v0.18.0, async startup load)
	// failed, in plain language: a mount that could not be built
	// stays listed with status "error" and this reason, instead of
	// disappearing or failing silently. Runtime-only: it is never
	// persisted to the mounts table, and a successful TestMount /
	// rebuild clears it.
	LoadError string `json:"loadError,omitempty"`
	// ProxyRef selects this mount's proxy (v0.18.0, per-mount
	// proxy): "" follows the global proxy setting, "direct" means
	// no proxy at all, anything else is a proxy-list entry id.
	// Persisted in the mount's config map as "proxy_ref", never
	// as a mounts-table column.
	ProxyRef string `json:"proxyRef"`
	// MountEnabled is the FUSE mount switch (v0.19.0): whether
	// this mount is exposed as a folder under ~/ZyDrive.
	// Persisted in the mount's config map as "mount_enabled"
	// ("1"/"0", missing = off), never as a mounts-table
	// column — the same precedent as ProxyRef / "proxy_ref".
	// Memory-only, filled from the config map on load.
	MountEnabled bool `json:"mountEnabled"`
	// SearchLive is the per-mount live-search switch (§21,
	// v0.21.0): whether this mount may be searched live
	// (server-side) by cross-mount search. Persisted in the
	// mount's config map as "search_live" ("1"/"0", missing =
	// on), never as a mounts-table column — the same
	// precedent as MountEnabled / "mount_enabled".
	// Memory-only, filled from the config map on load; the
	// Settings page reads it straight off the Mount, so the
	// switch it shows is the persisted value, never a guess.
	SearchLive bool `json:"searchLive"`
	// Verified is whether the mount passed a connection probe at
	// least once (C, one-page form): mounts saved from the wizard
	// after a passed test are verified; mounts saved without a
	// passed test (user chose "先保存、后测试") are unverified and
	// the sidebar + Settings mark them "未验证" until TestMount
	// passes. Mounts saved before this field existed were all
	// probe-verified at save time, so the DB default is 1.
	Verified  bool      `json:"verified"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// MountSummary is the lightweight shape of a saved mount (v0.40.0):
// just enough for the sidebar to render loading skeletons grouped
// like the real cards — id, name, group, sort order. No provider
// construction, no network: it comes straight from the mounts
// table, so it is available the moment the window opens, before
// any mount has finished loading.
type MountSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Group       string `json:"group"`
	SortOrder   int    `json:"sortOrder"`
}

// MountQuota is one mount's storage usage as returned by the batch
// GetMountQuotas Bind (one call, per-mount isolation: a failure on
// one mount never blocks the others). Used/Total are bytes.
// Unlimited is set when the provider has no quota API at all
// (S3/R2): the UI shows "不限量", never a made-up number.
// IsLocalDisk is set for local-folder mounts: the numbers are the
// disk the folder sits on (total disk size, used disk space), not
// a cloud quota, and the UI says so. Error is non-empty when the
// quota fetch failed for this mount: the UI shows "容量暂不可用"
// for that mount only.
type MountQuota struct {
	MountID string `json:"mountId"`
	Used    int64  `json:"used"`
	Total   int64  `json:"total"`
	// OrgUsed is the organization-wide usage when Total is a
	// pooled organization cap (Google Workspace pooled storage:
	// Used is the individual's Drive usage, OrgUsed/Total are
	// the organization's). Zero when not applicable.
	OrgUsed     int64  `json:"orgUsed,omitempty"`
	Unlimited   bool   `json:"unlimited"`
	IsLocalDisk bool   `json:"isLocalDisk"`
	Error       string `json:"error,omitempty"`
}
