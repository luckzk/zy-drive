// SPDX-License-Identifier: MPL-2.0
// Package storage defines the unified Provider interface, the capability
// table and the registry. Application, sync and transfer code only import
// this package — never a concrete driver package. Driver registration
// happens once, in the entry points (cmd/*).
package storage

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

type uploadModTimeKey struct{}

// WithUploadModTime carries the source file's modification
// time into Upload / UploadResumable (v0.72.56): drivers whose
// Caps().SupportsPreserveModTime is true write it through the
// provider's official field (OneDrive fileSystemInfo, Google
// Drive modifiedTime, Dropbox client_modified, Box
// content_modified_at, pCloud mtime, Drime lastModified,
// local Chtimes); the rest ignore it. Zero time = unset.
func WithUploadModTime(ctx context.Context, t time.Time) context.Context {
	if t.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, uploadModTimeKey{}, t)
}

// UploadModTime reads the source mtime WithUploadModTime set.
func UploadModTime(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(uploadModTimeKey{}).(time.Time)
	return t, ok && !t.IsZero()
}

type sentProgressKey struct{}

// SentProgressFunc receives the absolute number of file bytes a
// driver has handed to the network so far (not read from the
// source): drivers that buffer a whole chunk before sending it
// (OneDrive/SharePoint 5 MiB fragments) would otherwise report
// progress in chunk-sized jumps with multi-second stalls between
// them at slow speeds. Absolute, so a retried chunk re-reporting
// the same range never double-counts; callers take the max.
type SentProgressFunc func(done int64)

// WithSentProgress carries a SentProgressFunc into Upload /
// UploadResumable. Drivers that report it implement
// SentProgressReporter so the caller knows not to also count
// source reads (that would double-count).
func WithSentProgress(ctx context.Context, fn SentProgressFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, sentProgressKey{}, fn)
}

// ReportSentProgress calls the SentProgressFunc WithSentProgress
// set, if any. Safe to call from the HTTP transport goroutine
// reading the request body; the callback must be goroutine-safe.
func ReportSentProgress(ctx context.Context, done int64) {
	if fn, ok := ctx.Value(sentProgressKey{}).(SentProgressFunc); ok && fn != nil {
		fn(done)
	}
}

// SentProgressReporter is implemented by drivers that report
// network-sent bytes via ReportSentProgress during Upload.
type SentProgressReporter interface {
	ReportsSentProgress() bool
}

// sentProgressReader wraps a request body and reports
// base+bytes-read as the transport consumes it — bytes read by
// the transport are bytes on the wire (modulo socket buffers).
type sentProgressReader struct {
	r    io.Reader
	base int64
	read int64
	fn   SentProgressFunc
}

// NewSentProgressReader wraps r (a chunk body starting at file
// offset base) so consumption reports sent progress. Without a
// callback in ctx it returns r unchanged.
func NewSentProgressReader(ctx context.Context, r io.Reader, base int64) io.Reader {
	fn, ok := ctx.Value(sentProgressKey{}).(SentProgressFunc)
	if !ok || fn == nil {
		return r
	}
	return &sentProgressReader{r: r, base: base, fn: fn}
}

func (s *sentProgressReader) Read(b []byte) (int, error) {
	n, err := s.r.Read(b)
	if n > 0 {
		s.read += int64(n)
		s.fn(s.base + s.read)
	}
	return n, err
}

// ErrNotImplemented is returned by placeholder drivers (e.g. Dropbox in
// V0.1) and by optional capabilities a driver does not support.
var ErrNotImplemented = errors.New("storage: not implemented")

// ProviderError wraps a driver failure with the operation that failed.
// It never contains secrets: no tokens, no presigned URLs, no keys.
type ProviderError struct {
	Op       string // e.g. "s3.List"
	Provider string
	Err      error
}

func (e *ProviderError) Error() string {
	return "storage: " + e.Provider + "." + e.Op + ": " + e.Err.Error()
}

func (e *ProviderError) Unwrap() error { return e.Err }

