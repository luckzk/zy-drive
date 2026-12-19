// SPDX-License-Identifier: MPL-2.0
// Package dropbox implements storage.Provider for Dropbox using the
// official Dropbox API v2 over plain HTTP (no third-party SDK).
//
// Endpoints (api.dropboxapi.com for RPC, content.dropboxapi.com for
// upload/download). Auth is Bearer + OAuth2 refresh via
// internal/storage/oauth (single-flight TokenSource, refresh once on
// 401 via the shared http client hook).
//   - List: files/list_folder + files/list_folder/continue (cursor).
//   - Upload: single call files/upload up to 150 MiB; above that (or
//     unknown size) upload_session/start + append_v2 + finish, 4 MiB
//     chunks (Caps.MinPartSize).
//   - Hash: content_hash (SHA-256 based); never compared with S3 ETags
//     across clouds.
//   - Paths are case-insensitive for identity but case-preserving for
//     display; refs are stored without a leading slash, "" is the root.
package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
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
	defaultAPIBase     = "https://api.dropboxapi.com"
	defaultContentBase = "https://content.dropboxapi.com"
	// singleUploadLimit is Dropbox's single-call upload limit (150 MiB).
	singleUploadLimit = 150 << 20
	chunkSize         = 4 << 20
)

// Provider is a Dropbox-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own token,
// its own TokenSource and its own http client, so two Dropbox accounts
// can never share state.
//
// ListShares implements storage.ShareLister (v0.26.0, share page).
var _ storage.ShareLister = (*Provider)(nil)

// OpenReadRange implements storage.RangedReader (Phase 3).
var _ storage.RangedReader = (*Provider)(nil)

type Provider struct {
	apiBase     string
	contentBase string
	tokens      *oauth.TokenSource
	client      *shttp.Client
	// downloadClient serves only the OpenRead body stream
	// (v0.47.0): same retry policy and 401-refresh hook as client,
	// but its HTTP client has no total timeout —
	// http.Client.Timeout covers the whole body read, so a file
	// that legitimately streams longer than the API client's 120s
	// died mid-body with "Client.Timeout ... while reading body"
	// (Drime lost 340-500 MB files that way in v0.46.0; Dropbox's
	// download ran on the same 120s client). Cancellation comes
	// from ctx.
	downloadClient *shttp.Client
	// notifyClient serves only list_folder/longpoll on
	// notify.dropboxapi.com: that endpoint is No Authentication
	// (the cursor is the capability) and Dropbox answers 400
	// when an Authorization header is present, so this client
	// must NOT carry authTransport. No total timeout either —
	// longpoll blocks up to its timeout arg (30–480s) plus up
	// to 90s of server jitter; ctx cancels.
	notifyClient *shttp.Client
	mountID      string       // "" while the mount is unsaved; keys resume sessions
	store        upload.Store // nil = resume disabled (fresh session, abort on failure)

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex
}

// New builds a Dropbox provider. cfg.Token is the OAuth access token
// (memory only). cfg.Extra may carry refresh_token / client_id /
// client_secret for refresh; without them an expired token is fatal
// and the user must re-authorise. cfg.Extra["api_base"] /
// ["content_base"] override the API endpoints (tests and
// self-hosted/proxied deployments; normally empty).
func New(cfg storage.Config) (storage.Provider, error) {
	apiBase, contentBase := defaultAPIBase, defaultContentBase
	if v := cfg.Extra["api_base"]; v != "" {
		apiBase = v
	}
	if v := cfg.Extra["content_base"]; v != "" {
		contentBase = v
	}
	return newWithBases(cfg, apiBase, contentBase)
}

