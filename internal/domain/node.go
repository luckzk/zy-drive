// SPDX-License-Identifier: MPL-2.0
package domain

import "time"

// Node is the unified file/folder model. Sync, transfer and UI only ever
// see Node; they never know whether the backend is path-based
// (Dropbox, S3: the path IS the identity) or ID-based
// (Drive, OneDrive: names may repeat, rename does not change the ID).
// Drivers own the path<->ref mapping and persist it in the cache.
type Node struct {
	// Ref is the driver-internal locator: a path for path-based backends,
	// an ID for ID-based backends. Used for operations, never displayed.
	Ref string `json:"ref"`
	// StableID is the rename-proof identity of this node, independent
	// of Ref (whose meaning Ref keeps: a path for path-based backends,
	// an ID for ID-based backends). It is the server-side item ID
	// wherever the provider has one — Drive file ID, Dropbox id,
	// OneDrive item ID, Drime numeric ID, Box file ID, pCloud
	// file/folder ID, MEGA node handle — so the Inspector can
	// re-anchor a selection after a rename on another computer.
	// Empty when the provider has no item ID (S3/R2, local folders):
	// there the path IS the identity and the UI falls back to a
	// size+modTime+hash fingerprint match. Never used for
	// operations; only for re-anchoring a selection.
	StableID string `json:"stableId,omitempty"`
	// Path is the display logical path, e.g. /照片/2026/.
	Path string `json:"path"`
	// Name is the display name (last path segment).
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	// Size is -1 for directories; never 0 to fake an empty file.
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	// Hash is only set when the driver can provide one; HashKind names
	// the algorithm. Hashes are never compared across clouds when the
	// algorithms differ (e.g. Dropbox content_hash vs S3 ETag).
	Hash     string `json:"hash,omitempty"`
	HashKind string `json:"hashKind,omitempty"`
	// Version is the provider's optimistic-concurrency token for
	// this node (OneDrive eTag, Google Drive headRevisionId,
	// Dropbox rev), when the driver reports one (v0.73.0, File
	// Provider conditional write). Empty = unknown; callers must
	// fall back to Stat+hash comparison, never invent one.
	Version string `json:"version,omitempty"`
	Mime    string `json:"mime,omitempty"`
	// Width/Height/DurationSec are media metadata when the
	// provider's listing carries it (Google Drive
	// imageMediaMetadata / videoMediaMetadata). 0 = unknown,
	// never invented. The gallery index copies them so video
	// cards can show a real duration badge.
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	DurationSec float64 `json:"durationSec,omitempty"`
	// StorageClass is the provider's storage tier, display-only
	// (S3/R2: STANDARD, STANDARD_IA, GLACIER, ...). Empty when
	// the provider has no such concept. ZyDrive never changes
	// it — a tier change is a CopyObject away, but no driver
	// offers that as an operation, so this field is read-only.
	StorageClass string `json:"storageClass,omitempty"`
	// CreatedAt is the file's creation time in RFC3339, when the
	// provider reports one: Drive createdTime, OneDrive
	// createdDateTime, Drime created_at, Box created_at, pCloud
	// created, MEGA node timestamp (a node's ts IS its creation
	// time; the file's own mtime lives in attributes go-mega
	// does not surface). Dropbox reports no creation time — its
	// client_modified is a client mtime, not a creation time —
	// so Dropbox leaves this empty rather than mislabelling an
	// mtime as "创建时间". Empty when the provider has none: S3
	// objects carry only LastModified, local files have no
	// portable birth time. Never invented — an empty value
	// means "unknown".
	CreatedAt string `json:"createdAt,omitempty"`
	// Shared is true only when the driver can tell from the
	// listing itself that the file is shared: Drive `shared`,
	// Dropbox `sharing_info`, OneDrive `shared` facet, Box
	// `shared_link`, pCloud `isshared`. It is never guessed:
	// drivers that cannot tell leave it false, and the UI
	// treats false as "unknown", not as "not shared". Drime's
	// list wire type carries no share flag and MEGA's tree
	// nodes carry no exported-state (go-mega exposes Link but
	// no "is this node exported" query), so those two never
	// fill Shared — filling it would need a per-file share
	// lookup, and inventing it from nothing would be worse.
	Shared bool `json:"shared,omitempty"`
	// SharedReadOnly refines Shared: the share is read-only for
	// this account (Dropbox sharing_info.read_only — a folder
	// shared TO the user without edit rights). Only set when
	// the driver reports it; false means "not reported", never
	// "writable" — the UI only badges the true case.
	SharedReadOnly bool `json:"sharedReadOnly,omitempty"`
	// NotDownloadable marks a file the provider forbids
	// downloading (Dropbox is_downloadable=false, e.g. a
	// view-only shared file). Negated so the zero value is
	// the common case: drivers that never report it leave it
	// false and downloads proceed as before.
	NotDownloadable bool `json:"notDownloadable,omitempty"`
	// WebURL is the provider's own web page for this item
	// (Google Drive webViewLink, OneDrive webUrl), for an
	// "在 Google Drive 中打开" entry. Empty when the provider
	// has no such page in its listing. Display/navigation
	// only — never fetched by ZyDrive itself, and never set
	// inside a vault (the ciphertext page would leak the
	// vault's existence and shape).
	WebURL string `json:"webUrl,omitempty"`
	// ThumbURL is short-lived; it is cached in the nodes table only
	// so a cold-cache open does not lose thumbnails on the first
	// background refresh (v0.25.0, E9) — a stale cached URL is
	// replaced by the next live listing, never trusted long-term.
	ThumbURL string `json:"thumbUrl,omitempty"`
	// Extra is a containment zone for vendor-specific fields.
	// Generic logic must never read it.
	Extra map[string]string `json:"extra,omitempty"`
}