// Config is the per-account configuration a driver factory receives.
// Secrets travel here only in memory; they are never logged or persisted
// by this package.
type Config struct {
	// Kind is the provider kind this config is built for,
	// stamped by Registry.New from the registration kind so
	// a driver serving two kinds (OneDrive personal drive /
	// SharePoint document library) can tell them apart and
	// validate kind-specific config (SharePoint requires
	// Extra["drive_id"]). Callers building a driver directly
	// may leave it empty; such drivers fall back to their
	// Extra config. It is part of the app's test memo key
	// (the whole Config is hashed), which is right: the same
	// tokens under a different kind are a different probe.
	Kind      domain.ProviderKind `json:"kind,omitempty"`
	Endpoint  string              `json:"endpoint,omitempty"`  // S3-compatible endpoint
	Region    string              `json:"region,omitempty"`    // S3 region
	AccessKey string              `json:"accessKey,omitempty"` // S3 AK
	SecretKey string              `json:"secretKey,omitempty"` // S3 SK, memory only
	Token     string              `json:"token,omitempty"`     // OAuth access token, memory only
	Extra     map[string]string   `json:"extra,omitempty"`
	// Proxy is this mount's own proxy (v0.18.0, per-mount proxy),
	// already resolved by the app layer from the mount's ProxyRef
	// ("" = global, "direct" = no proxy, an id = that proxy-list
	// entry). The zero Config means "not set": drivers treat it
	// as the global config (netproxy.Current()) so configs built
	// before this field existed keep working. It IS part of the
	// app's test memo key (testMemoKey hashes the whole Config),
	// so changing a mount's proxy voids a passed probe memo and
	// the new proxy is really tested. storage importing netproxy
	// cannot cycle: netproxy depends on no internal package.
	Proxy netproxy.Config `json:"proxy,omitempty"`
	// MountID is the mount this config belongs to ("" while the
	// mount is unsaved). Drivers that persist per-mount state
	// (Drime resume sessions) key it by this id. json:"-" on
	// purpose: the app's test memo key (testMemoKey) hashes the
	// whole Config, and a mount id minted after the probe must
	// not change the memo of the config that was just tested.
	MountID string `json:"-"`
	// ResumeStore persists resumable-upload sessions (SQLite,
	// internal/cache). nil means resume is disabled: a driver
	// that implements ResumableUploader falls back to a fresh
	// session that aborts on failure, exactly like plain Upload.
	// json:"-" for the same memo reason as MountID (it holds a
	// *cache.DB, which must never be marshalled into a hash).
	ResumeStore upload.Store `json:"-"`
	// OnSessionUpdated, when set, is called by drivers that rotate
	// stored credentials on refresh (189: access/refresh tokens
	// plus session keys and device id — plan §4.2, scheme B).
	// The app layer persists the new values; drivers never
	// persist credentials themselves. The map is keyed by the
	// driver's cfg.Extra keys; an empty value clears the stored
	// value (a refresh token the server rejected). json:"-"
	// like MountID/ResumeStore: it must never be marshalled
	// into the test memo key (a func value is not JSON).
	OnSessionUpdated func(SessionUpdate) `json:"-"`
	// OnTokenRefreshed, when set, is called after a successful
	// OAuth refresh with the new access token and (possibly
	// rotated) refresh token (v0.73.0, WP-13). The app/Agent
	// layer persists them back into the encrypted secret blob;
	// drivers never persist credentials themselves. Without it,
	// a rotated refresh token (OneDrive/Box/Drime) lived only
	// in memory and a restart fell back to the stale stored
	// one. json:"-" for the same memo reason as above.
	OnTokenRefreshed func(accessToken, refreshToken string) `json:"-"`
}

// SessionUpdate is the set of rotated credential values a driver
// reports after a successful refresh, keyed by the driver's
// cfg.Extra keys. An empty value means "clear the stored value".
type SessionUpdate map[string]string

