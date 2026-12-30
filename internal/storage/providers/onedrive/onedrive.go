// SPDX-License-Identifier: MPL-2.0
// Package onedrive implements storage.Provider for Microsoft
// OneDrive (personal, work/school, and the OneDrive for Business
// document library behind it) through the Microsoft Graph API v1.0
// over plain HTTP (no third-party SDK).
//
// API base: https://graph.microsoft.com/v1.0, Bearer OAuth2 token.
// Docs: learn.microsoft.com Graph REST 1.0 (driveItem, delta,
// createUploadSession, upload content, search, createLink,
// versions, thumbnails), and the Microsoft identity platform docs
// for the authorization code flow.
//
//   - OneDrive is ID-based: a driveItem has a stable id and a
//     parentReference (id + path like "/drive/root:/Photos").
//     Refs in this driver are display paths ("a/b/c.jpg", "" is
//     the root), resolved to ids through a path -> id cache, like
//     the Drive and Drime drivers. Resolution is one call:
//     GET /me/drive/root:{path} (path addressing), not a walk.
//   - List: GET /me/drive/items/{id}/children, pages followed via
//     @odata.nextLink.
//   - Stat: GET /me/drive/items/{id} ($select=id,name,size,file,
//     folder,parentReference,lastModifiedDateTime,webUrl).
//   - Download: the item's @microsoft.graph.downloadUrl (a
//     pre-authenticated short-lived URL), GET directly with a plain
//     client — never through Graph, never with the bearer token.
//     Falls back to GET /me/drive/items/{id}/content.
//   - Upload: files up to 4 MiB are one PUT to
//     /me/drive/items/{parentId}:/{name}:/content (Graph accepts
//     250 MB in one PUT, but Microsoft's guidance is to use an
//     upload session above 4 MiB, and this driver follows it).
//     Larger files: POST .../createUploadSession (conflictBehavior
//     replace), then PUT 5 MiB chunks (a multiple of 320 KiB) to
//     the pre-authenticated uploadUrl with Content-Range and NO
//     Authorization header. Final chunk returns the driveItem.
//     UploadResumable (v0.23.0) persists the session — the
//     pre-authenticated uploadUrl, the server's expirationDateTime
//     and the finished 5 MiB parts — in the resume store, so an
//     interrupted upload continues from the server's
//     nextExpectedRanges after a restart instead of starting over.
//     The uploadUrl is a bearer-equivalent secret: it lives only
//     in the session row (RemoteID), never in logs or in Meta.
//     A chunk PUT that answers 409 (or 404/410,
//     session gone) is not a failure on its own: the driver first
//     checks whether the file is already complete on the server
//     (size and SHA-1 — never size alone) and otherwise
//     resumes from the session's nextExpectedRanges, restarting
//     with a fresh session when the old one is dead and the source
//     can be re-read. Unknown size is buffered up to 4 MiB, then
//     spooled to a temp file so the session gets an exact total
//     (same pattern as Drime). OneDrive's per-file ceiling is 250 GB.
//   - Mkdir: POST /me/drive/items/{parentId}/children
//     {name, folder:{}, @microsoft.graph.conflictBehavior:"fail"};
//     a 409 is re-checked (already exists = success).
//   - Rename/move: one PATCH /me/drive/items/{id} with name and/or
//     parentReference.id.
//   - Delete: DELETE /me/drive/items/{id} (204; the item goes to
//     the recycle bin, so DeleteToTrash is true).
//   - Search: GET /me/drive/root/search(q='...'); display paths
//     are rebuilt from parentReference.path.
//   - Delta: GET /me/drive/root/delta, following @odata.nextLink
//     until @odata.deltaLink; the cursor IS the deltaLink URL.
//     Deleted items carry the "deleted" facet.
//   - Share: POST /me/drive/items/{id}/createLink
//     {type:"view", scope:"anonymous"} -> link.webUrl.
//   - Versions: GET /me/drive/items/{id}/versions, restore via
//     POST .../versions/{versionId}/restoreVersion.
//   - Thumbnail: GET /me/drive/items/{id}/thumbnails, large URL
//     first, then medium, then small.
//   - Path length: OneDrive caps the full path at about 400
//     characters; longer refs are rejected client-side with a
//     plain-language error instead of a cryptic Graph 400.
//   - Hash: file.hashes.sha1Hash when present (a real content
//     hash). quickXorHash is OneDrive-specific and is NOT exposed
//     as a comparable hash.
//
// Auth: standard OAuth 2.0 authorization code flow against the
// Microsoft identity platform (login.microsoftonline.com/common,
// so personal and work/school accounts both work). Scopes:
// Files.ReadWrite.All + offline_access (the latter is what makes
// Microsoft issue a refresh token). Desktop apps are public
// clients: register the app under "Mobile and desktop
// applications", no client secret, PKCE S256 (RFC 7636) — the
// same generic PKCE machinery as Drime, because Microsoft's own
// guidance for public/native clients is authorization code +
// PKCE. A confidential (web) registration still works too: if a
// client secret is stored, it is sent on refresh/exchange like
// Dropbox/Google. Token refresh is the shared FormRefresher.
//
// SharePoint (ProviderSharePoint) is the same driver bound to
// one document library: cfg.Extra["drive_id"] is fixed at
// add-mount time and every drive-scoped call goes to
// /drives/{driveId}/... instead of /me/drive/... (drivePath).
// Auth differs only in the tenant: "organizations" (work/school
// accounts only) plus the Sites.ReadWrite.All scope, both set
// by the app layer's oauthProviders table; the token refresh
// default below follows the kind so a SharePoint refresh never
// redeems at "common". Quota reads /drives/{driveId} (the
// library's own quota object), never /me/drive — that would
// show the account's personal drive numbers on the library.
//
// Rate limits: Graph throttles with 429/503 and a Retry-After
// header. The shared client honours Retry-After, then waits 60s
// and retries a 429 at most twice; a third 429 fails with a
// plain-language error — never a loop. 5xx retries use exponential
// backoff (max 3). Upload-session chunk PUTs retry the same way
// (up to 3 attempts per chunk, re-reading Retry-After).
package onedrive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/netproxy"
	"github.com/luckzk/zy-drive/internal/storage"
	shttp "github.com/luckzk/zy-drive/internal/storage/http"
	"github.com/luckzk/zy-drive/internal/storage/oauth"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

const (
	defaultAPIBase  = "https://graph.microsoft.com/v1.0"
	defaultTokenURL = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	// sharePointTokenURL is the refresh endpoint for
	// SharePoint mounts: the authorization ran against
	// "organizations" (work/school only), so the refresh
	// redeems there too, never at "common".
	sharePointTokenURL = "https://login.microsoftonline.com/organizations/oauth2/v2.0/token"
	// simpleUploadLimit is the small-upload ceiling: files up to
	// 4 MiB go in one PUT /content; larger files use an upload
	// session (Microsoft's own guidance draws the line at 4 MiB,
	// even though a single PUT accepts up to 250 MB).
	simpleUploadLimit = 4 << 20
	// chunkSize is the upload-session fragment size: 5 MiB, a
	// multiple of the 320 KiB fragment alignment Graph requires,
	// and under the 60 MiB per-fragment ceiling.
	chunkSize = 5 << 20
	// maxFileSize is OneDrive's per-file ceiling (250 GB).
	maxFileSize = 250 << 30
	// maxPathLen is OneDrive's full-path ceiling (~400 chars).
	maxPathLen = 400
	// chunkAttempts is the per-chunk PUT budget on the session URL.
	chunkAttempts = 3
	// maxChunkConflicts is the number of 409 (or
	// 404/410 session-gone) recoveries allowed per upload session
	// before giving up: a chunk that keeps conflicting is a real
	// problem (e.g. the file keeps changing on OneDrive), not a
	// lost response, so the upload fails instead of looping.
	maxChunkConflicts = 3
	// maxSessionRestarts is the number of fresh upload sessions a
	// single Upload may start after the first one dies mid-upload.
	// One restart is enough to recover from an expired session;
	// more would risk re-uploading a large file in a loop.
	maxSessionRestarts = 1
)

// graphPolicy is the retry discipline for Graph API calls: network
// errors and 5xx back off exponentially (max 3 retries); a 429
// honours Retry-After when present, otherwise waits 60s, and is
// retried at most twice — then the call fails with a plain-language
// rate-limit error. Never a loop.
var graphPolicy = &shttp.RetryPolicy{
	MaxRetries:    3,
	BaseBackoff:   500 * time.Millisecond,
	MaxBackoff:    30 * time.Second,
	RetryOn429:    true,
	Backoff429:    60 * time.Second,
	Max429Retries: 2,
}

// Provider is a OneDrive-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own
// token, its own TokenSource and its own http client, so two
// OneDrive accounts can never share state.
type Provider struct {
	proxyCfg netproxy.Config // mount proxy, for [ext-play] route diagnostics
	apiBase  string
	// kind is ProviderOneDrive (personal/work drive,
	// /me/drive) or ProviderSharePoint (one document
	// library, /drives/{driveId}); drivePrefix is the
	// drive-scoped path prefix every call hangs off.
	kind        domain.ProviderKind
	drivePrefix string
	tokens      *oauth.TokenSource
	client      *shttp.Client
	plain       *http.Client // downloadUrl / uploadUrl: no credential, no retry wrapper
	// download is the raw client for the pre-authenticated
	// downloadUrl GET in OpenRead (v0.47.0); downloadAPI is the
	// retrying client for the /content fallback. Both have no
	// total timeout: http.Client.Timeout covers the whole body
	// read, so a file that legitimately streams longer than the
	// API client's 120s died mid-body — Drime lost 340-500 MB
	// files that way in v0.46.0, and OneDrive's downloadUrl
	// branch (180s plain client) and /content branch (120s
	// shttp client) had the same wall. Cancellation comes from
	// ctx. plain keeps its 180s: it still serves chunk PUTs.
	download    *http.Client
	downloadAPI *shttp.Client

	mountID string       // "" while the mount is unsaved; keys resume sessions
	store   upload.Store // nil = resume disabled (UploadResumable falls back to plain Upload)

	mu    sync.Mutex
	idMap map[string]string // display path ("/a/b") -> driveItem id

	// dlCache caches downloadItem (incl. the short-lived
	// downloadUrl) for downloadItemCacheTTL. Players probe with
	// many Range requests; each one used to cost a Graph GET
	// (429s there wait 60s per retry), which made external
	// playback start minutes late (2026-12-26 real-device).
	// The URL is pre-authenticated, so it is only ever held in
	// memory, briefly, and evicted+refetched on any failed use.
	dlMu    sync.Mutex
	dlCache map[string]dlCacheEntry

	// driveMu guards driveID: the drive's id, cached from the
	// quota call (GET {drive}?$select=id,quota returns it —
	// v0.33.0). The recycle-bin calls are drive-scoped
	// (/drives/{driveId}/...), so ListTrash / RestoreTrash /
	// DeleteTrashForever read the id here instead of a second
	// round trip. A SharePoint mount's id is known from the
	// start (cfg.Extra["drive_id"]) and is preset in New.
	driveMu sync.Mutex
	driveID string

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex
}

// ListTrash / RestoreTrash / DeleteTrashForever implement
// storage.TrashLister (v0.32.0, trash page).
var _ storage.TrashLister = (*Provider)(nil)

// OpenReadRange implements storage.RangedReader (Phase 3).
var _ storage.RangedReader = (*Provider)(nil)

// StatByID implements storage.IDStatter (v0.32.0): fetch one item
// by its OneDrive item ID, with no path walk. The display path
// comes from parentReference.path, so a rename on another
// computer shows up here with the new path instead of
// invalidating the row that keyed on this ID. A missing ID (404)
// or a deleted item is storage.ErrNotFound, like Stat's missing
// path — favorites / recents treat both as "原文件已不在".
func (p *Provider) StatByID(ctx context.Context, id string) (domain.Node, error) {
	it, err := p.getItem(ctx, "StatByID", id)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			return domain.Node{}, p.wrap("StatByID", fmt.Errorf("onedrive: no such file: %s: %w", id, storage.ErrNotFound))
		}
		return domain.Node{}, err
	}
	if it.Deleted != nil {
		return domain.Node{}, p.wrap("StatByID", fmt.Errorf("onedrive: file is deleted: %s: %w", id, storage.ErrNotFound))
	}
	return it.node(displayPathOf(it)), nil
}

