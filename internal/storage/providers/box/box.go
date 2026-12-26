// SPDX-License-Identifier: MPL-2.0
// Package box implements storage.Provider for Box using the
// official Box API v2 over plain HTTP (no third-party SDK).
//
// Endpoints (api.box.com/2.0 for metadata, upload.box.com/api/2.0
// for content). Auth is Bearer + OAuth2 refresh via
// internal/storage/oauth (single-flight TokenSource, refresh once
// on 401 via the shared http client hook). Box's token endpoint
// requires a client secret at exchange time, so there is no
// built-in one-click app for Box: the wizard uses the user's own
// app (Client ID + Secret), see docs/oauth-apps/box.md.
//   - List: GET /folders/{id}/items, paged by limit/offset.
//   - Upload: POST /files/content (multipart/form-data) up to
//     50 MiB; at or above 20 MiB the chunked upload session is
//     used instead (POST /files/upload_sessions, PUT parts with
//     Content-Range + SHA-1 Digest, POST .../commit). The session
//     lasts 7 days and is persisted in SQLite with its committed
//     part list, so a failed chunked upload resumes from the last
//     confirmed part instead of restarting from zero
//     (UploadResumable, v0.23.0; SupportsResumableUpload is true).
//     A failed upload never aborts the server session: only an
//     explicit user cancel would, and no cancel entry point
//     exists yet.
//   - Download: GET /files/{id}/content (302 to a temporary URL;
//     the client follows it; the Authorization header is not
//     forwarded cross-host by Go, which is what the redirect
//     wants).
//   - Quota: GET /users/me (space_used / space_amount).
//   - Box is ID-based: files and folders carry string ids, refs
//     are display paths ("a/b/c.jpg", "" is the root, id "0"),
//     resolved to ids through a path -> id cache, like Drime.
//   - Delete moves to trash (Box's default); folders delete
//     recursively (recursive=true).
//   - Trash: GET /folders/trash/items (limit/offset paged);
//     GET /files/{id}/trash or /folders/{id}/trash to identify
//     a trashed item; POST /files/{id} or /folders/{id} to
//     restore ({} = in place, {"parent": {"id": "0"}} = root);
//     DELETE /files/{id}/trash or /folders/{id}/trash to
//     permanently delete. Trash items carry a real trashed_at
//     and path_collection (the original path) — unlike Drive
//     and OneDrive, no timestamp has to be approximated. The
//     Favorites collection (/collections/{id}/items) is a
//     different thing entirely and is never the trash.
//   - Search: GET /search (content search; the driver filters to
//     the name when the server matches content too).
package box

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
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
	defaultAPIBase    = "https://api.box.com/2.0"
	defaultUploadBase = "https://upload.box.com/api/2.0"
	// chunkedMinSize is the smallest file that may use an upload
	// session (Box requires >= 20 MiB for sessions).
	chunkedMinSize = 20 << 20
	// listLimit is the page size for folder listings.
	listLimit = 1000
)

// Provider is a Box-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own
// token, its own TokenSource and its own http client, so two Box
// accounts can never share state.
type Provider struct {
	apiBase    string
	uploadBase string
	tokens     *oauth.TokenSource
	client     *shttp.Client
	mountID    string       // "" while the mount is unsaved; keys resume sessions
	store      upload.Store // nil = resume disabled (fresh session, retained on failure)

	mu     sync.Mutex
	idMap  map[string]string // display path ("/a/b") -> Box id
	dirMap map[string]bool   // display path -> is a folder

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex
}