// Provider is the small core interface every cloud implements. Only
// operations every cloud has belong here; anything else is an optional
// interface below, probed with a type assertion so weak drivers are
// never forced to fake an implementation.
type Provider interface {
	// List returns the direct children of ref. Pagination is consumed
	// inside the driver; callers always get the full listing.
	List(ctx context.Context, ref string) ([]domain.Node, error)
	// Stat returns metadata for one node.
	Stat(ctx context.Context, ref string) (domain.Node, error)
	// OpenRead streams a file for download. Callers must Close it.
	// Cross-cloud copy pipes OpenRead into Upload via io.Pipe so files
	// are never staged on local disk.
	OpenRead(ctx context.Context, ref string) (io.ReadCloser, error)
	// Upload writes a file. size may be -1 when unknown. The driver
	// picks the upload strategy (single-part vs multipart) from Caps.
	Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error)
	// Mkdir creates a folder. On S3 (no real folders) this creates a
	// zero-byte placeholder object with a trailing slash.
	Mkdir(ctx context.Context, ref string) error
	// Rename moves/renames within the same provider.
	Rename(ctx context.Context, src, dst string) error
	// Delete removes one node. Trash vs permanent delete is declared
	// in Caps().DeleteToTrash.
	Delete(ctx context.Context, ref string) error
	// Caps returns the static capability table for this provider.
	Caps() domain.Caps
}

// RecursiveLister is the optional server-side recursive-listing
// interface (v0.72.62): every descendant of ref in a handful of
// paginated calls instead of one List round-trip per folder —
// Google Drive pages files.list globally and rebuilds paths
// from the parent chain, Dropbox calls list_folder with
// recursive=true. The sync scan prefers it for a full-tree scan
// and falls back to the per-folder walk on any error, so a
// driver may fail this call for a root it cannot serve
// recursively (a file root, a shared-drive subtree the global
// listing cannot see) and the scan still completes the old way.
//
// Semantics mirror List: ref itself is NOT included, trashed /
// deleted entries are excluded, pagination is consumed inside
// the driver, and each Node.Path is the full display path
// ("/photos/sub/a.txt" for a descendant of "/photos"), exactly
// what List returns for that node's parent folder. An error
// must mean "no usable listing" — a partial result is never
// returned as complete, because the scan treats the result as
// the whole tree (Mirror would propose deleting whatever is
// missing).
type RecursiveLister interface {
	ListRecursive(ctx context.Context, ref string) ([]domain.Node, error)
}

// PagedRecursiveLister is RecursiveLister with a hook between
// pages: page is called after each page except the last,
// before the next page is fetched, and returning an error
// from it aborts the listing with that error (returned
// unwrapped, so a context cancellation stays identifiable).
// A nil page is exactly ListRecursive. The sync scan uses it
// to hold a paginated listing at the panel pause gate
// mid-pagination — RecursiveLister alone only lets the gate
// be checked before the whole listing starts, so pausing
// during a long Drive/Dropbox pagination did nothing until
// it finished. Semantics otherwise mirror RecursiveLister:
// a partial result is never returned as complete.
type PagedRecursiveLister interface {
	ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error)
}

// Searcher is the optional server-side search interface.
type Searcher interface {
	Search(ctx context.Context, query string) ([]domain.Node, error)
}

// RangedReader is the optional ranged-read interface (Phase 3).
// The preview proxy prefers it for Range requests: it asks for
// exactly [offset, offset+length) and serves those bytes without
// re-reading and discarding the prefix. Drivers that do not
// implement it keep working — the proxy falls back to OpenRead
// plus discard, exactly as before.
//
// Semantics: return exactly the bytes [offset, offset+length),
// or an error. offset < 0 or offset >= size must return an error.
// A range running past EOF is truncated to the end of the file,
// not an error. Never return misaligned bytes: if the upstream
// ignores the Range and answers 200 with the whole file, return
// an error instead of streaming byte 0 as if it were offset.
type RangedReader interface {
	OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error)
}

// DeltaSource is the optional incremental-change interface. Drivers
// without it fall back to timed full refresh of a directory.
type DeltaSource interface {
	// Delta returns changed nodes since cursor, plus the new cursor.
	// An empty cursor means "start from now" (no history replay).
	Delta(ctx context.Context, cursor string) (changes []domain.Node, newCursor string, err error)
}

// DeltaPager is the paged half of DeltaSource: one page of
// changes per call, with an intermediate cursor that can be
// persisted between pages. The change feed uses it to yield
// its concurrency slot mid-burst so one huge drive paging
// for minutes cannot starve the others; Delta (all pages)
// remains for callers that want the whole batch at once.
// done reports the burst is fully drained and newCursor is
// the steady-state cursor.
type DeltaPager interface {
	DeltaPage(ctx context.Context, cursor string) (changes []domain.Node, newCursor string, done bool, err error)
}

