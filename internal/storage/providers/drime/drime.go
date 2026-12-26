// SPDX-License-Identifier: MPL-2.0
// Package drime implements storage.Provider for Drime Cloud using the
// official Drime API v1 over plain HTTP (no third-party SDK).
//
// API base: https://app.drime.cloud/api/v1, Bearer personal access
// token (Settings → Developers → Create token) or OAuth2 access token.
// Docs snapshot (2026-11-17, ~/workspace/ts-spaces/
// drime-api-wen-dang-jing-tai-zhan) and the verified helper
// ~/workspace/custom-connectors/custom.drime/bin/drime.py agree on
// the wire shape; this driver follows both, it does not copy rclone.
//
//   - Entries are ID-based: files and folders carry integer ids, a
//     parent_id (null at the root) and a hash (URL-safe id, NOT a
//     content hash). Refs in this driver are display paths
//     ("a/b/c.jpg", "" is the root), resolved to ids through a
//     path -> id cache, exactly like the Drive driver.
//   - List: GET /drive/file-entries?workspaceId=N&perPage=100&
//     page=N&parentIds[]=ID, paginated via current_page/last_page.
//   - Stat: GET /file-entries/{id}/model (without /model the same
//     URL returns the file CONTENT, not metadata).
//   - Download: GET /file-entries/{id} streams the content.
//   - Upload: POST /uploads (multipart/form-data) under 5 MiB;
//     at or above 5 MiB: POST /s3/multipart/create, sign parts in
//     batches of 8 (POST /s3/multipart/batch-sign-part-urls), PUT
//     each 5 MiB part to its presigned R2 URL (no credential),
//     POST /s3/multipart/complete, then POST /s3/entries to
//     register. Sizes are verified after upload.
//   - Mkdir: POST /folders?workspaceId=N {name, parentId}.
//   - Rename: PUT /file-entries/{id} {name} for a same-folder
//     rename; POST /file-entries/move {entryIds, destinationId}
//     when the parent changes (destinationId null = root).
//   - Delete: POST /file-entries/delete {entryIds} moves to trash
//     (deleteForever is never set: DeleteToTrash is true).
//   - Search: GET /drive/file-entries?query=... on the same list
//     endpoint; result paths are rebuilt by walking parent ids.
//   - Share: GET /file-entries/{id}/shareable-link, creating one
//     (POST .../shareable-link) when none exists; the public URL is
//     https://app.drime.cloud/drive/shares/{hash}.
//   - Thumbnail: the entry's thumbnail_url (signed, 7 days).
//   - No versions API that maps to storage.Versioner (file-backup
//     is backup history, restore is for trashed entries), and no
//     delta endpoint: both are honestly absent from Caps.
//   - Drime gives no content hash by default (file_hash is the
//     client-declared SHA-256, or an MD5 after an in-place replace,
//     or null); Node.Hash is only set when file_hash looks like a
//     64-hex SHA-256 or 32-hex MD5, and is never compared across
//     clouds when the algorithm differs.
//
// Rate limits: Drime 429s have historically meant a long penalty
// window (~15h). The shared retry client waits 60s and retries a
// 429 exactly once, then gives up with a plain-language error —
// never a loop. Multipart part PUTs go to R2, not to Drime, and
// retry per part (re-sign, up to 3 attempts). A failed plain
// Upload is best-effort aborted (no session is kept); a failed
// UploadResumable instead PERSISTS its session (upload id + done
// parts in SQLite, v0.9.1) and the next attempt resumes from the
// next missing part. Drime documents no TTL for multipart upload
// ids (docs snapshot 2026-11-17, verified 2026-11-25: the
// get-uploaded-parts endpoint exists but no expiry is stated
// anywhere): an unknown upload id is treated as expired — the
// session is discarded and a fresh one is created, re-uploading
// the parts that are missing in the new session.
package drime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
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
	defaultAPIBase  = "https://app.drime.cloud/api/v1"
	defaultTokenURL = "https://app.drime.cloud/oauth/token"
	// singleUploadLimit is Drime's simple-upload ceiling: files of
	// 5 MiB or more must use multipart (docs + drime.py agree).
	singleUploadLimit = 5 << 20
	// partSize is the multipart chunk size (5 MiB, per docs).
	partSize = 5 << 20
	// signBatch is how many part URLs are signed at once.
	signBatch = 8
	// partAttempts is the per-part PUT budget (re-sign between tries).
	partAttempts = 3
)

// drimePolicy is the retry discipline for Drime API calls: network
// errors and 5xx back off exponentially (max 2 retries); a 429
// waits 60s and is retried exactly once, then the call fails with a
// plain-language rate-limit error. Never a loop: a second 429 means
// Drime wants us gone for a while (~15h penalty seen in practice).
var drimePolicy = &shttp.RetryPolicy{
	MaxRetries:    2,
	BaseBackoff:   500 * time.Millisecond,
	MaxBackoff:    30 * time.Second,
	RetryOn429:    true,
	Backoff429:    60 * time.Second,
	Max429Retries: 1,
}

// errUploadSessionGone is returned by getUploadedParts when the
// server no longer knows the upload id (400/404/410): the session
// expired or was cleaned up server-side, and the caller must start
// a fresh session. It is a sentinel: callers check it with
// errors.Is, never by string.
var errUploadSessionGone = errors.New("drime: multipart upload session no longer exists on the server")

// Provider is a Drime-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own
// token, its own TokenSource and its own http client, so two Drime
// accounts can never share state.
type Provider struct {
	proxyCfg    netproxy.Config // mount proxy, for [ext-play] route diagnostics
	apiBase     string
	workspaceID int
	tokens      *oauth.TokenSource
	client      *shttp.Client
	partClient  *http.Client // presigned R2 PUTs: no credential, no retry wrapper
	// openReadAPI is the shttp client for OpenRead's API hop (GET
	// /file-entries/{id}): same retry discipline and 401 refresh as
	// client, but it does NOT follow redirects — OpenRead follows
	// the 302 to the R2 presigned URL by hand with downloadClient
	// below. downloadClient has no total timeout: a download's
	// wall-clock time is size/throughput, and http.Client.Timeout
	// covers the whole body read, so a file that legitimately
	// streams longer than any fixed budget would die mid-body
	// (v0.46.0: 340-500 MB files died at the 120s wall with
	// "Client.Timeout ... while reading body"). Cancellation comes
	// from ctx.
	openReadAPI    *shttp.Client
	downloadClient *http.Client
	mountID        string       // "" while the mount is unsaved; keys resume sessions
	store          upload.Store // nil = resume disabled (fresh session, abort on failure)

	mu    sync.Mutex
	idMap map[string]int64 // display path ("/a/b") -> entry id
	// modelCache short-caches entry metadata for ranged reads:
	// a player probes with many Range requests and each one used
	// to pay a getModel API round trip before the download hop.
	modelCache map[int64]cachedModel

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex
}