// New builds a Box provider. cfg.Token is the OAuth access token
// (memory only). cfg.Extra may carry refresh_token / client_id /
// client_secret for refresh; without them an expired token is
// fatal and the user must re-authorise. cfg.Extra["api_base"] /
// ["upload_base"] override the API endpoints (tests; normally
// empty).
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
		return nil, fmt.Errorf("box: access token or refresh token is required")
	}
	var refresher oauth.Refresher
	if cfg.Extra["refresh_token"] != "" {
		tokenURL := cfg.Extra["token_url"]
		if tokenURL == "" {
			tokenURL = "https://api.box.com/oauth2/token"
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
		tokens:      ts,
		mountID:     cfg.MountID,
		store:       cfg.ResumeStore,
		idMap:       map[string]string{},
		dirMap:      map[string]bool{},
		resumeLocks: map[string]*sync.Mutex{},
	}
	p.client = shttp.NewWithProxy(nil, cfg.Proxy)
	// The Authorization header is attached by the transport on
	// EVERY attempt, not when the request is built: after a 401
	// the shared client refreshes the token once and replays the
	// request, and the replay must carry the NEW token (see the
	// Drime driver, which does it the same way).
	p.client.HTTP = &http.Client{
		Timeout:   120 * time.Second,
		Transport: authTransport{base: netproxy.TransportOrShared(cfg.Proxy), tokens: ts},
	}
	if refresher != nil {
		p.client.OnAuthExpired = func(ctx context.Context) error {
			_, err := ts.Refresh(ctx)
			return err
		}
	}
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

// Search implements storage.Searcher via the Box search API
// (v0.21.0, §21: the assertion locks the live-search contract —
// Box's Search is real server-side search, name-filtered).
var _ storage.Searcher = (*Provider)(nil)

// ListTrash / RestoreTrash / DeleteTrashForever implement
// storage.TrashLister (v0.68.0, trash page).
var _ storage.TrashLister = (*Provider)(nil)

// Caps declares Box capabilities.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
		SupportsServerSideCopy:  false,
		SupportsVersions:        false,
		SupportsShare:           true,
		SupportsRevokeShare:     true,
		SupportsTrashList:       true, // v0.68.0, trash page: /folders/trash/items + POST restore + DELETE /trash
		SupportsSearch:          true,
		SupportsDelta:           false,
		SupportsThumbnail:       true, // official thumbnail API (thumb.go)
		SupportsResumableUpload: true, // chunked sessions persist in SQLite (id + part_size + expiry + committed parts) and resume across restarts (v0.23.0)
		SupportsEncryption:      false,
		SupportsStorageClass:    false,
		SupportsPresignedURL:    false, // Box uses temporary download links instead
		SupportsPreserveModTime: true,  // v0.72.56: attributes.content_modified_at on upload/commit; node ModTime reads it back first
		IDBased:                 true,
		MaxFileSize:             50 << 30,           // 50 GiB via upload sessions (Box limit)
		MinPartSize:             boxTypicalPartSize, // Box picks the part size per session (8 MiB in practice); the session's real part_size governs
		MaxPathLen:              255,                // file names limited to 255 characters
	}
}

// --- wire types ---