// DeltaWaiter is the optional long-poll half of DeltaSource
// (v0.72.57 持续同步): block up to timeout waiting for changes
// after cursor, reporting whether any arrived. Dropbox
// implements it via list_folder/longpoll; Google Drive and
// OneDrive have no client long-poll, so the watcher polls
// their Delta on an interval instead.
type DeltaWaiter interface {
	WaitChanges(ctx context.Context, cursor string, timeout time.Duration) (changed bool, err error)
}

// ShareInfo is the result of creating a share link: the public
// URL and, when the provider reports one, when the link stops
// working. ExpiresAt is zero when the provider sets no expiry —
// the usual case: ZyDrive never sets one, and Drive / Dropbox /
// OneDrive / Box / pCloud / MEGA links do not expire unless one
// is set. Drime is the exception: its link object carries
// expires_at (null when unset), so Drime fills this in.
type ShareInfo struct {
	URL       string
	ExpiresAt time.Time // zero = no expiry reported
}

// Sharer is the optional share-link interface. Forms differ per cloud;
// the UI only shows the share menu when this is implemented.
type Sharer interface {
	Share(ctx context.Context, ref string) (ShareInfo, error)
}

// ShareRevoker is the optional revoke half of sharing, deliberately
// separate from Sharer: a provider can mint links without offering
// any "delete the link" call (MEGA: go-mega exposes Link but no
// disable-export), and the UI must then say so instead of offering
// a revoke button that cannot work. RevokeShare is idempotent: a
// file with no link to revoke reports success.
type ShareRevoker interface {
	RevokeShare(ctx context.Context, ref string) error
}

// ImageHoster is the optional image-hosting interface
// (v0.72.19 OneDrive pilot, v0.72.26 S3/R2): return a direct
// content URL for one file — one that serves the file bytes
// themselves, so it embeds in <img> tags and Markdown, unlike
// a share landing page. OneDrive mints an anonymous view
// share; S3/R2 needs the bucket publicly reachable under a
// configured public domain and the URL is domain + key. The
// file becomes publicly reachable by anyone holding the URL.
type ImageHoster interface {
	ImageDirectLink(ctx context.Context, ref string) (ImageHostLinks, error)
}

// ErrImageHostNeedsPublicDomain is returned by the S3 driver
// when no public-access domain is configured on the mount:
// without one there is no public URL to mint. The app layer
// turns it into guidance (fill the domain in the mount edit,
// bucket must allow public access).
var ErrImageHostNeedsPublicDomain = errors.New("storage: image host needs a public domain configured")

// ImageHostPreflight is the optional "can this mount host
// right now" check, run before an upload so a missing public
// domain fails before bytes move, not after.
type ImageHostPreflight interface {
	ImageHostReady() error
}

// ImageHostExpirer is the optional expiry half of image
// hosting (v0.72.26, S3/R2): ensure objects under prefix
// (a driver ref, e.g. "ZyDrive图床/expire-7d") are deleted
// days after creation, via a bucket lifecycle rule scoped to
// that prefix. Existing unrelated lifecycle rules must be
// preserved (merge, never replace the whole configuration).
// ErrImageHostExpiryPermission wraps a permission failure:
// lifecycle writes need an Admin-level key, which the common
// object-read/write R2 token is not.
type ImageHostExpirer interface {
	EnsureImageHostExpiry(ctx context.Context, prefix string, days int) error
}

var ErrImageHostExpiryPermission = errors.New("storage: image host expiry needs lifecycle permission")

// ImageHostLinks carries both forms of a hosted image's link:
// DirectURL serves the bytes (embeddable), ShareURL is the
// underlying anyone-link it was derived from. Both are kept in
// the local 图床 history so the user can tell what is public.
type ImageHostLinks struct {
	DirectURL string
	ShareURL  string
}