func newWithBases(cfg storage.Config, apiBase, contentBase string) (*Provider, error) {
	if cfg.Token == "" && cfg.Extra["refresh_token"] == "" {
		return nil, fmt.Errorf("dropbox: access token or refresh token is required")
	}
	var refresher oauth.Refresher
	if cfg.Extra["refresh_token"] != "" {
		tokenURL := cfg.Extra["token_url"]
		if tokenURL == "" {
			tokenURL = "https://api.dropboxapi.com/oauth2/token"
		}
		refresher = oauth.FormRefresherWithProxy(tokenURL,
			cfg.Extra["client_id"], cfg.Extra["client_secret"], cfg.Proxy)
	}
	ts := oauth.NewTokenSource(&oauth.Token{
		AccessToken:  cfg.Token,
		RefreshToken: cfg.Extra["refresh_token"],
	}, refresher)
	ts.SetOnRefreshed(cfg.OnTokenRefreshed) // WP-13 write-back
	p := &Provider{apiBase: strings.TrimSuffix(apiBase, "/"), contentBase: strings.TrimSuffix(contentBase, "/"), tokens: ts,
		mountID: cfg.MountID, store: cfg.ResumeStore, resumeLocks: map[string]*sync.Mutex{}}
	// The Authorization header is attached by the transport on
	// EVERY attempt, not when the request is built: after a 401
	// the shared client refreshes the token once and replays the
	// request, and the replay must carry the NEW token — a header
	// baked in at build time would replay the stale one and 401
	// again (2026-12-04: Quota 401d on every poll even though
	// the refresh itself succeeded). Same pattern as the
	// OneDrive / Drime / Box drivers.
	p.client = shttp.NewWithProxy(nil, cfg.Proxy)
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
	// Longpoll client: proxy-aware transport WITHOUT auth (see
	// the notifyClient field comment); no OnAuthExpired hook —
	// there is no token to refresh on this endpoint.
	p.notifyClient = shttp.NewWithProxy(nil, cfg.Proxy)
	p.notifyClient.HTTP.Timeout = 0
	p.notifyClient.HTTP.Transport = netproxy.TransportOrShared(cfg.Proxy)
	return p, nil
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

// Caps declares Dropbox capabilities.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy:   true,
		SupportsVersions:         true,
		SupportsShare:            true,
		SupportsRevokeShare:      true,
		SupportsShareList:        true, // v0.26.0, share page
		SupportsSearch:           true,
		SupportsDelta:            true, // list_folder cursor + longpoll
		SupportsThumbnail:        true,
		SupportsResumableUpload:  true, // v0.23.0, persisted cross-restart resume (see resume.go)
		SupportsEncryption:       false,
		SupportsStorageClass:     false,
		SupportsPresignedURL:     false,   // Dropbox uses temporary links instead
		SupportsMount:            true,    // v0.19.0, FUSE P0
		SupportsFileProvider:     true,    // v0.73.0 P1: Finder 挂载第三家（list_folder cursor + longpoll 变更、rev 条件写）
		SupportsConditionalWrite: true,    // v0.73.0 P1: WriteMode.update{rev} + autorename:false + strict_conflict:true，rev 不符报错不覆盖
		SupportsPreserveModTime:  true,    // v0.72.56: client_modified on upload / session-finish commit; node() reads it back as ModTime
		SupportsRecursiveList:    true,    // v0.72.62: list_folder recursive=true (ListRecursive)
		IDBased:                  false,   // path-based
		MaxFileSize:              2 << 40, // 2 TiB per upload session: Dropbox raised the API session limit from 350 GiB to 2 TiB (staff announcement 2025-12-22); the API spec docstrings still say 350 GB, the 2 TiB figure is the newer word
		MinPartSize:              chunkSize,
		MaxPathLen:               0, // no documented hard limit
		// Only "/" and "\" are always disallowed in Dropbox
		// names (help.dropbox.com naming rules); the rest of
		// the Windows set is merely not recommended and the
		// API accepts it, so it is not rejected here. "/"
		// and ":" are rejected by fileops.ValidateName for
		// every drive; without "\" here a Finder name like
		// `a\b.txt` reached the API and failed as a retryable
		// internal error instead of a clear invalid_name.
		IllegalChars: `\`,
	}
}

// --- wire types ---

type dbxEntry struct {
	Tag            string `json:".tag"`
	Name           string `json:"name"`
	PathDisplay    string `json:"path_display"`
	PathLower      string `json:"path_lower"`
	ID             string `json:"id"`
	Rev            string `json:"rev"`
	Size           int64  `json:"size"`
	ClientModified string `json:"client_modified"`
	ServerModified string `json:"server_modified"`
	ContentHash    string `json:"content_hash"`
	// IsDownloadable is a pointer: folder entries omit it, and
	// "absent" must not read as "not downloadable".
	IsDownloadable *bool `json:"is_downloadable"`

	// SharingInfo is present when the entry is shared (directly,
	// or via a parent shared folder). Presence marks Shared;
	// ReadOnly refines it (v0.72.10).
	SharingInfo *struct {
		ReadOnly             bool   `json:"read_only"`
		ParentSharedFolderID string `json:"parent_shared_folder_id"`
	} `json:"sharing_info,omitempty"`
}

func (e dbxEntry) node() domain.Node {
	ref := strings.Trim(e.PathDisplay, "/")
	n := domain.Node{
		Ref:   ref,
		Path:  "/" + ref,
		Name:  e.Name,
		IsDir: e.Tag == "folder",
		Size:  -1,
		Mime:  mimeOf(e.Name),
		Extra: map[string]string{},
	}
	if e.Tag == "file" {
		n.Size = e.Size
		n.Hash = e.ContentHash
		n.HashKind = "content_hash"
		// Version is the rev: the optimistic-concurrency token
		// UploadConditional sends back as WriteMode.update
		// (File Provider conflict rule, v0.73.0 P1).
		n.Version = e.Rev
	}
	if e.ID != "" {
		n.Extra["dropboxId"] = e.ID
		n.StableID = e.ID
	}
	// Deleted entries (list_folder with include_deleted, the
	// Delta feed) carry the same removed marker Drive/OneDrive
	// set, so change consumers need one spelling (v0.72.73).
	if e.Tag == "deleted" {
		n.Extra["removed"] = "true"
	}
	// ModTime prefers client_modified (v0.72.56): that is the
	// source file's mtime — the value this driver now stamps
	// on upload (storage.WithUploadModTime) and the Dropbox
	// desktop client stamps on sync — so it is the time a
	// size+time comparison against another mount must see.
	// server_modified (when Dropbox last stored a change,
	// i.e. upload time for a fresh upload) is only the
	// fallback for entries carrying no client time.
	for _, f := range []string{e.ClientModified, e.ServerModified} {
		if t, err := time.Parse(time.RFC3339, f); err == nil {
			n.ModTime = t
			break
		}
	}
	// CreatedAt is deliberately NOT set from client_modified:
	// that is the client's own mtime, not a creation time, and
	// labelling it "创建时间" in the UI would be dishonest.
	// Dropbox reports no creation time, so CreatedAt stays
	// empty — "unknown", never invented. ModTime above
	// already carries the source modification time.
	if e.SharingInfo != nil {
		n.Shared = true
		// v0.72.10: read_only refines the share badge — a
		// folder shared to this account without edit rights.
		n.SharedReadOnly = e.SharingInfo.ReadOnly
	}
	// v0.72.10: is_downloadable=false (view-only shared
	// files) into Node.NotDownloadable so the UI can badge
	// it and disable download before it fails server-side.
	if e.Tag == "file" && e.IsDownloadable != nil && !*e.IsDownloadable {
		n.NotDownloadable = true
	}
	if ref == "" {
		n.Path = "/"
		n.Name = ""
	}
	return n
}

type listResp struct {
	Entries []dbxEntry `json:"entries"`
	Cursor  string     `json:"cursor"`
	HasMore bool       `json:"has_more"`
}

// --- request helpers ---

// rpc calls an api.dropboxapi.com JSON endpoint and decodes resp into out.
func (p *Provider) rpc(ctx context.Context, op, endpoint string, arg any, out any) error {
	var buf bytes.Buffer
	if arg != nil {
		if err := json.NewEncoder(&buf).Encode(arg); err != nil {
			return p.wrap(op, err)
		}
	} else {
		// Void input (only Quota calls rpc with a nil arg):
		// Dropbox's documented form is a literal JSON `null`
		// body, not an empty body — every SDK sends `null`
		// for get_space_usage / get_current_account.
		buf.WriteString("null")
	}
	// The Authorization header is attached by authTransport on
	// every attempt (see newWithBases), not here: a header baked
	// in at build time would replay the stale token after a 401
	// refresh.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiBase+endpoint, &buf)
	if err != nil {
		return p.wrap(op, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return p.wrap(op, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p.wrap(op, p.readError(resp))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return p.wrap(op, err)
		}
	}
	return nil
}

// contentArg builds a content-endpoint request with a Dropbox-API-Arg header.
// The Authorization header is attached by authTransport on every
// attempt (see newWithBases), not here.
func (p *Provider) contentReq(ctx context.Context, method, endpoint string, arg any, body io.Reader) (*http.Request, error) {
	argJSON, err := json.Marshal(arg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, p.contentBase+endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Dropbox-API-Arg", string(argJSON))
	return req, nil
}

// apiError is a Dropbox API error with its structured body kept:
// the top-level ".tag" (and, for finish's lookup_failed wrapper,
// the inner tag) plus correct_offset when the server reports one.
// Error() keeps the historical "dropbox api %d: %s" text, so
// existing string checks (e.g. Share's shared_link_already_exists)
// keep working; resume code reads the fields with errors.As
// (ProviderError unwraps, so the chain survives p.wrap).
type apiError struct {
	status           int
	summary          string
	tag              string // top-level ".tag" of the error object
	nestedTag        string // ".tag" inside lookup_failed, if any
	correctOffset    int64
	hasCorrectOffset bool
}

func (e *apiError) Error() string {
	return fmt.Sprintf("dropbox api %d: %s", e.status, e.summary)
}

func (p *Provider) readError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		ErrorSummary string          `json:"error_summary"`
		Error        json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(data, &body)
	ae := &apiError{status: resp.StatusCode, summary: body.ErrorSummary}
	if ae.summary == "" {
		ae.summary = strings.TrimSpace(string(data))
	}
	// The error object is a tagged union. append_v2 reports
	// incorrect_offset flat ({".tag": "incorrect_offset",
	// "correct_offset": N}); finish wraps the same union in
	// lookup_failed ({".tag": "lookup_failed", "lookup_failed":
	// {".tag": "incorrect_offset", "correct_offset": N}}).
	// Anything unparseable (a string error, a shape from another
	// endpoint) leaves the tags empty: the summary text is still
	// there, only the structured resume handling opts out.
	var tagged struct {
		Tag           string `json:".tag"`
		CorrectOffset *int64 `json:"correct_offset,omitempty"`
		LookupFailed  *struct {
			Tag           string `json:".tag"`
			CorrectOffset *int64 `json:"correct_offset,omitempty"`
		} `json:"lookup_failed,omitempty"`
	}
	if len(body.Error) > 0 {
		if err := json.Unmarshal(body.Error, &tagged); err == nil {
			ae.tag = tagged.Tag
			if tagged.CorrectOffset != nil {
				ae.correctOffset, ae.hasCorrectOffset = *tagged.CorrectOffset, true
			}
			if tagged.LookupFailed != nil {
				ae.nestedTag = tagged.LookupFailed.Tag
				if tagged.LookupFailed.CorrectOffset != nil {
					ae.correctOffset, ae.hasCorrectOffset = *tagged.LookupFailed.CorrectOffset, true
				}
			}
		}
	}
	return ae
}

// normRef converts a user ref to a Dropbox path: "" (root) or "/a/b".
func normRef(ref string) string {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return ""
	}
	return "/" + ref
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &storage.ProviderError{Op: op, Provider: "dropbox", Err: err}
}

// --- Provider ---

// List returns direct children of ref. Pagination is consumed inside.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.listFolder(ctx, "List", ref, false, nil)
}

// ListRecursive implements storage.RecursiveLister (v0.72.62):
// list_folder with recursive=true returns the whole subtree
// under ref (folders and files, each with its full
// path_display) in cursor pages of up to 2000 — a deep tree
// costs tens of pages instead of one round-trip per folder.
// A file ref errors (path/not_folder) and the scan falls back
// to the per-folder walk, exactly as the interface promises.
func (p *Provider) ListRecursive(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.ListRecursivePaged(ctx, ref, nil)
}

// ListRecursivePaged is ListRecursive with the page hook
// called between cursor pages (storage.PagedRecursiveLister),
// so the sync scan can hold the listing at the pause gate
// mid-pagination instead of only before it starts.
func (p *Provider) ListRecursivePaged(ctx context.Context, ref string, page func(ctx context.Context) error) ([]domain.Node, error) {
	return p.listFolder(ctx, "ListRecursive", ref, true, page)
}

var _ storage.RecursiveLister = (*Provider)(nil)
var _ storage.PagedRecursiveLister = (*Provider)(nil)

// listFolder is List / ListRecursive's shared pagination:
// list_folder then list_folder/continue until has_more is
// false. limit=2000 is the API maximum page size; without it
// Dropbox pages at its own smaller default and a deep tree
// pays more round-trips than it has to. page, when set, runs
// between pages; its error aborts the listing unwrapped.
func (p *Provider) listFolder(ctx context.Context, op, ref string, recursive bool, page func(ctx context.Context) error) ([]domain.Node, error) {
	var out []domain.Node
	var resp listResp
	if err := p.rpc(ctx, op, "/2/files/list_folder",
		map[string]any{"path": normRef(ref), "recursive": recursive, "include_deleted": false, "limit": 2000}, &resp); err != nil {
		return nil, err
	}
	for {
		for _, e := range resp.Entries {
			if e.Tag == "deleted" {
				continue // include_deleted=false already; never trust it alone
			}
			out = append(out, e.node())
		}
		if !resp.HasMore {
			break
		}
		if page != nil {
			if err := page(ctx); err != nil {
				return nil, err
			}
		}
		var next listResp
		if err := p.rpc(ctx, op, "/2/files/list_folder/continue",
			map[string]any{"cursor": resp.Cursor}, &next); err != nil {
			return nil, err
		}
		resp = next
	}
	return out, nil
}

// Stat returns metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if strings.Trim(ref, "/") == "" {
		return domain.Node{Ref: "", Path: "/", IsDir: true, Size: -1}, nil
	}
	var e dbxEntry
	if err := p.rpc(ctx, "Stat", "/2/files/get_metadata",
		map[string]any{"path": normRef(ref)}, &e); err != nil {
		// get_metadata on a missing path answers 409 with
		// error_summary "path/not_found/": a provable absence,
		// not an ambiguous failure.
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusConflict && ae.tag == "path" && strings.Contains(ae.summary, "not_found") {
			return domain.Node{}, p.wrap("Stat", fmt.Errorf("dropbox: no such file or folder: %s: %w", ref, storage.ErrNotFound))
		}
		return domain.Node{}, err
	}
	return e.node(), nil
}

// OpenRead streams a file for download. The body stream runs on
// downloadClient (no total timeout, v0.47.0) — the API client's
// 120s total timeout used to cover the whole body read, so a large
// file died mid-body. Cancellation comes from ctx.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/download",
		map[string]any{"path": normRef(ref)}, nil)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	resp, err := p.downloadClient.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, p.wrap("OpenRead", p.readError(resp))
	}
	return resp.Body, nil
}

// OpenReadRange implements storage.RangedReader: exactly
// [offset, offset+length) bytes of the file, via one POST
// /2/files/download with a Range header (content-download
// endpoints support single-range requests: 206 + Content-Range,
// 416 for an unsatisfiable range). The size comes from a
// get_metadata call first, so the bounds check and the
// end-of-file clamp are exact. A 200 (server ignored Range) or
// a Content-Range that does not start at offset is an error,
// never a misaligned stream.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("dropbox: invalid range offset=%d length=%d", offset, length))
	}
	var e dbxEntry
	if err := p.rpc(ctx, "OpenReadRange", "/2/files/get_metadata",
		map[string]any{"path": normRef(ref)}, &e); err != nil {
		return nil, err
	}
	if e.Tag != "file" {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("dropbox: %s is not a file", ref))
	}
	if offset >= e.Size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("dropbox: range offset %d beyond file size %d", offset, e.Size))
	}
	if length > e.Size-offset {
		length = e.Size - offset
	}
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/download",
		map[string]any{"path": normRef(ref)}, nil)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := p.downloadClient.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	if resp.StatusCode == http.StatusOK {
		// The server ignored Range and answered with the whole
		// file: do NOT read it as the requested slice. The body
		// is file bytes, not a JSON error, so readError must not
		// parse it either.
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("dropbox: ranged download returned 200 OK, want 206 Partial Content (server ignored Range)"))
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

// uploadModTimeString formats the source mtime carried by ctx
// (storage.WithUploadModTime) for the wire: UTC, second
// precision — Dropbox timestamps are second-grained
// ("%Y-%m-%dT%H:%M:%SZ") and the sync compare tolerates a
// second. ok=false when no mtime was given — callers then
// send exactly the request they sent before v0.72.56.
func uploadModTimeString(ctx context.Context) (string, bool) {
	t, ok := storage.UploadModTime(ctx)
	if !ok {
		return "", false
	}
	return t.UTC().Truncate(time.Second).Format(time.RFC3339), true
}

// Upload writes a file. Small files use one call; large or unknown-size
// files use an upload session with 4 MiB chunks.
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	return p.uploadMode(ctx, ref, r, size, "overwrite", false)
}

// UploadConditional implements storage.ConditionalUploader
// (v0.73.0 P1, File Provider): WriteMode.update pinned to
// baseVersion (the rev captured at materialisation) with
// autorename:false + strict_conflict:true, so a rev
// mismatch — including the file having been deleted —
// fails with a conflict error instead of committing a
// "conflicted copy" or silently overwriting. The FP layer
// turns ErrConflict into its own conflict copy. Works for
// both the single-call and session paths (the mode rides
// the session-finish commit).
func (p *Provider) UploadConditional(ctx context.Context, ref string, r io.Reader, size int64, baseVersion string) (domain.Node, error) {
	if baseVersion == "" {
		return domain.Node{}, storage.ErrNotImplemented
	}
	mode := map[string]any{".tag": "update", "update": baseVersion}
	node, err := p.uploadMode(ctx, ref, r, size, mode, true)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status == http.StatusConflict &&
			strings.Contains(ae.summary, "conflict") {
			return domain.Node{}, storage.ErrConflict
		}
		return domain.Node{}, err
	}
	return node, nil
}

var _ storage.ConditionalUploader = (*Provider)(nil)

// uploadMode is Upload with an explicit WriteMode.
// strictConflict adds strict_conflict:true (conditional
// writes only; plain overwrite keeps the historical shape).
func (p *Provider) uploadMode(ctx context.Context, ref string, r io.Reader, size int64, mode any, strictConflict bool) (domain.Node, error) {
	if size >= 0 && size <= singleUploadLimit {
		data, err := io.ReadAll(io.LimitReader(r, singleUploadLimit+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		arg := map[string]any{"path": normRef(ref), "mode": mode, "autorename": false}
		if strictConflict {
			arg["strict_conflict"] = true
		}
		// v0.72.56: client_modified stamps the source mtime;
		// Dropbox reports it back as the entry's
		// client_modified, which node() reads as ModTime.
		if mt, ok := uploadModTimeString(ctx); ok {
			arg["client_modified"] = mt
		}
		req, err := p.contentReq(ctx, http.MethodPost, "/2/files/upload",
			arg, bytes.NewReader(data))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		// Replayable body so the shared retry client can retry.
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
		resp, err := p.client.Do(ctx, req)
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return domain.Node{}, p.wrap("Upload", p.readError(resp))
		}
		var e dbxEntry
		if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		return e.node(), nil
	}
	return p.uploadSessionMode(ctx, ref, r, mode, strictConflict)
}

func (p *Provider) uploadSessionMode(ctx context.Context, ref string, r io.Reader, mode any, strictConflict bool) (domain.Node, error) {
	// Start session.
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/upload_session/start",
		map[string]any{"close": false}, nil)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	var start struct {
		SessionID string `json:"session_id"`
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return domain.Node{}, p.wrap("Upload", p.readError(resp))
	}
	if err := json.NewDecoder(resp.Body).Decode(&start); err != nil {
		resp.Body.Close()
		return domain.Node{}, p.wrap("Upload", err)
	}
	resp.Body.Close()

	var offset int64
	buf := make([]byte, chunkSize)
	for {
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			chunk := buf[:n]
			closeSession := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
			// Append (or finish directly when this is the last chunk).
			if closeSession {
				return p.sessionFinishMode(ctx, ref, start.SessionID, offset, chunk, mode, strictConflict)
			}
			if err := p.sessionAppend(ctx, start.SessionID, offset, chunk, false); err != nil {
				return domain.Node{}, err
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			// Empty file or exact multiple of chunkSize: finish with empty chunk.
			return p.sessionFinishMode(ctx, ref, start.SessionID, offset, nil, mode, strictConflict)
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			return domain.Node{}, p.wrap("Upload", readErr)
		}
	}
}

func (p *Provider) sessionAppend(ctx context.Context, sessionID string, offset int64, chunk []byte, close bool) error {
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/upload_session/append_v2",
		map[string]any{
			"cursor": map[string]any{"session_id": sessionID, "offset": offset},
			"close":  close,
		}, bytes.NewReader(chunk))
	if err != nil {
		return p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p.wrap("Upload", p.readError(resp))
	}
	return nil
}

// sessionFinish commits a session with plain overwrite
// (UploadResumable path, resume.go).
func (p *Provider) sessionFinish(ctx context.Context, ref, sessionID string, offset int64, chunk []byte) (domain.Node, error) {
	return p.sessionFinishMode(ctx, ref, sessionID, offset, chunk, "overwrite", false)
}

func (p *Provider) sessionFinishMode(ctx context.Context, ref, sessionID string, offset int64, chunk []byte, mode any, strictConflict bool) (domain.Node, error) {
	if chunk == nil {
		chunk = []byte{}
	}
	commit := map[string]any{"path": normRef(ref), "mode": mode, "autorename": false}
	if strictConflict {
		commit["strict_conflict"] = true
	}
	// v0.72.56: the commit info is where a session upload
	// stamps client_modified — same field, same meaning as
	// the single-call upload. This covers Upload's session
	// path and UploadResumable alike (both finish here), and
	// because the stamp happens at finish, even a session
	// resumed from an earlier attempt gets the current
	// source mtime.
	if mt, ok := uploadModTimeString(ctx); ok {
		commit["client_modified"] = mt
	}
	req, err := p.contentReq(ctx, http.MethodPost, "/2/files/upload_session/finish",
		map[string]any{
			"cursor": map[string]any{"session_id": sessionID, "offset": offset},
			"commit": commit,
		}, bytes.NewReader(chunk))
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return domain.Node{}, p.wrap("Upload", p.readError(resp))
	}
	var e dbxEntry
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	return e.node(), nil
}

// Mkdir creates a folder.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	var out map[string]any
	// create_folder_v2 returns 409 when the folder already exists; treat
	// that as success (idempotent mkdir).
	err := p.rpc(ctx, "Mkdir", "/2/files/create_folder_v2",
		map[string]any{"path": normRef(ref), "autorename": false}, &out)
	if err != nil && strings.Contains(err.Error(), "path/conflict/folder") {
		return nil
	}
	return err
}

// Rename moves/renames within the same provider (files and folders).
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	var out map[string]any
	return p.rpc(ctx, "Rename", "/2/files/move_v2",
		map[string]any{"from_path": normRef(src), "to_path": normRef(dst), "autorename": false}, &out)
}

// Copy implements storage.Copier via copy_v2: a same-account
// server-side copy — the bytes never leave Dropbox. It never
// deletes the source: moves delete it themselves, after the copy
// succeeded.
func (p *Provider) Copy(ctx context.Context, src, dst string) error {
	var out map[string]any
	return p.rpc(ctx, "Copy", "/2/files/copy_v2",
		map[string]any{"from_path": normRef(src), "to_path": normRef(dst), "autorename": false}, &out)
}

// Versions implements storage.Versioner via list_revisions: the
// entries are the file's older revisions, oldest first. Each
// version node names the same file and carries the revision id in
// Extra["versionId"] — Restore needs exactly that id.
// list_revisions pages by revision, not by cursor: while the
// response says has_more, the next page is fetched with
// before_rev set to the last entry's rev (path mode only, which
// is the default). The API answers newest first, so the collected
// pages are reversed to the oldest-first order the UI shows.
// The loop is capped at 100 pages so a server that always claims
// more cannot spin forever.
func (p *Provider) Versions(ctx context.Context, ref string) ([]domain.Node, error) {
	var out []domain.Node
	beforeRev := ""
	for page := 0; page < 100; page++ {
		arg := map[string]any{"path": normRef(ref), "limit": 100}
		if beforeRev != "" {
			arg["before_rev"] = beforeRev
		}
		var resp struct {
			Entries   []dbxEntry `json:"entries"`
			HasMore   bool       `json:"has_more"`
			IsDeleted bool       `json:"is_deleted"`
		}
		if err := p.rpc(ctx, "Versions", "/2/files/list_revisions", arg, &resp); err != nil {
			return nil, err
		}
		for _, e := range resp.Entries {
			n := e.node()
			if n.Extra == nil {
				n.Extra = map[string]string{}
			}
			n.Extra["versionId"] = e.Rev
			out = append(out, n)
		}
		if !resp.HasMore || len(resp.Entries) == 0 {
			break
		}
		beforeRev = resp.Entries[len(resp.Entries)-1].Rev
		if beforeRev == "" {
			break
		}
	}
	// Newest first from the API; the UI shows oldest first, like
	// Drive's revisions.list.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if out == nil {
		out = []domain.Node{}
	}
	return out, nil
}

// Restore implements storage.Versioner via files/restore: the
// named revision becomes the new head, and the old head stays in
// the revision history, so a restore is itself undoable.
func (p *Provider) Restore(ctx context.Context, ref, versionID string) error {
	var e dbxEntry
	return p.rpc(ctx, "Restore", "/2/files/restore",
		map[string]any{"path": normRef(ref), "rev": versionID}, &e)
}

// Delete removes one node (Dropbox moves it to trash by default).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	var out map[string]any
	return p.rpc(ctx, "Delete", "/2/files/delete_v2",
		map[string]any{"path": normRef(ref)}, &out)
}

// --- optional interfaces ---

// Search implements storage.Searcher via files/search_v2. The
// endpoint pages: has_more + cursor must be followed with
// files/search_v2/continue (S7 — the old code read only the first
// page and silently dropped the rest). The walk is bounded at 10
// pages so a huge account cannot spin forever; the caller caps
// each mount at 50 results anyway.
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	var out []domain.Node
	cursor := ""
	for page := 0; page < 10; page++ {
		var resp struct {
			Matches []struct {
				Metadata dbxEntry `json:"metadata"`
			} `json:"matches"`
			HasMore bool   `json:"has_more"`
			Cursor  string `json:"cursor"`
		}
		var err error
		if cursor == "" {
			err = p.rpc(ctx, "Search", "/2/files/search_v2",
				map[string]any{"query": query}, &resp)
		} else {
			err = p.rpc(ctx, "Search", "/2/files/search_v2/continue",
				map[string]any{"cursor": cursor}, &resp)
		}
		if err != nil {
			return nil, err
		}
		for _, m := range resp.Matches {
			out = append(out, m.Metadata.node())
		}
		if !resp.HasMore || resp.Cursor == "" {
			break
		}
		cursor = resp.Cursor
	}
	return out, nil
}

// Delta implements storage.DeltaSource via the list_folder cursor.
// An empty cursor means "start from now" (get_latest_cursor, no
// history replay — v0.72.57; the old fresh-listing form reported
// the whole tree as changes, which a watcher would read as a
// burst). A non-empty cursor continues from it.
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

// DeltaPage is one list_folder page (storage.DeltaPager).
func (p *Provider) DeltaPage(ctx context.Context, cursor string) ([]domain.Node, string, bool, error) {
	var resp listResp
	if cursor == "" {
		if err := p.rpc(ctx, "Delta", "/2/files/list_folder/get_latest_cursor",
			map[string]any{"path": "", "recursive": true, "include_deleted": true}, &resp); err != nil {
			return nil, "", false, err
		}
		return nil, resp.Cursor, true, nil
	}
	if err := p.rpc(ctx, "Delta", "/2/files/list_folder/continue",
		map[string]any{"cursor": cursor}, &resp); err != nil {
		return nil, "", false, err
	}
	out := make([]domain.Node, 0, len(resp.Entries))
	for _, e := range resp.Entries {
		out = append(out, e.node())
	}
	return out, resp.Cursor, !resp.HasMore, nil
}

// WaitChanges implements storage.DeltaWaiter via
// list_folder/longpoll on the notify host (no auth header —
// the cursor itself is the capability, per Dropbox docs).
// timeout is clamped to Dropbox's 30–480s window by the
// caller passing a sane value; a backoff hint is honoured by
// sleeping it out before reporting.
func (p *Provider) WaitChanges(ctx context.Context, cursor string, timeout time.Duration) (bool, error) {
	secs := int(timeout / time.Second)
	if secs < 30 {
		secs = 30
	}
	if secs > 480 {
		secs = 480
	}
	base := p.apiBase
	if base == defaultAPIBase {
		base = "https://notify.dropboxapi.com"
	}
	body, _ := json.Marshal(map[string]any{"cursor": cursor, "timeout": secs})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/2/files/list_folder/longpoll", bytes.NewReader(body))
	if err != nil {
		return false, p.wrap("WaitChanges", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Dedicated no-auth, no-total-timeout client: the notify
	// endpoint rejects Authorization headers (400) and blocks
	// up to secs+90s of jitter (ctx cancels).
	resp, err := p.notifyClient.Do(ctx, req)
	if err != nil {
		return false, p.wrap("WaitChanges", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, p.wrap("WaitChanges", p.readError(resp))
	}
	var out struct {
		Changes bool `json:"changes"`
		Backoff int  `json:"backoff"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, p.wrap("WaitChanges", err)
	}
	if out.Backoff > 0 {
		select {
		case <-time.After(time.Duration(out.Backoff) * time.Second):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return out.Changes, nil
}

// Share implements storage.Sharer via create_shared_link_with_settings.
// Dropbox links have no expiry unless a team policy sets one, so
// ExpiresAt stays zero. Sharing a file that already has a link
// answers 409 shared_link_already_exists; that falls back to
// list_shared_links (direct_only) and returns the existing link
// instead of surfacing the 409. When the fallback list itself
// fails, the list error is returned — not the original 409, which
// would blame the wrong step. When several direct links exist,
// the one matching the link this call would have created is
// preferred: no expiry and a public requested visibility, i.e.
// the settings create_shared_link_with_settings uses by default.
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	var resp struct {
		URL string `json:"url"`
	}
	if err := p.rpc(ctx, "Share", "/2/sharing/create_shared_link_with_settings",
		map[string]any{"path": normRef(ref)}, &resp); err != nil {
		if !strings.Contains(err.Error(), "shared_link_already_exists") {
			return storage.ShareInfo{}, err
		}
		var list struct {
			Links []struct {
				URL             string  `json:"url"`
				Expires         *string `json:"expires,omitempty"`
				LinkPermissions *struct {
					RequestedVisibility *struct {
						Tag string `json:".tag"`
					} `json:"requested_visibility,omitempty"`
				} `json:"link_permissions,omitempty"`
			} `json:"links"`
		}
		if lerr := p.rpc(ctx, "Share", "/2/sharing/list_shared_links",
			map[string]any{"path": normRef(ref), "direct_only": true}, &list); lerr != nil {
			return storage.ShareInfo{}, lerr
		}
		best := ""
		bestScore := -1
		for _, l := range list.Links {
			if l.URL == "" {
				continue
			}
			score := 0
			if l.Expires == nil || *l.Expires == "" {
				score++
			}
			if l.LinkPermissions != nil && l.LinkPermissions.RequestedVisibility != nil &&
				l.LinkPermissions.RequestedVisibility.Tag == "public" {
				score++
			}
			if score > bestScore {
				best, bestScore = l.URL, score
			}
		}
		if best == "" {
			return storage.ShareInfo{}, err
		}
		return storage.ShareInfo{URL: best}, nil
	}
	return storage.ShareInfo{URL: resp.URL}, nil
}