// New builds a Drime provider. cfg.Token is the Bearer token: a
// personal access token (never expires) or an OAuth access token
// (expires in 1h). cfg.Extra may carry refresh_token / client_id /
// token_url for OAuth refresh; without them an expired OAuth token
// is fatal and the user must re-authorise. cfg.Extra["api_base"]
// overrides the API endpoint (tests; normally empty).
// cfg.Extra["workspace_id"] picks a non-personal workspace
// (default 0 = personal workspace).
func New(cfg storage.Config) (storage.Provider, error) {
	apiBase := defaultAPIBase
	if v := cfg.Extra["api_base"]; v != "" {
		apiBase = v
	}
	return newWithBase(cfg, apiBase)
}

func newWithBase(cfg storage.Config, apiBase string) (*Provider, error) {
	if cfg.Token == "" && cfg.Extra["refresh_token"] == "" {
		return nil, fmt.Errorf("drime: access token or refresh token is required")
	}
	ws := 0
	if v := strings.TrimSpace(cfg.Extra["workspace_id"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("drime: workspace_id must be a non-negative integer, got %q", v)
		}
		ws = n
	}
	var refresher oauth.Refresher
	if cfg.Extra["refresh_token"] != "" {
		tokenURL := cfg.Extra["token_url"]
		if tokenURL == "" {
			tokenURL = defaultTokenURL
		}
		// Drime desktop apps are public clients: no client secret
		// is ever sent (Drime refuses one from a public client).
		// The refresh travels through the mount's own proxy
		// (cfg.Proxy, v0.18.0), like every other request this
		// driver makes.
		refresher = oauth.FormRefresherWithProxy(tokenURL,
			cfg.Extra["client_id"], cfg.Extra["client_secret"], cfg.Proxy)
	}
	ts := oauth.NewTokenSource(&oauth.Token{
		AccessToken:  cfg.Token,
		RefreshToken: cfg.Extra["refresh_token"],
	}, refresher)
	ts.SetOnRefreshed(cfg.OnTokenRefreshed) // WP-13 write-back
	p := &Provider{
		proxyCfg:    cfg.Proxy,
		apiBase:     strings.TrimSuffix(apiBase, "/"),
		workspaceID: ws,
		tokens:      ts,
		mountID:     cfg.MountID,
		store:       cfg.ResumeStore,
		idMap:       map[string]int64{},
		partClient:  &http.Client{Timeout: 180 * time.Second, Transport: netproxy.TransportOrShared(cfg.Proxy)},
		resumeLocks: map[string]*sync.Mutex{},
	}
	p.client = shttp.NewWithProxy(drimePolicy, cfg.Proxy)
	// The Authorization header is attached by the transport on
	// every attempt to the API host, not when the request is built:
	// after a 401 the shared client refreshes the token once and
	// replays the request, and the replay must carry the NEW token —
	// a header baked in at build time would replay the stale one
	// and 401 again. (Dropbox/Drive build the header up front;
	// their 401-refresh path has exactly that flaw. Drime does it
	// right.) The token is scoped to the API host on purpose, see
	// authTransport.
	apiHost := ""
	if u, err := url.Parse(p.apiBase); err == nil {
		apiHost = u.Host
	}
	apiTransport := authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts, apiHost: apiHost}
	p.client.HTTP = &http.Client{
		Timeout:   120 * time.Second,
		Transport: apiTransport,
	}
	// OpenRead's two hops need different clients (v0.46.0): the API
	// hop keeps the shttp retry discipline but must not follow the
	// 302, so the byte stream can run on downloadClient, which has
	// no total timeout. Both share the host-gated auth transport,
	// so the R2 hop never carries the Bearer token (v0.45.0).
	p.openReadAPI = &shttp.Client{
		HTTP: &http.Client{
			Timeout:   120 * time.Second,
			Transport: apiTransport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Policy: *drimePolicy,
	}
	p.downloadClient = &http.Client{Transport: apiTransport}
	// Refresh only when a refresher exists: a personal access token
	// never expires, so a 401 on it means wrong/revoked — the
	// original 401 must reach the caller, not a bogus refresh error.
	if refresher != nil {
		p.client.OnAuthExpired = func(ctx context.Context) error {
			_, err := ts.Refresh(ctx)
			return err
		}
		p.openReadAPI.OnAuthExpired = p.client.OnAuthExpired
	}
	return p, nil
}

// authTransport attaches the Bearer token on every attempt to the
// API host, so a retried request (after a 401 refresh) carries the
// fresh token. It deliberately attaches NOTHING to any other host:
// GET /file-entries/{id} answers 302 to a presigned R2 URL, and R2
// rejects a presigned GET that also carries an Authorization header
// with 400 InvalidRequest "Missing x-amz-content-sha256" (verified
// against the live API 2026-12-01: the same URL returns 200 with no
// Authorization header, and 403 when an x-amz-content-sha256 header
// is added — the presigned URL signs host only). Go's client strips
// Authorization on a cross-host redirect, but without this guard
// the transport would re-attach it on the R2 hop (v0.45.0).
type authTransport struct {
	base    http.RoundTripper
	tokens  *oauth.TokenSource
	apiHost string // "" = unparsable apiBase: attach everywhere (old behaviour)
}

func (t authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.apiHost != "" && req.URL.Host != t.apiHost {
		return t.base.RoundTrip(req)
	}
	token, err := t.tokens.Token(req.Context())
	if err != nil {
		return nil, err
	}
	req2 := req.Clone(req.Context())
	req2.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(req2)
}