var _ storage.IDStatter = (*Provider)(nil)

// New builds a OneDrive provider — or, when cfg.Kind is
// ProviderSharePoint (or cfg.Extra["drive_id"] is set), the
// same driver bound to that SharePoint document library.
// cfg.Token is the OAuth access token. cfg.Extra may carry
// refresh_token / client_id / client_secret (confidential
// registrations only; public clients leave it empty) /
// token_url / drive_id (SharePoint, required). cfg.Extra
// ["api_base"] overrides the Graph endpoint (tests; normally
// empty).
func New(cfg storage.Config) (storage.Provider, error) {
	apiBase := defaultAPIBase
	if v := cfg.Extra["api_base"]; v != "" {
		apiBase = v
	}
	return newWithBase(cfg, apiBase)
}

func newWithBase(cfg storage.Config, apiBase string) (*Provider, error) {
	driveID := strings.TrimSpace(cfg.Extra["drive_id"])
	kind := cfg.Kind
	if kind == "" {
		// Direct construction without the registry: a fixed
		// drive id can only mean a SharePoint library.
		if driveID != "" {
			kind = domain.ProviderSharePoint
		} else {
			kind = domain.ProviderOneDrive
		}
	}
	if kind == domain.ProviderSharePoint && driveID == "" {
		// Never fall back to /me/drive: that would silently
		// mount the account's personal drive under a
		// SharePoint name.
		return nil, fmt.Errorf("sharepoint: 还没选文档库，请在添加向导里先选站点和文档库再保存")
	}
	if cfg.Token == "" && cfg.Extra["refresh_token"] == "" {
		return nil, fmt.Errorf("onedrive: access token or refresh token is required")
	}
	var refresher oauth.Refresher
	if cfg.Extra["refresh_token"] != "" {
		tokenURL := cfg.Extra["token_url"]
		if tokenURL == "" {
			tokenURL = defaultTokenURL
			if kind == domain.ProviderSharePoint {
				tokenURL = sharePointTokenURL
			}
		}
		// Public (desktop) clients send no secret; confidential
		// (web) registrations send theirs. FormRefresher only
		// includes client_secret when it is non-empty. The
		// refresh travels through the mount's own proxy
		// (cfg.Proxy, v0.18.0).
		refresher = oauth.FormRefresherWithProxy(tokenURL,
			cfg.Extra["client_id"], cfg.Extra["client_secret"], cfg.Proxy)
	}
	ts := oauth.NewTokenSource(&oauth.Token{
		AccessToken:  cfg.Token,
		RefreshToken: cfg.Extra["refresh_token"],
	}, refresher)
	// WP-13: OneDrive rotates refresh tokens; persist the new
	// pair or a restart falls back to the stale stored one.
	ts.SetOnRefreshed(cfg.OnTokenRefreshed)
	p := &Provider{
		proxyCfg:    cfg.Proxy,
		apiBase:     strings.TrimSuffix(apiBase, "/"),
		kind:        kind,
		drivePrefix: drivePrefixFor(kind, driveID),
		driveID:     driveID,
		tokens:      ts,
		idMap:       map[string]string{},
		plain:       &http.Client{Timeout: 180 * time.Second, Transport: netproxy.TransportOrShared(cfg.Proxy)},
		// v0.23.0: the resume store persists upload sessions
		// across restarts (UploadResumable); nil disables it.
		mountID:     cfg.MountID,
		store:       cfg.ResumeStore,
		resumeLocks: map[string]*sync.Mutex{},
	}
	p.client = shttp.NewWithProxy(graphPolicy, cfg.Proxy)
	// The Authorization header is attached by the transport on
	// EVERY attempt, not when the request is built: after a 401
	// the shared client refreshes the token once and replays the
	// request, and the replay must carry the NEW token — a header
	// baked in at build time would replay the stale one and 401
	// again. (Same pattern as the Drime driver; the Drive driver
	// still has that flaw.)
	p.client.HTTP = &http.Client{
		Timeout:   120 * time.Second,
		Transport: authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts},
	}
	// v0.47.0: OpenRead body streams run on clients with no total
	// timeout (see the download/downloadAPI fields).
	p.download = &http.Client{Transport: netproxy.TransportOrShared(cfg.Proxy)}
	p.downloadAPI = shttp.NewWithProxy(graphPolicy, cfg.Proxy)
	p.downloadAPI.HTTP = &http.Client{
		Transport: authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts},
	}
	if refresher != nil {
		p.client.OnAuthExpired = func(ctx context.Context) error {
			_, err := ts.Refresh(ctx)
			return err
		}
		p.downloadAPI.OnAuthExpired = p.client.OnAuthExpired
	}
	return p, nil
}

// drivePrefixFor is the drive-scoped Graph path prefix: the
// account's own drive for OneDrive, the fixed document
// library for SharePoint. Every item/root/search/delta call
// hangs off this prefix (drivePath), so the two kinds share
// one implementation.
func drivePrefixFor(kind domain.ProviderKind, driveID string) string {
	if kind == domain.ProviderSharePoint {
		return "/drives/" + url.PathEscape(driveID)
	}
	return "/me/drive"
}

// drivePath is apiBase + the drive prefix: the base every
// drive-scoped URL is built from.
func (p *Provider) drivePath() string { return p.apiBase + p.drivePrefix }

// label is the human name for error wording ("OneDrive" /
// "SharePoint"), so a SharePoint mount never reports itself
// as OneDrive.
func (p *Provider) label() string {
	if p.kind == domain.ProviderSharePoint {
		return "SharePoint"
	}
	return "OneDrive"
}

// authTransport attaches the Bearer token on every attempt, so a
// retried request (after a 401 refresh) carries the fresh token.
type authTransport struct {
	base   http.RoundTripper
	tokens *oauth.TokenSource
}

func (t authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.tokens.Token(req.Context())
	if err != nil {
		return nil, err
	}
	req2 := req.Clone(req.Context())
	req2.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(req2)
}

// Caps declares OneDrive / SharePoint capabilities, from the
// Graph docs. The two kinds share most of the table: the
// driveItem/drive calls below (list/upload/download/rename/
// move/delete/search/share/versions/thumbnails/delta) are
// served the same way on a document library, and the
// image-host anyone-link branch is the work/school one
// SharePoint shares use. Two honest exceptions:
//
//   - Trash: SharePoint reports SupportsTrashList=false.
//     Graph v1.0 has no recycleBin relationship on a drive,
//     and driveItem restore is documented as OneDrive
//     Personal only (delegated work/school: not supported);
//     a site's recycle bin is reachable only via the
//     SharePoint REST API (/_api/web/recyclebin) or the
//     beta site recycleBin, neither of which this driver
//     speaks. permanentDelete exists for work/school, but
//     without a list there is no ref to aim it at, so the
//     whole trash surface stays off rather than half-on.
//     Delete still lands in the site recycle bin
//     (DeleteToTrash=true, 93 days, restorable on the web).
//   - Share / image host stay on for SharePoint:
//     createLink scope=anonymous is a documented
//     document-library call, but whether it succeeds is
//     tenant+site sharing policy (Anyone links may be
//     disabled, or forced to expire), only knowable at
//     runtime — the app layer words that refusal in plain
//     language instead of the capability pretending the
//     feature does not exist.
//
// fileSystemInfo modtime preservation is declared for both:
// the facet is documented read/write on driveItems, but
// whether a document library honours it the same way is
// unverified against a real tenant (the PATCH/session item
// is identical, so it is kept on rather than silently
// dropping sync's mtime comparisons).
// Absent on purpose: server-side copy (Graph has a copy action,
// but it is async with a monitor URL, not the synchronous
// semantics the transfer engine expects) and encryption / storage
// class (not a OneDrive concept).
func (p *Provider) Caps() domain.Caps {
	caps := domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy:   false,
		SupportsVersions:         true,
		SupportsShare:            true,
		SupportsRevokeShare:      true,
		SupportsImageHost:        true, // v0.72.19 图床试点: anonymous share → direct URL (personal: api.onedrive.com shares/u!…/root/content; work/school: sharepoint anyone-link + download=1, v0.72.22)
		SupportsTrashList:        true, // v0.32.0, trash page: /drives/{driveId}/recycleBin (v0.33.0: drive-scoped — /me/drive/recycleBin does not exist on some drives)
		SupportsSearch:           true,
		SupportsDelta:            true,
		SupportsThumbnail:        true,
		SupportsResumableUpload:  true, // v0.23.0: upload sessions persist in the resume store and resume across restarts (ResumableUploader)
		SupportsEncryption:       false,
		SupportsStorageClass:     false,
		SupportsPresignedURL:     false, // @microsoft.graph.downloadUrl is preview-internal via DirectURLer: short-lived, but Graph reports no expiry for it, so it cannot back the user-facing PresignedURL (which must show a real expiry)
		SupportsFileProvider:     true,  // v0.73.0, FP 第一版（先行）
		SupportsConditionalWrite: true,  // v0.73.0: eTag If-Match on PUT /content (真账号待验)
		SupportsPreserveModTime:  true,  // v0.72.56: fileSystemInfo.lastModifiedDateTime (session item / PATCH after simple PUT); node() prefers it over the server lastModifiedDateTime
		IDBased:                  true,
		MaxFileSize:              maxFileSize,
		MinPartSize:              chunkSize,
		MaxPathLen:               maxPathLen,
		IllegalChars:             `"/\:*?<>|`,
		ReservedNames:            []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"},
	}
	if p.kind == domain.ProviderSharePoint {
		// See the Caps comment: no Graph v1.0 recycle-bin
		// surface for a document library. The trash page
		// hides this mount; the driver methods below also
		// refuse plainly in case a stale UI still calls.
		caps.SupportsTrashList = false
	}
	return caps
}

// --- wire types ---

const itemFields = "id,name,size,file,folder,parentReference,createdDateTime,lastModifiedDateTime,fileSystemInfo,webUrl,shared,eTag,cTag,root"

