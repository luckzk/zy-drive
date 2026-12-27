// SPDX-License-Identifier: MPL-2.0
// Package drive implements storage.Provider for Google Drive using
// the Drive API v3 over plain HTTP (no third-party SDK).
//
// Drive is ID-based: a file's identity is its file ID, names may repeat
// in different folders and a rename does not change the ID. This driver
// owns the path<->ID mapping: it resolves display paths by walking
// from the root folder ID (cfg.Extra["rootId"], default "root") with
// name queries, and keeps an in-memory path->ID cache per instance
// (one instance per Mount, so two Drive accounts never share IDs).
// The cache is a pure accelerator: every entry is re-derivable from
// the API, and it is invalidated on Mkdir/Rename/Delete/Upload.
//
// Special cases handled here, not in generic code:
//   - Google Docs/Sheets/Slides have no bytes of their own: OpenRead
//     exports them (docx/xlsx/pptx) via files.export.
//   - Delete moves to trash (files.update trashed=true); Caps
//     DeleteToTrash is true.
//   - Upload: multipart for small files, resumable session (32 MiB
//     chunks) for large or unknown-size files.
//   - Delta: changes.list with a startPageToken.
package drive

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"sort"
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
	defaultAPIBase    = "https://www.googleapis.com"
	defaultUploadBase = "https://www.googleapis.com"
	folderMime        = "application/vnd.google-apps.folder"
	// multipartLimit: files up to this size use one multipart call.
	// 5 MiB is Google Drive's multipart-upload ceiling: a single
	// multipart request may not exceed 5 MB, so anything larger
	// needs a resumable session. The boundary is inclusive
	// ("<="): a file of exactly 5 MiB takes the plain path, like
	// S3's and Drime's exactly-5 MiB files (see R8).
	multipartLimit = 5 << 20
	// chunkSize is the resumable-upload chunk (v0.72.72: 8→32 MiB).
	// Drive requires every chunk except the last to be a multiple
	// of 256 KiB; 32 MiB is. Larger chunks mean fewer PUT-and-wait
	// round trips per file — measured on s22871 (Drime→Drive,
	// 4-way concurrency) downloads were queueing behind uploads
	// at ~16 MB/s average. Memory: the seekable/resume path
	// streams each part (no whole-chunk buffer); the streaming
	// path buffers one chunk per concurrent file from a pool
	// (32 MiB × concurrency — 128 MiB at the default 4, 512 MiB
	// at the max 16, which is why the default stays 4).
	// Persisted resume sessions record PartSize, so sessions
	// created at 8 MiB fail validStoredSession after this change
	// and restart from zero — accepted, they are at most one
	// in-flight file each.
	chunkSize = 32 << 20
)

var exportMimes = map[string]string{
	"application/vnd.google-apps.document":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/vnd.google-apps.spreadsheet":  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.google-apps.presentation": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.google-apps.drawing":      "image/png",
}

// Provider is a Drive-backed storage.Provider. One instance per Mount.
type Provider struct {
	apiBase    string
	uploadBase string
	rootID     string
	tokens     *oauth.TokenSource
	client     *shttp.Client
	// downloadClient serves only the OpenRead body stream
	// (v0.47.0): same retry policy and 401-refresh hook as client,
	// but its HTTP client has no total timeout —
	// http.Client.Timeout covers the whole body read, so a file
	// that legitimately streams longer than the API client's 120s
	// died mid-body with "Client.Timeout ... while reading body"
	// (Drime lost 340-500 MB files that way in v0.46.0; Drive's
	// download ran on the same 120s client). Cancellation comes
	// from ctx.
	downloadClient *shttp.Client
	// uploadClient serves only resumable-session chunk PUTs
	// (v0.72.72): HTTP/1.1 on a cloned transport so concurrent
	// file uploads get parallel TCP connections instead of
	// multiplexing over one HTTP/2 connection (measured: 4
	// concurrent uploads shared a single TCP connection to
	// Google, capping throughput well under the link). No total
	// timeout, like downloadClient: a 32 MiB chunk on a slow
	// link legitimately outlives the API client's 120s.
	// Cancellation comes from ctx.
	uploadClient *shttp.Client
	mountID      string       // "" while the mount is unsaved; keys resume sessions
	store        upload.Store // nil = resume disabled (fresh session, no persistence)

	mu    sync.Mutex
	idMap map[string]string // display path ("/a/b") -> file ID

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

// StatByID implements storage.IDStatter (v0.32.0): fetch one file
// by its Drive file ID, with no path walk. The display path is
// rebuilt from the parent chain, so a rename on another computer
// shows up here with the new path instead of invalidating the
// row that keyed on this ID. A missing ID (404) or a trashed
// file is storage.ErrNotFound, like Stat's missing path —
// favorites / recents treat both as "原文件已不在".
func (p *Provider) StatByID(ctx context.Context, id string) (domain.Node, error) {
	f, err := p.getFileRaw(ctx, "StatByID", id)
	if err != nil {
		if strings.Contains(err.Error(), "404") {
			return domain.Node{}, p.wrap("StatByID", fmt.Errorf("drive: no such file: %s: %w", id, storage.ErrNotFound))
		}
		return domain.Node{}, err
	}
	if f.Trashed {
		return domain.Node{}, p.wrap("StatByID", fmt.Errorf("drive: file is in trash: %s: %w", id, storage.ErrNotFound))
	}
	path := "/" + f.Name
	if len(f.Parents) > 0 {
		parent, err := p.parentDisplayPath(ctx, f.Parents[0], map[string]string{})
		if err != nil {
			return domain.Node{}, err
		}
		if parent != "" && parent != "/" {
			path = parent + "/" + f.Name
		}
	}
	return f.node(path), nil
}

var _ storage.IDStatter = (*Provider)(nil)

// New builds a Drive provider. cfg.Token is the OAuth access token.
// cfg.Extra may carry refresh_token / client_id / client_secret /
// rootId (default "root"). cfg.Extra["api_base"] / ["upload_base"]
// override the API endpoints (tests and self-hosted/proxied
// deployments; normally empty).
func New(cfg storage.Config) (storage.Provider, error) {
	apiBase, uploadBase := defaultAPIBase, defaultUploadBase
	if v := cfg.Extra["api_base"]; v != "" {
		apiBase = v
	}
	if v := cfg.Extra["upload_base"]; v != "" {
		uploadBase = v
	}
	return newWithBases(cfg, apiBase, uploadBase)
}

func newWithBases(cfg storage.Config, apiBase, uploadBase string) (*Provider, error) {
	if cfg.Token == "" && cfg.Extra["refresh_token"] == "" {
		return nil, fmt.Errorf("drive: access token or refresh token is required")
	}
	var refresher oauth.Refresher
	if cfg.Extra["refresh_token"] != "" {
		tokenURL := cfg.Extra["token_url"]
		if tokenURL == "" {
			tokenURL = "https://oauth2.googleapis.com/token"
		}
		refresher = oauth.FormRefresherWithProxy(tokenURL,
			cfg.Extra["client_id"], cfg.Extra["client_secret"], cfg.Proxy)
	}
	ts := oauth.NewTokenSource(&oauth.Token{
		AccessToken:  cfg.Token,
		RefreshToken: cfg.Extra["refresh_token"],
	}, refresher)
	ts.SetOnRefreshed(cfg.OnTokenRefreshed) // WP-13 write-back
	p := &Provider{
		apiBase:     strings.TrimSuffix(apiBase, "/"),
		uploadBase:  strings.TrimSuffix(uploadBase, "/"),
		rootID:      cfg.Extra["rootId"],
		tokens:      ts,
		mountID:     cfg.MountID,
		store:       cfg.ResumeStore,
		idMap:       map[string]string{},
		resumeLocks: map[string]*sync.Mutex{},
	}
	if p.rootID == "" {
		p.rootID = "root"
	}
	p.client = shttp.NewWithProxy(nil, cfg.Proxy)
	// The Authorization header is attached by the transport on
	// EVERY attempt, not when the request is built: after a 401
	// the shared client refreshes the token once and replays the
	// request, and the replay must carry the NEW token — a header
	// baked in at build time would replay the stale one and 401
	// again (the OneDrive driver already calls this flaw out in
	// its own comment). Same pattern as the OneDrive / Drime /
	// Box drivers.
	p.client.HTTP = &http.Client{
		Timeout:   120 * time.Second,
		Transport: authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts},
	}
	// Refresh only when a refresher exists: without a stored
	// refresh token there is nothing to refresh with, and the
	// live 401 must reach the caller (so the app layer can map
	// it to "re-authorise") instead of a bogus "token refresh
	// failed: no refresher configured" masking it.
	if refresher != nil {
		p.client.OnAuthExpired = func(ctx context.Context) error {
			_, err := ts.Refresh(ctx)
			if err != nil && oauth.RefreshRejected(err) {
				// The stored grant is dead (invalid_grant and
				// friends): only a fresh login revives this
				// mount. The typed marker lets the app layer
				// flip it to "needs re-authorisation".
				return fmt.Errorf("%w: %w", storage.ErrSessionExpired, err)
			}
			return err
		}
	}
	// v0.47.0: the OpenRead body stream runs on downloadClient
	// (no total timeout); see the field comment. Same
	// per-attempt auth transport as the API client.
	p.downloadClient = shttp.NewWithProxy(nil, cfg.Proxy)
	p.downloadClient.HTTP.Timeout = 0
	p.downloadClient.HTTP.Transport = authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts}
	p.downloadClient.OnAuthExpired = p.client.OnAuthExpired
	// v0.72.72: chunk PUTs run on uploadClient (HTTP/1.1
	// multi-connection, no total timeout); see the field comment.
	p.uploadClient = shttp.NewWithProxy(nil, cfg.Proxy)
	p.uploadClient.HTTP.Timeout = 0
	p.uploadClient.HTTP.Transport = authTransport{base: uploadTransport(netproxy.TransportOrShared(cfg.Proxy)), tokens: ts}
	p.uploadClient.OnAuthExpired = p.client.OnAuthExpired
	return p, nil
}