// Caps declares Drime capabilities, from the API docs (2026-11-17
// snapshot). Absent on purpose: Versions (file-backup is backup
// history, not a versions API), Delta (no delta endpoint), server-
// side copy (a duplicate endpoint exists but is not wired),
// encryption (Vault files stay encrypted server-side; the API
// cannot decrypt them).
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy:  false,
		SupportsVersions:        false,
		SupportsShare:           true,
		SupportsRevokeShare:     true,
		SupportsSearch:          true,
		SupportsDelta:           false,
		SupportsThumbnail:       true,
		SupportsResumableUpload: true, // multipart; uploadId + done parts persist in SQLite, resume across restarts (v0.9.1)
		SupportsEncryption:      false,
		SupportsStorageClass:    false,
		SupportsPresignedURL:    false, // no signed-URL endpoint in API v1: downloads need the Bearer <redacted> (GET /file-entries/{id}), and the entry's `url` is an API path, not a bearer-free link — so there is nothing honest to hand the user as a presigned URL
		SupportsPreserveModTime: true,  // v0.72.56: lastModified (ms) on upload/register; node ModTime reads client_last_modified first
		IDBased:                 true,
		MaxFileSize:             0, // no documented limit
		MinPartSize:             partSize,
		MaxPathLen:              255, // file names limited to 255 bytes UTF-8
	}
}

// --- wire types ---