type driveItem struct {
	ID string `json:"id"`
	// ETag is the optimistic-concurrency token (v0.73.0):
	// Node.Version carries it and UploadConditional sends it
	// back as If-Match. CTag changes on content/metadata
	// edits; eTag is the one Graph documents for If-Match.
	ETag string `json:"eTag"`
	CTag string `json:"cTag"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	File *struct {
		MimeType string `json:"mimeType"`
		Hashes   struct {
			SHA1Hash     string `json:"sha1Hash"`
			QuickXorHash string `json:"quickXorHash"`
		} `json:"hashes"`
	} `json:"file"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	ParentReference *struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"parentReference"`
	CreatedDateTime      string `json:"createdDateTime"`
	LastModifiedDateTime string `json:"lastModifiedDateTime"`
	// FileSystemInfo carries the client-side timestamps
	// (v0.72.56): lastModifiedDateTime here is the source
	// file's mtime the uploading client stamped, while the
	// top-level LastModifiedDateTime is when the server last
	// changed the item. node() prefers this one so a
	// preserved mtime reads back as ModTime.
	FileSystemInfo *struct {
		LastModifiedDateTime string `json:"lastModifiedDateTime"`
	} `json:"fileSystemInfo,omitempty"`
	WebURL      string    `json:"webUrl"`
	DownloadURL string    `json:"@microsoft.graph.downloadUrl"`
	Deleted     *struct{} `json:"deleted,omitempty"`
	// Root is the root facet Graph stamps on a drive's root
	// item. A SharePoint library root's name is the library
	// name (not "root"), so delta/display code keys off
	// this facet, never the name.
	Root *struct{} `json:"root,omitempty"`
	// Shared is the shared facet: present only when the item is
	// shared (its absence means "not shared", per Graph docs).
	Shared *struct {
		Scope string `json:"scope"`
	} `json:"shared,omitempty"`
}

func (it driveItem) node(displayPath string) domain.Node {
	n := domain.Node{
		Ref:   strings.Trim(displayPath, "/"),
		Path:  "/" + strings.Trim(displayPath, "/"),
		Name:  it.Name,
		IsDir: it.Folder != nil,
		Size:  -1,
	}
	if it.File != nil {
		n.Size = it.Size
		n.Mime = it.File.MimeType
		// Only the SHA-1 is a real content hash. quickXorHash is
		// OneDrive-specific and must never be compared across
		// clouds as if it were a digest.
		if h := it.File.Hashes.SHA1Hash; h != "" {
			n.Hash = strings.ToLower(h)
			n.HashKind = "sha1"
		}
	}
	if it.ID != "" {
		if n.Extra == nil {
			n.Extra = map[string]string{}
		}
		n.Extra["onedriveId"] = it.ID
		n.StableID = it.ID
	}
	if it.Deleted != nil {
		if n.Extra == nil {
			n.Extra = map[string]string{}
		}
		n.Extra["removed"] = "true"
	}
	// ModTime prefers fileSystemInfo.lastModifiedDateTime
	// (v0.72.56): that is the preserved source mtime. The
	// top-level lastModifiedDateTime is the server's own
	// change time (upload time for a fresh upload) and is
	// only the fallback for items no client stamped.
	modTime := it.LastModifiedDateTime
	if it.FileSystemInfo != nil && it.FileSystemInfo.LastModifiedDateTime != "" {
		modTime = it.FileSystemInfo.LastModifiedDateTime
	}
	if t, err := time.Parse(time.RFC3339, modTime); err == nil {
		n.ModTime = t
	} else if t, err := time.Parse(time.RFC3339, it.CreatedDateTime); err == nil {
		n.ModTime = t
	}
	if t, err := time.Parse(time.RFC3339, it.CreatedDateTime); err == nil {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	if it.Shared != nil {
		n.Shared = true
	}
	// v0.72.10: webUrl into Node.WebURL for the
	// "在 OneDrive 中打开" entry (was parsed but dropped).
	n.WebURL = it.WebURL
	n.Version = it.ETag
	if n.Ref == "" {
		n.Path = "/"
		n.Name = ""
	}
	return n
}

// displayPathOf rebuilds a display path from a driveItem's
// parentReference.path plus its name. The path is
// "/drive/root:/a/b" on a personal drive and
// "/drives/{driveId}/root:/a/b" on a SharePoint library, so
// the cut is at the "/root:" marker, never a fixed prefix —
// stripping only "/drive/root:" left the drive id in every
// SharePoint search/favorite/recent path. The root item
// itself (root facet, or no parent path) maps to "".
func displayPathOf(it driveItem) string {
	if it.Root != nil {
		return ""
	}
	if it.ParentReference == nil || it.ParentReference.Path == "" {
		return it.Name
	}
	parent := it.ParentReference.Path
	if i := strings.Index(parent, "/root:"); i >= 0 {
		parent = parent[i+len("/root:"):]
	} else {
		parent = strings.TrimPrefix(parent, "/drive/root:")
	}
	parent = strings.Trim(parent, "/")
	if parent == "" {
		return it.Name
	}
	return parent + "/" + it.Name
}

// --- request helpers ---

// newRequest builds a request. GetBody is always set so the shared
// client's 401-refresh replay works. The Authorization header is
// NOT set here: authTransport attaches the current token on every
// attempt (see newWithBase).
func (p *Provider) newRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	var bodyBytes []byte
	var err error
	if body != nil {
		bodyBytes, err = io.ReadAll(body)
		if err != nil {
			return nil, err
		}
	}
	var rdr io.Reader
	if bodyBytes != nil {
		rdr = bytes.NewReader(bodyBytes)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return nil, err
	}
	if bodyBytes != nil {
		b := bodyBytes
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
	} else {
		req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	}
	return req, nil
}

// doJSON sends a JSON request and decodes the response into out.
// A non-2xx status is a Graph API error, never a decode attempt.
func (p *Provider) doJSON(ctx context.Context, op, method, url string, arg any, out any) error {
	var body io.Reader
	if arg != nil {
		buf, err := json.Marshal(arg)
		if err != nil {
			return p.wrap(op, err)
		}
		body = bytes.NewReader(buf)
	}
	req, err := p.newRequest(ctx, method, url, body)
	if err != nil {
		return p.wrap(op, err)
	}
	if arg != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return p.wrap(op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return p.wrap(op, p.readError(resp))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return p.wrap(op, err)
		}
	}
	return nil
}

// apiError is a Graph API failure with its HTTP status kept: the
// Error() text stays the historical "graph api %d ..." form, so
// existing string checks keep working, and callers that need the
// status (resolve: 404 means "no such file or folder") read it
// with errors.As instead of parsing the message.
type apiError struct {
	status int
	code   string
	msg    string
}

func (e *apiError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("graph api %d (%s): %s", e.status, e.code, e.msg)
	}
	return fmt.Sprintf("graph api %d: %s", e.status, e.msg)
}

func (p *Provider) readError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &body)
	code := body.Error.Code
	msg := body.Error.Message
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if msg == "" {
		msg = resp.Status
	}
	return &apiError{status: resp.StatusCode, code: code, msg: msg}
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	name := string(p.kind)
	if name == "" {
		name = "onedrive"
	}
	return &storage.ProviderError{Op: op, Provider: name, Err: err}
}

// checkPath rejects refs OneDrive cannot store: a full path over
// ~400 characters, or a name containing characters OneDrive
// forbids. The caller gets a plain-language error instead of a
// cryptic Graph 400.
func checkPath(ref string) error { return checkPathFor("OneDrive", ref) }

func (p *Provider) checkPath(ref string) error { return checkPathFor(p.label(), ref) }

func checkPathFor(label, ref string) error {
	ref = strings.Trim(ref, "/")
	if len(ref) > maxPathLen {
		return fmt.Errorf("onedrive: 路径太长（%d 字符，%s 上限约 400 字符）：请缩短文件夹名或把文件往上层放", len(ref), label)
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" {
			continue
		}
		if strings.ContainsAny(seg, `"/\:*?<>|`) {
			return fmt.Errorf("onedrive: 文件名 %q 含有 %s 不允许的字符（\" : * ? < > |），请改名后再试", seg, label)
		}
	}
	return nil
}

// --- path <-> ID ---

func cleanRef(ref string) string { return "/" + strings.Trim(ref, "/") }

func splitRef(ref string) (parent, name string) {
	ref = strings.Trim(ref, "/")
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return "", ref
}