// uploadTransport clones the proxy-aware base transport for bulk
// upload: HTTP/2 off (ForceAttemptHTTP2=false plus an empty
// TLSNextProto, so ALPN never negotiates h2) so each concurrent
// upload gets its own TCP connection, and per-host connection
// limits sized to the sync concurrency ceiling (16). Cloning
// preserves the base's Proxy func and DialContext, so per-mount
// and global proxy semantics are unchanged; the shared transport
// itself is never mutated. A non-*http.Transport base (never in
// production — netproxy always builds one) is returned as-is.
func uploadTransport(base http.RoundTripper) http.RoundTripper {
	ht, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	t := ht.Clone()
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	t.MaxConnsPerHost = 16
	t.MaxIdleConnsPerHost = 16
	return t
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

// Caps declares Drive capabilities.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy:  false, // Drive copy is files.copy, not same semantics
		SupportsVersions:        true,
		SupportsShare:           true,
		SupportsRevokeShare:     true,
		SupportsTrashList:       true, // v0.32.0, trash page: files.list q="trashed=true"
		SupportsSearch:          true,
		SupportsDelta:           true, // changes.list
		SupportsThumbnail:       true,
		SupportsResumableUpload: true, // v0.23.0: resumable sessions persist in upload_sessions (see resume.go); ResumeState/UploadResumable implement storage.ResumableUploader
		SupportsEncryption:      false,
		SupportsStorageClass:    false,
		SupportsPresignedURL:    false,
		SupportsFileProvider:    true, // v0.73.0, FP 第一版（紧随 OneDrive）
		// No real upload precondition: files.update has no
		// documented If-Match on headRevisionId, so FP upload
		// uses Stat+md5 comparison (plan §8.2, 真账号待验).
		SupportsConditionalWrite: false,
		SupportsPreserveModTime:  true, // v0.72.56: metadata modifiedTime on create/update/resumable-session; node() already reads modifiedTime as ModTime
		SupportsRecursiveList:    true, // v0.72.62: files.list global pagination + parent chain (ListRecursive)
		IDBased:                  true,
		MaxFileSize:              5 << 40, // 5 TB
		MinPartSize:              chunkSize,
		MaxPathLen:               0,
	}
}

// --- wire types ---