// SharedItem is one entry of a provider's list of shared files:
// the file or folder a public link points at, the link itself,
// and the real expiry when the provider reports one. Ref is the
// driver-native ref of the item — a Dropbox path, or a pCloud
// id ref ("f123" / "d456", see pcloud.resolve) — so the share
// page can pass it back to RevokeShare or Browse. ExpiresAt is
// zero when the provider reports no expiry: callers must say
// "有效期未知", never assert "长期有效".
type SharedItem struct {
	Ref       string
	Name      string
	URL       string
	ExpiresAt time.Time // zero = no expiry reported
	IsDir     bool
	// HasPassword reports the link needs a password to open
	// (v0.53.0). Only drivers whose list API reports it set
	// this (Dropbox link_permissions.require_password); the
	// rest leave it false — "not reported", never "no password".
	HasPassword bool
}

// ShareLister is the optional interface for listing every shared
// link on the account (v0.26.0, share page). Only drivers whose
// API has a list-all-links call implement it (Dropbox
// sharing/list_shared_links, pCloud /listpublinks); the rest
// leave the share page's sidebar without that mount instead of
// faking a list from per-file Share calls.
type ShareLister interface {
	ListShares(ctx context.Context) ([]SharedItem, error)
}

// TrashItem is one entry of a provider's recycle bin (v0.32.0):
// the file or folder as the user deleted it, where it lived, when
// it was deleted, and whether it is a folder. Ref is the
// driver-native ref — a Drive file ID, or a OneDrive item ID —
// so the trash page can pass it back to RestoreTrash /
// DeleteTrashForever. OriginalPath is the display path the item
// lived at before deletion ("/Photos/a.jpg"); "" when the provider
// cannot tell (the item's parent is gone). DeletedAt is the time
// the provider reports for the deletion: Drive and OneDrive report
// no separate trashed-at timestamp, so both drivers fill it from
// the item's last-modified time and the UI must say "删除时间"
// without claiming a precision the API does not give.
type TrashItem struct {
	Ref          string
	Name         string
	OriginalPath string
	DeletedAt    time.Time // zero = not reported
	Size         int64
	IsDir        bool
}

// TrashLister is the optional interface for listing a provider's
// recycle bin and restoring / permanently deleting from it
// (v0.32.0, trash page). Only drivers whose API has a list-trash
// call implement it (Google Drive files.list q="trashed=true",
// OneDrive /me/drive/recycleBin); the rest leave the trash page's
// sidebar without that mount instead of faking a list. Restore
// puts the item back where it was; when its original parent is
// gone the driver restores it to the root instead of failing,
// and reports that with restoredToRoot so the UI can say so.
// DeleteTrashForever is irreversible.
type TrashLister interface {
	ListTrash(ctx context.Context) ([]TrashItem, error)
	RestoreTrash(ctx context.Context, ref string) (restoredToRoot bool, err error)
	DeleteTrashForever(ctx context.Context, ref string) error
}

// IDStatter is the optional by-ID lookup for ID-based drivers
// (Google Drive, OneDrive): Stat takes a display path, which a
// rename breaks, but favorites / recents key rows by the stable
// server ID and must re-resolve the current path after a rename
// (v0.32.0). A missing or trashed ID is reported with
// storage.ErrNotFound, like Stat's missing path. Drivers whose
// refs already resolve by ID (pCloud's "f123") do not need this:
// their Stat takes the stored ref directly.
type IDStatter interface {
	StatByID(ctx context.Context, id string) (domain.Node, error)
}

// Presigner is the optional presigned-URL interface: a short-lived
// direct download URL the user can copy out of the app (the
// Inspector's "预签名直链"). It is NOT DirectURLer: that one
// serves in-app preview and carries no expiry for the UI to show.
// A Presigner always reports a real expiry, so the UI never has
// to invent one. Providers whose only short-lived URL is a
// preview-internal one with no API-reported expiry (OneDrive's
// @microsoft.graph.downloadUrl, Dropbox's temporary link) do NOT
// implement this — showing them as "长期有效" would be a lie.
type Presigner interface {
	// PresignedURL mints a direct download URL for ref and
	// reports when it stops working.
	PresignedURL(ctx context.Context, ref string) (url string, expiresAt time.Time, err error)
}