// escapePath escapes one path segment at a time for Graph's
// path-addressing syntax (/me/drive/root:/a/b/c:).
func escapePath(ref string) string {
	parts := strings.Split(strings.Trim(ref, "/"), "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// resolve returns the driveItem id for a display path. "" and "/"
// resolve to the root sentinel "root" (a real id Graph accepts in
// /me/drive/items/root/...). Resolution is one path-addressing
// GET, not a walk: GET /me/drive/root:{path}.
func (p *Provider) resolve(ctx context.Context, ref string) (string, error) {
	ref = cleanRef(ref)
	if ref == "/" {
		return "root", nil
	}
	p.mu.Lock()
	if id, ok := p.idMap[ref]; ok {
		p.mu.Unlock()
		return id, nil
	}
	p.mu.Unlock()
	u := p.drivePath() + "/root:/" + escapePath(ref) +
		"?$select=" + url.QueryEscape("id")
	var it driveItem
	if err := p.doJSON(ctx, "Stat", http.MethodGet, u, nil, &it); err != nil {
		// Path-addressing a missing path answers 404
		// (itemNotFound): a provable absence, not an ambiguous
		// failure — the caller may plan a copy instead of
		// failing the preview.
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			return "", p.wrap("Stat", fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
		}
		return "", err
	}
	if it.ID == "" {
		return "", p.wrap("Stat", fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
	}
	p.mu.Lock()
	p.idMap[ref] = it.ID
	p.mu.Unlock()
	return it.ID, nil
}

func (p *Provider) invalidate(refs ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range refs {
		ref = cleanRef(ref)
		for cached := range p.idMap {
			if cached == ref || strings.HasPrefix(cached, ref+"/") {
				delete(p.idMap, cached)
			}
		}
	}
}

// purgeIDMap drops every cached path for one item ID,
// including descendants cached under those paths. Delta
// reports a remote rename/delete by ID with only the new
// path (or none), so path-prefix invalidation alone left
// the old path resolving to the moved/trashed item — FP
// delete of an already-gone file could then hit the
// recycle-bin item by ID instead of answering not-found
// (2026-12-19 audit). OneDrive items have exactly one
// parent, so no alias path is lost.
func (p *Provider) purgeIDMap(id string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	var old []string
	for path, mapped := range p.idMap {
		if mapped == id {
			old = append(old, path)
		}
	}
	p.mu.Unlock()
	p.invalidate(old...)
}

// resolveLive resolves ref and verifies the item is not in
// the recycle bin. A stale idMap entry (remote delete not
// yet seen by delta) otherwise hands Delete/Rename/
// conditional upload the trashed item's ID to act on.
// User-action paths only: the extra metadata GET is not
// spent on listing/scan traffic.
func (p *Provider) resolveLive(ctx context.Context, op, ref string) (string, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	if strings.Trim(ref, "/") == "" {
		return id, nil // root sentinel
	}
	it, err := p.getItem(ctx, op, id)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusNotFound {
			p.invalidate(ref)
			return "", p.wrap(op, fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
		}
		return "", err
	}
	if it.Deleted != nil {
		p.invalidate(ref)
		p.purgeIDMap(id)
		return "", p.wrap(op, fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
	}
	return id, nil
}

// getItem fetches one item's metadata by id.
func (p *Provider) getItem(ctx context.Context, op, id string) (driveItem, error) {
	u := p.drivePath() + "/items/" + url.PathEscape(id) +
		"?$select=" + url.QueryEscape(itemFields)
	var it driveItem
	if err := p.doJSON(ctx, op, http.MethodGet, u, nil, &it); err != nil {
		return driveItem{}, err
	}
	return it, nil
}

// listChildren returns the direct children of a folder id,
// consuming @odata.nextLink pagination inside.
func (p *Provider) listChildren(ctx context.Context, parentID string) ([]driveItem, error) {
	var out []driveItem
	u := p.drivePath() + "/items/" + url.PathEscape(parentID) + "/children" +
		"?$select=" + url.QueryEscape(itemFields) + "&$top=200"
	for u != "" {
		var resp struct {
			Value    []driveItem `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := p.doJSON(ctx, "List", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Value...)
		u = resp.NextLink
	}
	return out, nil
}

// --- Provider ---

// List returns direct children of ref. Pagination is consumed inside.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	if err := p.checkPath(ref); err != nil {
		return nil, p.wrap("List", err)
	}
	parentID, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	children, err := p.listChildren(ctx, parentID)
	if err != nil {
		return nil, err
	}
	parentRef := strings.Trim(ref, "/")
	out := make([]domain.Node, 0, len(children))
	for _, it := range children {
		childRef := it.Name
		if parentRef != "" {
			childRef = parentRef + "/" + it.Name
		}
		out = append(out, it.node(childRef))
		p.mu.Lock()
		p.idMap[cleanRef(childRef)] = it.ID
		p.mu.Unlock()
	}
	return out, nil
}

// Stat returns metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if err := p.checkPath(ref); err != nil {
		return domain.Node{}, p.wrap("Stat", err)
	}
	if strings.Trim(ref, "/") == "" {
		return domain.Node{Ref: "", Path: "/", IsDir: true, Size: -1}, nil
	}
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	it, err := p.getItem(ctx, "Stat", id)
	if err != nil {
		return domain.Node{}, err
	}
	if it.Deleted != nil {
		// Stale idMap entry for a remotely deleted item:
		// not-found, never a live node (2026-12-19 audit).
		p.invalidate(ref)
		p.purgeIDMap(id)
		return domain.Node{}, p.wrap("Stat", fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
	}
	return it.node(ref), nil
}

const downloadItemCacheTTL = 2 * time.Minute

type dlCacheEntry struct {
	item    driveItem
	expires time.Time
}

func (p *Provider) evictDownloadItem(ref string) {
	p.dlMu.Lock()
	delete(p.dlCache, cleanRef(ref))
	p.dlMu.Unlock()
}

// downloadItem fetches one item's metadata including
// @microsoft.graph.downloadUrl — a pre-authenticated short-lived
// URL. Shared by OpenRead / DirectURL (which use the URL) and
// OpenReadRange (which also needs the size). An empty URL is not
// an error here: the caller falls back to GET .../content
// (OpenRead) or to the loopback proxy (DirectURL).
func (p *Provider) downloadItem(ctx context.Context, op, ref string) (driveItem, error) {
	if err := p.checkPath(ref); err != nil {
		return driveItem{}, p.wrap(op, err)
	}
	p.dlMu.Lock()
	if e, ok := p.dlCache[cleanRef(ref)]; ok && time.Now().Before(e.expires) {
		p.dlMu.Unlock()
		return e.item, nil
	}
	p.dlMu.Unlock()
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return driveItem{}, err
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) +
		"?$select=" + url.QueryEscape(itemFields+",@microsoft.graph.downloadUrl")
	var it driveItem
	if err := p.doJSON(ctx, op, http.MethodGet, u, nil, &it); err != nil {
		return driveItem{}, err
	}
	if it.Deleted != nil {
		p.invalidate(ref)
		p.purgeIDMap(id)
		return driveItem{}, p.wrap(op, fmt.Errorf("onedrive: no such file or folder: %s: %w", ref, storage.ErrNotFound))
	}
	if it.Folder != nil {
		return driveItem{}, p.wrap(op, fmt.Errorf("onedrive: %s is a folder, not a file", ref))
	}
	if it.DownloadURL != "" {
		p.dlMu.Lock()
		if p.dlCache == nil {
			p.dlCache = map[string]dlCacheEntry{}
		}
		p.dlCache[cleanRef(ref)] = dlCacheEntry{item: it, expires: time.Now().Add(downloadItemCacheTTL)}
		p.dlMu.Unlock()
	}
	return it, nil
}

// downloadURL fetches one item's @microsoft.graph.downloadUrl —
// a pre-authenticated short-lived URL. Shared by OpenRead (which
// GETs it) and DirectURL (which hands it to the webview). An empty
// URL is not an error here: the caller falls back to GET
// .../content (OpenRead) or to the loopback proxy (DirectURL).
func (p *Provider) downloadURL(ctx context.Context, op, ref string) (string, error) {
	it, err := p.downloadItem(ctx, op, ref)
	if err != nil {
		return "", err
	}
	return it.DownloadURL, nil
}

// DirectURL implements storage.DirectURLer: the item's
// @microsoft.graph.downloadUrl, handed to the webview for in-app
// preview. Empty (the item carries none) is an error — the caller
// falls back to the loopback preview proxy, which streams OpenRead.
func (p *Provider) DirectURL(ctx context.Context, ref string) (string, error) {
	u, err := p.downloadURL(ctx, "DirectURL", ref)
	if err != nil {
		return "", err
	}
	if u == "" {
		return "", p.wrap("DirectURL", fmt.Errorf("onedrive: no download URL for %q", ref))
	}
	return u, nil
}

// OpenRead streams a file for download. The item's
// @microsoft.graph.downloadUrl is a pre-authenticated short-lived
// URL: it is GET directly with a plain client (no bearer token,
// no Graph round-trip). Falls back to GET .../content when the
// item carries no download URL.
//
// Both body streams run on clients with no total timeout
// (v0.47.0): http.Client.Timeout covers the whole body read, so a
// large file legitimately streaming past the budget died mid-body
// with "Client.Timeout ... while reading body" — the downloadUrl
// branch used to run on the 180s plain client, the /content
// fallback on the 120s shttp client. Cancellation comes from ctx.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	u, err := p.downloadURL(ctx, "OpenRead", ref)
	if err != nil {
		return nil, err
	}
	if u != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, p.wrap("OpenRead", err)
		}
		resp, err := p.download.Do(req)
		if err != nil {
			return nil, p.wrap("OpenRead", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			defer resp.Body.Close()
			return nil, p.wrap("OpenRead", fmt.Errorf("onedrive: download URL returned %s", resp.Status))
		}
		return resp.Body, nil
	}
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	req, err := p.newRequest(ctx, http.MethodGet, p.drivePath()+"/items/"+url.PathEscape(id)+"/content", nil)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	resp, err := p.downloadAPI.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, p.wrap("OpenRead", p.readError(resp))
	}
	return resp.Body, nil
}

// OpenReadRange implements storage.RangedReader: exactly
// [offset, offset+length) bytes, via one GET with a Range header.
// The item (incl. its short-lived downloadUrl) is cached in
// memory for downloadItemCacheTTL — players issue many Range
// probes and a Graph GET per probe (429 = 60s waits) made
// playback start minutes late; a failed use evicts and retries
// once fresh. When the item carries no download URL, the range
// goes to the Graph .../content endpoint instead. A 200 (server ignored Range) or
// a Content-Range that does not start at offset is an error,
// never a misaligned stream.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("onedrive: invalid range offset=%d length=%d", offset, length))
	}
	extPlay := storage.IsExternalPlayback(ctx)
	for attempt := 0; ; attempt++ {
		metaStarted := time.Now()
		it, err := p.downloadItem(ctx, "OpenReadRange", ref)
		metaDur := time.Since(metaStarted)
		if err != nil {
			if extPlay {
				log.Printf("[ext-play] provider=onedrive stage=meta attempt=%d dur=%s err=%v", attempt, metaDur.Round(time.Millisecond), err)
			}
			return nil, err
		}
		if offset >= it.Size {
			return nil, p.wrap("OpenReadRange", fmt.Errorf("onedrive: range offset %d beyond file size %d", offset, it.Size))
		}
		clamped := length
		if clamped > it.Size-offset {
			clamped = it.Size - offset
		}
		rangeHeader := fmt.Sprintf("bytes=%d-%d", offset, offset+clamped-1)
		if it.DownloadURL == "" {
			length = clamped
			// fall through to the /content endpoint below
			return p.openReadRangeContent(ctx, it, rangeHeader, offset, length)
		}
		reqCtx := ctx
		var traceSummary func() string
		if extPlay {
			reqCtx, traceSummary = netproxy.TraceContext(ctx)
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, it.DownloadURL, nil)
		if err != nil {
			return nil, p.wrap("OpenReadRange", err)
		}
		req.Header.Set("Range", rangeHeader)
		getStarted := time.Now()
		resp, err := p.download.Do(req)
		if extPlay {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			log.Printf("[ext-play] provider=onedrive stage=download attempt=%d offset=%d len=%d meta=%s get=%s status=%d %s %s err=%v",
				attempt, offset, clamped, metaDur.Round(time.Millisecond), time.Since(getStarted).Round(time.Millisecond), status,
				netproxy.RouteDescription(p.proxyCfg, it.DownloadURL), traceSummary(), err)
		}
		if err == nil {
			var body io.ReadCloser
			body, err = p.rangedBody(resp, offset, clamped)
			if err == nil {
				return body, nil
			}
		}
		// Cached downloadUrl may have expired: evict and retry
		// once with a fresh Graph fetch.
		p.evictDownloadItem(ref)
		if attempt >= 1 || ctx.Err() != nil {
			return nil, p.wrap("OpenReadRange", err)
		}
	}
}

func (p *Provider) openReadRangeContent(ctx context.Context, it driveItem, rangeHeader string, offset, length int64) (io.ReadCloser, error) {
	req, err := p.newRequest(ctx, http.MethodGet, p.drivePath()+"/items/"+url.PathEscape(it.ID)+"/content", nil)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	req.Header.Set("Range", rangeHeader)
	resp, err := p.downloadAPI.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	return p.rangedBody(resp, offset, length)
}

// rangedBody validates a ranged download response and returns its
// body: exactly 206, with a Content-Range starting at offset.
// A 200 means the server ignored Range and answered with the
// whole file — the body is file bytes, not a Graph error, so
// readError must not parse it; any other non-206 goes through
// readError like OpenRead does.
func (p *Provider) rangedBody(resp *http.Response, offset, length int64) (io.ReadCloser, error) {
	if resp.StatusCode == http.StatusOK {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("onedrive: ranged download returned 200 OK, want 206 Partial Content (server ignored Range)"))
	}
	if resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", p.readError(resp))
	}
	if err := checkContentRange(resp.Header.Get("Content-Range"), offset, length); err != nil {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", err)
	}
	return resp.Body, nil
}

// checkContentRange validates a "bytes <start>-<end>/<total>"
// Content-Range against the range that was asked for: the server
// must start exactly at offset and must not return more than
// length bytes (fewer is the end-of-file truncation). A missing
// or unparsable header is an error — a 206 without it cannot be
// trusted to be the requested slice.
func checkContentRange(v string, offset, length int64) error {
	var start, end, total int64
	if _, err := fmt.Sscanf(v, "bytes %d-%d/%d", &start, &end, &total); err != nil {
		return fmt.Errorf("invalid Content-Range %q", v)
	}
	if start != offset {
		return fmt.Errorf("Content-Range starts at %d, want %d", start, offset)
	}
	if end < start || end-start+1 > length {
		return fmt.Errorf("Content-Range %q returns %d bytes, want at most %d", v, end-start+1, length)
	}
	return nil
}

// Upload writes a file and then stamps the source mtime from
// the context (storage.WithUploadModTime, v0.72.56) when the
// upload itself did not already carry it: the session path
// sends fileSystemInfo in the createUploadSession item, but a
// simple PUT /content has nowhere to put metadata, and a
// resumed or 409-recovered session may have been created
// without it — applyUploadModTime PATCHes those, and is a
// no-op when the returned node already reads the source time
// back (or no mtime was given).
// ReportsSentProgress: chunk bodies are wrapped in a counting
// reader, so progress tracks bytes on the wire, not bytes read
// into the 5 MiB chunk buffer (which jumped then stalled for
// seconds at slow speeds). Covers SharePoint too (same driver).
func (p *Provider) ReportsSentProgress() bool { return true }

func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	node, err := p.upload(ctx, ref, r, size)
	if err != nil {
		return domain.Node{}, err
	}
	return p.applyUploadModTime(ctx, node)
}

// upload writes a file. Up to 4 MiB it is one PUT /content; larger
// (or unknown-size, once spooled) it is an upload session with
// 5 MiB chunks. Unknown size is buffered up to 4 MiB in memory;
// beyond that it is spooled to a temp file so the session gets an
// exact total.
func (p *Provider) upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	if err := p.checkPath(ref); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	parentRef, name := splitRef(ref)
	if name == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: cannot upload to %q: no file name", ref))
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	if size >= 0 && size <= simpleUploadLimit {
		data, err := io.ReadAll(io.LimitReader(r, simpleUploadLimit+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		return p.simpleUpload(ctx, ref, parentID, name, data)
	}
	if size < 0 {
		data, err := io.ReadAll(io.LimitReader(r, simpleUploadLimit+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if int64(len(data)) <= simpleUploadLimit {
			return p.simpleUpload(ctx, ref, parentID, name, data)
		}
		tmp, err := p.spool(r, data)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		defer func() { _ = os.Remove(tmp) }()
		f, err := os.Open(tmp)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		return p.sessionUpload(ctx, ref, parentID, name, f, st.Size())
	}
	return p.sessionUpload(ctx, ref, parentID, name, r, size)
}

// spool writes the already-buffered head plus the rest of r to a
// temp file and returns its path.
func (p *Provider) spool(r io.Reader, head []byte) (string, error) {
	f, err := os.CreateTemp("", "zy-drive-onedrive-upload-*")
	if err != nil {
		return "", err
	}
	if _, err := f.Write(head); err != nil {
		f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// simpleUpload is one PUT /content (files up to 4 MiB). A PUT to a
// path address creates the file or replaces an existing file of
// the same name.
func (p *Provider) simpleUpload(ctx context.Context, ref, parentID, name string, data []byte) (domain.Node, error) {
	u := p.drivePath() + "/items/" + url.PathEscape(parentID) + ":/" +
		url.PathEscape(name) + ":/content"
	req, err := p.newRequest(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", mimeOf(name))
	// newRequest buffered the body; re-wrap it so consumption
	// reports sent progress (small files on slow links too).
	req.Body = io.NopCloser(storage.NewSentProgressReader(ctx, bytes.NewReader(data), 0))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(storage.NewSentProgressReader(ctx, bytes.NewReader(data), 0)), nil
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return domain.Node{}, p.wrap("Upload", p.readError(resp))
	}
	var it driveItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if it.Size != int64(len(data)) {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"onedrive: size mismatch after upload: OneDrive says %d, local is %d",
			it.Size, len(data)))
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = it.ID
	p.mu.Unlock()
	return it.node(ref), nil
}

// sessionUpload runs the createUploadSession -> PUT chunks flow
// for files over 4 MiB. See sessionUploadAttempt for the 409
// recovery: a chunk PUT that conflicts is verified and resumed,
// never reported as a failure for a file that is already there.
func (p *Provider) sessionUpload(ctx context.Context, ref, parentID, name string, r io.Reader, size int64) (domain.Node, error) {
	return p.sessionUploadAttempt(ctx, ref, parentID, name, r, size, 0)
}

// sessionUploadAttempt runs one upload session: create it, then PUT
// 5 MiB chunks (a multiple of the 320 KiB alignment Graph
// requires); the final chunk returns the driveItem. A chunk PUT
// carries no Authorization header: the uploadUrl is already
// pre-authenticated, and sending a bearer token with it can 401.
// Plain Upload keeps no resume state across restarts: a failed
// session is abandoned server-side (it expires on its own).
// UploadResumable (resume.go) is the path that persists the
// session in the resume store; this function stays the
// single-attempt engine both paths drive.
//
// A 409 on a chunk PUT is NOT a final failure.
// The usual cause is a retried chunk: putChunk retries a chunk
// whose first attempt landed but whose response was lost, so the
// second PUT's range no longer matches the session — the chunk,
// or the whole file, is already on the server. Recovery, in
// order (the same re-check pattern as Mkdir's 409 handling):
//
//  1. verifyUploadComplete: if the target already holds the whole
//     file (size and the same SHA-1), the
//     upload is a success.
//  2. queryUploadSession: ask the session for nextExpectedRanges
//     and resume from the offset the server expects, with the
//     SAME session — re-sending only the unwritten tail of the
//     chunk that conflicted, never blind-retrying the same PUT.
//  3. If the session is dead (GET 404/410), restartSessionOrFail
//     starts a fresh session from the beginning, but only when the
//     source can be re-read; a forward-only reader fails with a
//     clear error instead of a false success or a loop.
//
// Recovery is capped (maxChunkConflicts per session, at most
// maxSessionRestarts fresh sessions), so a persistently conflicting
// upload always terminates with an error.
// createUploadSession POSTs .../createUploadSession and returns
// the pre-authenticated uploadUrl plus the server's
// expirationDateTime, when the server sends one. The uploadUrl is
// a bearer-equivalent secret: callers store it in the session
// row (RemoteID) and never log it or put it in Meta. An
// unparsable expirationDateTime is ignored (nil expiry = no
// known expiry), never a reason to fail the create.
func (p *Provider) createUploadSession(ctx context.Context, parentID, name string) (uploadURL string, expiresAt *time.Time, rawExpiry string, err error) {
	item := map[string]any{
		"@microsoft.graph.conflictBehavior": "replace",
		"name":                              name,
	}
	// v0.72.56: stamp the source mtime on the item the session
	// will create, so the finished file's
	// fileSystemInfo.lastModifiedDateTime is the source time,
	// not the upload time. Absent mtime = field absent,
	// exactly the pre-v0.72.56 request.
	if mt, ok := uploadModTimeString(ctx); ok {
		item["fileSystemInfo"] = map[string]any{"lastModifiedDateTime": mt}
	}
	body := map[string]any{"item": item}
	u := p.drivePath() + "/items/" + url.PathEscape(parentID) + ":/" +
		url.PathEscape(name) + ":/createUploadSession"
	var session struct {
		UploadURL          string `json:"uploadUrl"`
		ExpirationDateTime string `json:"expirationDateTime"`
	}
	if err := p.doJSON(ctx, "Upload", http.MethodPost, u, body, &session); err != nil {
		return "", nil, "", err
	}
	if session.UploadURL == "" {
		return "", nil, "", p.wrap("Upload", fmt.Errorf("onedrive: createUploadSession returned no uploadUrl"))
	}
	if session.ExpirationDateTime != "" {
		if t, perr := time.Parse(time.RFC3339, session.ExpirationDateTime); perr == nil {
			expiresAt = &t
			rawExpiry = session.ExpirationDateTime
		}
	}
	return session.UploadURL, expiresAt, rawExpiry, nil
}

// uploadModTimeString formats the source mtime carried by ctx
// (storage.WithUploadModTime) for the wire: UTC, second
// precision (the sync compare tolerates a second, and Graph
// timestamps are second-grained in practice). ok=false when
// no mtime was given — callers then send exactly the request
// they sent before v0.72.56.
func uploadModTimeString(ctx context.Context) (string, bool) {
	t, ok := storage.UploadModTime(ctx)
	if !ok {
		return "", false
	}
	return t.UTC().Truncate(time.Second).Format(time.RFC3339), true
}

// applyUploadModTime PATCHes fileSystemInfo.lastModifiedDateTime
// onto a just-uploaded item when the node does not already
// read the source mtime back (v0.72.56): the simple-PUT path
// (no metadata slot), a session created before the mtime was
// known (resumed across the upgrade), or a 409-recovered file
// another client uploaded. A PATCH failure fails the upload:
// reporting success with the upload time stamped would make
// every later size+time comparison re-upload the file
// silently, where an error at least surfaces.
func (p *Provider) applyUploadModTime(ctx context.Context, node domain.Node) (domain.Node, error) {
	t, ok := storage.UploadModTime(ctx)
	if !ok {
		return node, nil
	}
	want := t.UTC().Truncate(time.Second)
	if node.ModTime.UTC().Truncate(time.Second).Equal(want) {
		return node, nil
	}
	id := node.Extra["onedriveId"]
	if id == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: uploaded item has no id, cannot stamp the source modification time"))
	}
	body := map[string]any{
		"fileSystemInfo": map[string]any{
			"lastModifiedDateTime": want.Format(time.RFC3339),
		},
	}
	var it driveItem
	u := p.drivePath() + "/items/" + url.PathEscape(id)
	if err := p.doJSON(ctx, "Upload", http.MethodPatch, u, body, &it); err != nil {
		return domain.Node{}, err
	}
	node.ModTime = want
	return node, nil
}

func (p *Provider) sessionUploadAttempt(ctx context.Context, ref, parentID, name string, r io.Reader, size int64, restarts int) (domain.Node, error) {
	uploadURL, _, _, err := p.createUploadSession(ctx, parentID, name)
	if err != nil {
		return domain.Node{}, err
	}
	buf := make([]byte, chunkSize)
	hash := sha1.New()
	var offset, bytesRead int64
	var conflicts int
	var pending []byte // unwritten tail of an already-read chunk
	var pendingLast bool
	for {
		var chunk []byte
		var chunkOffset int64
		var last bool
		var readErr error
		if pending != nil {
			chunk, chunkOffset, last = pending, offset, pendingLast
			pending = nil
		} else {
			n, rerr := io.ReadFull(r, buf)
			readErr = rerr
			if n > 0 {
				hash.Write(buf[:n])
				bytesRead += int64(n)
				chunk = buf[:n]
				chunkOffset = offset
				last = readErr == io.EOF || readErr == io.ErrUnexpectedEOF || offset+int64(n) >= size
			} else if readErr == io.EOF {
				if offset == 0 {
					// Empty file through the session path: one
					// zero-length final chunk.
					chunk, chunkOffset, last = []byte{}, 0, true
				} else {
					return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload session ended without completion"))
				}
			} else if readErr != nil {
				return domain.Node{}, p.wrap("Upload", readErr)
			} else {
				// io.ReadFull with a non-empty buffer never
				// returns (0, nil); treat it as a broken source
				// rather than spinning.
				return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload source returned no data without an error"))
			}
		}
		it, done, _, err := p.putChunk(ctx, uploadURL, chunkOffset, chunk, size, last)
		if err != nil {
			var conflict *chunkConflictError
			var gone *chunkSessionGoneError
			isConflict := errors.As(err, &conflict)
			isGone := !isConflict && errors.As(err, &gone)
			if !isConflict && !isGone {
				return domain.Node{}, err
			}
			conflicts++
			if conflicts > maxChunkConflicts {
				return p.restartSessionOrFail(ctx, ref, parentID, name, r, size, restarts,
					fmt.Errorf("onedrive: chunk upload at offset %d failed repeatedly (%d recoveries spent)", chunkOffset, maxChunkConflicts))
			}
			// 1. The file may already be complete on the server:
			// a retried chunk PUT can conflict after its first
			// attempt landed and completed the file but the
			// response was lost. Verify before anything else.
			if node, ok := p.verifyUploadComplete(ctx, ref, size, hex.EncodeToString(hash.Sum(nil)), bytesRead); ok {
				if id := node.Extra["onedriveId"]; id != "" {
					p.mu.Lock()
					p.idMap[cleanRef(ref)] = id
					p.mu.Unlock()
				}
				return node, nil
			}
			// A 404/410 from the chunk PUT already says the
			// session is gone: no status query can revive it.
			if isGone {
				return p.restartSessionOrFail(ctx, ref, parentID, name, r, size, restarts,
					fmt.Errorf("onedrive: upload session is gone (chunk PUT returned 404/410)"))
			}
			// 2. Ask the live session where it stands and resume
			// from there with the SAME session.
			st, dead, qerr := p.queryUploadSession(ctx, uploadURL)
			if qerr != nil {
				return domain.Node{}, qerr
			}
			if dead {
				return p.restartSessionOrFail(ctx, ref, parentID, name, r, size, restarts,
					fmt.Errorf("onedrive: upload session expired during upload"))
			}
			expected := st.nextExpected
			end := chunkOffset + int64(len(chunk))
			switch {
			case expected == end:
				// The whole chunk already landed; only its
				// response was lost. Carry on with the next
				// chunk — the bytes are already consumed from
				// the reader.
				offset = expected
			case expected > chunkOffset && expected < end:
				// Part of the chunk landed; re-send only the
				// unwritten tail, at the offset the server
				// expects. The bytes are still in buf.
				pending = chunk[expected-chunkOffset:]
				pendingLast = last
				offset = expected
			case expected == chunkOffset:
				// Nothing of this chunk landed; the server still
				// expects exactly this range, so re-send it
				// once with the corrected expectation. A repeat
				// conflict spends another recovery from the
				// capped budget above, so this cannot loop.
				pending = chunk
				pendingLast = last
			default:
				return domain.Node{}, p.wrap("Upload", fmt.Errorf(
					"onedrive: upload session expects offset %d, but the upload is at %d: cannot resume", expected, chunkOffset))
			}
			continue
		}
		if done {
			if it.Size != size {
				return domain.Node{}, p.wrap("Upload", fmt.Errorf(
					"onedrive: size mismatch after upload: OneDrive says %d, local is %d",
					it.Size, size))
			}
			p.mu.Lock()
			p.idMap[cleanRef(ref)] = it.ID
			p.mu.Unlock()
			return it.node(ref), nil
		}
		if len(chunk) == 0 {
			// The empty file's single zero-length chunk was
			// accepted without completing the upload: the
			// session cannot finish this file.
			return domain.Node{}, p.wrap("Upload", fmt.Errorf("onedrive: upload session ended without completion"))
		}
		offset = chunkOffset + int64(len(chunk))
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			return domain.Node{}, p.wrap("Upload", readErr)
		}
	}
}

// verifyUploadComplete checks whether the target already holds the
// complete file, for the 409 recovery path. It only reports success
// when the whole file was read (bytesRead == size, so hashHex is
// the SHA-1 of the complete file) and the server item has the
// expected size AND the same SHA-1. When the server carries no
// SHA-1, the bytes are unprovable: a size-only match against an
// earlier, different file of the same name must never pass as
// success, so the check reports "not verified" and the caller
// falls through to the session resume instead. Any lookup failure
// means "not verified", never an error: the caller falls through
// to the session resume.
func (p *Provider) verifyUploadComplete(ctx context.Context, ref string, size int64, hashHex string, bytesRead int64) (domain.Node, bool) {
	if bytesRead != size {
		return domain.Node{}, false
	}
	node, err := p.Stat(ctx, ref)
	if err != nil {
		return domain.Node{}, false
	}
	if node.IsDir || node.Size != size {
		return domain.Node{}, false
	}
	if node.HashKind != "sha1" || node.Hash == "" || node.Hash != hashHex {
		return domain.Node{}, false
	}
	return node, true
}

// uploadSessionStatus is what a live upload session reports:
// where it wants the upload to continue, and when the session
// itself expires (nil when the server sent no expirationDateTime).
// Every chunk PUT extends the session's life — the server sends a
// fresh expirationDateTime with each 202 and each status GET — so
// callers refresh the persisted expiry from it; the session only
// expires after a period with no activity.
type uploadSessionStatus struct {
	nextExpected int64
	expiration   *time.Time
}

// queryUploadSession asks a live upload session where it stands. It
// GETs the pre-authenticated uploadUrl (no Authorization header,
// like the chunk PUTs) and parses nextExpectedRanges and
// expirationDateTime. dead is true when the session is gone
// (404/410): the caller must start a fresh session instead of
// resuming this one.
func (p *Provider) queryUploadSession(ctx context.Context, uploadURL string) (uploadSessionStatus, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uploadURL, nil)
	if err != nil {
		return uploadSessionStatus{}, false, p.wrap("Upload", err)
	}
	resp, err := p.plain.Do(req)
	if err != nil {
		return uploadSessionStatus{}, false, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return uploadSessionStatus{}, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return uploadSessionStatus{}, false, p.wrap("Upload", p.readError(resp))
	}
	var status struct {
		ExpirationDateTime string   `json:"expirationDateTime"`
		NextExpectedRanges []string `json:"nextExpectedRanges"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		return uploadSessionStatus{}, false, p.wrap("Upload", err)
	}
	if len(status.NextExpectedRanges) == 0 {
		return uploadSessionStatus{}, false, p.wrap("Upload", fmt.Errorf("onedrive: upload session returned no nextExpectedRanges"))
	}
	// Ranges look like "5242880-" or "0-1048575"; the first range's
	// start is where the server wants the upload to continue.
	first := status.NextExpectedRanges[0]
	startStr, _, _ := strings.Cut(first, "-")
	expected, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || expected < 0 {
		return uploadSessionStatus{}, false, p.wrap("Upload", fmt.Errorf("onedrive: upload session returned an unparsable nextExpectedRanges %q", first))
	}
	st := uploadSessionStatus{nextExpected: expected}
	if status.ExpirationDateTime != "" {
		if t, perr := time.Parse(time.RFC3339, status.ExpirationDateTime); perr == nil {
			st.expiration = &t
		}
	}
	return st, false, nil
}

// restartSessionOrFail starts the upload over with a fresh session
// when the current one can no longer be resumed — but only when the
// source can be re-read from the beginning. A forward-only reader
// that is already part-consumed cannot restart: failing clearly
// beats silently reporting success or looping forever. At most
// maxSessionRestarts fresh sessions are started per Upload.
func (p *Provider) restartSessionOrFail(ctx context.Context, ref, parentID, name string, r io.Reader, size int64, restarts int, cause error) (domain.Node, error) {
	if restarts >= maxSessionRestarts {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("%w: no fresh-session restart is left", cause))
	}
	rs, ok := r.(io.Seeker)
	if !ok {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("%w: upload cannot resume from a non-seekable source (the reader cannot be re-read from the beginning), please retry the upload", cause))
	}
	if _, err := rs.Seek(0, io.SeekStart); err != nil {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("%w: upload cannot resume: seeking the source back to the beginning failed: %v", cause, err))
	}
	return p.sessionUploadAttempt(ctx, ref, parentID, name, r, size, restarts+1)
}

// putChunk PUTs one fragment to the session uploadUrl. A 202 means
// "accepted, send the next range"; 200/201 carries the finished
// driveItem. Retries (up to chunkAttempts) honour Retry-After when
// present. No Authorization header is ever sent here. The returned
// expiration is the session's expirationDateTime from a 202
// response (nil on completion, or when the server sent none):
// every accepted chunk extends the session, so the resumable path
// refreshes its persisted expiry from it.
//
// A 409 is NOT retried and NOT a plain failure:
// it is returned as a *chunkConflictError so sessionUpload can
// verify the target and resume from the server's nextExpectedRanges
// instead of blind-retrying the same chunk. A 404/410 (the session
// is gone) is likewise returned typed, as *chunkSessionGoneError.
func (p *Provider) putChunk(ctx context.Context, uploadURL string, offset int64, chunk []byte, total int64, last bool) (driveItem, bool, *time.Time, error) {
	var lastErr error
	for attempt := 0; attempt < chunkAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Second << uint(attempt-1)
			if wait > 30*time.Second {
				wait = 30 * time.Second
			}
			select {
			case <-ctx.Done():
				return driveItem{}, false, nil, p.wrap("Upload", ctx.Err())
			case <-time.After(wait):
			}
		}
		end := offset + int64(len(chunk)) - 1
		totalStr := strconv.FormatInt(total, 10)
		if total < 0 {
			totalStr = strconv.FormatInt(offset+int64(len(chunk)), 10)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, storage.NewSentProgressReader(ctx, bytes.NewReader(chunk), offset))
		if err != nil {
			return driveItem{}, false, nil, p.wrap("Upload", err)
		}
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", offset, end, totalStr))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = int64(len(chunk))
		resp, err := p.plain.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		switch resp.StatusCode {
		case http.StatusOK, http.StatusCreated:
			var it driveItem
			err := json.NewDecoder(resp.Body).Decode(&it)
			resp.Body.Close()
			if err != nil {
				return driveItem{}, false, nil, p.wrap("Upload", err)
			}
			return it, true, nil, nil
		case http.StatusAccepted:
			// Chunk accepted; the body names the next expected
			// ranges and the session's (extended) expiry. We
			// track the offset ourselves, so the ranges are
			// only drained here — the expiry is returned so
			// the resumable path can refresh its persisted
			// session instead of letting it go stale.
			var status struct {
				ExpirationDateTime string   `json:"expirationDateTime"`
				NextExpectedRanges []string `json:"nextExpectedRanges"`
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&status)
			resp.Body.Close()
			var exp *time.Time
			if status.ExpirationDateTime != "" {
				if t, perr := time.Parse(time.RFC3339, status.ExpirationDateTime); perr == nil {
					exp = &t
				}
			}
			return driveItem{}, false, exp, nil
		default:
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			lastErr = fmt.Errorf("onedrive: chunk PUT returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
			// 429/503: honour Retry-After, then retry the chunk.
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
				if ra := resp.Header.Get("Retry-After"); ra != "" {
					if secs, err := strconv.Atoi(ra); err == nil && secs > 0 && secs <= 300 {
						select {
						case <-ctx.Done():
							return driveItem{}, false, nil, p.wrap("Upload", ctx.Err())
						case <-time.After(time.Duration(secs) * time.Second):
						}
						continue
					}
				}
				continue
			}
			// 409: the chunk's range no longer matches what the
			// session expects — the chunk may already be written
			// (a retried PUT whose first attempt landed but whose
			// response was lost) or the session's bound item
			// changed. Never blind-retry the same chunk: return
			// a typed conflict so sessionUpload can verify the
			// target and resume from the server's
			// nextExpectedRanges instead. This holds for ANY
			// 409, not just resourceModified: a 409 whose body
			// carries another code (or no parseable code at all)
			// gets the same one recovery chance instead of
			// failing outright — the verify + query steps
			// decide whether the upload is really complete,
			// and the capped conflict budget bounds the retry.
			if resp.StatusCode == http.StatusConflict {
				return driveItem{}, false, nil, p.wrap("Upload", &chunkConflictError{msg: lastErr.Error()})
			}
			// 404/410: the session is gone (it completed and was
			// deleted, or it expired). The file may already be
			// complete, so this is typed too — sessionUpload
			// verifies the target before restarting.
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
				return driveItem{}, false, nil, p.wrap("Upload", &chunkSessionGoneError{msg: lastErr.Error()})
			}
			// Any other status is final: retrying the same chunk
			// cannot fix it.
			return driveItem{}, false, nil, p.wrap("Upload", lastErr)
		}
	}
	return driveItem{}, false, nil, p.wrap("Upload", fmt.Errorf("onedrive: chunk at offset %d failed after %d attempts: %w", offset, chunkAttempts, lastErr))
}

