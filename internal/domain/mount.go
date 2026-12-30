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
	// ProviderSharePoint is a SharePoint document library
	// (work/school account only), served by the OneDrive
	// Graph driver with a fixed drive id. It is a separate
	// kind — not an OneDrive subtype — so only it carries
	// the Sites.ReadWrite.All scope and the free-tier
	// per-cloud account count stays separate.
	ProviderSharePoint ProviderKind = "sharepoint"
	ProviderDrime      ProviderKind = "drime"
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
	case ProviderSharePoint:
		return "SharePoint"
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
	// WorkspaceID is the Drime workspace id this mount is bound
	// to ("0" = personal space), from the stored non-secret
	// config. The add-mount wizard uses it to mark workspaces
	// that are already added; "" for non-Drime mounts.
	WorkspaceID string `json:"workspaceId,omitempty"`
	// DrimeAccountID is which Drime account this mount's token
	// belongs to (GET /users/me id, non-secret, from the stored
	// config). The add-mount wizard uses it to mark already-added
	// workspaces per account: a second account's personal space
	// (also workspace id 0) is not already added. "" for
	// non-Drime mounts and Drime mounts saved before the identity
	// was recorded (re-authorizing backfills it).
	DrimeAccountID string `json:"drimeAccountId,omitempty"`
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
	// CloudflareAccountID / HasCloudflareToken (v0.72.25, R2
	// free-tier monitoring): an S3 mount on a Cloudflare R2
	// endpoint may carry a Cloudflare Account ID (non-secret,
	// persisted in the config map) plus an API token (secret,
	// encrypted blob only — the Mount carries just whether one
	// is saved, so the edit dialog can say "已保存，留空不改"
	// without the token ever reaching the frontend). Both are
	// display/edit only; the driver reads them from its config.
	CloudflareAccountID string `json:"cloudflareAccountId,omitempty"`
	HasCloudflareToken  bool   `json:"hasCloudflareToken,omitempty"`
	// PublicDomain is the S3/R2 mount's public-access domain
	// for image hosting (v0.72.26): a custom domain bound to
	// the bucket or its pub-xxx.r2.dev address. Non-secret,
	// persisted in the config map; the driver builds direct
	// links as domain + key. "" = image hosting not set up
	// on this mount yet (the 图床 page says so instead of
	// uploading into a bucket nobody can read).
	PublicDomain string `json:"publicDomain,omitempty"`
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
	// FPEnabled is the Apple File Provider switch (v0.73.0):
	// whether this mount is registered as a Finder location.
	// Persisted in the mount's config map as "fp_enabled"
	// ("1"/"0", missing = off), same precedent as ProxyRef.
	// Memory-only, filled from the config map on load.
	FPEnabled bool `json:"fpEnabled"`
	// SearchLive is the per-mount live-search switch (§21,
	// v0.21.0): whether this mount may be searched live
	// (server-side) by cross-mount search. Persisted in the
	// mount's config map as "search_live" ("1"/"0", missing =
	// on), never as a mounts-table column — the same
	// precedent as ProxyRef / "proxy_ref".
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
// just enough for the sidebar to render a real-looking card grouped
// like the loaded ones — id, name, provider (icon + label), group,
// sort order, plus the display-only workspace/endpoint labels and
// the verified flag the card shows. No provider construction, no
// network: it comes straight from the mounts table and its
// non-secret config map, so it is available the moment the window
// opens, before any mount has finished loading. The card it feeds
// is marked "loading" until the real mount arrives; it never
// carries credentials or a status claim.
type MountSummary struct {
	ID             string       `json:"id"`
	DisplayName    string       `json:"displayName"`
	Provider       ProviderKind `json:"provider"`
	Group          string       `json:"group"`
	SortOrder      int          `json:"sortOrder"`
	WorkspaceLabel string       `json:"workspaceLabel,omitempty"`
	WorkspaceID    string       `json:"workspaceId,omitempty"`
	DrimeAccountID string       `json:"drimeAccountId,omitempty"`
	EndpointHost   string       `json:"endpointHost,omitempty"`
	Verified       bool         `json:"verified"`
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
	// R2 is the Cloudflare account's current-month R2 usage
	// against the free tier (v0.72.25), present only when the
	// mount is an R2 endpoint with a Cloudflare Account ID +
	// API token saved and the GraphQL query succeeded. The
	// numbers are account-level (the free tier is per account,
	// not per bucket), so several mounts of one account show
	// the same figures. R2Hint is set instead when the mount
	// IS R2 but no token is saved yet: the UI invites filling
	// one in the mount edit dialog. R2Error carries a
	// plain-language reason when the query failed — it never
	// replaces the quota itself (the mount still reports
	// Unlimited), it just explains the missing numbers.
	R2      *R2Usage `json:"r2,omitempty"`
	R2Hint  bool     `json:"r2Hint,omitempty"`
	R2Error string   `json:"r2Error,omitempty"`
}

// R2Usage is one Cloudflare account's R2 usage this month
// (UTC calendar month) against the free tier: 10 GB storage,
// 1M Class A operations, 10M Class B operations. StorageBytes
// is the latest reported account total (payload + metadata,
// summed over buckets); the operation counts are month-to-date
// sums classified by Cloudflare's pricing page (deletes and
// aborts are free and excluded).
type R2Usage struct {
	StorageBytes     int64 `json:"storageBytes"`
	StorageFreeBytes int64 `json:"storageFreeBytes"`
	ClassA           int64 `json:"classA"`
	ClassAFree       int64 `json:"classAFree"`
	ClassB           int64 `json:"classB"`
	ClassBFree       int64 `json:"classBFree"`
}