// Copier is the optional same-mount server-side copy interface.
// Copy duplicates src to dst without downloading and re-uploading:
// the bytes never leave the provider (S3 CopyObject, Dropbox
// copy_v2). The transfer path uses it only when source and
// destination are the SAME mount and the provider implements it;
// cross-mount copies keep streaming OpenRead -> Upload, and
// drivers without it (Drive, OneDrive, local, ...) fall back to
// the same streaming path. Copy must not delete the source —
// moves delete it themselves, after the copy succeeded.
type Copier interface {
	Copy(ctx context.Context, src, dst string) error
}

// Versioner is the optional history-versions interface.
type Versioner interface {
	Versions(ctx context.Context, ref string) ([]domain.Node, error)
	Restore(ctx context.Context, ref, versionID string) error
}

// Thumber is the optional thumbnail interface. The returned
// URL must be fetchable WITHOUT credentials (the webview and
// the File Provider bridge load it bare) and must never carry
// a token — ThumbURL is cached in the nodes table.
type Thumber interface {
	Thumbnail(ctx context.Context, ref string) (url string, err error)
}

// ThumbnailSized is the optional width-aware form of Thumber,
// for providers whose official thumbnail link takes a size
// (Drive thumbnailLink =sNNN, pCloud getthumblink size=WxH,
// OneDrive small/medium/large tiers). Only the gallery asks
// sized — it knows the card's display width × devicePixelRatio;
// every other caller (File Provider, search) keeps the plain
// Thumber so their behaviour is unchanged. width is the
// desired pixel width; the driver clamps to its own tiers and
// may return a smaller image when the provider caps out
// (OneDrive large is 800px). Same no-token rule as Thumber.
type ThumbnailSized interface {
	ThumbnailSized(ctx context.Context, ref string, width int) (url string, err error)
}

// ErrNoThumbnail marks "this file has no provider thumbnail"
// (unsupported type, generation failed) as opposed to a
// transient failure. The gallery service falls back to a
// locally generated thumbnail or a placeholder on it, and
// never caches a provider placeholder image as the real one.
var ErrNoThumbnail = errors.New("storage: no thumbnail for this file")

// ThumbnailByter is the optional byte-form thumbnail interface
// for providers whose official thumbnail endpoint returns
// authenticated image bytes instead of a fetchable URL (Box:
// GET /files/{id}/thumbnail.jpg, verified against the official
// reference 2026-12-26). The gallery's unified thumbnail
// service caches the bytes on disk; nothing here may return a
// URL with a token in it. width is the desired pixel width
// (the driver clamps to its own tiers).
type ThumbnailByter interface {
	ThumbnailBytes(ctx context.Context, ref string, width int) (body io.ReadCloser, contentType string, err error)
}

// QuotaSource is the optional storage-quota interface. Quota
// returns (used, total) in bytes. total <= 0 means the provider
// reports no total (unlimited plan, or the API only reports used):
// callers must not invent a total from it. Drivers that have no
// quota API at all simply do not implement this interface, and
// the UI says "不限量" instead of showing a made-up number. The
// S3 driver is the exception that implements it anyway: plain
// S3 has no quota, but an R2 endpoint with a Cloudflare API
// token saved can report free-tier usage (see QuotaDetail).
type QuotaSource interface {
	Quota(ctx context.Context) (used, total int64, err error)
}

// QuotaDetail is Quota plus the organization-wide usage for
// pooled-storage accounts (Google Workspace): Used is the
// individual's usage, OrgUsed/Total are the organization's.
// OrgUsed is 0 when the account is not on pooled storage.
//
// Unlimited marks "no quota API for this mount" from inside a
// DetailedQuotaSource (plain S3, or R2 without a Cloudflare
// token): the app layer reports the mount unlimited instead of
// inventing numbers. R2 / R2Hint / R2Error carry the R2
// free-tier monitoring state (v0.72.25) alongside — see
// domain.MountQuota. A failed R2 query fills R2Error and still
// returns a nil error: monitoring must never break the quota
// line itself.
type QuotaDetail struct {
	Used      int64
	Total     int64
	OrgUsed   int64
	Unlimited bool
	R2        *domain.R2Usage
	R2Hint    bool
	R2Error   string
}