// chunkConflictError is returned by putChunk when the server
// answers a chunk PUT with 409: the chunk's range
// no longer matches the session's expected ranges. sessionUpload
// recovers from it (verify the target, then resume from the
// server's nextExpectedRanges); it is never a blind retry.
type chunkConflictError struct{ msg string }

func (e *chunkConflictError) Error() string { return e.msg }

// chunkSessionGoneError is returned by putChunk when the server
// answers a chunk PUT with 404/410: the upload session no longer
// exists. sessionUpload recovers from it (verify the target, then
// restart with a fresh session when the source can be re-read).
type chunkSessionGoneError struct{ msg string }

func (e *chunkSessionGoneError) Error() string { return e.msg }

// Mkdir creates a folder. A folder that already exists is success:
// a 409 re-checks with resolve, so a real failure (no permission,
// bad parent) still surfaces.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	if err := p.checkPath(ref); err != nil {
		return p.wrap("Mkdir", err)
	}
	parentRef, name := splitRef(ref)
	if name == "" {
		return p.wrap("Mkdir", fmt.Errorf("onedrive: cannot create folder %q: no name", ref))
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return err
	}
	body := map[string]any{
		"name":                              name,
		"folder":                            map[string]any{},
		"@microsoft.graph.conflictBehavior": "fail",
	}
	u := p.drivePath() + "/items/" + url.PathEscape(parentID) + "/children"
	var it driveItem
	if err := p.doJSON(ctx, "Mkdir", http.MethodPost, u, body, &it); err != nil {
		if strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "nameAlreadyExists") {
			if id, rerr := p.resolve(ctx, ref); rerr == nil {
				p.mu.Lock()
				p.idMap[cleanRef(ref)] = id
				p.mu.Unlock()
				return nil
			}
		}
		return err
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = it.ID
	p.mu.Unlock()
	return nil
}