type entry struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Type               string `json:"type"`
	Hash               string `json:"hash"`
	FileHash           string `json:"file_hash"`
	FileSize           int64  `json:"file_size"`
	Mime               string `json:"mime"`
	Extension          string `json:"extension"`
	ParentID           *int64 `json:"parent_id"`
	WorkspaceID        int    `json:"workspace_id"`
	URL                string `json:"url"`
	ThumbnailURL       string `json:"thumbnail_url"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
	ClientLastModified *int64 `json:"client_last_modified"`
}

func (e entry) node(ref string) domain.Node {
	n := domain.Node{
		Ref:      strings.Trim(ref, "/"),
		Path:     "/" + strings.Trim(ref, "/"),
		Name:     e.Name,
		IsDir:    e.Type == "folder",
		Size:     -1,
		Mime:     e.Mime,
		ThumbURL: e.ThumbnailURL,
		Extra:    map[string]string{},
	}
	if e.Type != "folder" {
		n.Size = e.FileSize
		if e.Mime == "" {
			n.Mime = mimeOf(e.Name)
		}
	}
	if h, kind := hashOf(e.FileHash); h != "" {
		n.Hash = h
		n.HashKind = kind
	}
	if e.ID != 0 {
		n.Extra["drimeId"] = strconv.FormatInt(e.ID, 10)
		n.StableID = strconv.FormatInt(e.ID, 10)
	}
	if e.Hash != "" {
		n.Extra["drimeHash"] = e.Hash
	}
	// v0.72.56: client_last_modified is the source mtime the
	// uploader declared (lastModified at upload, ms since
	// epoch); updated_at is when Drime last touched the entry
	// (upload/rename), so the client time wins when present.
	if e.ClientLastModified != nil && *e.ClientLastModified > 0 {
		n.ModTime = time.UnixMilli(*e.ClientLastModified).UTC()
	} else if t, err := parseTime(e.UpdatedAt); err == nil {
		n.ModTime = t
	} else if t, err := parseTime(e.CreatedAt); err == nil {
		n.ModTime = t
	}
	if t, err := parseTime(e.CreatedAt); err == nil {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	if n.Ref == "" {
		n.Path = "/"
		n.Name = ""
	}
	return n
}

// hashOf trusts file_hash only when it looks like a real digest:
// 64 hex = SHA-256 (after Verify File Integrity, or client-declared
// at upload), 32 hex = MD5 (in-place content replace). Anything
// else is not a hash we can compare, so it is dropped.
func hashOf(h string) (string, string) {
	h = strings.ToLower(strings.TrimSpace(h))
	if len(h) == 64 && isHex(h) {
		return h, "sha256"
	}
	if len(h) == 32 && isHex(h) {
		return h, "md5"
	}
	return "", ""
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("empty time")
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// --- request helpers ---

// newRequest builds a request. GetBody is always set (http.NoBody
// for bodyless requests) so the shared client's 401-refresh replay
// works for GETs as well as POSTs. The Authorization header is NOT
// set here: authTransport attaches the current token on every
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
// A non-2xx status is a Drime API error, never a decode attempt.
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

func (p *Provider) readError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Message string         `json:"message"`
		Errors  map[string]any `json:"errors"`
	}
	_ = json.Unmarshal(data, &body)
	msg := body.Message
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("drime api %d: %s", resp.StatusCode, msg)
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &storage.ProviderError{Op: op, Provider: "drime", Err: err}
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

// resolve returns the entry ID for a display path, walking from the
// root with per-folder listings. "" and "/" resolve to the root
// (id 0 is the sentinel: no real entry has id 0).
func (p *Provider) resolve(ctx context.Context, ref string) (int64, error) {
	ref = cleanRef(ref)
	if ref == "/" {
		return 0, nil
	}
	p.mu.Lock()
	if id, ok := p.idMap[ref]; ok {
		p.mu.Unlock()
		return id, nil
	}
	p.mu.Unlock()
	segments := strings.Split(strings.Trim(ref, "/"), "/")
	var parent int64 // 0 = root
	cur := ""
	for _, seg := range segments {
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
			return 0, err
		}
		p.mu.Lock()
		p.idMap[cur] = id
		p.mu.Unlock()
		parent = id
	}
	return parent, nil
}

// findChild finds one child of parentID by exact name. parentID 0
// means the workspace root.
func (p *Provider) findChild(ctx context.Context, parentID int64, name string) (int64, error) {
	children, err := p.listChildren(ctx, parentID)
	if err != nil {
		return 0, err
	}
	for _, e := range children {
		if e.Name == name {
			return e.ID, nil
		}
	}
	return 0, p.wrap("Stat", fmt.Errorf("drime: no such file or folder: %s: %w", name, storage.ErrNotFound))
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

// listChildren returns the direct children of a folder id (0=root),
// consuming pagination inside.
func (p *Provider) listChildren(ctx context.Context, parentID int64) ([]entry, error) {
	var out []entry
	page := 1
	for {
		u := fmt.Sprintf("%s/drive/file-entries?workspaceId=%d&perPage=100&page=%d",
			p.apiBase, p.workspaceID, page)
		if parentID != 0 {
			u += "&parentIds[]=" + strconv.FormatInt(parentID, 10)
		}
		var resp struct {
			Data        []entry `json:"data"`
			CurrentPage int     `json:"current_page"`
			LastPage    int     `json:"last_page"`
		}
		if err := p.doJSON(ctx, "List", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Data...)
		if resp.LastPage == 0 || page >= resp.LastPage {
			break
		}
		page++
	}
	return out, nil
}

// getModel fetches one entry's metadata by id.
type cachedModel struct {
	e       entry
	expires time.Time
}

const modelCacheTTL = 2 * time.Minute

// getModelCached is getModel with the short modelCache; only
// the ranged-read path uses it (Stat stays authoritative).
func (p *Provider) getModelCached(ctx context.Context, op string, id int64) (entry, bool, error) {
	p.mu.Lock()
	if c, ok := p.modelCache[id]; ok && time.Now().Before(c.expires) {
		p.mu.Unlock()
		return c.e, true, nil
	}
	p.mu.Unlock()
	e, err := p.getModel(ctx, op, id)
	if err != nil {
		return entry{}, false, err
	}
	p.mu.Lock()
	if p.modelCache == nil {
		p.modelCache = map[int64]cachedModel{}
	}
	p.modelCache[id] = cachedModel{e: e, expires: time.Now().Add(modelCacheTTL)}
	p.mu.Unlock()
	return e, false, nil
}

func (p *Provider) getModel(ctx context.Context, op string, id int64) (entry, error) {
	var resp struct {
		FileEntry entry `json:"fileEntry"`
	}
	u := fmt.Sprintf("%s/file-entries/%d/model?workspaceId=%d", p.apiBase, id, p.workspaceID)
	if err := p.doJSON(ctx, op, http.MethodGet, u, nil, &resp); err != nil {
		return entry{}, err
	}
	return resp.FileEntry, nil
}

// --- Provider ---

// List returns direct children of ref. Pagination is consumed inside.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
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
	for _, e := range children {
		childRef := e.Name
		if parentRef != "" {
			childRef = parentRef + "/" + e.Name
		}
		out = append(out, e.node(childRef))
		p.mu.Lock()
		p.idMap[cleanRef(childRef)] = e.ID
		p.mu.Unlock()
	}
	return out, nil
}

// Stat returns metadata for one node.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if strings.Trim(ref, "/") == "" {
		return domain.Node{Ref: "", Path: "/", IsDir: true, Size: -1}, nil
	}
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	e, err := p.getModel(ctx, "Stat", id)
	if err != nil {
		return domain.Node{}, err
	}
	return e.node(ref), nil
}

// OpenRead streams a file for download. A Stat first confirms the
// ref is a file: GET /file-entries/{id} on a folder would return a
// ZIP, which is not file content. The API answers 302 to a presigned
// R2 URL; the auth transport must not carry the Bearer token onto
// that hop (see authTransport, v0.45.0).
//
// The 302 is followed by hand, not by the API client (v0.46.0):
// http.Client.Timeout covers the whole body read, so a file that
// legitimately streams longer than the API client's 120s died
// mid-body with "Client.Timeout ... while reading body" — Drime2sp
// lost 340-500 MB files that way, both failing runs lasting ~142s.
// The API hop keeps the shttp client (retries + 401 refresh); the
// R2 hop runs on downloadClient, which has no total timeout —
// cancellation comes from ctx.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	e, err := p.getModel(ctx, "OpenRead", id)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	if e.Type == "folder" {
		return nil, p.wrap("OpenRead", fmt.Errorf("drime: %s is a folder, not a file", ref))
	}
	u := fmt.Sprintf("%s/file-entries/%d", p.apiBase, id)
	req, err := p.newRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	resp, err := p.openReadAPI.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	if isRedirect(resp.StatusCode) {
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if loc == "" {
			return nil, p.wrap("OpenRead", fmt.Errorf("drime: download redirect without Location"))
		}
		locURL, err := resp.Request.URL.Parse(loc)
		if err != nil {
			return nil, p.wrap("OpenRead", err)
		}
		req2, err := http.NewRequestWithContext(ctx, http.MethodGet, locURL.String(), nil)
		if err != nil {
			return nil, p.wrap("OpenRead", err)
		}
		resp2, err := p.downloadClient.Do(req2)
		if err != nil {
			return nil, p.wrap("OpenRead", err)
		}
		if resp2.StatusCode < 200 || resp2.StatusCode >= 300 {
			defer resp2.Body.Close()
			return nil, p.wrap("OpenRead", p.readError(resp2))
		}
		return resp2.Body, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, p.wrap("OpenRead", p.readError(resp))
	}
	// A 2xx without a redirect is not the documented shape (the API
	// answers 302); the body streams under the API client's 120s
	// timeout in that case, as before.
	return resp.Body, nil
}

// OpenReadRange implements storage.RangedReader (Phase 3): the
// API hop carries the Range header, and the manual 302 follow to
// the presigned R2 URL carries it again on the final GET — the
// presigned URL signs only the method, so adding Range is the
// standard approach and R2 honours it. A 200 (Range ignored) is
// an error, never a stream of byte 0 — the preview proxy falls
// back to OpenRead + discard on error, so the read stays
// correct, just slower. No Bearer token ever reaches the R2 hop:
// downloadClient shares the host-gated auth transport, like
// OpenRead.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	extPlay := storage.IsExternalPlayback(ctx)
	metaStarted := time.Now()
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	e, modelCached, err := p.getModelCached(ctx, "OpenReadRange", id)
	metaDur := time.Since(metaStarted)
	if err != nil {
		if extPlay {
			log.Printf("[ext-play] provider=drime stage=meta dur=%s err=%v", metaDur.Round(time.Millisecond), err)
		}
		return nil, p.wrap("OpenReadRange", err)
	}
	if e.Type == "folder" {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: %s is a folder, not a file", ref))
	}
	size := e.FileSize
	if offset < 0 || offset >= size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: offset %d out of range for size %d", offset, size))
	}
	if length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: length %d must be positive", length))
	}
	if offset+length > size {
		length = size - offset
	}
	rangeHeader := fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	u := fmt.Sprintf("%s/file-entries/%d", p.apiBase, id)
	req, err := p.newRequest(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	req.Header.Set("Range", rangeHeader)
	apiStarted := time.Now()
	resp, err := p.openReadAPI.Do(ctx, req)
	if extPlay {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		log.Printf("[ext-play] provider=drime stage=api offset=%d len=%d meta=%s modelCached=%v api=%s status=%d err=%v",
			offset, length, metaDur.Round(time.Millisecond), modelCached, time.Since(apiStarted).Round(time.Millisecond), status, err)
	}
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	if isRedirect(resp.StatusCode) {
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		if loc == "" {
			return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: download redirect without Location"))
		}
		locURL, err := resp.Request.URL.Parse(loc)
		if err != nil {
			return nil, p.wrap("OpenReadRange", err)
		}
		reqCtx := ctx
		var traceSummary func() string
		if extPlay {
			reqCtx, traceSummary = netproxy.TraceContext(ctx)
		}
		req2, err := http.NewRequestWithContext(reqCtx, http.MethodGet, locURL.String(), nil)
		if err != nil {
			return nil, p.wrap("OpenReadRange", err)
		}
		req2.Header.Set("Range", rangeHeader)
		getStarted := time.Now()
		resp2, err := p.downloadClient.Do(req2)
		if extPlay {
			status := 0
			if resp2 != nil {
				status = resp2.StatusCode
			}
			log.Printf("[ext-play] provider=drime stage=download get=%s status=%d %s %s err=%v",
				time.Since(getStarted).Round(time.Millisecond), status,
				netproxy.RouteDescription(p.proxyCfg, locURL.String()), traceSummary(), err)
		}
		if err != nil {
			return nil, p.wrap("OpenReadRange", err)
		}
		if resp2.StatusCode != http.StatusPartialContent {
			defer resp2.Body.Close()
			return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: ranged download http %d (server ignored Range?)", resp2.StatusCode))
		}
		if err := checkPartialRange(resp2, offset, length); err != nil {
			_ = resp2.Body.Close()
			return nil, p.wrap("OpenReadRange", err)
		}
		return struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp2.Body, length), resp2.Body}, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("drime: ranged download http %d (server ignored Range?)", resp.StatusCode))
	}
	if err := checkPartialRange(resp, offset, length); err != nil {
		_ = resp.Body.Close()
		return nil, p.wrap("OpenReadRange", err)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, length), resp.Body}, nil
}

// checkPartialRange verifies a 206 response really covers the
// requested byte range: the Content-Range header, when present,
// must start at offset and end at offset+length-1. A 206 without
// the header is trusted on its status alone.
func checkPartialRange(resp *http.Response, offset, length int64) error {
	cr := resp.Header.Get("Content-Range")
	if cr == "" {
		return nil
	}
	var start, end, total int64
	if _, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &start, &end, &total); err != nil {
		return fmt.Errorf("drime: bad Content-Range %q", cr)
	}
	if start != offset || end != offset+length-1 {
		return fmt.Errorf("drime: Content-Range %q does not cover bytes %d-%d", cr, offset, offset+length-1)
	}
	return nil
}

var _ storage.RangedReader = (*Provider)(nil)

// isRedirect reports whether status is a redirect carrying a
// Location to follow.
func isRedirect(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// Upload writes a file. Under 5 MiB it is one POST /uploads call;
// at or above 5 MiB it is the multipart flow (create, sign in
// batches of 8, PUT parts to presigned R2 URLs, complete, register).
// Unknown size (-1) is buffered up to 5 MiB in memory; beyond that
// it is spooled to a temp file so the multipart create still gets
// an exact size. Callers that know the size (every transfer in the
// app does) never touch disk.
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	parentRef, name := splitRef(ref)
	if name == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("drime: cannot upload to %q: no file name", ref))
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	var pid *int64
	if parentID != 0 {
		pid = &parentID
	}
	if size >= 0 && size < singleUploadLimit {
		data, err := io.ReadAll(io.LimitReader(r, singleUploadLimit))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		return p.simpleUpload(ctx, ref, name, pid, data)
	}
	if size < 0 {
		// Unknown size: buffer up to the simple limit; spill to a
		// temp file only when the file turns out to be large.
		data, err := io.ReadAll(io.LimitReader(r, singleUploadLimit+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if int64(len(data)) <= singleUploadLimit {
			return p.simpleUpload(ctx, ref, name, pid, data)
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
		return p.multipartUpload(ctx, ref, name, pid, f, st.Size())
	}
	return p.multipartUpload(ctx, ref, name, pid, r, size)
}

// spool writes the already-buffered head plus the rest of r to a
// temp file and returns its path.
func (p *Provider) spool(r io.Reader, head []byte) (string, error) {
	f, err := os.CreateTemp("", "zy-drive-drime-upload-*")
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

// simpleUpload is POST /uploads (multipart/form-data), files < 5 MiB.
// The whole body is in memory, so the shared client's retries can
// replay it. The returned entry's size is verified.
func (p *Provider) simpleUpload(ctx context.Context, ref, name string, parentID *int64, data []byte) (domain.Node, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", name)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if _, err := part.Write(data); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if parentID != nil {
		_ = w.WriteField("parentId", strconv.FormatInt(*parentID, 10))
	}
	_ = w.WriteField("workspaceId", strconv.Itoa(p.workspaceID))
	// v0.72.56: preserve the source mtime (lastModified, ms
	// since epoch — Drime stores it as client_last_modified);
	// absent = unchanged form.
	if t, ok := storage.UploadModTime(ctx); ok {
		_ = w.WriteField("lastModified", strconv.FormatInt(t.UnixMilli(), 10))
	}
	if err := w.Close(); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	bodyBytes := buf.Bytes()
	req, err := p.newRequest(ctx, http.MethodPost, p.apiBase+"/uploads", bytes.NewReader(bodyBytes))
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return domain.Node{}, p.wrap("Upload", p.readError(resp))
	}
	var out struct {
		FileEntry entry `json:"fileEntry"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if out.FileEntry.FileSize != int64(len(data)) {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"drime: size mismatch after upload: Drime says %d, local is %d",
			out.FileEntry.FileSize, len(data)))
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = out.FileEntry.ID
	p.mu.Unlock()
	return out.FileEntry.node(ref), nil
}