// DetailedQuotaSource is the optional richer quota interface;
// the app layer prefers it over QuotaSource when implemented.
type DetailedQuotaSource interface {
	QuotaDetail(ctx context.Context) (QuotaDetail, error)
}

// RemainingQuotaSource is implemented by drivers whose quota API
// reports remaining bytes and a quota state directly (OneDrive
// Graph: quota.remaining / quota.state normal|nearing|critical|
// exceeded). remaining < 0 means the API gave no remaining figure;
// state "" means no state reported. The 图床 upload preflight
// uses it: a tenant-level exceeded state blocks writes even when
// used/total arithmetic still shows room (2026-12-29 507).
type RemainingQuotaSource interface {
	QuotaRemaining(ctx context.Context) (remaining int64, state string, err error)
}

// SeekableSource is what UploadResumable reads from: a local
// file (or any source that supports random access). It needs
// ReadAt for part reads (io.SectionReader) and Seek+Read for
// verification reads (which the app layer deliberately does not
// count toward progress or the limiter). *os.File satisfies it,
// and so does the app layer's resumableReader wrapper.
type SeekableSource interface {
	io.Reader
	io.Seeker
	io.ReaderAt
}

// ResumableUploader is the optional interface for drivers whose
// multipart upload can continue after an interruption (Drime,
// v0.9.1). UploadResumable reads the file from a seekable source
// and uploads only the parts that are not already confirmed on the
// server, resuming a persisted session when one exists; ResumeState
// reports how many bytes are already confirmed uploaded, so the
// caller can seed its progress display. The session (server
// upload id + finished part numbers) lives in Config.ResumeStore
// and survives restarts; without a store the driver falls back to
// a fresh session that aborts on failure, exactly like plain
// Upload. Callers only use this path when the source is seekable
// (a local file): cross-cloud pipe copies keep plain Upload,
// because a pipe cannot re-read the parts it already sent.
// ErrConflict is returned by ConditionalUploader when the
// remote node changed since baseVersion was captured: the
// precondition failed and nothing was overwritten. Callers
// (File Provider upload) turn it into a conflict copy, never
// a silent overwrite.
var ErrConflict = errors.New("storage: remote version changed (conditional write conflict)")

// ConditionalUploader is the optional optimistic-concurrency
// upload interface (v0.73.0, File Provider): upload ref only
// if the remote node's current version still equals
// baseVersion (OneDrive eTag If-Match, Google Drive
// headRevisionId check). A mismatch returns ErrConflict and
// leaves the remote untouched. Drivers that cannot honour a
// real precondition do not implement it; Caps declares the
// truth via SupportsConditionalWrite.
type ConditionalUploader interface {
	UploadConditional(ctx context.Context, ref string, r io.Reader, size int64, baseVersion string) (domain.Node, error)
}

type ResumableUploader interface {
	ResumeState(ctx context.Context, ref string, size int64) (doneBytes int64, err error)
	UploadResumable(ctx context.Context, ref string, rs SeekableSource, size int64) (domain.Node, error)
}

// IncompleteUploadCleanup is the result of sweeping a driver's
// abandoned multipart uploads: how many were listed under the
// mount (Found), how many were aborted (Aborted), how many were
// too new to touch (Skipped), and the ones whose abort failed
// (Failed, one human-readable "key: reason" entry each — the
// driver also logs every failure, so a failed abort is never
// silently swallowed). A non-empty Failed does not make the
// call an error: the rest were still cleaned, and the caller
// reports the failures from this list.
type IncompleteUploadCleanup struct {
	Found   int      `json:"found"`
	Aborted int      `json:"aborted"`
	Skipped int      `json:"skipped"`
	Failed  []string `json:"failed"`
}

// IncompleteUploadCleaner is the optional interface for drivers
// whose uploads can leave billable server-side residue: an S3
// multipart upload interrupted by a crash or a killed process
// keeps its already-uploaded parts (and their storage charge)
// until something aborts it. CleanupIncompleteUploads lists the
// uploads still open under the mount and aborts the ones older
// than olderThan; olderThan <= 0 means the driver's default age
// (7 days on S3 — old enough that no live session can still be
// resuming it, young enough that real residue does not linger
// for months). Aborting an upload that still has a live local
// resume session is safe, never data loss: the next attempt sees
// NoSuchUpload and starts fresh, re-uploading the parts. Only
// the error return is a hard failure (the listing itself
// failed); per-upload abort failures land in Failed instead.
type IncompleteUploadCleaner interface {
	CleanupIncompleteUploads(ctx context.Context, olderThan time.Duration) (IncompleteUploadCleanup, error)
}