// Rename moves/renames within the same provider. One PATCH carries
// the new name and/or the new parent id.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	if err := checkPath(dst); err != nil {
		return p.wrap("Rename", err)
	}
	id, err := p.resolveLive(ctx, "Rename", src)
	if err != nil {
		return err
	}
	srcParentRef, _ := splitRef(src)
	dstParentRef, dstName := splitRef(dst)
	if dstName == "" {
		return p.wrap("Rename", fmt.Errorf("onedrive: cannot rename to %q: no file name", dst))
	}
	srcParentID, err := p.resolve(ctx, srcParentRef)
	if err != nil {
		return err
	}
	dstParentID, err := p.resolveLive(ctx, "Rename", dstParentRef)
	if err != nil {
		return err
	}
	body := map[string]any{"name": dstName}
	if srcParentID != dstParentID {
		body["parentReference"] = map[string]any{"id": dstParentID}
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id)
	var it driveItem
	if err := p.doJSON(ctx, "Rename", http.MethodPatch, u, body, &it); err != nil {
		return err
	}
	p.invalidate(src, dst)
	return nil
}

// Delete removes one node. OneDrive moves it to the recycle bin
// (DeleteToTrash is true), it is not permanently deleted.
func (p *Provider) Delete(ctx context.Context, ref string) error {
	id, err := p.resolveLive(ctx, "Delete", ref)
	if err != nil {
		return err
	}
	req, err := p.newRequest(ctx, http.MethodDelete, p.drivePath()+"/items/"+url.PathEscape(id), nil)
	if err != nil {
		return p.wrap("Delete", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return p.wrap("Delete", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return p.wrap("Delete", p.readError(resp))
	}
	p.invalidate(ref)
	return nil
}

// --- optional interfaces ---

// getDriveID returns the drive's id, cached from the quota call
// (GET {drive}?$select=id,quota already returns it — no extra
// round trip when Quota has run, which the app does at startup).
// If Quota has not run yet, one drive call fetches and caches
// it; later trash calls reuse it. A SharePoint mount's id is
// preset from the config, so this never round-trips there.
func (p *Provider) getDriveID(ctx context.Context) (string, error) {
	p.driveMu.Lock()
	if p.driveID != "" {
		id := p.driveID
		p.driveMu.Unlock()
		return id, nil
	}
	p.driveMu.Unlock()
	var resp struct {
		ID string `json:"id"`
	}
	if err := p.doJSON(ctx, "DriveID", http.MethodGet, p.drivePath()+"?$select=id,quota", nil, &resp); err != nil {
		return "", err
	}
	if resp.ID == "" {
		return "", p.wrap("DriveID", fmt.Errorf("onedrive: Graph 没有返回 drive id"))
	}
	p.driveMu.Lock()
	p.driveID = resp.ID
	p.driveMu.Unlock()
	return resp.ID, nil
}

// trashUnsupported turns a Graph 400 on a drive-scoped
// recycle-bin call into a plain-language error: the drive has
// no recycle-bin surface at all (seen on a work/school drive
// where /me/drive/recycleBin answers 400 "Resource not found
// for the segment 'recycleBin'"), so retrying cannot help.
// Other failures pass through unchanged. The raw Graph error
// stays chained so the app log still carries it.
// sharePointTrashUnsupported is the plain-language refusal
// for every trash operation on a SharePoint mount (see the
// Caps comment for why Graph cannot serve them). The
// sentence carries the marker humanCloudError passes
// through verbatim, and names the way out: the site
// recycle bin on the SharePoint web UI. It is returned
// before any Graph call — retrying the personal-only
// endpoints against a document library cannot help.
func (p *Provider) sharePointTrashUnsupported(action string) error {
	return fmt.Errorf("sharepoint: 这个 SharePoint 文档库不支持在 ZyDrive 里%s，请到 SharePoint 网页端的站点回收站里恢复或永久删除（删除的文件在那里保留 93 天）", action)
}

func (p *Provider) trashUnsupported(action string, err error) error {
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusBadRequest {
		if p.kind == domain.ProviderSharePoint {
			return fmt.Errorf("sharepoint: 这个 SharePoint 文档库不支持%s: %w", action, err)
		}
		return fmt.Errorf("onedrive: 这个 OneDrive 账号不支持%s: %w", action, err)
	}
	return err
}

// ListTrash implements storage.TrashLister (v0.32.0, trash page;
// v0.33.0 drive-scoped): GET /drives/{driveId}/recycleBin/children,
// paginated via @odata.nextLink. The /me/drive/recycleBin path
// does not exist on some drives (a work/school account's drive
// answers 400 "Resource not found for the segment
// 'recycleBin'"), so the drive id from the quota call is used
// instead. Ref is the driveItem ID — trash operations take IDs,
// never display paths (resolve() maps paths to IDs and cannot
// find a trashed item). DeletedAt is the item's last-modified
// time: Graph reports no separate deleted-at timestamp for
// recycle-bin items. OriginalPath is rebuilt from
// parentReference.path ("/drive/root:/Photos" → "/Photos").
func (p *Provider) ListTrash(ctx context.Context) ([]storage.TrashItem, error) {
	if p.kind == domain.ProviderSharePoint {
		return nil, p.sharePointTrashUnsupported("查看回收站")
	}
	id, err := p.getDriveID(ctx)
	if err != nil {
		return nil, err
	}
	u := p.apiBase + "/drives/" + url.PathEscape(id) + "/recycleBin/children?$select=" + url.QueryEscape(itemFields) + "&$top=100"
	var out []storage.TrashItem
	for u != "" {
		var resp struct {
			Value    []driveItem `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := p.doJSON(ctx, "ListTrash", http.MethodGet, u, nil, &resp); err != nil {
			return nil, p.trashUnsupported("查看回收站", err)
		}
		for _, it := range resp.Value {
			item := storage.TrashItem{
				Ref:   it.ID,
				Name:  it.Name,
				IsDir: it.Folder != nil,
				Size:  -1,
			}
			if it.File != nil {
				item.Size = it.Size
			}
			if t, err := time.Parse(time.RFC3339, it.LastModifiedDateTime); err == nil {
				item.DeletedAt = t
			}
			item.OriginalPath = "/" + displayPathOf(it)
			out = append(out, item)
		}
		u = resp.NextLink
	}
	return out, nil
}

// RestoreTrash implements storage.TrashLister: POST
// /drives/{driveId}/items/{id}/restore with no body restores
// the item to its original location (Graph returns 200 with the
// restored item). restoredToRoot is decided up front: the
// trashed item's parentReference names its original parent, and
// a 404 on that parent means the original location is gone —
// the restore then carries parentReference {id: "root"} so the
// item lands in the drive root instead of failing. A transient
// parent lookup failure leaves restoredToRoot false and the
// restore runs without a parent override (Graph's own fallback
// then decides). Note the Graph docs say restore is currently
// only available for OneDrive Personal: a work/school account
// answers this call with an error, which the app layer reports
// in plain language. SharePoint never reaches the call at
// all (guard above).
func (p *Provider) RestoreTrash(ctx context.Context, ref string) (bool, error) {
	if p.kind == domain.ProviderSharePoint {
		return false, p.sharePointTrashUnsupported("从回收站恢复文件")
	}
	toRoot := false
	if it, err := p.getItem(ctx, "RestoreTrash", ref); err == nil && it.ParentReference != nil && it.ParentReference.ID != "" && it.ParentReference.ID != "root" {
		if _, err := p.getItem(ctx, "RestoreTrash", it.ParentReference.ID); err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.status == http.StatusNotFound {
				toRoot = true
			}
		}
	}
	id, err := p.getDriveID(ctx)
	if err != nil {
		return false, err
	}
	var arg any
	if toRoot {
		arg = map[string]any{"parentReference": map[string]any{"id": "root"}}
	}
	if err := p.doJSON(ctx, "RestoreTrash", http.MethodPost,
		p.apiBase+"/drives/"+url.PathEscape(id)+"/items/"+url.PathEscape(ref)+"/restore", arg, nil); err != nil {
		return false, p.trashUnsupported("从回收站恢复文件", err)
	}
	return toRoot, nil
}

// DeleteTrashForever implements storage.TrashLister: DELETE
// /drives/{driveId}/items/{id} on a recycle-bin item
// permanently deletes it (the same call Delete uses on a live
// item — the difference is only which item the ID points at).
// Irreversible; the app layer asks the user to confirm first.
func (p *Provider) DeleteTrashForever(ctx context.Context, ref string) error {
	if p.kind == domain.ProviderSharePoint {
		return p.sharePointTrashUnsupported("永久删除回收站里的文件")
	}
	id, err := p.getDriveID(ctx)
	if err != nil {
		return err
	}
	return p.trashUnsupported("永久删除回收站里的文件", p.doJSON(ctx, "DeleteTrashForever", http.MethodDelete,
		p.apiBase+"/drives/"+url.PathEscape(id)+"/items/"+url.PathEscape(ref), nil, nil))
}

// Search implements storage.Searcher via /me/drive/root/search.
// Display paths come from parentReference.path, so results are
// operable refs.
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	q := strings.ReplaceAll(query, "'", "''")
	u := p.drivePath() + "/root/search(q='" + url.QueryEscape(q) + "')" +
		"?$select=" + url.QueryEscape(itemFields) + "&$top=100"
	var out []domain.Node
	for u != "" {
		var resp struct {
			Value    []driveItem `json:"value"`
			NextLink string      `json:"@odata.nextLink"`
		}
		if err := p.doJSON(ctx, "Search", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		for _, it := range resp.Value {
			out = append(out, it.node(displayPathOf(it)))
			p.mu.Lock()
			p.idMap[cleanRef(displayPathOf(it))] = it.ID
			p.mu.Unlock()
		}
		u = resp.NextLink
	}
	return out, nil
}

// Delta implements storage.DeltaSource via /me/drive/root/delta.
// The cursor IS the @odata.deltaLink URL from the previous call:
// an empty cursor asks for token=latest (no history replay, just
// the current token). Deleted items carry the "deleted" facet and
// are marked Extra["removed"]="true".
// Delta drains all pages (continuous sync / incremental).
func (p *Provider) Delta(ctx context.Context, cursor string) ([]domain.Node, string, error) {
	var out []domain.Node
	for {
		changes, next, done, err := p.DeltaPage(ctx, cursor)
		if err != nil {
			return nil, "", err
		}
		out = append(out, changes...)
		cursor = next
		if done {
			return out, cursor, nil
		}
	}
}

// DeltaPage is one delta page (storage.DeltaPager): the
// intermediate cursor is the nextLink URL, persistable
// between pages.
func (p *Provider) DeltaPage(ctx context.Context, cursor string) ([]domain.Node, string, bool, error) {
	var u string
	if cursor == "" {
		u = p.drivePath() + "/root/delta?token=latest"
		var resp struct {
			DeltaLink string `json:"@odata.deltaLink"`
		}
		if err := p.doJSON(ctx, "Delta", http.MethodGet, u, nil, &resp); err != nil {
			return nil, "", false, err
		}
		if resp.DeltaLink == "" {
			return nil, "", false, p.wrap("Delta", fmt.Errorf("onedrive: delta returned no deltaLink"))
		}
		return nil, resp.DeltaLink, true, nil
	}
	u = cursor
	var out []domain.Node
	{
		var resp struct {
			Value     []driveItem `json:"value"`
			NextLink  string      `json:"@odata.nextLink"`
			DeltaLink string      `json:"@odata.deltaLink"`
		}
		if err := p.doJSON(ctx, "Delta", http.MethodGet, u, nil, &resp); err != nil {
			return nil, "", false, err
		}
		for _, it := range resp.Value {
			// The root item itself (no parent path, folder facet
			// with a "root" marker) is not a change to report.
			if it.Root != nil || (it.ParentReference == nil && it.Folder != nil && it.Name == "root") {
				continue
			}
			n := it.node(displayPathOf(it))
			// A live item with no parentReference cannot be
			// placed in the tree (displayPathOf degrades to the
			// bare name, which would silently mean "root").
			// Mark it so the incremental planner falls back to
			// a rescan instead of guessing (v0.72.73). Deleted
			// items need no path — consumers match by StableID.
			if it.ParentReference == nil && it.Deleted == nil {
				if n.Extra == nil {
					n.Extra = map[string]string{}
				}
				n.Extra["pathUnknown"] = "true"
				p.purgeIDMap(it.ID)
			} else if it.Deleted == nil {
				// Remote rename/move: drop the old cached
				// path (and descendants under it) before
				// recording the new one, or the old path
				// keeps resolving to this item
				// (2026-12-19 audit).
				p.purgeIDMap(it.ID)
				p.mu.Lock()
				p.idMap[cleanRef(displayPathOf(it))] = it.ID
				p.mu.Unlock()
			} else {
				p.purgeIDMap(it.ID)
			}
			out = append(out, n)
		}
		if resp.DeltaLink != "" {
			return out, resp.DeltaLink, true, nil
		}
		if resp.NextLink == "" {
			return nil, "", false, p.wrap("Delta", fmt.Errorf("onedrive: delta ended with neither nextLink nor deltaLink"))
		}
		return out, resp.NextLink, false, nil
	}
}

// Share implements storage.Sharer via createLink: a view-only
// anyone link (no sign-in required), returning link.webUrl.
// On SharePoint / work-school drives the tenant+site sharing
// policy decides whether an anonymous link may exist at all
// and whether it must expire; a refusal surfaces as the raw
// Graph error here and the app layer words it (policy, way
// out) in plain language. When the policy forces an expiry,
// Graph reports expirationDateTime on the returned
// permission — it is passed through so the UI never claims
// a link is permanent when the tenant will kill it.
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	var out struct {
		Link struct {
			WebURL string `json:"webUrl"`
		} `json:"link"`
		ExpirationDateTime string `json:"expirationDateTime"`
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) + "/createLink"
	if err := p.doJSON(ctx, "Share", http.MethodPost, u,
		map[string]any{"type": "view", "scope": "anonymous"}, &out); err != nil {
		return storage.ShareInfo{}, err
	}
	if out.Link.WebURL == "" {
		return storage.ShareInfo{}, p.wrap("Share", fmt.Errorf("onedrive: share link created but no webUrl returned"))
	}
	info := storage.ShareInfo{URL: out.Link.WebURL}
	if t, err := time.Parse(time.RFC3339, out.ExpirationDateTime); err == nil {
		info.ExpiresAt = t
	}
	return info, nil
}

// ImageDirectLink implements storage.ImageHoster (v0.72.19
// 图床试点): create the same anonymous view share as Share,
// then rewrite its webUrl into a direct-content form that
// serves the file bytes, so the URL embeds directly in
// <img>/Markdown. The rewrite depends on the account kind,
// which the share host gives away (v0.72.22):
//
//   - Personal (1drv.ms / onedrive.live.com): the legacy
//     OneDrive sharing API form,
//     https://api.onedrive.com/v1.0/shares/u!{base64url(webUrl)}/root/content
//     — that endpoint only knows consumer accounts.
//   - Work/school (…sharepoint.com): the same anyone-link
//     with download=1 appended, which makes SharePoint serve
//     the bytes instead of the preview page. Encoding a
//     SharePoint link into the consumer shares endpoint
//     resolves to nothing.
//
// Work/school tenants that forbid anonymous links fail inside
// Share; the app layer turns that into plain language. The
// download=1 rewrite is not a documented Graph surface, and
// a tenant Anyone-link expiry policy can kill the direct
// link later even when minting succeeded — both unverified
// against a real SharePoint tenant, so the provider notes
// say so instead of promising a permanent direct link.
func (p *Provider) ImageDirectLink(ctx context.Context, ref string) (storage.ImageHostLinks, error) {
	info, err := p.Share(ctx, ref)
	if err != nil {
		return storage.ImageHostLinks{}, err
	}
	return storage.ImageHostLinks{DirectURL: directContentURL(info.URL), ShareURL: info.URL}, nil
}

// directContentURL rewrites a share webUrl per the account
// kind above. An unparseable URL falls back to the consumer
// encoding (the pre-v0.72.22 behaviour).
func directContentURL(shareURL string) string {
	if u, err := url.Parse(shareURL); err == nil &&
		(u.Host == "sharepoint.com" || strings.HasSuffix(u.Host, ".sharepoint.com")) {
		q := u.Query()
		q.Set("download", "1")
		u.RawQuery = q.Encode()
		return u.String()
	}
	enc := base64.URLEncoding.EncodeToString([]byte(shareURL))
	enc = strings.TrimRight(enc, "=")
	return "https://api.onedrive.com/v1.0/shares/u!" + enc + "/root/content"
}

// RevokeShare implements storage.ShareRevoker: a share link IS a
// permission carrying a link facet, so it lists the item's
// permissions and deletes every one that has a link. Plain
// grants to named people (no link facet) are never touched, and
// no link permission at all is success, not an error.
//
// Scope is narrowed to the kind of link Share creates (a
// view-only anonymous link): an edit link, or a link scoped to
// the organisation, is left alone — deleting those would remove
// links the user made elsewhere for other purposes. A permission
// whose link carries no type/scope at all is deleted (Graph
// versions that omit them cannot be told apart from a link
// ZyDrive created).
//
// Inherited link permissions (granted on a parent folder or
// the site) cannot be deleted from the item — Graph
// documents delete-permission as direct grants only, and
// OneDrive for Business / SharePoint do not even return
// inheritedFrom to tell them apart. A refusal surfaces raw
// here; the app layer points at SharePoint's own
// "manage access" UI. Unverified against a real tenant.
func (p *Provider) RevokeShare(ctx context.Context, ref string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) + "/permissions"
	var list struct {
		Value []struct {
			ID   string `json:"id"`
			Link *struct {
				Type  string `json:"type,omitempty"`
				Scope string `json:"scope,omitempty"`
			} `json:"link,omitempty"`
		} `json:"value"`
	}
	if err := p.doJSON(ctx, "RevokeShare", http.MethodGet, u, nil, &list); err != nil {
		return err
	}
	for _, perm := range list.Value {
		if perm.Link == nil {
			continue
		}
		if perm.Link.Type != "" && perm.Link.Type != "view" {
			continue
		}
		if perm.Link.Scope != "" && perm.Link.Scope != "anonymous" {
			continue
		}
		if err := p.doJSON(ctx, "RevokeShare", http.MethodDelete,
			u+"/"+url.PathEscape(perm.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// Versions implements storage.Versioner via the versions
// collection; Restore posts restoreVersion for one version id.
// The collection pages with @odata.nextLink, which is followed
// until exhausted, so old versions past the first page are not
// silently dropped.
func (p *Provider) Versions(ctx context.Context, ref string) ([]domain.Node, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) + "/versions" +
		"?$select=" + url.QueryEscape("id,lastModifiedDateTime,size")
	var out []domain.Node
	for u != "" {
		var resp struct {
			Value []struct {
				ID                   string `json:"id"`
				LastModifiedDateTime string `json:"lastModifiedDateTime"`
				Size                 int64  `json:"size"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		if err := p.doJSON(ctx, "Versions", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		for _, v := range resp.Value {
			n := domain.Node{
				Ref:   strings.Trim(ref, "/"),
				Path:  "/" + strings.Trim(ref, "/"),
				Name:  path.Base(strings.Trim(ref, "/")),
				Size:  v.Size,
				Extra: map[string]string{"versionId": v.ID},
			}
			if t, err := time.Parse(time.RFC3339, v.LastModifiedDateTime); err == nil {
				n.ModTime = t
			}
			out = append(out, n)
		}
		u = resp.NextLink
	}
	if out == nil {
		out = []domain.Node{}
	}
	return out, nil
}

func (p *Provider) Restore(ctx context.Context, ref, versionID string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) +
		"/versions/" + url.PathEscape(versionID) + "/restoreVersion"
	if err := p.doJSON(ctx, "Restore", http.MethodPost, u, nil, nil); err != nil {
		return err
	}
	p.invalidate(ref)
	return nil
}

// Thumbnail implements storage.Thumber via the thumbnails
// collection: large first, then medium, then small.
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	return p.thumbnail(ctx, ref, 0)
}

// ThumbnailSized implements storage.ThumbnailSized. Graph's
// tiers are fixed — small 96px, medium 176px, large 800px
// (longest side) — with no arbitrary-size link, so the
// gallery tiers (320/640/960) all land on large: already the
// biggest link Graph mints, sharp through the 640 tier and
// slightly soft only on a 960-tier card. Smaller asks take
// the smallest tier that covers them.
func (p *Provider) ThumbnailSized(ctx context.Context, ref string, width int) (string, error) {
	return p.thumbnail(ctx, ref, width)
}

func (p *Provider) thumbnail(ctx context.Context, ref string, width int) (string, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	u := p.drivePath() + "/items/" + url.PathEscape(id) + "/thumbnails"
	var resp struct {
		Value []struct {
			Large struct {
				URL string `json:"url"`
			} `json:"large"`
			Medium struct {
				URL string `json:"url"`
			} `json:"medium"`
			Small struct {
				URL string `json:"url"`
			} `json:"small"`
		} `json:"value"`
	}
	if err := p.doJSON(ctx, "Thumbnail", http.MethodGet, u, nil, &resp); err != nil {
		return "", err
	}
	if len(resp.Value) == 0 {
		return "", p.wrap("Thumbnail", fmt.Errorf("onedrive: %s has no thumbnail", ref))
	}
	th := resp.Value[0]
	// Smallest tier covering the ask first, then the rest in
	// descending order — a missing tier never fails the card
	// while another tier exists. width<=0 (plain Thumber)
	// keeps the historical large-first behaviour.
	tiers := []string{th.Large.URL, th.Medium.URL, th.Small.URL}
	switch {
	case width > 0 && width <= 96:
		tiers = []string{th.Small.URL, th.Medium.URL, th.Large.URL}
	case width > 0 && width <= 176:
		tiers = []string{th.Medium.URL, th.Large.URL, th.Small.URL}
	}
	for _, u := range tiers {
		if u != "" {
			return u, nil
		}
	}
	return "", p.wrap("Thumbnail", fmt.Errorf("onedrive: %s has no thumbnail", ref))
}

// Quota implements storage.QuotaSource via GET {drive}
// ($select=id,quota; /me/drive for OneDrive, /drives/{id}
// for a SharePoint library — never the personal drive's
// numbers on a library): {"id": <drive id>, "quota": {"used":
// <bytes>, "total": <bytes>, "remaining": <bytes>}}. The id is
// cached for the drive-scoped trash endpoints
// (/drives/{id}/...) — the quota call already returns it, so
// trash never needs its own /me/drive round trip. A zero total
// is returned as -1: no total is invented.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	var resp struct {
		ID    string `json:"id"`
		Quota struct {
			Used  int64 `json:"used"`
			Total int64 `json:"total"`
		} `json:"quota"`
	}
	if err := p.doJSON(ctx, "Quota", http.MethodGet, p.drivePath()+"?$select=id,quota", nil, &resp); err != nil {
		return 0, 0, err
	}
	if resp.ID != "" {
		p.driveMu.Lock()
		p.driveID = resp.ID
		p.driveMu.Unlock()
	}
	total = resp.Quota.Total
	if total <= 0 {
		total = -1
	}
	return resp.Quota.Used, total, nil
}