// multipartUpload runs the create → sign → PUT parts → complete →
// register flow for files >= 5 MiB. Parts are PUT sequentially to
// their presigned R2 URLs (no credential); a failed part is
// re-signed and retried (up to partAttempts). On any failure the
// server-side upload is best-effort aborted: the plain path keeps
// no resume state (use UploadResumable when the caller can retry
// from a seekable source).
func (p *Provider) multipartUpload(ctx context.Context, ref, name string, parentID *int64, r io.Reader, size int64) (domain.Node, error) {
	mime := mimeOf(name)
	ext := ""
	if i := strings.LastIndex(name, "."); i >= 0 && i < len(name)-1 {
		ext = strings.ToLower(name[i+1:])
	}
	key, uploadID, err := p.createMultipart(ctx, name, mime, size, ext, parentID)
	if err != nil {
		return domain.Node{}, err
	}
	node, err := p.multipartRun(ctx, ref, name, mime, ext, parentID, r, size, key, uploadID)
	if err != nil {
		// Best effort: do not leave an orphaned multipart upload.
		_ = p.abortMultipart(ctx, key, uploadID)
		return domain.Node{}, err
	}
	return node, nil
}

// createMultipart opens a server-side multipart session and returns
// the object key and upload id. Both are opaque server values: the
// key is the S3 object key, the upload id the session handle.
func (p *Provider) createMultipart(ctx context.Context, name, mime string, size int64, ext string, parentID *int64) (key, uploadID string, err error) {
	createBody := map[string]any{
		"filename": name, "mime": mime, "size": size,
		"extension": ext, "workspaceId": p.workspaceID,
	}
	if parentID != nil {
		createBody["parentId"] = *parentID
	}
	var created struct {
		Key      string `json:"key"`
		UploadID string `json:"uploadId"`
	}
	if err := p.doJSON(ctx, "Upload", http.MethodPost, p.apiBase+"/s3/multipart/create", createBody, &created); err != nil {
		return "", "", err
	}
	if created.Key == "" || created.UploadID == "" {
		return "", "", p.wrap("Upload", fmt.Errorf("drime: multipart create returned no key/uploadId"))
	}
	return created.Key, created.UploadID, nil
}