type driveFile struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	MimeType      string `json:"mimeType"`
	Size          int64  `json:"size,string,omitempty"`
	ModifiedTime  string `json:"modifiedTime"`
	CreatedTime   string `json:"createdTime"`
	Shared        bool   `json:"shared"`
	MD5Checksum   string `json:"md5Checksum"`
	Trashed       bool   `json:"trashed"`
	WebViewLink   string `json:"webViewLink"`
	ThumbnailLink string `json:"thumbnailLink"`
	// Parents is the list of parent folder IDs. Only ListTrash
	// asks for it (it is in fileFields for every call, so the
	// field is always populated when the API returns it): the
	// trash page rebuilds the original path from it.
	Parents []string `json:"parents,omitempty"`
	// HeadRevisionID is the current revision (v0.73.0):
	// Node.Version carries it for FP conflict comparison.
	HeadRevisionID string `json:"headRevisionId"`
	Version        string `json:"version"`
	// Media metadata (gallery duration badge + aspect ratio):
	// Drive reports these in the listing itself, no extra
	// call. durationMillis is a string-encoded int64.
	ImageMediaMetadata *struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"imageMediaMetadata,omitempty"`
	VideoMediaMetadata *struct {
		Width          int   `json:"width"`
		Height         int   `json:"height"`
		DurationMillis int64 `json:"durationMillis,string,omitempty"`
	} `json:"videoMediaMetadata,omitempty"`
}

func (f driveFile) node(displayPath string) domain.Node {
	n := domain.Node{
		Ref:      f.ID,
		StableID: f.ID,
		Path:     displayPath,
		Name:     f.Name,
		IsDir:    f.MimeType == folderMime,
		Size:     -1,
		Mime:     f.MimeType,
	}
	if !n.IsDir {
		n.Size = f.Size
		n.Hash = f.MD5Checksum
		if f.MD5Checksum != "" {
			n.HashKind = "md5"
		}
	}
	if t, err := time.Parse(time.RFC3339, f.ModifiedTime); err == nil {
		n.ModTime = t
	}
	if t, err := time.Parse(time.RFC3339, f.CreatedTime); err == nil {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	if f.Shared {
		n.Shared = true
	}
	// v0.72.10: webViewLink into Node.WebURL for the
	// "在 Google Drive 中打开" entry (was parsed but only
	// used as the share-link fallback).
	n.WebURL = f.WebViewLink
	if f.ThumbnailLink != "" {
		n.ThumbURL = f.ThumbnailLink
	}
	n.Version = f.HeadRevisionID
	if n.Version == "" {
		n.Version = f.Version
	}
	if f.ImageMediaMetadata != nil {
		n.Width = f.ImageMediaMetadata.Width
		n.Height = f.ImageMediaMetadata.Height
	}
	if f.VideoMediaMetadata != nil {
		n.Width = f.VideoMediaMetadata.Width
		n.Height = f.VideoMediaMetadata.Height
		if f.VideoMediaMetadata.DurationMillis > 0 {
			n.DurationSec = float64(f.VideoMediaMetadata.DurationMillis) / 1000
		}
	}
	// Native Google documents have no downloadable bytes
	// (v0.73.0 FP read-only materialisation): mark them so
	// the FP layer shows the export name and refuses saves.
	// Extra is a containment zone; only FP reads these keys.
	if strings.HasPrefix(f.MimeType, "application/vnd.google-apps.") &&
		f.MimeType != folderMime {
		if n.Extra == nil {
			n.Extra = map[string]string{}
		}
		n.Extra["nativeDoc"] = "true"
		if ext, ok := exportExts[f.MimeType]; ok {
			n.Extra["exportExt"] = ext
		}
	}
	return n
}

// exportExts maps native types to the extension of their
// export format (display name in Finder, plan §8.2).
var exportExts = map[string]string{
	"application/vnd.google-apps.document":     ".docx",
	"application/vnd.google-apps.spreadsheet":  ".xlsx",
	"application/vnd.google-apps.presentation": ".pptx",
	"application/vnd.google-apps.drawing":      ".png",
}

const fileFields = "id,name,mimeType,size,modifiedTime,createdTime,shared,md5Checksum,trashed,webViewLink,thumbnailLink,parents,headRevisionId,version,imageMediaMetadata(width,height),videoMediaMetadata(width,height,durationMillis)"

// --- request helpers ---

func (p *Provider) do(ctx context.Context, op string, req *http.Request) (*http.Response, error) {
	// The Authorization header is attached by authTransport on
	// every attempt (see newWithBases), not here: a header baked
	// in at build time would replay the stale token after a 401
	// refresh.
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, p.wrap(op, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, p.wrap(op, p.readError(resp))
	}
	return resp, nil
}

// doDownload is do for the OpenRead body stream (v0.47.0): same
// token attach and error mapping, but the request runs on
// downloadClient, whose HTTP client has no total timeout.
func (p *Provider) doDownload(ctx context.Context, op string, req *http.Request) (*http.Response, error) {
	resp, err := p.downloadClient.Do(ctx, req)
	if err != nil {
		return nil, p.wrap(op, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, p.wrap(op, p.readError(resp))
	}
	return resp, nil
}

func (p *Provider) getJSON(ctx context.Context, op, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return p.wrap(op, err)
	}
	resp, err := p.do(ctx, op, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return p.wrap(op, json.NewDecoder(resp.Body).Decode(out))
}

func (p *Provider) readError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &body)
	if body.Error.Message != "" {
		return fmt.Errorf("drive api %d: %s", resp.StatusCode, body.Error.Message)
	}
	return fmt.Errorf("drive api %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &storage.ProviderError{Op: op, Provider: "drive", Err: err}
}

// --- path <-> ID ---

func cleanRef(ref string) string { return "/" + strings.Trim(ref, "/") }

// resolve returns the file ID for a ref. "" and "/" resolve to
// the root folder ID.
func (p *Provider) resolve(ctx context.Context, ref string) (string, error) {
	id, _, err := p.resolveDisplay(ctx, ref)
	return id, err
}

// looksLikeDriveID reports whether s has the shape of a Drive
// file ID (long, [A-Za-z0-9_-] only), so resolve only spends a
// getFile probe on refs that could be IDs — an ordinary folder
// name with spaces, dots or CJK never probes. A long plain name
// can still pass the gate; the probe then 404s and resolution
// falls back to the name walk, so the cost is one request, never
// a wrong answer.
func looksLikeDriveID(s string) bool {
	if len(s) < 16 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// resolveDisplay resolves a ref to (file ID, display path).
//
// Two ref shapes reach here (v0.72.71): display paths
// ("/Aptest/sub", built by the sync engine joining names onto a
// root, and by older saved jobs) and ID-rooted refs — node()
// sets Ref=f.ID, so the picker hands back a bare Drive ID, and
// the sync engine joins child names onto it ("<ID>/sub").
// Before this, resolve only understood paths: an ID first
// segment was looked up as a folder NAME, never found, and
// opening any picked Drive folder failed with「找不到这个位置」
// (the v0.72.69 index-lag fallback was a secondary issue).
//
// Order: exact idMap path hit first; then a first segment that
// is a known ID (idMap value) or probes as one via getFile
// becomes the root and the remaining segments walk by name; a
// probe 404 falls back to the plain name walk, so a folder
// whose name merely looks like an ID still resolves by name.
// The display path is rebuilt alongside (idMap reverse hit, or
// the parent chain for a probed ID) so callers never surface
// "/<ID>/name" as a path, and every resolved display path is
// written back to idMap.
func (p *Provider) resolveDisplay(ctx context.Context, ref string) (string, string, error) {
	ref = cleanRef(ref)
	if ref == "/" {
		return p.rootID, "/", nil
	}
	p.mu.Lock()
	if id, ok := p.idMap[ref]; ok {
		p.mu.Unlock()
		return id, ref, nil
	}
	p.mu.Unlock()
	segments := strings.Split(strings.Trim(ref, "/"), "/")
	parent := p.rootID
	cur := ""
	rest := segments
	if first := segments[0]; first == p.rootID {
		// "root" alias (Stat hands it back as the root Ref):
		// the root folder itself, remaining segments by name.
		cur = ""
		rest = segments[1:]
	} else if display, known := p.displayPathForID(first); known {
		parent, cur, rest = first, display, segments[1:]
	} else if looksLikeDriveID(first) {
		f, err := p.getFile(ctx, "Stat", first)
		switch {
		case err == nil:
			display := "/" + f.Name
			if len(f.Parents) > 0 {
				parentPath, perr := p.parentDisplayPath(ctx, f.Parents[0], map[string]string{})
				if perr != nil {
					return "", "", perr
				}
				if parentPath != "" && parentPath != "/" {
					display = parentPath + "/" + f.Name
				}
			}
			p.mu.Lock()
			p.idMap[display] = f.ID
			p.mu.Unlock()
			parent, cur, rest = f.ID, display, segments[1:]
		case strings.Contains(err.Error(), "404"):
			// Not an ID after all: fall through to the name
			// walk below with all segments intact.
		default:
			return "", "", err
		}
	}
	for _, seg := range rest {
		cur += "/" + seg
		p.mu.Lock()
		if id, ok := p.idMap[cur]; ok {
			p.mu.Unlock()
			parent = id
			continue
		}
		p.mu.Unlock()
		id, err := p.findChild(ctx, parent, seg)
		if err != nil {
			return "", "", err
		}
		p.mu.Lock()
		p.idMap[cur] = id
		p.mu.Unlock()
		parent = id
	}
	if cur == "" {
		cur = "/"
	}
	return parent, cur, nil
}

// displayPathForID reverse-looks-up an ID in idMap. When several
// display paths point at the same ID (same folder reached via
// two parents), the shortest wins — deterministic, and the
// closest to the root.
func (p *Provider) displayPathForID(id string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	best := ""
	for display, mapped := range p.idMap {
		if mapped != id {
			continue
		}
		if best == "" || len(display) < len(best) || len(display) == len(best) && display < best {
			best = display
		}
	}
	return best, best != ""
}

// findChild finds one child of parentID by exact name.
//
// The name query rides Drive's search index, which is eventually
// consistent: a folder created moments ago (web UI, or before a
// restart emptied idMap) can be missing from `name = 'X'`
// results while a plain children listing already shows it —
// opening it then failed with「找不到这个位置」(v0.72.69). On a
// name-query miss, fall back to listing the parent's children
// and matching the name exactly. Only on a miss, so the common
// path stays one small query. When a file and a folder share
// the name, the folder wins: path resolution overwhelmingly
// navigates into folders, and a same-name file must not shadow
// the folder (the old pageSize=1 query took whichever came
// first).
func (p *Provider) findChild(ctx context.Context, parentID, name string) (string, error) {
	return p.findChildMode(ctx, parentID, name, false)
}

// findExistingFile is findChild for upload overwrite
// resolution: Drive allows a file and a folder with the
// same name in one parent, and the folder preference
// above would hand the upload the folder's ID to
// overwrite (2026-12-19 audit). Only a non-folder match
// counts; a same-name folder alone means create new.
func (p *Provider) findExistingFile(ctx context.Context, parentID, name string) (string, error) {
	return p.findChildMode(ctx, parentID, name, true)
}

func (p *Provider) findChildMode(ctx context.Context, parentID, name string, fileOnly bool) (string, error) {
	// Drive query literals escape backslash first, then the
	// quote (a legal Drive name may contain both).
	escaped := strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), "'", "\\'")
	q := fmt.Sprintf("name = '%s' and '%s' in parents and trashed = false",
		escaped, parentID)
	u := p.apiBase + "/drive/v3/files?q=" + url.QueryEscape(q) +
		"&fields=" + url.QueryEscape("files(id,mimeType)") + "&pageSize=10"
	var resp struct {
		Files []driveFile `json:"files"`
	}
	if err := p.getJSON(ctx, "Stat", u, &resp); err != nil {
		return "", err
	}
	if id := pickChildMode(resp.Files, name, false, fileOnly); id != "" {
		return id, nil
	}
	children, err := p.listChildren(ctx, parentID)
	if err != nil {
		return "", err
	}
	if id := pickChildMode(children, name, true, fileOnly); id != "" {
		return id, nil
	}
	return "", p.wrap("Stat", fmt.Errorf("drive: no such file or folder: %s: %w", name, storage.ErrNotFound))
}

// pickChildMode chooses among same-name candidates: exact
// name match (when checkName); folder mime first for path
// navigation, or files only for upload overwrite
// resolution. Returns "" when nothing matches.
func pickChildMode(files []driveFile, name string, checkName, fileOnly bool) string {
	first := ""
	for _, f := range files {
		if checkName && f.Name != name {
			continue
		}
		if f.MimeType == folderMime {
			if fileOnly {
				continue
			}
			return f.ID
		}
		if first == "" {
			first = f.ID
		}
	}
	return first
}

func (p *Provider) invalidate(paths ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range paths {
		ref = cleanRef(ref)
		for cached := range p.idMap {
			if cached == ref || strings.HasPrefix(cached, ref+"/") {
				delete(p.idMap, cached)
			}
		}
	}
}

// purgeIDMap drops every display-path mapping for one file
// ID. Rename/Delete/delta-removed know the ID but not
// necessarily the display path it was cached under (FP
// addresses items by bare ID), so path-prefix invalidation
// alone left stale mappings resolving to the moved/trashed
// file (2026-12-19 audit). A multi-parent file's other
// alias paths re-resolve by name walk on next use.
func (p *Provider) purgeIDMap(id string) []string {
	if id == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var old []string
	for display, mapped := range p.idMap {
		if mapped == id {
			old = append(old, display)
			delete(p.idMap, display)
		}
	}
	return old
}

// listChildren returns the direct children of a folder ID.
func (p *Provider) listChildren(ctx context.Context, parentID string) ([]driveFile, error) {
	q := fmt.Sprintf("'%s' in parents and trashed = false", parentID)
	var out []driveFile
	pageToken := ""
	for {
		u := p.apiBase + "/drive/v3/files?q=" + url.QueryEscape(q) +
			"&fields=" + url.QueryEscape("nextPageToken,files("+fileFields+")") +
			"&pageSize=100"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			NextPageToken string      `json:"nextPageToken"`
			Files         []driveFile `json:"files"`
		}
		if err := p.getJSON(ctx, "List", u, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Files...)
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

func (p *Provider) getFile(ctx context.Context, op, id string) (driveFile, error) {
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) +
		"?fields=" + url.QueryEscape(fileFields)
	var f driveFile
	if err := p.getJSON(ctx, op, u, &f); err != nil {
		return driveFile{}, err
	}
	if f.Trashed {
		// Trashed is not-found (mirrors StatByID): FP delete
		// of an already-trashed file is result-idempotent,
		// children of a trashed folder are 404, and a save
		// over a remotely trashed file takes the
		// conflict-copy branch — all keyed on ErrNotFound.
		// Without the wrap this surfaced as internal 500
		// (2026-12-19 audit).
		return driveFile{}, p.wrap(op, fmt.Errorf("drive: file is in trash: %s: %w", id, storage.ErrNotFound))
	}
	return f, nil
}

// getFileRaw is getFile without the trashed rejection: trash
// operations need to read trashed files (and their trashed
// parents) that getFile refuses. Callers check f.Trashed
// themselves.
func (p *Provider) getFileRaw(ctx context.Context, op, id string) (driveFile, error) {
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) +
		"?fields=" + url.QueryEscape(fileFields)
	var f driveFile
	if err := p.getJSON(ctx, op, u, &f); err != nil {
		return driveFile{}, err
	}
	return f, nil
}

// --- Provider ---

// List returns direct children of ref.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	id, base, err := p.resolveDisplay(ctx, ref)
	if err != nil {
		return nil, err
	}
	children, err := p.listChildren(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Node, 0, len(children))
	for _, f := range children {
		childPath := path.Join(base, f.Name)
		if base == "/" {
			childPath = "/" + f.Name
		}
		out = append(out, f.node(childPath))
		p.mu.Lock()
		p.idMap[childPath] = f.ID
		p.mu.Unlock()
	}
	return out, nil
}

// ListRecursive implements storage.RecursiveLister (v0.72.62):
// the whole subtree under ref from one global files.list
// pagination (q="trashed = false", pageSize=1000 — the API
// maximum) instead of one listChildren round-trip per folder.
// Paths are rebuilt by walking the parent chain down from the
// scan root over the in-memory children map, so a deep tree
// costs tens of pages, not thousands of folder listings.
//
// Trade-off, stated plainly: the global listing pages the
// WHOLE account even when ref is a small subfolder, so syncing
// a tiny folder of a huge Drive can be slower than the
// per-folder walk. The scan falls back to that walk on any
// error from here, but it cannot know the account size in
// advance; deep trees (the case this exists for) win by orders
// of magnitude.
//
// Safety: the result is treated by the scan as the complete
// tree, so anything that could make it silently partial is an
// error instead — a non-folder root, a parent cycle, or a
// direct child the per-folder listing can see but the global
// listing missed (a subtree outside the global listing's
// scope, e.g. a shared drive: files.list here keeps the same
// default corpus listChildren uses, so the two normally agree;
// when they do not, the scan must walk, not trust this).
func (p *Provider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.ListRecursivePaged(ctx, ref, nil)
}

// ListRecursivePaged is ListRecursive with the page hook
// called between files.list pages
// (storage.PagedRecursiveLister), so the sync scan can hold
// the listing at the pause gate mid-pagination instead of
// only before it starts.
func (p *Provider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	rootID, base, err := p.resolveDisplay(ctx, ref)
	if err != nil {
		return nil, err
	}
	// Canonicalise the root: resolve("/") returns the "root"
	// alias (or a configured rootId), but children name the
	// real folder ID in parents — the chain walk must start
	// from that ID or it finds nothing. getFile also rejects
	// a trashed root.
	rootFile, err := p.getFile(ctx, "ListRecursive", rootID)
	if err != nil {
		return nil, err
	}
	if rootFile.MimeType != folderMime {
		return nil, p.wrap("ListRecursive", fmt.Errorf("drive: %q is not a folder", ref))
	}
	rootID = rootFile.ID

	var all []driveFile
	pageToken := ""
	for {
		u := p.apiBase + "/drive/v3/files?q=" + url.QueryEscape("trashed = false") +
			"&fields=" + url.QueryEscape("nextPageToken,files("+fileFields+")") +
			"&pageSize=1000"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			NextPageToken string      `json:"nextPageToken"`
			Files         []driveFile `json:"files"`
		}
		if err := p.getJSON(ctx, "ListRecursive", u, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Files...)
		if resp.NextPageToken == "" {
			break
		}
		if page != nil {
			if err := page(ctx); err != nil {
				return nil, err
			}
		}
		pageToken = resp.NextPageToken
	}

	children := map[string][]driveFile{}
	for _, f := range all {
		if f.Trashed {
			continue // q already filters; never trust it alone
		}
		for _, parent := range f.Parents {
			children[parent] = append(children[parent], f)
		}
	}
	for parent := range children {
		kids := children[parent]
		sort.Slice(kids, func(i, j int) bool {
			if kids[i].Name != kids[j].Name {
				return kids[i].Name < kids[j].Name
			}
			return kids[i].ID < kids[j].ID
		})
		children[parent] = kids
	}

	// Cross-check the root's direct children against the
	// per-folder listing (one extra round-trip): if the
	// global listing missed any of them its scope does not
	// cover this subtree and the result would be a partial
	// tree presented as complete.
	direct, err := p.listChildren(ctx, rootID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, f := range children[rootID] {
		seen[f.ID] = true
	}
	for _, f := range direct {
		if !seen[f.ID] {
			return nil, p.wrap("ListRecursive", fmt.Errorf("drive: global listing missed child %q of %q; falling back to per-folder scan", f.Name, ref))
		}
	}

	var out []domain.Node
	var walkErr error
	var walk func(parentID, parentPath string, ancestors map[string]bool)
	walk = func(parentID, parentPath string, ancestors map[string]bool) {
		for _, f := range children[parentID] {
			if walkErr != nil {
				return
			}
			childPath := parentPath + "/" + f.Name
			if parentPath == "/" {
				childPath = "/" + f.Name
			}
			out = append(out, f.node(childPath))
			p.mu.Lock()
			p.idMap[childPath] = f.ID
			p.mu.Unlock()
			if f.MimeType == folderMime {
				if ancestors[f.ID] {
					walkErr = p.wrap("ListRecursive", fmt.Errorf("drive: folder cycle at %q", childPath))
					return
				}
				ancestors[f.ID] = true
				walk(f.ID, childPath, ancestors)
				delete(ancestors, f.ID)
			}
		}
	}
	walk(rootID, base, map[string]bool{rootID: true})
	if walkErr != nil {
		return nil, walkErr
	}
	return out, nil
}

var _ storage.RecursiveLister = (*Provider)(nil)
var _ storage.PagedRecursiveLister = (*Provider)(nil)

// Stat returns metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if strings.Trim(ref, "/") == "" {
		return domain.Node{Ref: p.rootID, Path: "/", IsDir: true, Size: -1, Mime: folderMime}, nil
	}
	id, display, err := p.resolveDisplay(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	f, err := p.getFile(ctx, "Stat", id)
	if err != nil {
		return domain.Node{}, err
	}
	return f.node(display), nil
}

// OpenRead streams a file. Google-native files are exported to the
// matching Office format (docx/xlsx/pptx/png). The body stream runs
// on downloadClient (no total timeout, v0.47.0) — see doDownload.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	f, err := p.getFile(ctx, "OpenRead", id)
	if err != nil {
		return nil, err
	}
	var u string
	if mime, ok := exportMimes[f.MimeType]; ok {
		u = p.apiBase + "/drive/v3/files/" + url.PathEscape(id) +
			"/export?mimeType=" + url.QueryEscape(mime)
	} else {
		u = p.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?alt=media"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	resp, err := p.doDownload(ctx, "OpenRead", req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// OpenReadRange implements storage.RangedReader: exactly
// [offset, offset+length) bytes of the file, via one alt=media
// GET with a Range header. The size comes from the getFile call
// OpenRead already makes, so the bounds check and the
// end-of-file clamp cost no extra round-trip. Google-native
// files are refused: they are served by /export, which has no
// stable byte range — the proxy falls back to the
// OpenRead+discard path for them. A 200 (server ignored Range)
// or a Content-Range that does not start at offset is an error,
// never a misaligned stream.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drive: invalid range offset=%d length=%d", offset, length))
	}
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	f, err := p.getFile(ctx, "OpenReadRange", id)
	if err != nil {
		return nil, err
	}
	if _, ok := exportMimes[f.MimeType]; ok {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drive: ranged read not supported for Google-native file %q", ref))
	}
	if offset >= f.Size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drive: range offset %d beyond file size %d", offset, f.Size))
	}
	if length > f.Size-offset {
		length = f.Size - offset
	}
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := p.doDownload(ctx, "OpenReadRange", req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drive: ranged download returned %s, want 206 Partial Content", resp.Status))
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

// Upload writes a file (create or overwrite by name in the
// parent), stamping the source mtime from the context
// (storage.WithUploadModTime, v0.72.56) as metadata
// modifiedTime: both the multipart and the resumable-session
// metadata carry it, and applyUploadModTime PATCHes the rare
// completion that did not (a session created before the mtime
// was known). No mtime in ctx = the pre-v0.72.56 requests,
// byte for byte.
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	node, err := p.upload(ctx, ref, r, size)
	if err != nil {
		return domain.Node{}, err
	}
	return p.applyUploadModTime(ctx, node)
}

func (p *Provider) upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	ref = cleanRef(ref)
	name := path.Base(ref)
	parentRef := path.Dir(ref)
	if parentRef == "." {
		parentRef = "/"
	}
	parentID, parentDisplay, err := p.resolveDisplay(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	// The ref may be ID-rooted ("<ID>/name" from a picked sync
	// root): cache and report the display path, never "/<ID>/name".
	displayRef := "/" + name
	if parentDisplay != "/" {
		displayRef = parentDisplay + "/" + name
	}
	// Overwrite when a file of the same name already exists.
	existingID, _ := p.findExistingFile(ctx, parentID, name)
	if size >= 0 && size <= multipartLimit {
		data, err := io.ReadAll(io.LimitReader(r, multipartLimit+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		f, err := p.uploadMultipart(ctx, parentID, name, existingID, data)
		if err != nil {
			return domain.Node{}, err
		}
		p.mu.Lock()
		p.idMap[displayRef] = f.ID
		p.mu.Unlock()
		return f.node(displayRef), nil
	}
	f, err := p.uploadResumable(ctx, parentID, name, existingID, r, size)
	if err != nil {
		return domain.Node{}, err
	}
	p.mu.Lock()
	p.idMap[displayRef] = f.ID
	p.mu.Unlock()
	return f.node(displayRef), nil
}

// uploadModTimeString formats the source mtime carried by ctx
// (storage.WithUploadModTime) for the wire: UTC, second
// precision (the sync compare tolerates a second). ok=false
// when no mtime was given — callers then send exactly the
// request they sent before v0.72.56.
func uploadModTimeString(ctx context.Context) (string, bool) {
	t, ok := storage.UploadModTime(ctx)
	if !ok {
		return "", false
	}
	return t.UTC().Truncate(time.Second).Format(time.RFC3339), true
}

// applyUploadModTime PATCHes metadata modifiedTime onto a
// just-uploaded file when the node does not already read the
// source mtime back (v0.72.56): a resumable session created
// before the mtime was known (resumed across the upgrade, or
// its completion response was lost and the file was read
// back). Fresh uploads carry modifiedTime in their metadata
// and skip this. A PATCH failure fails the upload: reporting
// success with the upload time stamped would make every
// later size+time comparison re-upload the file silently,
// where an error at least surfaces. node.Ref is the file ID
// in this driver.
func (p *Provider) applyUploadModTime(ctx context.Context, node domain.Node) (domain.Node, error) {
	t, ok := storage.UploadModTime(ctx)
	if !ok {
		return node, nil
	}
	want := t.UTC().Truncate(time.Second)
	if node.ModTime.UTC().Truncate(time.Second).Equal(want) {
		return node, nil
	}
	if node.Ref == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("drive: uploaded file has no id, cannot stamp the source modification time"))
	}
	meta, _ := json.Marshal(map[string]any{"modifiedTime": want.Format(time.RFC3339)})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		p.apiBase+"/drive/v3/files/"+url.PathEscape(node.Ref)+"?fields="+url.QueryEscape(fileFields),
		bytes.NewReader(meta))
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "Upload", req)
	if err != nil {
		return domain.Node{}, err
	}
	resp.Body.Close()
	node.ModTime = want
	return node, nil
}

func (p *Provider) uploadMultipart(ctx context.Context, parentID, name, existingID string, data []byte) (driveFile, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	meta := map[string]any{"name": name}
	if existingID == "" {
		meta["parents"] = []string{parentID}
	}
	// v0.72.56: modifiedTime is writable file metadata on
	// both create (POST) and update (PATCH) — the finished
	// file reads the source mtime back as ModTime.
	if mt, ok := uploadModTimeString(ctx); ok {
		meta["modifiedTime"] = mt
	}
	metaJSON, _ := json.Marshal(meta)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Type", "application/json; charset=UTF-8")
	part, err := mw.CreatePart(h)
	if err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	if _, err := part.Write(metaJSON); err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	h2 := make(textproto.MIMEHeader)
	h2.Set("Content-Type", mimeOf(name))
	part2, err := mw.CreatePart(h2)
	if err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	if _, err := part2.Write(data); err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	if err := mw.Close(); err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	var u string
	var method string
	if existingID == "" {
		u = p.uploadBase + "/upload/drive/v3/files?uploadType=multipart&fields=" + url.QueryEscape(fileFields)
		method = http.MethodPost
	} else {
		u = p.uploadBase + "/upload/drive/v3/files/" + url.PathEscape(existingID) +
			"?uploadType=multipart&fields=" + url.QueryEscape(fileFields)
		method = http.MethodPatch
	}
	req, err := http.NewRequestWithContext(ctx, method, u, &buf)
	if err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := p.do(ctx, "Upload", req)
	if err != nil {
		return driveFile{}, err
	}
	defer resp.Body.Close()
	var f driveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return driveFile{}, p.wrap("Upload", err)
	}
	return f, nil
}

// createResumableSession starts a resumable upload session and
// returns its session URI (the Location header). The URI carries
// its own authorization (upload_id): it is a secret-equivalent
// capability URL — callers store it in Session.RemoteID and must
// never log it or copy it into Session.Meta.
func (p *Provider) createResumableSession(ctx context.Context, parentID, name, existingID string, size int64) (string, error) {
	meta := map[string]any{"name": name}
	if existingID == "" {
		meta["parents"] = []string{parentID}
	}
	// v0.72.56: the session metadata is the file metadata the
	// completed upload lands with — modifiedTime here stamps
	// the source mtime on create and update alike.
	if mt, ok := uploadModTimeString(ctx); ok {
		meta["modifiedTime"] = mt
	}
	metaJSON, _ := json.Marshal(meta)
	var u string
	var method string
	if existingID == "" {
		u = p.uploadBase + "/upload/drive/v3/files?uploadType=resumable&fields=" + url.QueryEscape(fileFields)
		method = http.MethodPost
	} else {
		u = p.uploadBase + "/upload/drive/v3/files/" + url.PathEscape(existingID) +
			"?uploadType=resumable&fields=" + url.QueryEscape(fileFields)
		method = http.MethodPatch
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(metaJSON))
	if err != nil {
		return "", p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	if size >= 0 {
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	}
	req.Header.Set("X-Upload-Content-Type", mimeOf(name))
	resp, err := p.do(ctx, "Upload", req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	sessionURL := resp.Header.Get("Location")
	if sessionURL == "" {
		return "", p.wrap("Upload", fmt.Errorf("drive: resumable upload returned no session URL"))
	}
	if !strings.HasPrefix(sessionURL, "http") {
		// Some endpoints return a relative Location; resolve it
		// against the upload base (the mock server does this).
		if base, err := url.Parse(p.uploadBase + "/"); err == nil {
			if rel, err := url.Parse(sessionURL); err == nil {
				sessionURL = base.ResolveReference(rel).String()
			}
		}
	}
	return sessionURL, nil
}

func (p *Provider) uploadResumable(ctx context.Context, parentID, name, existingID string, r io.Reader, size int64) (driveFile, error) {
	sessionURL, err := p.createResumableSession(ctx, parentID, name, existingID, size)
	if err != nil {
		return driveFile{}, err
	}
	// PUT chunks until the reader is exhausted. The stream is
	// not seekable, so each chunk is buffered whole (the retry
	// replay needs the bytes again); buffers come from a pool
	// so back-to-back files reuse them instead of reallocating
	// 32 MiB per file (v0.72.72).
	var offset int64
	bufp := chunkBufPool.Get().(*[]byte)
	buf := *bufp
	defer chunkBufPool.Put(bufp)
	for {
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			chunk := buf[:n]
			last := readErr == io.EOF || readErr == io.ErrUnexpectedEOF || (size >= 0 && offset+int64(n) >= size)
			f, done, err := p.putChunk(ctx, sessionURL, offset, chunk, size, last)
			if err != nil {
				return driveFile{}, err
			}
			if done {
				return f, nil
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			if offset == 0 {
				// Empty file: one zero-length final chunk.
				f, done, err := p.putChunk(ctx, sessionURL, 0, []byte{}, size, true)
				if err != nil {
					return driveFile{}, err
				}
				if done {
					return f, nil
				}
			}
			return driveFile{}, p.wrap("Upload", fmt.Errorf("drive: resumable upload ended without completion"))
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			return driveFile{}, p.wrap("Upload", readErr)
		}
	}
}

// chunkBufPool recycles the streaming path's chunk buffers.
var chunkBufPool = sync.Pool{New: func() any { b := make([]byte, chunkSize); return &b }}

func (p *Provider) putChunk(ctx context.Context, sessionURL string, offset int64, chunk []byte, total int64, last bool) (driveFile, bool, error) {
	return p.putChunkReader(ctx, sessionURL, offset, int64(len(chunk)), total, last,
		func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(chunk)), nil })
}

// putChunkReader PUTs one chunk whose bytes come from open,
// called once per attempt (the shared client's retry replay
// goes through req.GetBody), so a seekable source streams the
// part from disk instead of buffering 32 MiB in memory.
func (p *Provider) putChunkReader(ctx context.Context, sessionURL string, offset, length, total int64, last bool, open func() (io.ReadCloser, error)) (driveFile, bool, error) {
	body, err := open()
	if err != nil {
		return driveFile{}, false, p.wrap("Upload", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, body)
	if err != nil {
		return driveFile{}, false, p.wrap("Upload", err)
	}
	req.ContentLength = length
	req.GetBody = open
	totalStr := "*"
	if total >= 0 {
		totalStr = strconv.FormatInt(total, 10)
	}
	if last && total < 0 {
		totalStr = strconv.FormatInt(offset+length, 10)
	}
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", offset, offset+length-1, totalStr))
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := p.sessionPUT(ctx, req)
	if err != nil {
		return driveFile{}, false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var f driveFile
		if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
			return driveFile{}, false, p.wrap("Upload", err)
		}
		return f, true, nil
	case 308:
		// Resume Incomplete: chunk accepted, more to come.
		// The Range header (which bytes the server holds) is
		// only needed by the resume path, which asks for it
		// explicitly with queryUploadStatus; here it is
		// discarded like before.
		_, _ = io.Copy(io.Discard, resp.Body)
		return driveFile{}, false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		// An auth failure is transient (token refresh, revoked
		// grant): the session itself may still be alive, so
		// never report it as session-gone — the persisted
		// session stays for the next attempt.
		return driveFile{}, false, p.wrap("Upload", p.readError(resp))
	case http.StatusNotFound, http.StatusGone:
		// Only 404/410 say the server no longer knows this
		// session: the caller (UploadResumable) deletes the
		// persisted row and rebuilds a fresh session. Every
		// other 4xx (429 rate limited, 400, 413, 422, ...) is
		// a transient failure — the session may still be
		// alive, so it is reported as a plain error and the
		// row stays for the next attempt.
		return driveFile{}, false, p.wrap("Upload", errUploadSessionGone)
	default:
		return driveFile{}, false, p.wrap("Upload", p.readError(resp))
	}
}

// Mkdir creates a folder.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	ref = cleanRef(ref)
	name := path.Base(ref)
	parentRef := path.Dir(ref)
	if parentRef == "." {
		parentRef = "/"
	}
	parentID, parentDisplay, err := p.resolveDisplay(ctx, parentRef)
	if err != nil {
		return err
	}
	displayRef := "/" + name
	if parentDisplay != "/" {
		displayRef = parentDisplay + "/" + name
	}
	if id, err := p.findChild(ctx, parentID, name); err == nil {
		// Already exists: idempotent mkdir.
		p.mu.Lock()
		p.idMap[displayRef] = id
		p.mu.Unlock()
		return nil
	}
	meta, _ := json.Marshal(map[string]any{
		"name": name, "mimeType": folderMime, "parents": []string{parentID},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		p.apiBase+"/drive/v3/files?fields="+url.QueryEscape(fileFields), bytes.NewReader(meta))
	if err != nil {
		return p.wrap("Mkdir", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "Mkdir", req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var f driveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return p.wrap("Mkdir", err)
	}
	p.mu.Lock()
	p.idMap[displayRef] = f.ID
	p.mu.Unlock()
	return nil
}

// Rename moves/renames within the same provider.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	src, dst = cleanRef(src), cleanRef(dst)
	id, err := p.resolve(ctx, src)
	if err != nil {
		return err
	}
	dstParentRef := path.Dir(dst)
	if dstParentRef == "." {
		dstParentRef = "/"
	}
	dstParentID, err := p.resolve(ctx, dstParentRef)
	if err != nil {
		return err
	}
	// The source parents come from the file itself, never
	// from the src ref's shape: FP addresses items by bare
	// file ID, whose "parent" path is always the root, so
	// deriving it sent no parent change on a folder->root
	// move (the file stayed in the folder) and
	// removeParents=root on a folder->folder move (the
	// file gained a second parent) — 2026-12-19 audit.
	file, err := p.getFile(ctx, "Rename", id)
	if err != nil {
		return err
	}
	if dstParentID == p.rootID {
		// Canonicalise the root alias: parents lists the
		// root folder's real ID, not "root".
		if root, rerr := p.getFile(ctx, "Rename", dstParentID); rerr == nil && root.ID != "" {
			dstParentID = root.ID
		}
	}
	var remove []string
	dstIsParent := false
	for _, parent := range file.Parents {
		if parent == dstParentID {
			dstIsParent = true
		} else {
			remove = append(remove, parent)
		}
	}
	meta, _ := json.Marshal(map[string]any{"name": path.Base(dst)})
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?fields=" + url.QueryEscape(fileFields)
	if !dstIsParent {
		u += "&addParents=" + url.QueryEscape(dstParentID)
	}
	if len(remove) > 0 {
		u += "&removeParents=" + url.QueryEscape(strings.Join(remove, ","))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(meta))
	if err != nil {
		return p.wrap("Rename", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "Rename", req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	p.invalidate(src, dst)
	p.purgeIDMap(id)
	return nil
}

// Delete moves a node to trash.
func (p *Provider) Delete(ctx context.Context, ref string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	meta, _ := json.Marshal(map[string]any{"trashed": true})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		p.apiBase+"/drive/v3/files/"+url.PathEscape(id), bytes.NewReader(meta))
	if err != nil {
		return p.wrap("Delete", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "Delete", req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	p.invalidate(ref)
	p.purgeIDMap(id)
	return nil
}

// --- optional interfaces ---

// ListTrash implements storage.TrashLister (v0.32.0, trash page):
// files.list q="trashed=true", paginated. Ref is the file ID —
// trash operations take IDs, never display paths: resolve()
// walks by name with trashed=false and cannot find a trashed
// file. DeletedAt is the file's last-modified time: Drive
// reports no separate trashed-at timestamp. OriginalPath is
// rebuilt from the first parent's chain (parentPath); "" when
// the parent is gone (the UI then restores to the root).
func (p *Provider) ListTrash(ctx context.Context) ([]storage.TrashItem, error) {
	var out []storage.TrashItem
	pageToken := ""
	parentCache := map[string]string{}
	for {
		u := p.apiBase + "/drive/v3/files?q=" + url.QueryEscape("trashed = true") +
			"&fields=" + url.QueryEscape("nextPageToken,files("+fileFields+")") +
			"&pageSize=100"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			NextPageToken string      `json:"nextPageToken"`
			Files         []driveFile `json:"files"`
		}
		if err := p.getJSON(ctx, "ListTrash", u, &resp); err != nil {
			return nil, err
		}
		for _, f := range resp.Files {
			it := storage.TrashItem{
				Ref:   f.ID,
				Name:  f.Name,
				IsDir: f.MimeType == folderMime,
				Size:  -1,
			}
			if !it.IsDir {
				it.Size = f.Size
			}
			if t, err := time.Parse(time.RFC3339, f.ModifiedTime); err == nil {
				it.DeletedAt = t
			}
			if len(f.Parents) > 0 {
				if parent, ok := parentCache[f.Parents[0]]; ok {
					it.OriginalPath = parent
				} else {
					parent, err := p.parentDisplayPath(ctx, f.Parents[0], parentCache)
					if err != nil {
						return nil, err
					}
					parentCache[f.Parents[0]] = parent
					it.OriginalPath = parent
				}
				if it.OriginalPath != "" {
					if it.OriginalPath == "/" {
						it.OriginalPath = "/" + f.Name
					} else {
						it.OriginalPath = it.OriginalPath + "/" + f.Name
					}
				}
			}
			out = append(out, it)
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

// parentDisplayPath rebuilds the display path of a folder ID by
// walking its parents up to the root ("/Photos"). It returns ""
// (nil error) when the parent is trashed or gone — the caller
// then treats the item as parentless and restores it to the
// root. cache memoises IDs already resolved in this call, so a
// trash listing with N items in one folder costs one walk, not N.
func (p *Provider) parentDisplayPath(ctx context.Context, id string, cache map[string]string) (string, error) {
	if id == "" || id == p.rootID {
		return "/", nil
	}
	if cached, ok := cache[id]; ok {
		return cached, nil
	}
	// Walk up, collecting names, then join. Depth is capped:
	// a parent cycle (or a path deeper than Drive allows) must
	// not loop forever.
	var names []string
	cur := id
	for depth := 0; depth < 64; depth++ {
		f, err := p.getFileRaw(ctx, "ListTrash", cur)
		if err != nil {
			// A 404 means the parent is gone (deleted forever
			// after its child was trashed); any other error is
			// real and fails the listing.
			if strings.Contains(err.Error(), "404") {
				return "", nil
			}
			return "", err
		}
		if f.Trashed {
			return "", nil
		}
		if f.ID == p.rootID {
			break
		}
		names = append([]string{f.Name}, names...)
		if len(f.Parents) == 0 {
			break
		}
		cur = f.Parents[0]
		if cur == p.rootID {
			break
		}
	}
	joined := "/" + strings.Join(names, "/")
	cache[id] = joined
	return joined, nil
}

// RestoreTrash implements storage.TrashLister: files.update
// trashed=false. When the original parent is gone (404) or
// itself trashed, the item is restored to the root instead
// (addParents/removeParents), per the trash page contract —
// never failed for a parent the user cannot bring back.
// restoredToRoot reports that fallback so the UI can say so.
func (p *Provider) RestoreTrash(ctx context.Context, ref string) (bool, error) {
	f, err := p.getFileRaw(ctx, "RestoreTrash", ref)
	if err != nil {
		return false, err
	}
	if !f.Trashed {
		return false, nil // already out of the trash: nothing to do.
	}
	restoreToRoot := false
	if len(f.Parents) > 0 && f.Parents[0] != p.rootID {
		parent, err := p.getFileRaw(ctx, "RestoreTrash", f.Parents[0])
		if err != nil {
			if strings.Contains(err.Error(), "404") {
				restoreToRoot = true
			} else {
				return false, err
			}
		} else if parent.Trashed {
			restoreToRoot = true
		}
	}
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(f.ID)
	if restoreToRoot {
		u += "?addParents=" + url.QueryEscape(p.rootID) +
			"&removeParents=" + url.QueryEscape(f.Parents[0])
	}
	meta, _ := json.Marshal(map[string]any{"trashed": false})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(meta))
	if err != nil {
		return false, p.wrap("RestoreTrash", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "RestoreTrash", req)
	if err != nil {
		return false, err
	}
	resp.Body.Close()
	return restoreToRoot, nil
}

// DeleteTrashForever implements storage.TrashLister: files.delete
// permanently deletes the item. Irreversible; the app layer asks
// the user to confirm first.
func (p *Provider) DeleteTrashForever(ctx context.Context, ref string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		p.apiBase+"/drive/v3/files/"+url.PathEscape(ref), nil)
	if err != nil {
		return p.wrap("DeleteTrashForever", err)
	}
	resp, err := p.do(ctx, "DeleteTrashForever", req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Search implements storage.Searcher via files.list name contains.
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	q := fmt.Sprintf("name contains '%s' and trashed = false", strings.ReplaceAll(query, "'", "\\'"))
	u := p.apiBase + "/drive/v3/files?q=" + url.QueryEscape(q) +
		"&fields=" + url.QueryEscape("files("+fileFields+")") + "&pageSize=100"
	var resp struct {
		Files []driveFile `json:"files"`
	}
	if err := p.getJSON(ctx, "Search", u, &resp); err != nil {
		return nil, err
	}
	out := make([]domain.Node, 0, len(resp.Files))
	for _, f := range resp.Files {
		out = append(out, f.node("/"+f.Name))
	}
	return out, nil
}

// Delta implements storage.DeltaSource via changes.list.
// Changed nodes carry their full display path (rebuilt from
// the parents chain, memoised per call) so the app layer can
// place them under a sync root without rescanning (v0.72.73
// 免重扫增量); before this they carried "/"+Name only, which
// is why the watcher could count changes but never plan from
// them. Removed/trashed changes carry Extra["removed"] and
// the fileId as StableID with an empty Path — a removed file
// has no place in the tree, and the consumer matches it
// against its baseline by ID. A live file whose parent chain
// is gone (parent trashed/deleted) is marked
// Extra["pathUnknown"] instead of being silently placed at
// the root: the consumer falls back to a rescan rather than
// guess where it lives.
// Delta drains all pages (continuous sync / incremental):
// a burst bigger than one page must not strand the rest
// behind a nextPageToken treated as the new cursor.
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

// DeltaPage is one changes page (storage.DeltaPager): the
// intermediate cursor is nextPageToken, persistable
// between pages.
func (p *Provider) DeltaPage(ctx context.Context, cursor string) ([]domain.Node, string, bool, error) {
	if cursor == "" {
		var start struct {
			StartPageToken string `json:"startPageToken"`
		}
		if err := p.getJSON(ctx, "Delta", p.apiBase+"/drive/v3/changes/startPageToken", &start); err != nil {
			return nil, "", false, err
		}
		cursor = start.StartPageToken
		// No history to replay from a fresh token.
		return nil, cursor, true, nil
	}
	var out []domain.Node
	parentCache := map[string]string{}
	{
		u := p.apiBase + "/drive/v3/changes?pageToken=" + url.QueryEscape(cursor) +
			"&fields=" + url.QueryEscape("nextPageToken,newStartPageToken,changes(fileId,removed,file("+fileFields+"))")
		var resp struct {
			NextPageToken     string `json:"nextPageToken"`
			NewStartPageToken string `json:"newStartPageToken"`
			Changes           []struct {
				FileID  string    `json:"fileId"`
				Removed bool      `json:"removed"`
				File    driveFile `json:"file"`
			} `json:"changes"`
		}
		if err := p.getJSON(ctx, "Delta", u, &resp); err != nil {
			return nil, "", false, err
		}
		for _, c := range resp.Changes {
			if c.Removed || c.File.Trashed {
				// Purge cached display paths for the gone
				// file, or a later path lookup resolves
				// through the stale mapping (2026-12-19
				// audit).
				p.purgeIDMap(c.FileID)
				n := c.File.node("")
				if n.StableID == "" {
					n.StableID = c.FileID
					n.Ref = c.FileID
				}
				if n.Extra == nil {
					n.Extra = map[string]string{}
				}
				n.Extra["removed"] = "true"
				out = append(out, n)
				continue
			}
			display := "/" + c.File.Name
			pathUnknown := false
			if len(c.File.Parents) > 0 {
				parent, err := p.parentDisplayPath(ctx, c.File.Parents[0], parentCache)
				if err != nil {
					return nil, "", false, err
				}
				switch {
				case parent == "":
					pathUnknown = true
				case parent != "/":
					display = parent + "/" + c.File.Name
				}
			}
			n := c.File.node(display)
			if pathUnknown {
				if n.Extra == nil {
					n.Extra = map[string]string{}
				}
				n.Extra["pathUnknown"] = "true"
				p.invalidate(p.purgeIDMap(c.File.ID)...)
			} else {
				// Remote rename/move: drop the old cached
				// display path and descendants under it
				// before recording the new one
				// (2026-12-19 audit).
				p.invalidate(p.purgeIDMap(c.File.ID)...)
				p.mu.Lock()
				p.idMap[display] = c.File.ID
				p.mu.Unlock()
			}
			out = append(out, n)
		}
		if resp.NewStartPageToken != "" {
			return out, resp.NewStartPageToken, true, nil
		}
		if resp.NextPageToken == "" {
			return out, cursor, true, nil
		}
		return out, resp.NextPageToken, false, nil
	}
}

// Share implements storage.Sharer: anyone-with-link read, then the
// file's webViewLink. Drive links have no expiry unless one is
// set, and ZyDrive never sets one, so ExpiresAt stays zero.
//
// Idempotent: Drive answers a duplicate anyone permission with an
// error, so Share first lists the file's permissions and reuses
// the existing link when an anyone permission is already there —
// sharing the same file twice must not create a second permission
// (and must not fail).
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	anyone, err := p.hasAnyonePermission(ctx, id)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	if !anyone {
		body, _ := json.Marshal(map[string]any{"type": "anyone", "role": "reader"})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			p.apiBase+"/drive/v3/files/"+url.PathEscape(id)+"/permissions", bytes.NewReader(body))
		if err != nil {
			return storage.ShareInfo{}, p.wrap("Share", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := p.do(ctx, "Share", req)
		if err != nil {
			return storage.ShareInfo{}, err
		}
		resp.Body.Close()
	}
	f, err := p.getFile(ctx, "Share", id)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	return storage.ShareInfo{URL: f.WebViewLink}, nil
}

// hasAnyonePermission reports whether the file already carries a
// type=anyone permission — i.e. it already has a public link.
func (p *Provider) hasAnyonePermission(ctx context.Context, id string) (bool, error) {
	perms, err := p.listPermissions(ctx, "Share", id)
	if err != nil {
		return false, err
	}
	for _, perm := range perms {
		if perm.Type == "anyone" {
			return true, nil
		}
	}
	return false, nil
}

// listPermissions returns the file's permissions (id + type only).
func (p *Provider) listPermissions(ctx context.Context, op, id string) ([]struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}, error) {
	var resp struct {
		Permissions []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"permissions"`
	}
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) +
		"/permissions?fields=" + url.QueryEscape("permissions(id,type)")
	if err := p.getJSON(ctx, op, u, &resp); err != nil {
		return nil, err
	}
	return resp.Permissions, nil
}