type boxItem struct {
	Type       string `json:"type"` // "file" or "folder"
	ID         string `json:"id"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modified_at"`
	// ContentModifiedAt is the client-declared content mtime
	// (v0.72.56, set from the source file at upload); null/""
	// when the uploader never declared one. It is the file's
	// real ModTime — modified_at is when Box last touched the
	// item (upload/rename/share), so node() prefers this.
	ContentModifiedAt string `json:"content_modified_at"`
	CreatedAt         string `json:"created_at"`
	SHA1              string `json:"sha1"`
	// TrashedAt is the time the item was put in the trash
	// (trash items only; null otherwise). Box is the one
	// provider that reports a real deletion timestamp — no
	// approximation from the modified time is needed.
	TrashedAt string `json:"trashed_at,omitempty"`
	// Parent is the folder the item lives in — for a trashed
	// item, its original parent (null when Box cannot tell).
	Parent *struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"parent,omitempty"`
	// PathCollection is the chain of ancestors, root first —
	// for a trashed item, the original path (Search reuses
	// the same shape for its own path_collection).
	PathCollection *struct {
		Entries []struct {
			Name string `json:"name"`
		} `json:"entries"`
	} `json:"path_collection,omitempty"`
	// SharedLink is present when the item has a shared link
	// (null otherwise). Only its presence is read.
	SharedLink *struct {
		URL string `json:"url"`
	} `json:"shared_link,omitempty"`
}

func (e boxItem) node(ref string) domain.Node {
	n := domain.Node{
		Ref:      ref,
		StableID: e.ID,
		Path:     "/" + strings.Trim(ref, "/"),
		Name:     e.Name,
		IsDir:    e.Type == "folder",
		Size:     -1,
		Mime:     mimeOf(e.Name),
		Extra:    map[string]string{"boxId": e.ID},
	}
	if e.Type == "file" {
		n.Size = e.Size
		if e.SHA1 != "" {
			n.Hash = e.SHA1
			n.HashKind = "sha1"
		}
	}
	if t, err := time.Parse(time.RFC3339, e.ContentModifiedAt); err == nil {
		n.ModTime = t
	} else if t, err := time.Parse(time.RFC3339, e.ModifiedAt); err == nil {
		n.ModTime = t
	}
	if t, err := time.Parse(time.RFC3339, e.CreatedAt); err == nil {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	if e.SharedLink != nil {
		n.Shared = true
	}
	if ref == "" {
		n.Path = "/"
		n.Name = ""
	}
	return n
}

// --- request helpers ---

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

// doJSON sends a JSON request to the Box API and decodes the
// response into out. A non-2xx status is a Box API error.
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
		Type    string `json:"type"`
		Status  int    `json:"status"`
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &body)
	msg := body.Message
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if msg == "" {
		msg = resp.Status
	}
	return fmt.Errorf("box api %d: %s", resp.StatusCode, msg)
}

func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return &storage.ProviderError{Op: op, Provider: "box", Err: err}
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

// resolve returns the Box id and folder flag for a display path,
// walking from the root with per-folder listings. "" and "/" are
// the root (id "0"). Results are cached in idMap/dirMap; Rename
// and Delete invalidate the affected paths.
func (p *Provider) resolve(ctx context.Context, ref string) (string, bool, error) {
	ref = strings.Trim(ref, "/")
	if ref == "" {
		return "0", true, nil
	}
	p.mu.Lock()
	if id, ok := p.idMap[cleanRef(ref)]; ok {
		isDir := p.dirMap[cleanRef(ref)]
		p.mu.Unlock()
		return id, isDir, nil
	}
	p.mu.Unlock()
	// Walk down from the root, listing each parent once.
	parts := strings.Split(ref, "/")
	parentID := "0"
	var parentRef string
	for i, name := range parts {
		items, err := p.listChildren(ctx, parentID)
		if err != nil {
			return "", false, err
		}
		var found *boxItem
		for _, it := range items {
			if it.Name == name {
				c := it
				found = &c
				break
			}
		}
		if found == nil {
			return "", false, p.wrap("List", fmt.Errorf("box: no such file or folder: %q: %w", ref, storage.ErrNotFound))
		}
		curRef := parentRef + "/" + name
		if i == len(parts)-1 {
			p.mu.Lock()
			p.idMap[cleanRef(curRef)] = found.ID
			p.dirMap[cleanRef(curRef)] = found.Type == "folder"
			p.mu.Unlock()
			return found.ID, found.Type == "folder", nil
		}
		if found.Type != "folder" {
			return "", false, p.wrap("List", fmt.Errorf("box: %q is not a folder", curRef))
		}
		parentID = found.ID
		parentRef = curRef
	}
	return "", false, p.wrap("List", fmt.Errorf("box: no such file or folder: %q", ref))
}

func (p *Provider) invalidate(refs ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ref := range refs {
		ref = cleanRef(ref)
		for k := range p.idMap {
			if k == ref || strings.HasPrefix(k, ref+"/") {
				delete(p.idMap, k)
				delete(p.dirMap, k)
			}
		}
	}
}

func (p *Provider) listChildren(ctx context.Context, parentID string) ([]boxItem, error) {
	var out []boxItem
	offset := 0
	for {
		u := fmt.Sprintf("%s/folders/%s/items?limit=%d&offset=%d&fields=id,type,name,size,modified_at,content_modified_at,created_at,sha1,shared_link",
			p.apiBase, url.PathEscape(parentID), listLimit, offset)
		var resp struct {
			TotalCount int       `json:"total_count"`
			Entries    []boxItem `json:"entries"`
		}
		if err := p.doJSON(ctx, "List", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		out = append(out, resp.Entries...)
		if len(out) >= resp.TotalCount || len(resp.Entries) == 0 {
			break
		}
		offset += len(resp.Entries)
	}
	return out, nil
}

// --- Provider methods ---

func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !isDir {
		n, err := p.Stat(ctx, ref)
		if err != nil {
			return nil, err
		}
		return []domain.Node{n}, nil
	}
	items, err := p.listChildren(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Node, 0, len(items))
	base := strings.Trim(ref, "/")
	for _, it := range items {
		childRef := it.Name
		if base != "" {
			childRef = base + "/" + it.Name
		}
		out = append(out, it.node(childRef))
		p.mu.Lock()
		p.idMap[cleanRef(childRef)] = it.ID
		p.dirMap[cleanRef(childRef)] = it.Type == "folder"
		p.mu.Unlock()
	}
	return out, nil
}

func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return domain.Node{}, err
	}
	kind := "files"
	if isDir {
		kind = "folders"
	}
	var item boxItem
	u := fmt.Sprintf("%s/%s/%s?fields=id,type,name,size,modified_at,content_modified_at,created_at,sha1,shared_link", p.apiBase, kind, url.PathEscape(id))
	if err := p.doJSON(ctx, "Stat", http.MethodGet, u, nil, &item); err != nil {
		return domain.Node{}, err
	}
	return item.node(strings.Trim(ref, "/")), nil
}

func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if isDir {
		return nil, p.wrap("OpenRead", fmt.Errorf("box: %q is a folder", ref))
	}
	req, err := p.newRequest(ctx, http.MethodGet, p.apiBase+"/files/"+url.PathEscape(id)+"/content", nil)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, p.wrap("OpenRead", p.readError(resp))
	}
	return resp.Body, nil
}

// OpenReadRange implements storage.RangedReader (Phase 3): the
// content endpoint GET carries a Range header, which the client
// also forwards across the endpoint's 302 to the temporary
// download URL (Go only strips Authorization/Cookie on a
// cross-host redirect, not Range). A 200 (Range ignored) is an
// error, never a stream of byte 0 — the preview proxy falls back
// to OpenRead + discard on error, so the read stays correct,
// just slower.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	st, err := p.Stat(ctx, ref)
	if err != nil {
		return nil, err
	}
	if st.IsDir {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("box: %q is a folder", ref))
	}
	size := st.Size
	if offset < 0 || offset >= size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("box: offset %d out of range for size %d", offset, size))
	}
	if length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("box: length %d must be positive", length))
	}
	if offset+length > size {
		length = size - offset
	}
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return nil, err
	}
	if isDir {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("box: %q is a folder", ref))
	}
	req, err := p.newRequest(ctx, http.MethodGet, p.apiBase+"/files/"+url.PathEscape(id)+"/content", nil)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		return nil, p.wrap("OpenReadRange", fmt.Errorf("box: ranged download http %d (server ignored Range?)", resp.StatusCode))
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
		return fmt.Errorf("box: bad Content-Range %q", cr)
	}
	if start != offset || end != offset+length-1 {
		return fmt.Errorf("box: Content-Range %q does not cover bytes %d-%d", cr, offset, offset+length-1)
	}
	return nil
}

var _ storage.RangedReader = (*Provider)(nil)

// Mkdir creates a folder. A folder that already exists is success:
// the error path re-checks with resolve, so a real failure (no
// permission, bad parent) still surfaces.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	parentRef, name := splitRef(ref)
	if name == "" {
		return p.wrap("Mkdir", fmt.Errorf("box: cannot create folder %q: no name", ref))
	}
	parentID, _, err := p.resolve(ctx, parentRef)
	if err != nil {
		return err
	}
	var out boxItem
	if err := p.doJSON(ctx, "Mkdir", http.MethodPost, p.apiBase+"/folders",
		map[string]any{"name": name, "parent": map[string]any{"id": parentID}}, &out); err != nil {
		if _, _, ferr := p.resolve(ctx, ref); ferr == nil {
			return nil
		}
		return err
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = out.ID
	p.dirMap[cleanRef(ref)] = true
	p.mu.Unlock()
	return nil
}

// Rename moves/renames within the same provider. A same-folder
// rename is one PUT; a cross-folder move adds the new parent id.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	id, isDir, err := p.resolve(ctx, src)
	if err != nil {
		return err
	}
	srcParentRef, srcName := splitRef(src)
	dstParentRef, dstName := splitRef(dst)
	if dstName == "" {
		return p.wrap("Rename", fmt.Errorf("box: cannot rename to %q: no file name", dst))
	}
	dstParentID, _, err := p.resolve(ctx, dstParentRef)
	if err != nil {
		return err
	}
	kind := "files"
	if isDir {
		kind = "folders"
	}
	body := map[string]any{}
	if srcName != dstName {
		body["name"] = dstName
	}
	if srcParentRef != dstParentRef {
		body["parent"] = map[string]any{"id": dstParentID}
	}
	if len(body) == 0 {
		return nil
	}
	var out boxItem
	u := fmt.Sprintf("%s/%s/%s", p.apiBase, kind, url.PathEscape(id))
	if err := p.doJSON(ctx, "Rename", http.MethodPut, u, body, &out); err != nil {
		return err
	}
	p.invalidate(src, dst)
	return nil
}

// Delete moves one node to trash (Box's default; folders delete
// recursively).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	kind := "files"
	u := p.apiBase + "/files/" + url.PathEscape(id)
	if isDir {
		kind = "folders"
		u = p.apiBase + "/folders/" + url.PathEscape(id) + "?recursive=true"
	}
	_ = kind
	if err := p.doJSON(ctx, "Delete", http.MethodDelete, u, nil, nil); err != nil {
		return err
	}
	p.invalidate(ref)
	return nil
}

// --- optional interfaces: trash ---

// ListTrash implements storage.TrashLister (v0.68.0, trash page):
// GET /folders/trash/items, paged by limit/offset. Ref is the
// Box id — trash operations take IDs, never display paths.
// DeletedAt is the real trashed_at Box reports (unlike Drive /
// OneDrive, which have to approximate from the modified time);
// it falls back to modified_at when Box leaves it null.
// OriginalPath is rebuilt from path_collection (the original
// ancestors, root first); "" when Box reports none. This is
// the trash — not the Favorites collection, which is a
// separate /collections/{id}/items listing and is never read
// here.
func (p *Provider) ListTrash(ctx context.Context) ([]storage.TrashItem, error) {
	var out []storage.TrashItem
	offset := 0
	for {
		u := fmt.Sprintf("%s/folders/trash/items?limit=%d&offset=%d&fields=id,type,name,size,modified_at,content_modified_at,created_at,trashed_at,parent,path_collection",
			p.apiBase, listLimit, offset)
		var resp struct {
			TotalCount int       `json:"total_count"`
			Entries    []boxItem `json:"entries"`
		}
		if err := p.doJSON(ctx, "ListTrash", http.MethodGet, u, nil, &resp); err != nil {
			return nil, err
		}
		for _, e := range resp.Entries {
			it := storage.TrashItem{
				Ref:   e.ID,
				Name:  e.Name,
				IsDir: e.Type == "folder",
				Size:  -1,
			}
			if !it.IsDir {
				it.Size = e.Size
			}
			if t, err := time.Parse(time.RFC3339, e.TrashedAt); err == nil {
				it.DeletedAt = t
			} else if t, err := time.Parse(time.RFC3339, e.ModifiedAt); err == nil {
				it.DeletedAt = t
			}
			if e.PathCollection != nil && len(e.PathCollection.Entries) > 0 {
				var parts []string
				for _, pe := range e.PathCollection.Entries {
					if pe.Name != "" {
						parts = append(parts, pe.Name)
					}
				}
				parts = append(parts, e.Name)
				it.OriginalPath = "/" + strings.Join(parts, "/")
			}
			out = append(out, it)
		}
		if len(out) >= resp.TotalCount || len(resp.Entries) == 0 {
			break
		}
		offset += len(resp.Entries)
	}
	return out, nil
}

// trashedItem identifies one trashed item by id: Box has no
// single "trashed item" endpoint, so a file is probed first
// (GET /files/{id}/trash) and then a folder (GET
// /folders/{id}/trash). kind is "files" or "folders" — the
// segment RestoreTrash / DeleteTrashForever must use. Both
// probes 404ing means the id is not in the trash at all (live,
// permanently deleted, or never existed).
func (p *Provider) trashedItem(ctx context.Context, op, ref string) (boxItem, string, error) {
	var item boxItem
	if err := p.doJSON(ctx, op, http.MethodGet,
		p.apiBase+"/files/"+url.PathEscape(ref)+"/trash?fields=id,type,name,size,modified_at,content_modified_at,created_at,trashed_at,parent,path_collection",
		nil, &item); err == nil {
		return item, "files", nil
	} else if !strings.Contains(err.Error(), "404") {
		return boxItem{}, "", err
	}
	if err := p.doJSON(ctx, op, http.MethodGet,
		p.apiBase+"/folders/"+url.PathEscape(ref)+"/trash?fields=id,type,name,size,modified_at,content_modified_at,created_at,trashed_at,parent,path_collection",
		nil, &item); err != nil {
		if strings.Contains(err.Error(), "404") {
			return boxItem{}, "", p.wrap(op, fmt.Errorf("box: no such trashed item: %q: %w", ref, storage.ErrNotFound))
		}
		return boxItem{}, "", err
	}
	return item, "folders", nil
}

// RestoreTrash implements storage.TrashLister: POST
// /files/{id} (or /folders/{id}) with {} restores the item in
// place; {"parent": {"id": "0"}} restores it to the root.
// The original parent is checked first — a 404 on it means it
// is gone or itself trashed, and the restore goes to the root
// instead of failing, per the trash page contract (the same
// fallback Drive and OneDrive use). A name taken in the
// original folder is not handled: Box answers 409 and the
// error surfaces, like on the other drivers.
func (p *Provider) RestoreTrash(ctx context.Context, ref string) (bool, error) {
	item, kind, err := p.trashedItem(ctx, "RestoreTrash", ref)
	if err != nil {
		return false, err
	}
	restoreToRoot := false
	if item.Parent != nil && item.Parent.ID != "" && item.Parent.ID != "0" {
		var parent boxItem
		if err := p.doJSON(ctx, "RestoreTrash", http.MethodGet,
			p.apiBase+"/folders/"+url.PathEscape(item.Parent.ID)+"?fields=id,type,name,item_status",
			nil, &parent); err != nil {
			// A 404 means the parent is gone (permanently
			// deleted) or itself trashed — a live folder
			// answers 200. Any other error is real and
			// fails the restore.
			if strings.Contains(err.Error(), "404") {
				restoreToRoot = true
			} else {
				return false, err
			}
		}
	}
	body := map[string]any{}
	if restoreToRoot {
		body["parent"] = map[string]any{"id": "0"}
	}
	u := p.apiBase + "/" + kind + "/" + url.PathEscape(item.ID)
	if err := p.doJSON(ctx, "RestoreTrash", http.MethodPost, u, body, nil); err != nil {
		return false, err
	}
	return restoreToRoot, nil
}

// DeleteTrashForever implements storage.TrashLister: DELETE
// /files/{id}/trash (or /folders/{id}/trash) permanently
// deletes the trashed item — the /trash suffix matters: a
// plain DELETE would only move a live item to the trash.
// Irreversible; the app layer asks the user to confirm first.
func (p *Provider) DeleteTrashForever(ctx context.Context, ref string) error {
	item, kind, err := p.trashedItem(ctx, "DeleteTrashForever", ref)
	if err != nil {
		return err
	}
	u := p.apiBase + "/" + kind + "/" + url.PathEscape(item.ID) + "/trash"
	if err := p.doJSON(ctx, "DeleteTrashForever", http.MethodDelete, u, nil, nil); err != nil {
		return err
	}
	return nil
}

// Search searches by name (Box's search also matches content; the
// driver keeps only name matches, so a content hit does not
// surprise the user with a file whose name says nothing).
func (p *Provider) Search(ctx context.Context, query string) ([]domain.Node, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	u := fmt.Sprintf("%s/search?query=%s&type=file&limit=100&offset=0&fields=id,type,name,size,modified_at,content_modified_at,created_at,sha1,shared_link",
		p.apiBase, url.QueryEscape(query))
	var resp struct {
		TotalCount int `json:"total_count"`
		Entries    []struct {
			boxItem
		} `json:"entries"`
	}
	if err := p.doJSON(ctx, "Search", http.MethodGet, u, nil, &resp); err != nil {
		return nil, err
	}
	var out []domain.Node
	for _, e := range resp.Entries {
		if !strings.Contains(strings.ToLower(e.Name), strings.ToLower(query)) {
			continue
		}
		var parts []string
		if e.PathCollection != nil {
			for _, pe := range e.PathCollection.Entries {
				if pe.Name != "" {
					parts = append(parts, pe.Name)
				}
			}
		}
		parts = append(parts, e.Name)
		ref := strings.Join(parts, "/")
		out = append(out, e.node(ref))
	}
	return out, nil
}

// Quota returns (used, total) in bytes from GET /users/me.
// space_amount <= 0 means the account reports no total.
func (p *Provider) Quota(ctx context.Context) (int64, int64, error) {
	var me struct {
		SpaceUsed   int64 `json:"space_used"`
		SpaceAmount int64 `json:"space_amount"`
	}
	if err := p.doJSON(ctx, "Quota", http.MethodGet, p.apiBase+"/users/me", nil, &me); err != nil {
		return 0, 0, err
	}
	return me.SpaceUsed, me.SpaceAmount, nil
}

// Share implements storage.Sharer: returns a public shared link
// for a file, creating one (open access) when none exists, via
// PUT /2.0/files/{id} with {"shared_link": {"access": "open"}}
// — Box has no /shared_links endpoint. Box links have no expiry
// unless one is set, so ExpiresAt stays zero.
//
// The PUT asks for ?fields=shared_link explicitly: shared_link
// is NOT in Box's default field set, so a bare PUT answers with
// a file object that has no shared_link.url at all — the old
// code then reported failure for a link that was in fact created.
// If the PUT still comes back without a URL (a server that
// ignores the fields query), Share re-reads the file once with
// the same fields query instead of failing.
func (p *Provider) Share(ctx context.Context, ref string) (storage.ShareInfo, error) {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return storage.ShareInfo{}, err
	}
	if isDir {
		return storage.ShareInfo{}, p.wrap("Share", fmt.Errorf("box: cannot share a folder %q (files only)", ref))
	}
	var out struct {
		SharedLink struct {
			URL string `json:"url"`
		} `json:"shared_link"`
	}
	u := p.apiBase + "/files/" + url.PathEscape(id) + "?fields=shared_link"
	if err := p.doJSON(ctx, "Share", http.MethodPut, u,
		map[string]any{"shared_link": map[string]any{"access": "open"}}, &out); err != nil {
		return storage.ShareInfo{}, err
	}
	if out.SharedLink.URL == "" {
		// The PUT succeeded (the link exists server-side) but
		// the response carried no shared_link: re-read the file
		// once with the fields query rather than reporting a
		// failure for a link that was actually created.
		if err := p.doJSON(ctx, "Share", http.MethodGet, u, nil, &out); err != nil {
			return storage.ShareInfo{}, err
		}
	}
	if out.SharedLink.URL == "" {
		return storage.ShareInfo{}, p.wrap("Share", fmt.Errorf("box: the server returned no shared link for %q", ref))
	}
	return storage.ShareInfo{URL: out.SharedLink.URL}, nil
}

// RevokeShare implements storage.ShareRevoker: Box removes a
// shared link by updating the file with {"shared_link": null}
// (developer.box.com, "Remove Shared Link"). Folders are refused
// for symmetry with Share, which only shares files. Removing a
// link that does not exist is a no-op on Box's side.
func (p *Provider) RevokeShare(ctx context.Context, ref string) error {
	id, isDir, err := p.resolve(ctx, ref)
	if err != nil {
		return err
	}
	if isDir {
		return p.wrap("RevokeShare", fmt.Errorf("box: cannot revoke a share link on a folder %q (files only)", ref))
	}
	u := p.apiBase + "/files/" + url.PathEscape(id)
	return p.doJSON(ctx, "RevokeShare", http.MethodPut, u,
		map[string]any{"shared_link": nil}, nil)
}

func mimeOf(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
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
	case ".mov":
		return "video/quicktime"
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

// spool writes the already-buffered head plus the rest of r to a
// temp file and returns its path (for unknown-size uploads that
// turn out to be large).
func (p *Provider) spool(r io.Reader, head []byte) (string, error) {
	f, err := os.CreateTemp("", "zy-drive-box-upload-*")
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

// --- Upload ---

// Upload stores a file. Files under 20 MiB go up in one
// multipart/form-data call (buffered, so the shared client's
// retries can replay the body); 20 MiB and above use a chunked
// upload session, one part at a time (the server picks the part
// size). Unknown size is buffered up to 20 MiB in memory, then
// spooled to a temp file so the session still gets an exact size.
func (p *Provider) Upload(ctx context.Context, ref string, r io.Reader, size int64) (domain.Node, error) {
	parentRef, name := splitRef(ref)
	if name == "" {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("box: cannot upload to %q: no file name", ref))
	}
	parentID, _, err := p.resolve(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	if size >= 0 && size < chunkedMinSize {
		data, err := io.ReadAll(io.LimitReader(r, chunkedMinSize))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		return p.directUpload(ctx, ref, name, parentID, data)
	}
	if size < 0 {
		data, err := io.ReadAll(io.LimitReader(r, chunkedMinSize+1))
		if err != nil {
			return domain.Node{}, p.wrap("Upload", err)
		}
		if int64(len(data)) < chunkedMinSize {
			return p.directUpload(ctx, ref, name, parentID, data)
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
		return p.chunkedUpload(ctx, ref, name, parentID, f, st.Size())
	}
	return p.chunkedUpload(ctx, ref, name, parentID, r, size)
}

// directUpload is POST /files/content (multipart/form-data) for
// files under 20 MiB. The whole body is in memory, so the shared
// client's retries can replay it.
func (p *Provider) directUpload(ctx context.Context, ref, name, parentID string, data []byte) (domain.Node, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	attrMap := map[string]any{"name": name, "parent": map[string]any{"id": parentID}}
	// v0.72.56: preserve the source mtime when the caller set
	// one; without it the request is byte-identical to before.
	if t, ok := storage.UploadModTime(ctx); ok {
		attrMap["content_modified_at"] = t.UTC().Format(time.RFC3339)
	}
	attrs, _ := json.Marshal(attrMap)
	if err := w.WriteField("attributes", string(attrs)); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	part, err := w.CreateFormFile("file", name)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if _, err := part.Write(data); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if err := w.Close(); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	bodyBytes := buf.Bytes()
	req, err := p.newRequest(ctx, http.MethodPost, p.uploadBase+"/files/content", bytes.NewReader(bodyBytes))
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := p.client.Do(ctx, req)
	if err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return domain.Node{}, p.wrap("Upload", p.readError(resp))
	}
	var out struct {
		Entries []boxItem `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return domain.Node{}, p.wrap("Upload", err)
	}
	if len(out.Entries) == 0 {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("box: upload returned no file entry"))
	}
	item := out.Entries[0]
	if item.Size != int64(len(data)) {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"box: size mismatch after upload: Box says %d, local is %d",
			item.Size, len(data)))
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = item.ID
	p.dirMap[cleanRef(ref)] = false
	p.mu.Unlock()
	return item.node(strings.Trim(ref, "/")), nil
}