// abortMultipart asks the server to forget a session. Best effort:
// the caller ignores the error, because the upload already failed
// and the server expires unknown sessions on its own.
func (p *Provider) abortMultipart(ctx context.Context, key, uploadID string) error {
	return p.doJSON(ctx, "Upload", http.MethodPost, p.apiBase+"/s3/multipart/abort",
		map[string]any{"key": key, "uploadId": uploadID}, nil)
}

// completeAndRegister finishes a multipart upload (all parts
// present in done, keyed by part number with their ETags) and
// registers the file entry. It verifies the registered size.
func (p *Provider) completeAndRegister(ctx context.Context, ref, name, mime, ext string, parentID *int64, size int64, key, uploadID string, done map[int]string) (domain.Node, error) {
	totalParts := int((size + partSize - 1) / partSize)
	if len(done) != totalParts {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("drime: uploaded %d of %d parts", len(done), totalParts))
	}
	parts := make([]map[string]any, 0, totalParts)
	for n := 1; n <= totalParts; n++ {
		parts = append(parts, map[string]any{"PartNumber": n, "ETag": done[n]})
	}
	var completed struct {
		Location string `json:"location"`
	}
	if err := p.doJSON(ctx, "Upload", http.MethodPost, p.apiBase+"/s3/multipart/complete",
		map[string]any{"key": key, "uploadId": uploadID, "parts": parts}, &completed); err != nil {
		return domain.Node{}, err
	}
	uuidName := key[strings.LastIndex(key, "/")+1:]
	regBody := map[string]any{
		"filename": uuidName, "size": size, "clientName": name,
		"clientMime": mime, "clientExtension": ext, "workspaceId": p.workspaceID,
	}
	if parentID != nil {
		regBody["parentId"] = *parentID
	}
	// v0.72.56: same lastModified (ms) on the register call —
	// this one place covers both the plain multipart Upload
	// and UploadResumable, which share completeAndRegister.
	if t, ok := storage.UploadModTime(ctx); ok {
		regBody["lastModified"] = t.UnixMilli()
	}
	var reg struct {
		FileEntry entry `json:"fileEntry"`
	}
	if err := p.doJSON(ctx, "Upload", http.MethodPost, p.apiBase+"/s3/entries", regBody, &reg); err != nil {
		return domain.Node{}, err
	}
	if reg.FileEntry.FileSize != size {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"drime: size mismatch after register: Drime says %d, local is %d",
			reg.FileEntry.FileSize, size))
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = reg.FileEntry.ID
	p.mu.Unlock()
	return reg.FileEntry.node(ref), nil
}

func (p *Provider) multipartRun(ctx context.Context, ref, name, mime, ext string, parentID *int64, r io.Reader, size int64, key, uploadID string) (domain.Node, error) {
	totalParts := int((size + partSize - 1) / partSize)
	done := make(map[int]string, totalParts)
	buf := make([]byte, partSize)
	for batchStart := 1; batchStart <= totalParts; batchStart += signBatch {
		batchEnd := batchStart + signBatch - 1
		if batchEnd > totalParts {
			batchEnd = totalParts
		}
		var numbers []int
		for n := batchStart; n <= batchEnd; n++ {
			numbers = append(numbers, n)
		}
		urls, err := p.signParts(ctx, key, uploadID, numbers)
		if err != nil {
			return domain.Node{}, err
		}
		for _, n := range numbers {
			chunk, readErr := io.ReadFull(r, buf)
			if chunk > 0 {
				etag, err := p.putPart(ctx, key, uploadID, n, urls[n], buf[:chunk])
				if err != nil {
					return domain.Node{}, err
				}
				done[n] = etag
			}
			if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
				break
			}
			if readErr != nil {
				return domain.Node{}, p.wrap("Upload", readErr)
			}
		}
	}
	return p.completeAndRegister(ctx, ref, name, mime, ext, parentID, size, key, uploadID, done)
}