// DirectURLer is the optional interface for drivers that can hand
// the browser a short-lived direct download URL for a file
// (presigned URL, temporary link, or the provider's own file
// link). The URL must work without extra headers so <video>,
// <img> and <iframe> can load it directly; it is short-lived by
// nature, so callers fetch it fresh for each preview. Drivers
// without one (Drime, Box, MEGA, local) are served by the
// loopback preview proxy instead, which streams OpenRead.
type DirectURLer interface {
	DirectURL(ctx context.Context, ref string) (string, error)
}

// ErrSessionExpired marks a stored-session login that the provider
// rejected: the session is dead (expired, revoked, or never valid
// for this server), and only a fresh login with the user's
// credentials can revive the mount. It must NOT wrap transient
// failures (network, timeout): those are retryable, and marking
// them "expired" would send the user to re-authorize for a blip.
// Drivers wrap it with %w; LoadMounts maps it to MountAuthExpired.
var ErrSessionExpired = errors.New("storage: saved session expired")

// ErrNonRetryable marks an error the Agent runner must NOT retry
// (plan §3.5 G12, scheme (a)): a failure that cannot succeed on a
// second attempt soon — e.g. the day's upload quota is exhausted,
// where a retry 10 minutes later can only fail again and, on 189,
// still counts against the quota. Drivers wrap the concrete error
// with this marker (fmt.Errorf("...: %w", ErrNonRetryable)) and the
// runner checks it with IsNonRetryable before arming the single
// 10-minute retry.
var ErrNonRetryable = errors.New("storage: non-retryable")

// IsNonRetryable reports whether err (or any cause it wraps)
// carries the ErrNonRetryable marker.
func IsNonRetryable(err error) bool { return errors.Is(err, ErrNonRetryable) }

// ErrNotFound marks a lookup for a path the provider provably
// does not have: the server answered "no such file or folder"
// (404, a path/not_found error, an empty name search), not a
// transport failure or an ambiguous error. Drivers wrap it with
// %w at the exact point they determine non-existence; callers
// use IsNotFound, never string matching. The distinction matters
// for single-file sync: a provably-missing target file plans a
// copy, while any other Stat failure must fail the preview —
// treating a blip as "missing" would silently drop conflict
// detection and overwrite the target's newer copy.
var ErrNotFound = errors.New("storage: not found")

// IsNotFound reports whether err says the looked-up path does not
// exist. Besides the sentinel, a local-filesystem "does not exist"
// (os.Stat) counts: the local driver's Stat returns the raw
// os error through ProviderError, so errors.Is finds
// fs.ErrNotExist without the driver wrapping anything.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) {
		return true
	}
	return errors.Is(err, fs.ErrNotExist)
}

// login yields a storable session handle (MEGA, v0.9.1): the app
// persists the exported session instead of the user's password.
// sessionID is the opaque server session; secret is the master
// key, base64-encoded. Both are secrets: they travel only in
// memory and are stored encrypted like any other credential.
type SessionExporter interface {
	ExportSession(ctx context.Context) (sessionID, secret string, err error)
}

// externalPlaybackKey marks a context as serving an external
// player (Movist/Infuse/...) through the loopback proxy, so
// providers can emit [ext-play] stage diagnostics only for
// playback opens, not for sync traffic.
type externalPlaybackKey struct{}

// WithExternalPlayback tags ctx for provider diagnostics.
func WithExternalPlayback(ctx context.Context) context.Context {
	return context.WithValue(ctx, externalPlaybackKey{}, true)
}

// IsExternalPlayback reports the WithExternalPlayback tag.
func IsExternalPlayback(ctx context.Context) bool {
	v, _ := ctx.Value(externalPlaybackKey{}).(bool)
	return v
}