// chunkedUpload runs the upload-session flow for files >= 20 MiB:
// create a session, PUT each part (Content-Range + SHA-1 Digest),
// commit (retrying a 202 processing answer). On any failure the
// server session is RETAINED, not aborted: it expires server-side
// after 7 days. This plain path does NOT persist the session in
// SQLite — a later attempt cannot reuse it, it only knows the
// session is retained server-side until it expires. Only
// UploadResumable (resume.go) persists the session row and
// reuses it across attempts. Only an explicit user cancel aborts
// a session, and no cancel entry point exists yet.
func (p *Provider) chunkedUpload(ctx context.Context, ref, name, parentID string, r io.Reader, size int64) (domain.Node, error) {
	created, err := p.createBoxSession(ctx, parentID, name, size)
	if err != nil {
		return domain.Node{}, err
	}
	return p.chunkedRun(ctx, ref, name, r, size, created.ID, created.PartSize)
}

func (p *Provider) chunkedRun(ctx context.Context, ref, name string, r io.Reader, size int64, sessionID string, partSize int64) (domain.Node, error) {
	totalParts := int((size + partSize - 1) / partSize)
	parts := make([]boxCommittedPart, 0, totalParts)
	buf := make([]byte, partSize)
	var offset int64
	for n := 0; n < totalParts; n++ {
		chunk, readErr := io.ReadFull(r, buf)
		if chunk == 0 && readErr != nil {
			return domain.Node{}, p.wrap("Upload", readErr)
		}
		data := buf[:chunk]
		cp, err := p.putBoxPart(ctx, sessionID, offset, size, data)
		if err != nil {
			return domain.Node{}, err
		}
		parts = append(parts, cp)
		offset += int64(chunk)
		if readErr == io.EOF || readErr == io.ErrUnexpectedEOF {
			break
		}
		if readErr != nil {
			return domain.Node{}, p.wrap("Upload", readErr)
		}
	}
	if len(parts) != totalParts {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf("box: uploaded %d of %d parts", len(parts), totalParts))
	}
	item, err := p.commitBoxSession(ctx, sessionID, parts, nil)
	if err != nil {
		return domain.Node{}, err
	}
	if item.Size != size {
		return domain.Node{}, p.wrap("Upload", fmt.Errorf(
			"box: size mismatch after commit: Box says %d, local is %d",
			item.Size, size))
	}
	p.mu.Lock()
	p.idMap[cleanRef(ref)] = item.ID
	p.dirMap[cleanRef(ref)] = false
	p.mu.Unlock()
	return item.node(strings.Trim(ref, "/")), nil
}