// signParts signs one batch of part numbers.
func (p *Provider) signParts(ctx context.Context, key, uploadID string, numbers []int) (map[int]string, error) {
	var resp struct {
		URLs []struct {
			PartNumber int    `json:"partNumber"`
			URL        string `json:"url"`
		} `json:"urls"`
	}
	if err := p.doJSON(ctx, "Upload", http.MethodPost, p.apiBase+"/s3/multipart/batch-sign-part-urls",
		map[string]any{"key": key, "uploadId": uploadID, "partNumbers": numbers}, &resp); err != nil {
		return nil, err
	}
	out := make(map[int]string, len(resp.URLs))
	for _, u := range resp.URLs {
		out[u.PartNumber] = u.URL
	}
	for _, n := range numbers {
		if out[n] == "" {
			return nil, p.wrap("Upload", fmt.Errorf("drime: no signed URL for part %d", n))
		}
	}
	return out, nil
}

// putPart PUTs one chunk to its presigned R2 URL (no credential).
// On failure it re-signs that part and retries, up to partAttempts.
func (p *Provider) putPart(ctx context.Context, key, uploadID string, n int, url string, chunk []byte) (string, error) {
	var lastErr error
	curURL := url
	for attempt := 0; attempt < partAttempts; attempt++ {
		if attempt > 0 {
			urls, err := p.signParts(ctx, key, uploadID, []int{n})
			if err != nil {
				return "", err
			}
			curURL = urls[n]
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, curURL, bytes.NewReader(chunk))
		if err != nil {
			return "", p.wrap("Upload", err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = int64(len(chunk))
		resp, err := p.partClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		etag := resp.Header.Get("ETag")
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("drime: part %d PUT returned %s", n, resp.Status)
			continue
		}
		if etag == "" {
			lastErr = fmt.Errorf("drime: part %d PUT returned no ETag", n)
			continue
		}
		return etag, nil
	}
	return "", p.wrap("Upload", fmt.Errorf("drime: part %d failed after %d attempts: %w", n, partAttempts, lastErr))
}

// Mkdir creates a folder. A folder that already exists is success:
// the error path re-checks with findChild, so a real failure (no
// permission, bad parent) still surfaces.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	parentRef, name := splitRef(ref)
	if name == "" {
		return p.wrap("Mkdir", fmt.Errorf("drime: cannot create folder %q: no name", ref))
	}
	parentID, err := p.resolve(ctx, parentRef)
	if err != nil {
		return err
	}
	body := map[string]any{"name": name}
	if parentID != 0 {
		body["parentId"] = parentID
	}
	var out struct {
		Folder entry `json:"folder"`
	}
	u := fmt.Sprintf("%s/folders?workspaceId=%d", p.apiBase, p.workspaceID)
	if err := p.doJSON(ctx, "Mkdir", http.MethodPost, u, body, &out); err != nil {
		if id, ferr := p.findChild(ctx, parentID, name); ferr == nil {
			p.mu.Lock()
			p.idMap[cleanRef(ref)] = id
			p.mu.Unlock()
			return nil
		}
		return err
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = out.Folder.ID
	p.mu.Unlock()
	return nil
}

// Rename moves/renames within the same provider. A same-folder
// rename is one PUT; a cross-folder move is POST /move plus a PUT
// when the name also changes.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	id, err := p.resolve(ctx, src)
	if err != nil {
		return err
	}
	srcParentRef, srcName := splitRef(src)
	dstParentRef, dstName := splitRef(dst)
	if dstName == "" {
		return p.wrap("Rename", fmt.Errorf("drime: cannot rename to %q: no file name", dst))
	}
	srcParentID, err := p.resolve(ctx, srcParentRef)
	if err != nil {
		return err
	}
	dstParentID, err := p.resolve(ctx, dstParentRef)
	if err != nil {
		return err
	}
	if srcParentID != dstParentID {
		var dstID any
		if dstParentID != 0 {
			dstID = dstParentID
		}
		u := fmt.Sprintf("%s/file-entries/move?workspaceId=%d", p.apiBase, p.workspaceID)
		var out struct {
			Entries []entry `json:"entries"`
		}
		if err := p.doJSON(ctx, "Rename", http.MethodPost, u,
			map[string]any{"entryIds": []int64{id}, "destinationId": dstID}, &out); err != nil {
			return err
		}
	}
	if srcName != dstName {
		var out struct {
			FileEntry entry `json:"fileEntry"`
		}
		u := fmt.Sprintf("%s/file-entries/%d?workspaceId=%d", p.apiBase, id, p.workspaceID)
		if err := p.doJSON(ctx, "Rename", http.MethodPut, u,
			map[string]any{"name": dstName}, &out); err != nil {
			return err
		}
	}
	p.invalidate(src, dst)
	return nil
}

// Delete moves one node to trash (never permanent: DeleteToTrash).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := p.doJSON(ctx, "Delete", http.MethodPost, p.apiBase+"/file-entries/delete",
		map[string]any{"entryIds": []int64{id}, "deleteForever": false}, &out); err != nil {
		return err
	}
	p.invalidate(ref)
	return nil
}

// --- optional interfaces ---