// QuotaRemaining implements storage.RemainingQuotaSource from the
// same drive quota object: Graph reports remaining bytes and
// a state (normal/nearing/critical/exceeded) that used/total
// arithmetic cannot reproduce for pooled/tenant quotas — an
// exceeded state refuses writes (507 quotaLimitReached) while
// the personal numbers may still show room.
func (p *Provider) QuotaRemaining(ctx context.Context) (int64, string, error) {
	var resp struct {
		Quota struct {
			Remaining *int64 `json:"remaining"`
			State     string `json:"state"`
		} `json:"quota"`
	}
	if err := p.doJSON(ctx, "Quota", http.MethodGet, p.drivePath()+"?$select=id,quota", nil, &resp); err != nil {
		return -1, "", err
	}
	remaining := int64(-1)
	if resp.Quota.Remaining != nil {
		remaining = *resp.Quota.Remaining
	}
	return remaining, resp.Quota.State, nil
}

func mimeOf(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".mp4":
		return "video/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".md":
		return "text/plain"
	case ".zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

var (
	_ storage.Provider             = (*Provider)(nil)
	_ storage.Searcher             = (*Provider)(nil)
	_ storage.DeltaSource          = (*Provider)(nil)
	_ storage.Sharer               = (*Provider)(nil)
	_ storage.Versioner            = (*Provider)(nil)
	_ storage.Thumber              = (*Provider)(nil)
	_ storage.ThumbnailSized       = (*Provider)(nil)
	_ storage.QuotaSource          = (*Provider)(nil)
	_ storage.RemainingQuotaSource = (*Provider)(nil)
	_ storage.ResumableUploader    = (*Provider)(nil)
)