// RevokeShare implements storage.ShareRevoker: list the direct
// shared links for the path (direct_only, so a parent folder's
// link is never revoked by accident) and revoke each one. No
// link at all is success, not an error.
func (p *Provider) RevokeShare(ctx context.Context, ref string) error {
	var list struct {
		Links []struct {
			URL string `json:"url"`
		} `json:"links"`
	}
	if err := p.rpc(ctx, "RevokeShare", "/2/sharing/list_shared_links",
		map[string]any{"path": normRef(ref), "direct_only": true}, &list); err != nil {
		return err
	}
	for _, l := range list.Links {
		if l.URL == "" {
			continue
		}
		if err := p.rpc(ctx, "RevokeShare", "/2/sharing/revoke_shared_link",
			map[string]any{"url": l.URL}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ListShares implements storage.ShareLister: list_shared_links
// with no path lists every shared link on the account (v0.26.0,
// share page). Pagination is followed with the cursor until
// has_more is false, like search_v2. Expires is filled only when
// the link reports one — an absent or unparsable value leaves
// ExpiresAt zero, never a guessed expiry. Ref is the link's
// path_lower (the driver-native ref); a link without one falls
// back to "/"+name so the entry stays addressable.
func (p *Provider) ListShares(ctx context.Context) ([]storage.SharedItem, error) {
	type dbxLink struct {
		Tag       string  `json:".tag"`
		Name      string  `json:"name"`
		PathLower string  `json:"path_lower"`
		URL       string  `json:"url"`
		Expires   *string `json:"expires,omitempty"`
		// link_permissions.require_password (v0.53.0): the link
		// needs a password to open. Absent = not reported.
		LinkPermissions *struct {
			RequirePassword bool `json:"require_password"`
		} `json:"link_permissions,omitempty"`
	}
	var out []storage.SharedItem
	var cursor string
	for {
		arg := map[string]any{}
		if cursor != "" {
			arg["cursor"] = cursor
		}
		var list struct {
			Links   []dbxLink `json:"links"`
			HasMore bool      `json:"has_more"`
			Cursor  string    `json:"cursor"`
		}
		if err := p.rpc(ctx, "ListShares", "/2/sharing/list_shared_links", arg, &list); err != nil {
			return nil, err
		}
		for _, l := range list.Links {
			if l.URL == "" {
				continue
			}
			ref := l.PathLower
			if ref == "" {
				ref = "/" + l.Name
			}
			item := storage.SharedItem{
				Ref:   ref,
				Name:  l.Name,
				URL:   l.URL,
				IsDir: l.Tag == "folder",
			}
			if l.LinkPermissions != nil {
				item.HasPassword = l.LinkPermissions.RequirePassword
			}
			if l.Expires != nil && *l.Expires != "" {
				if exp, err := time.Parse(time.RFC3339, *l.Expires); err == nil {
					item.ExpiresAt = exp
				}
			}
			out = append(out, item)
		}
		if !list.HasMore {
			break
		}
		cursor = list.Cursor
	}
	return out, nil
}

// DirectURL implements storage.DirectURLer via get_temporary_link:
// a short-lived (4 hour) link Dropbox mints for one file. The
// webview loads it directly for in-app preview (<img>/<video>/
// <iframe>), which needs a URL that works without extra headers.
func (p *Provider) DirectURL(ctx context.Context, ref string) (string, error) {
	return p.tempLink(ctx, "DirectURL", ref)
}

// tempLink is the shared get_temporary_link call behind Thumbnail
// and DirectURL. op names the caller for error context.
func (p *Provider) tempLink(ctx context.Context, op, ref string) (string, error) {
	var resp struct {
		Link string `json:"link"`
	}
	if err := p.rpc(ctx, op, "/2/files/get_temporary_link",
		map[string]any{"path": normRef(ref)}, &resp); err != nil {
		return "", err
	}
	if resp.Link == "" {
		return "", p.wrap(op, fmt.Errorf("dropbox: get_temporary_link returned no link for %q", ref))
	}
	return resp.Link, nil
}

// Thumbnail implements storage.Thumber via get_temporary_link.
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	return p.tempLink(ctx, "Thumbnail", ref)
}

// Quota implements storage.QuotaSource via POST
// /2/users/get_space_usage: {"used": <bytes>, "allocation":
// {"allocated": <bytes>, ".tag": "individual"}}. A missing or
// zero allocated total (team plans report it differently) is
// returned as -1: no total is invented.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	var resp struct {
		Used       int64 `json:"used"`
		Allocation struct {
			Allocated int64 `json:"allocated"`
		} `json:"allocation"`
	}
	if err := p.rpc(ctx, "Quota", "/2/users/get_space_usage", nil, &resp); err != nil {
		return 0, 0, err
	}
	total = resp.Allocation.Allocated
	if total <= 0 {
		total = -1
	}
	return resp.Used, total, nil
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
	_ storage.Provider          = (*Provider)(nil)
	_ storage.DeltaSource       = (*Provider)(nil)
	_ storage.DeltaWaiter       = (*Provider)(nil)
	_ storage.Searcher          = (*Provider)(nil)
	_ storage.Sharer            = (*Provider)(nil)
	_ storage.Thumber           = (*Provider)(nil)
	_ storage.QuotaSource       = (*Provider)(nil)
	_ storage.Versioner         = (*Provider)(nil)
	_ storage.Copier            = (*Provider)(nil)
	_ storage.ResumableUploader = (*Provider)(nil)
)