// RevokeShare implements storage.ShareRevoker: Drive has no
// "delete this link" call — a share link IS an "anyone"
// permission on the file — so it lists the file's permissions
// and deletes every type=anyone one. A file with no anyone
// permission has no link to revoke: that is success, not an
// error. Permissions shared with specific people (type=user /
// group / domain) are never touched.
func (p *Provider) RevokeShare(ctx context.Context, ref string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	perms, err := p.listPermissions(ctx, "RevokeShare", id)
	if err != nil {
		return err
	}
	for _, perm := range perms {
		if perm.Type != "anyone" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
			p.apiBase+"/drive/v3/files/"+url.PathEscape(id)+"/permissions/"+url.PathEscape(perm.ID), nil)
		if err != nil {
			return p.wrap("RevokeShare", err)
		}
		r, err := p.do(ctx, "RevokeShare", req)
		if err != nil {
			return err
		}
		r.Body.Close()
	}
	return nil
}

// Versions implements storage.Versioner via revisions.list.
// Every version node names the same file (Ref/Path/Name of the
// head) and carries the revision id in Extra["versionId"] —
// Restore needs exactly that id, and generic code never reads
// Extra (see provider-capabilities.md §三.6). Revisions come
// back oldest first; the list is returned in that order.
func (p *Provider) Versions(ctx context.Context, ref string) ([]domain.Node, error) {
	id, display, err := p.resolveDisplay(ctx, ref)
	if err != nil {
		return nil, err
	}
	var out []domain.Node
	pageToken := ""
	for {
		u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "/revisions" +
			"?fields=" + url.QueryEscape("nextPageToken,revisions(id,modifiedTime,size,md5Checksum)") +
			"&pageSize=100"
		if pageToken != "" {
			u += "&pageToken=" + url.QueryEscape(pageToken)
		}
		var resp struct {
			NextPageToken string `json:"nextPageToken"`
			Revisions     []struct {
				ID           string `json:"id"`
				ModifiedTime string `json:"modifiedTime"`
				Size         int64  `json:"size,string,omitempty"`
				MD5Checksum  string `json:"md5Checksum"`
			} `json:"revisions"`
		}
		if err := p.getJSON(ctx, "Versions", u, &resp); err != nil {
			return nil, err
		}
		for _, r := range resp.Revisions {
			n := domain.Node{
				Ref:   id,
				Path:  display,
				Name:  path.Base(display),
				Size:  r.Size,
				Extra: map[string]string{"versionId": r.ID},
			}
			if r.MD5Checksum != "" {
				n.Hash = r.MD5Checksum
				n.HashKind = "md5"
			}
			if t, err := time.Parse(time.RFC3339, r.ModifiedTime); err == nil {
				n.ModTime = t
			}
			out = append(out, n)
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	return out, nil
}

// Restore implements storage.Versioner for Drive. Drive API v3
// has NO server-side restore endpoint — the revisions resource
// only offers get/list/update/delete (verified against the v3
// reference: developers.google.com/drive/v3/reference, REST
// Resource v3.revisions). So restore downloads the revision
// (revisions.get alt=media) and re-uploads it over the same file,
// which creates a new head version; the old head stays in the
// revision history, so a restore is itself undoable by restoring
// the previous head. The download streams straight into the
// upload (resp.Body is the reader): a whole revision is never
// held in memory. Google-native files (Docs/Sheets/Slides)
// have no downloadable revision bytes — alt=media fails for
// them — so they are refused up front with a plain error the
// human-error mapper turns into a readable message, instead of
// failing mid-download.
func (p *Provider) Restore(ctx context.Context, ref, versionID string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	f, err := p.getFile(ctx, "Restore", id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(f.MimeType, "application/vnd.google-apps.") {
		return p.wrap("Restore", fmt.Errorf("drive: cannot restore a Google-native document %q (Docs/Sheets/Slides have no downloadable file bytes)", ref))
	}
	u := p.apiBase + "/drive/v3/files/" + url.PathEscape(id) +
		"/revisions/" + url.PathEscape(versionID) + "?alt=media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return p.wrap("Restore", err)
	}
	resp, err := p.do(ctx, "Restore", req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := p.Upload(ctx, ref, resp.Body, resp.ContentLength); err != nil {
		return err
	}
	return nil
}

// Thumbnail implements storage.Thumber via the file's thumbnailLink.
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	return p.thumbnail(ctx, ref, 0)
}

// ThumbnailSized implements storage.ThumbnailSized: the
// thumbnailLink's trailing =sNNN is the longest side in
// pixels (the API hands out =s220, far too small for a
// Retina card), so the gallery's tier rewrites it. The
// gallery service falls back to the plain link if a sized
// link ever fails to download, and never caches that
// fallback under the tier's key.
func (p *Provider) ThumbnailSized(ctx context.Context, ref string, width int) (string, error) {
	return p.thumbnail(ctx, ref, width)
}

func (p *Provider) thumbnail(ctx context.Context, ref string, width int) (string, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	f, err := p.getFile(ctx, "Thumbnail", id)
	if err != nil {
		return "", err
	}
	if f.ThumbnailLink == "" {
		return "", p.wrap("Thumbnail", fmt.Errorf("drive: no thumbnail for %s", ref))
	}
	if width <= 0 {
		return f.ThumbnailLink, nil
	}
	imgW, imgH := 0, 0
	if f.ImageMediaMetadata != nil {
		imgW, imgH = f.ImageMediaMetadata.Width, f.ImageMediaMetadata.Height
	} else if f.VideoMediaMetadata != nil {
		imgW, imgH = f.VideoMediaMetadata.Width, f.VideoMediaMetadata.Height
	}
	return driveThumbSizedURL(f.ThumbnailLink, width, imgW, imgH), nil
}

// driveThumbSizedURL rewrites a thumbnailLink's size to serve
// a card `width` px wide. =sNNN caps the LONGEST side, so a
// portrait photo needs side = width × h/w or its width lands
// short of the tier (capped at 2048 — beyond that the
// "thumbnail" is a second original). Links without a
// recognisable size suffix come back unchanged: guessing a
// suffix onto an unknown URL shape risks a broken image,
// and the plain link is still a valid thumbnail.
func driveThumbSizedURL(link string, width, imgW, imgH int) string {
	if width <= 0 || link == "" {
		return link
	}
	side := width
	if imgW > 0 && imgH > imgW {
		side = (width*imgH + imgW - 1) / imgW
	}
	if side > 2048 {
		side = 2048
	}
	// lh3 form: ...=s220 (optionally =s220-c style flags,
	// preserved). The suffix after the digits must be empty
	// or -flag groups only, so a query value that merely
	// contains "=s" is never mangled.
	if i := strings.LastIndex(link, "=s"); i >= 0 {
		rest := link[i+2:]
		j := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		if j > 0 && driveThumbFlagSuffix(rest[j:]) {
			return link[:i+2] + strconv.Itoa(side) + rest[j:]
		}
	}
	// drive.google.com/thumbnail form: ?id=…&sz=w220
	if i := strings.Index(link, "sz=w"); i >= 0 {
		rest := link[i+4:]
		j := 0
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		if j > 0 {
			return link[:i+4] + strconv.Itoa(side) + rest[j:]
		}
	}
	return link
}

// driveThumbFlagSuffix reports whether s is empty or a run of
// -flag groups (letters/digits), e.g. "-c" or "-no-k".
func driveThumbFlagSuffix(s string) bool {
	for s != "" {
		if s[0] != '-' || len(s) < 2 {
			return false
		}
		s = s[1:]
		j := 0
		for j < len(s) && (s[j] >= 'a' && s[j] <= 'z' ||
			s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
			j++
		}
		if j == 0 {
			return false
		}
		s = s[j:]
	}
	return true
}

// Quota implements storage.QuotaSource via QuotaDetail.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	d, err := p.QuotaDetail(ctx)
	return d.Used, d.Total, err
}

// QuotaDetail implements storage.DetailedQuotaSource via
// about.get (GET /drive/v3/about?fields=storageQuota,user).
// storageQuota fields are decimal strings in bytes:
// usageInDrive is this account's Drive usage; plain usage and
// limit are the whole organization's under pooled Workspace
// storage (personal accounts: the account's own totals). A
// custom-domain account is a Workspace account, so when its
// usage clearly exceeds usageInDrive the difference is the
// organization pool and OrgUsed reports it; personal
// (gmail.com) accounts and near-equal values report no
// OrgUsed, so the UI keeps the single used/total line. An
// empty limit means no cap is reported: Total is -1, never
// guessed.
func (p *Provider) QuotaDetail(ctx context.Context) (storage.QuotaDetail, error) {
	var resp struct {
		StorageQuota struct {
			Limit        string `json:"limit"`
			Usage        string `json:"usage"`
			UsageInDrive string `json:"usageInDrive"`
		} `json:"storageQuota"`
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	if err := p.getJSON(ctx, "Quota", p.apiBase+"/drive/v3/about?fields=storageQuota,user(emailAddress)", &resp); err != nil {
		return storage.QuotaDetail{}, err
	}
	parse := func(v string) (int64, error) {
		if v == "" {
			return 0, nil
		}
		return strconv.ParseInt(v, 10, 64)
	}
	usage, err := parse(resp.StorageQuota.Usage)
	if err != nil {
		return storage.QuotaDetail{}, p.wrap("Quota", fmt.Errorf("drive: bad storageQuota.usage %q", resp.StorageQuota.Usage))
	}
	used, err := parse(resp.StorageQuota.UsageInDrive)
	if err != nil {
		return storage.QuotaDetail{}, p.wrap("Quota", fmt.Errorf("drive: bad storageQuota.usageInDrive %q", resp.StorageQuota.UsageInDrive))
	}
	if resp.StorageQuota.UsageInDrive == "" {
		used = usage
	}
	d := storage.QuotaDetail{Used: used, Total: -1}
	if resp.StorageQuota.Limit != "" {
		total, err := strconv.ParseInt(resp.StorageQuota.Limit, 10, 64)
		if err != nil {
			return storage.QuotaDetail{}, p.wrap("Quota", fmt.Errorf("drive: bad storageQuota.limit %q", resp.StorageQuota.Limit))
		}
		d.Total = total
	}
	domain := ""
	if i := strings.LastIndex(resp.User.EmailAddress, "@"); i >= 0 {
		domain = strings.ToLower(resp.User.EmailAddress[i+1:])
	}
	workspace := domain != "" && domain != "gmail.com" && domain != "googlemail.com"
	// Near-equal (within 5% or 10 MB) means the pool is
	// effectively this account alone — no separate org line.
	if workspace && usage > used && usage-used > max(used/20, 10<<20) {
		d.OrgUsed = usage
	}
	return d, nil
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
	_ storage.Provider            = (*Provider)(nil)
	_ storage.ResumableUploader   = (*Provider)(nil)
	_ storage.DeltaSource         = (*Provider)(nil)
	_ storage.Searcher            = (*Provider)(nil)
	_ storage.Sharer              = (*Provider)(nil)
	_ storage.Thumber             = (*Provider)(nil)
	_ storage.ThumbnailSized      = (*Provider)(nil)
	_ storage.QuotaSource         = (*Provider)(nil)
	_ storage.DetailedQuotaSource = (*Provider)(nil)
	_ storage.Versioner           = (*Provider)(nil)
)