// Search implements storage.Searcher on the list endpoint's query
// filter. Result paths are rebuilt by walking parent ids, so the
// returned refs are operable (unlike name-only refs). A hit whose
// path cannot be rebuilt is skipped, never silently downgraded to
// a bare file name (#14): same-named files in different folders
// would collide on ref, and the frontend would open the wrong one.
// A 429 mid-rebuild aborts the whole search as rate-limited, so no
// further request goes to the throttled server.
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	var all []entry
	page := 1
	for {
		u := fmt.Sprintf("%s/drive/file-entries?workspaceId=%d&perPage=50&page=%d&query=%s",
			p.apiBase, p.workspaceID, page, url.QueryEscape(query))
		var resp struct {
			Data     []entry `json:"data"`
			LastPage int     `json:"last_page"`
		}
		if err := p.doJSON(ctx, "Search", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		all = append(all, resp.Data...)
		if resp.LastPage == 0 || page >= resp.LastPage {
			break
		}
		page++
	}
	out := make([]domain.Node, 0, len(all))
	for _, e := range all {
		ref, err := p.rebuildPath(ctx, e)
		if err != nil {
			// #14: never fall back to the bare name. A
			// rate limit stops the search outright — the
			// caller marks the mount throttled for the
			// session and no more request is sent to this
			// server. Any other rebuild failure (parent
			// gone, 404, network) drops just this hit and
			// logs why, so the failure is diagnosable
			// instead of silently producing a wrong ref.
			if shttp.IsRateLimited(err) {
				return nil, err
			}
			log.Printf("drime: search: skip hit %q (id %d): rebuild path failed: %v", e.Name, e.ID, err)
			continue
		}
		out = append(out, e.node(ref))
	}
	return out, nil
}

// rebuildPath walks parent ids up to the root to rebuild a display
// path for a search hit. Up to 32 levels; anything deeper or any
// failed lookup is an error — the caller decides what to do with
// the hit, this function never invents a path.
func (p *Provider) rebuildPath(ctx context.Context, e entry) (string, error) {
	parts := []string{e.Name}
	cur := e.ParentID
	for depth := 0; depth < 32 && cur != nil; depth++ {
		parent, err := p.getModel(ctx, "Search", *cur)
		if err != nil {
			return "", err
		}
		parts = append([]string{parent.Name}, parts...)
		cur = parent.ParentID
	}
	if cur != nil {
		// Deeper than 32 levels: a partial path would point
		// at the wrong directory, so this is a failure, not a
		// shorter answer.
		return "", fmt.Errorf("drime: search: path for %q is deeper than 32 levels", e.Name)
	}
	return strings.Join(parts, "/"), nil
}

// shareLink is the Drime shareable-link object: the public hash
// plus the optional expiry the API reports (null when unset).
type shareLink struct {
	Hash      string  `json:"hash"`
	ExpiresAt *string `json:"expires_at"`
}

// info builds the storage.ShareInfo for a link: the public URL
// plus the real expiry when the API reported one.
func (l *shareLink) info() storage.ShareInfo {
	info := storage.ShareInfo{URL: "https://app.drime.cloud/drive/shares/" + l.Hash}
	if l.ExpiresAt != nil {
		if t, err := parseTime(*l.ExpiresAt); err == nil {
			info.ExpiresAt = t
		}
	}
	return info
}

// Share implements storage.Sharer via the shareable link: an
// existing link is reused, otherwise one is created (download
// allowed, edit not).
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	var got struct {
		Link *shareLink `json:"link"`
	}
	u := fmt.Sprintf("%s/file-entries/%d/shareable-link", p.apiBase, id)
	if err := p.doJSON(ctx, "Share", http.MethodGet, u, nil, &got); err != nil {
		// No link yet (404) is not a failure: create one below.
		// Any other error (auth, rate limit) must surface.
		if !strings.Contains(err.Error(), "404") {
			return storage.ShareInfo{}, err
		}
	} else if got.Link != nil && got.Link.Hash != "" {
		return got.Link.info(), nil
	}
	var created struct {
		Link shareLink `json:"link"`
	}
	if err := p.doJSON(ctx, "Share", http.MethodPost, u,
		map[string]any{"allow_download": true, "allow_edit": false}, &created); err != nil {
		return storage.ShareInfo{}, err
	}
	if created.Link.Hash == "" {
		return storage.ShareInfo{}, p.wrap("Share", fmt.Errorf("drime: share link created but no hash returned"))
	}
	return created.Link.info(), nil
}

// RevokeShare implements storage.ShareRevoker via DELETE
// .../shareable-link (docs: "Delete Shareable Link"). A 404
// means there is no link to revoke: success, not an error (the
// same reading as Share's GET).
func (p *Provider) RevokeShare(ctx context.Context, ref string) error {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/file-entries/%d/shareable-link", p.apiBase, id)
	if err := p.doJSON(ctx, "RevokeShare", http.MethodDelete, u, nil, nil); err != nil {
		if strings.Contains(err.Error(), "404") {
			return nil
		}
		return err
	}
	return nil
}

// Thumbnail implements storage.Thumber from the entry's signed
// thumbnail_url (valid 7 days, null when the file has none).
func (p *Provider) Thumbnail(ctx context.Context, ref string) (string, error) {
	id, err := p.resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	e, err := p.getModel(ctx, "Thumbnail", id)
	if err != nil {
		return "", err
	}
	if e.ThumbnailURL == "" {
		return "", p.wrap("Thumbnail", fmt.Errorf("drime: %s has no thumbnail", ref))
	}
	return e.ThumbnailURL, nil
}

// Quota implements storage.QuotaSource via GET /user/space-usage
// (Drime API docs, "Get Space Usage"): {"used": <bytes>,
// "available": <bytes>} for this mount's workspace. The total is
// used + available — the API reports no separate total field, so
// this sum is the documented total, not an invention.
func (p *Provider) Quota(ctx context.Context) (used, total int64, err error) {
	var resp struct {
		Used      int64 `json:"used"`
		Available int64 `json:"available"`
	}
	u := fmt.Sprintf("%s/user/space-usage?workspaceId=%d", p.apiBase, p.workspaceID)
	if err := p.doJSON(ctx, "Quota", http.MethodGet, u, nil, &resp); err != nil {
		return 0, 0, err
	}
	return resp.Used, resp.Used + resp.Available, nil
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
	_ storage.Provider    = (*Provider)(nil)
	_ storage.Searcher    = (*Provider)(nil)
	_ storage.Sharer      = (*Provider)(nil)
	_ storage.Thumber     = (*Provider)(nil)
	_ storage.QuotaSource = (*Provider)(nil)
)
