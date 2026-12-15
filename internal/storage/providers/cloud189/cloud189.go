// SPDX-License-Identifier: MPL-2.0
// Package cloud189 implements storage.Provider for China Telecom
// Cloud Drive （天翼云盘） using the PC-client protocol, reimplemented
// from observed behavior.
//
// There is no public open API for third-party desktop apps, so this
// driver speaks the protocol the official PC client (version 7.2.4.0,
// appId 9317140619) uses: signed API calls to api.cloud.189.cn,
// logbox login on open.e.189.cn, QR-code login via getUUID.do, and
// password login via loginSubmit.do. The behavior reference is the
// OpenList drivers/189pc driver (AGPL-3.0), frozen at main
// ef02ff04 in ~/workspace/research_notes/OpenList — read as a
// specification only. No OpenList code is copied here and this
// package does not depend on OpenList: every function below is
// hand-written from the observed wire shapes (see
// docs/189-integration-plan.md §2 for the full API reference).
//
// Auth model: a login yields an accessToken + refreshToken plus a
// sessionKey/sessionSecret pair used to sign every API call, plus a
// DEVICEID cookie and a user-finger that identify the device. The
// driver never persists credentials itself: it reads the session
// from cfg.Extra (memory only, injected by the app from the
// encrypted blob) and reports rotations back through
// cfg.OnSessionUpdated, so the app can write them back (plan §4.2,
// scheme B — driver-internal refresh + injected callback).
//
// Lifecycle (plan §4.4): there is NO keep-alive timer in this
// driver. storage.Provider has no Close, so a timer started in New
// could never be stopped. Sessions are refreshed on demand: the
// signed-request layer replays once after a session-invalid body
// marker, and a 401/403 refreshes once via the shared client's
// OnAuthExpired hook.
package cloud189

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// API base URLs. The *_base Extra keys override them (tests only;
// normally empty).
const (
	defaultAPIBase    = "https://api.cloud.189.cn"
	defaultAuthBase   = "https://open.e.189.cn"
	defaultWebBase    = "https://cloud.189.cn"
	defaultUploadBase = "https://upload.cloud.189.cn"
	// returnURL is the PC login callback page the server redirects
	// to after a successful login (observed value).
	returnURL = "https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html"
)

// newTimeout bounds the network inside New (session restore +
// probe). LoadMounts gives each mount 30s; 25s leaves a margin
// for the wrapper to report the timeout instead of racing it.
const newTimeout = 25 * time.Second

// rootFolderID is the personal cloud's root folder id (plan
// §2.6): the family cloud root is "" instead, but v1 is personal
// cloud only (D2).
const rootFolderID = "-11"

// listPageSize is the page size listFolder asks for (plan §2.6:
// 1000, matching the reference's getFiles).
const listPageSize = 1000

// maxFileSize is the single-file upload cap (plan §2.10): 2 GiB,
// the free-account value. Caps reports it and Upload /
// UploadResumable refuse above it before any network call (see
// errFileTooLarge). A paid account can hold larger files, but
// the driver cannot see the membership tier, so the conservative
// free-account value is the one enforced.
const maxFileSize = 2 << 30

// Provider is a 189-backed storage.Provider. One instance per
// Mount (never a per-type singleton): each account has its own
// session, its own DEVICEID and its own http client, so two 189
// accounts can never share state. A personal mount and its
// family mount are two instances sharing one account's tokens:
// the family instance signs with the family session keys and
// talks to the /family/file/ endpoints (family.go).
type Provider struct {
	cfg   storage.Config
	login *LoginClient
	api   *signedClient // signed API calls (retry + on-demand refresh)
	dl    *downloadClient
	put   *http.Client // unsigned part PUTs for chunked upload (Phase 3)

	mu   sync.RWMutex // guards sess
	sess Session

	// family is the cloud this instance serves (Extra
	// cloud189_cloud_type=family, default personal); familyID
	// is the family id (Extra cloud189_family_id, or resolved
	// from getFamilyList at New when empty).
	family   bool
	familyID string

	// refreshMu serialises refreshOnce: concurrent callers share
	// one in-flight refresh (like oauth.TokenSource), so a burst
	// of session-invalid answers does not mint several new
	// sessions.
	refreshMu sync.Mutex

	// idMap is the logical-path -> 189-id cache (plan §3.0):
	// List fills it for every child it returns, resolve() walks
	// it from the deepest cached ancestor. It is memory-only and
	// best-effort: a stale entry is dropped and re-walked when an
	// operation fails on the cached id (see resolveNode/List).
	idMu  sync.Mutex
	idMap map[string]string

	// mountID + store key resumable uploads (plan §3.2/§5 Phase
	// 4, Drime's pattern): the session (server upload id +
	// finished part numbers) lives in cfg.ResumeStore under
	// (mountID, ref, size) and survives restarts. ""/nil means
	// resume is disabled — UploadResumable falls back to plain
	// Upload (fresh session, abort on failure).
	mountID string
	store   upload.Store

	// resumeMu serialises UploadResumable per ref: two attempts
	// for the same file must never interleave their part uploads,
	// or they would overwrite each other's persisted session.
	// Different files still upload in parallel.
	resumeMu    sync.Mutex
	resumeLocks map[string]*sync.Mutex
}

// New builds a 189 provider and restores the saved session. The
// session comes from cfg.Extra (memory only, injected by the app
// from the encrypted blob): token/refresh_token for the OAuth-ish
// tokens, cloud189_session_key/secret for the signing keys,
// cloud189_device_id / cloud189_user_finger for the device
// identity, cloud189_login_name for the account name (display
// only). New never performs an interactive login: when the stored
// session keys are missing it re-establishes the session from the
// stored tokens (accessToken -> refreshSession, else refreshToken
// -> refreshToken.do -> refreshSession), then probes the session
// with getUserInfo.action. A server-rejected session fails New
// with storage.ErrSessionExpired (only a fresh login revives the
// mount); a transport failure is a plain error, never "expired".
func New(cfg storage.Config) (storage.Provider, error) {
	login := NewLoginClient(cfg)
	p := &Provider{
		cfg:         cfg,
		login:       login,
		idMap:       map[string]string{},
		mountID:     cfg.MountID,
		store:       cfg.ResumeStore,
		resumeLocks: map[string]*sync.Mutex{},
		family:      cloudTypeFromExtra(cfg) == cloudTypeFamily,
		familyID:    strings.TrimSpace(cfg.Extra["cloud189_family_id"]),
	}
	// The signed client must exist before the session is
	// established: ensureSession/probeSession already use it.
	p.api = newSignedClient(cfg, p)
	p.dl = newDownloadClient(cfg)
	p.put = newPutClient(cfg)
	p.sess = sessionFromExtra(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), newTimeout)
	defer cancel()
	if err := p.ensureSession(ctx); err != nil {
		return nil, err
	}
	if p.family {
		// The family id is resolved here (not lazily): a
		// family mount for an account with no family space
		// must fail at creation with a plain-language
		// error, not on the first browse.
		if err := p.ensureFamilyID(ctx); err != nil {
			return nil, err
		}
	}
	if err := p.probeSession(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// cloudType is which 189 cloud a mount serves (Extra
// cloud189_cloud_type; missing = personal).
type cloudType string

const (
	cloudTypePersonal cloudType = "personal"
	cloudTypeFamily   cloudType = "family"
)

// cloudTypeFromExtra reads the mount's cloud type: only the
// exact value "family" selects the family cloud; anything else
// (including a typo) is personal, so a bad value can never
// silently point a personal mount at the family endpoints.
func cloudTypeFromExtra(cfg storage.Config) cloudType {
	if strings.TrimSpace(cfg.Extra["cloud189_cloud_type"]) == string(cloudTypeFamily) {
		return cloudTypeFamily
	}
	return cloudTypePersonal
}

// IsFamily reports whether this provider serves the family
// cloud (the app layer gates the "转存到个人云" menu on it).
func (p *Provider) IsFamily() bool { return p.family }

// FamilyID returns the resolved family id ("" on a personal
// mount). The app persists it into the mount's non-secret
// config after New, so later loads skip the getFamilyList call.
func (p *Provider) FamilyID() string { return p.familyID }

// rootID is the cloud's root folder id (plan §2.6): "-11" for
// the personal cloud, "" for the family cloud.
func (p *Provider) rootID() string {
	if p.family {
		return ""
	}
	return rootFolderID
}

// signingKeys returns the session keys this instance signs
// with: the family pair on a family mount, the personal pair
// otherwise. A family mount with no family keys (an account
// with no family space that somehow got past New) fails here
// with a plain-language error instead of signing with an empty
// key and getting a cryptic server rejection.
func (p *Provider) signingKeys() (key, secret string, err error) {
	sess := p.currentSession()
	if p.family {
		if sess.FamilySessionKey == "" || sess.FamilySessionSecret == "" {
			return "", "", fmt.Errorf("cloud189: 该账号没有家庭云空间（未返回家庭云会话），请确认账号已开通家庭云")
		}
		return sess.FamilySessionKey, sess.FamilySessionSecret, nil
	}
	return sess.SessionKey, sess.SessionSecret, nil
}

// signingSecret is signingKeys without the key (EncryptParams
// only needs the secret).
func (p *Provider) signingSecret() (string, error) {
	_, secret, err := p.signingKeys()
	return secret, err
}

// ensureSession re-establishes the signing session when the stored
// session keys are missing: an accessToken refreshes the session
// directly, otherwise the refreshToken is exchanged first. When
// session keys are already present there is nothing to do here —
// the probe below (and the request layer) refreshes on demand.
func (p *Provider) ensureSession(ctx context.Context) error {
	p.mu.RLock()
	sess := p.sess
	p.mu.RUnlock()
	if sess.SessionKey != "" && sess.SessionSecret != "" {
		return nil
	}
	var err error
	if sess.AccessToken != "" {
		sess, err = p.login.RefreshSession(ctx, sess)
	} else if sess.RefreshToken != "" {
		sess, err = p.login.RefreshTokenChain(ctx, sess)
	} else {
		return fmt.Errorf("cloud189: 没有保存的会话，请先扫码或用账号密码登录")
	}
	if err != nil {
		if isRefreshTokenDead(err) {
			p.notifyRefreshTokenCleared()
			return fmt.Errorf("cloud189: 会话已过期，请重新扫码登录: %w", storage.ErrSessionExpired)
		}
		return err
	}
	p.setSession(sess)
	p.notifySessionUpdated(sess)
	return nil
}

// probeSession checks the session is alive with getUserInfo.action
// (the login-state probe, plan §2.1). The signed-request layer
// refreshes once and replays once on a session-invalid answer, so
// this is a single call: a refresh the server rejects surfaces
// here as storage.ErrSessionExpired.
func (p *Provider) probeSession(ctx context.Context) error {
	return p.getUserInfo(ctx)
}

// getUserInfo is GET {API}/getUserInfo.action: success (HTTP 200,
// no RespErr) means the session is alive. The body is discarded.
func (p *Provider) getUserInfo(ctx context.Context) error {
	_, err := p.api.get(ctx, "/getUserInfo.action", nil, nil)
	return err
}

// setSession replaces the in-memory session (refresh path).
func (p *Provider) setSession(sess Session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sess = sess
}

// currentSession returns a copy of the in-memory session.
func (p *Provider) currentSession() Session {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sess
}

// notifySessionUpdated reports a rotated session to the app
// (scheme B, plan §4.2) so it can persist the new values. The map
// is keyed by the cfg.Extra keys the driver reads; an empty value
// clears the stored value. A nil hook (unit tests, probe builds)
// is a no-op — the driver never persists credentials itself.
func (p *Provider) notifySessionUpdated(sess Session) {
	if p.cfg.OnSessionUpdated == nil {
		return
	}
	p.cfg.OnSessionUpdated(storage.SessionUpdate{
		"access_token":                   sess.AccessToken,
		"refresh_token":                  sess.RefreshToken,
		"cloud189_session_key":           sess.SessionKey,
		"cloud189_session_secret":        sess.SessionSecret,
		"cloud189_family_session_key":    sess.FamilySessionKey,
		"cloud189_family_session_secret": sess.FamilySessionSecret,
		"cloud189_device_id":             sess.DeviceID,
		"cloud189_user_finger":           sess.UserFinger,
	})
}

// notifyRefreshTokenCleared reports a refresh token the server
// rejected: the app must clear the stored value so the next start
// does not retry a dead token forever (snapshot behavior).
func (p *Provider) notifyRefreshTokenCleared() {
	if p.cfg.OnSessionUpdated == nil {
		return
	}
	p.cfg.OnSessionUpdated(storage.SessionUpdate{"refresh_token": ""})
}

// refreshOnce is the single-flight refresh: concurrent callers
// share one in-flight refresh (like oauth.TokenSource), so a burst
// of session-invalid answers does not mint several new sessions.
// On success the in-memory session is replaced and the app is
// notified; on a server-rejected refresh the stored refresh token
// is cleared and the error is storage.ErrSessionExpired.
func (p *Provider) refreshOnce(ctx context.Context) error {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	sess := p.currentSession()
	next, err := p.login.RefreshSession(ctx, sess)
	if err != nil {
		if isRefreshTokenDead(err) {
			p.setSession(Session{DeviceID: sess.DeviceID, UserFinger: sess.UserFinger, LoginName: sess.LoginName})
			p.notifyRefreshTokenCleared()
			return fmt.Errorf("cloud189: 会话已过期，请重新扫码登录: %w", storage.ErrSessionExpired)
		}
		return err
	}
	p.setSession(next)
	p.notifySessionUpdated(next)
	return nil
}

// ExportCloud189Session returns the current in-memory session for
// the app to persist encrypted at rest (plan §4.1). It is a local
// read — no network — and is called after a successful login
// (wizard save / re-auth), so the stored session is always the
// live one, including any rotation that happened during the probe.
func (p *Provider) ExportCloud189Session(ctx context.Context) (Session, error) {
	_ = ctx
	sess := p.currentSession()
	if sess.AccessToken == "" && sess.RefreshToken == "" {
		return Session{}, fmt.Errorf("cloud189: 没有可保存的会话")
	}
	return sess, nil
}

// ExportSession implements storage.SessionExporter: the session
// handle is the access token, the secret is the refresh token.
// The full session (signing keys, device id) is available via
// ExportCloud189Session; the app persists that (plan §4.1).
func (p *Provider) ExportSession(ctx context.Context) (sessionID, secret string, err error) {
	sess, err := p.ExportCloud189Session(ctx)
	if err != nil {
		return "", "", err
	}
	return sess.AccessToken, sess.RefreshToken, nil
}

// Caps returns the v1 capability table (plan §3.3). Every flag
// claims only an interface the driver actually implements — the
// contract test pins that (matrix §4.1): SupportsServerSideCopy
// flipped true in Phase 3 (Copier.Copy), SupportsThumbnail in
// Phase 2, SupportsResumableUpload in Phase 4.
func (p *Provider) Caps() domain.Caps {
	return domain.Caps{
		CanMkdir:      true,
		CanRename:     true,
		CanDelete:     true,
		DeleteToTrash: true,

		SupportsServerSideCopy:  true, // Phase 3: Copier.Copy (batch COPY)
		SupportsVersions:        false,
		SupportsShare:           false,
		SupportsRevokeShare:     false,
		SupportsShareList:       false,
		SupportsTrashList:       false,
		SupportsSearch:          false,
		SupportsDelta:           false,
		SupportsThumbnail:       true, // Phase 2: Thumber.Thumbnail (icon tiers)
		SupportsResumableUpload: true, // Phase 4: ResumableUploader (resume.go)
		SupportsEncryption:      false,
		SupportsStorageClass:    false,
		SupportsPresignedURL:    false,
		SupportsMount:           false,
		// SupportsPreserveModTime stays false (v0.72.56): the PC
		// protocol's upload init/commit params carry no
		// client-specified time field, and lastOpTime (reported
		// as ModTime) is server-assigned — so an uploaded file's
		// ModTime is its upload time.
		SupportsPreserveModTime: false,

		IDBased: true,

		// Free accounts cap at 2 GiB per file and 2 GB/day total
		// upload (plan §2.10); MaxPathLen/IllegalChars stay 0/empty
		// until the Phase 2 real-account probes fill them — never
		// invent a number. MinPartSize is the CAS slice floor
		// (10 MiB, plan §2.7): the sync engine only routes files
		// bigger than one part through UploadResumable.
		MaxFileSize:  maxFileSize,
		MinPartSize:  10 << 20,
		MaxPathLen:   0,
		IllegalChars: "",
	}
}

// wrap attaches the operation to an error. An error that is
// already a storage.ProviderError (a business error from the API
// layer, op "cloud189.request") passes through untouched —
// wrapping it again would only nest the same text.
func (p *Provider) wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var pe *storage.ProviderError
	if errors.As(err, &pe) {
		return err
	}
	return &storage.ProviderError{Op: op, Provider: "cloud189", Err: err}
}

// isBusinessError reports whether err is a server business error
// (a storage.ProviderError from the API layer). Transport errors
// and session-expiry are NOT business errors: the shared client
// already retried the transport ones, and a dead session must
// surface as "re-login", never trigger a re-walk.
func isBusinessError(err error) bool {
	var pe *storage.ProviderError
	return errors.As(err, &pe)
}

// --- logical path <-> 189 id (plan §3.0) ---

// cleanRef normalises a logical path to the idMap/Node form:
// "/photos/2026"; "" and "/" are the root.
func cleanRef(ref string) string { return "/" + strings.Trim(ref, "/") }

// splitParentRef splits a logical path into parent ref + name.
func splitParentRef(ref string) (parent, name string) {
	ref = cleanRef(ref)
	return path.Dir(ref), path.Base(ref)
}

// joinLogicalPath joins a parent logical ref and a child name.
func joinLogicalPath(parent, name string) string {
	return path.Join(parent, name)
}

// cachedID reads the idMap.
func (p *Provider) cachedID(ref string) (string, bool) {
	p.idMu.Lock()
	defer p.idMu.Unlock()
	id, ok := p.idMap[ref]
	return id, ok
}

// cacheID writes one idMap entry.
func (p *Provider) cacheID(ref, id string) {
	p.idMu.Lock()
	defer p.idMu.Unlock()
	p.idMap[ref] = id
}

// invalidate drops idMap entries for ref and everything under it
// (a rename/move/delete outside ZyDrive, or a failed operation on
// a cached id, makes the cached subtree untrustworthy).
func (p *Provider) invalidate(refs ...string) {
	p.idMu.Lock()
	defer p.idMu.Unlock()
	for _, ref := range refs {
		ref = cleanRef(ref)
		for cached := range p.idMap {
			if cached == ref || strings.HasPrefix(cached, ref+"/") {
				delete(p.idMap, cached)
			}
		}
	}
}

// resolve returns the 189 id for a logical path ("" / "/" is the
// root folder, -11). It is resolveNode without the node.
func (p *Provider) resolve(ctx context.Context, op, ref string) (string, error) {
	id, _, err := p.resolveNode(ctx, op, ref)
	return id, err
}

// resolveNode walks a logical path from the root, listing each
// level whose id is not cached, and returns the id plus the node
// the walk found at the final level (nil when the id came from
// the cache — the caller then verifies against a fresh parent
// listing, see Stat). A level whose listing lacks the child is
// ErrNotFound. A level whose listing fails on a cached parent id
// drops that parent and re-walks it once, so an external
// rename/delete fails over to a fresh walk instead of reporting
// the cached id as "not found" (plan §3.0: "resolve 失败后逐级
// 重解析一次再报错").
func (p *Provider) resolveNode(ctx context.Context, op, ref string) (string, *domain.Node, error) {
	ref = cleanRef(ref)
	if ref == "/" {
		return p.rootID(), nil, nil
	}
	if id, ok := p.cachedID(ref); ok {
		return id, nil, nil
	}
	segments := strings.Split(strings.Trim(ref, "/"), "/")
	parentID := p.rootID()
	cur := ""
	var found *domain.Node
	for i, seg := range segments {
		cur += "/" + seg
		if id, ok := p.cachedID(cur); ok {
			parentID = id
			continue
		}
		parentRef := path.Dir(cur)
		nodes, err := p.listFolder(ctx, parentID, parentRef, ListOrder{By: OrderByName})
		if err != nil && isBusinessError(err) {
			// The parent id may be stale: drop it, re-resolve
			// the parent from its own parent, and list once
			// more. (A dead session or transport failure is
			// not retried here.)
			p.invalidate(parentRef)
			if parentID, _, err = p.resolveNode(ctx, op, parentRef); err != nil {
				return "", nil, err
			}
			nodes, err = p.listFolder(ctx, parentID, parentRef, ListOrder{By: OrderByName})
		}
		if err != nil {
			return "", nil, err
		}
		var match *domain.Node
		for j := range nodes {
			if nodes[j].Name == seg {
				m := nodes[j]
				match = &m
				break
			}
		}
		if match == nil {
			return "", nil, p.wrap(op, fmt.Errorf("cloud189: 找不到 %s: %w", ref, storage.ErrNotFound))
		}
		parentID = match.StableID
		if i == len(segments)-1 {
			found = match
		}
	}
	return parentID, found, nil
}

// normalize189Name undoes the server's escaping of single quotes
// in names (the reference's normalizeCloud189Name).
func normalize189Name(name string) string {
	return strings.ReplaceAll(name, `\'`, "'")
}

// fileNode maps one listFiles file entry to a domain.Node (plan
// §3.4). Ref/Path are the logical path, StableID the 189 id.
// Directories are Size -1; an empty md5 leaves Hash empty (the
// engine then falls back to size+time, never treats empty as a
// value — G11). Mime is left empty: 189 returns none, and it
// must not be invented.
func (p *Provider) fileNode(f Cloud189File, parentLogicalRef string) domain.Node {
	name := normalize189Name(f.Name)
	ref := joinLogicalPath(parentLogicalRef, name)
	n := domain.Node{
		Ref: ref, StableID: string(f.ID), Path: ref, Name: name,
		IsDir:   false,
		Size:    f.Size,
		ModTime: time.Time(f.LastOpTime),
	}
	if t := time.Time(f.CreateDate); !t.IsZero() {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	if f.Md5 != "" {
		n.Hash = f.Md5
		n.HashKind = "md5"
	}
	if f.Icon.SmallURL != "" {
		n.ThumbURL = f.Icon.SmallURL
	}
	// The preview tiers ride in Extra (driver-only, plan §3.4):
	// Thumbnail reads them without another listing.
	if f.Icon.LargeURL != "" || f.Icon.Max600 != "" {
		n.Extra = map[string]string{}
		if f.Icon.LargeURL != "" {
			n.Extra["icon_large"] = f.Icon.LargeURL
		}
		if f.Icon.Max600 != "" {
			n.Extra["icon_max600"] = f.Icon.Max600
		}
	}
	return n
}

// folderNode maps one listFiles folder entry to a domain.Node.
func (p *Provider) folderNode(f Cloud189Folder, parentLogicalRef string) domain.Node {
	name := normalize189Name(f.Name)
	ref := joinLogicalPath(parentLogicalRef, name)
	n := domain.Node{
		Ref: ref, StableID: string(f.ID), Path: ref, Name: name,
		IsDir:   true,
		Size:    -1,
		ModTime: time.Time(f.LastOpTime),
	}
	if t := time.Time(f.CreateDate); !t.IsZero() {
		n.CreatedAt = t.Format(time.RFC3339)
	}
	return n
}

// ListOrder is the server-side list sort (plan §2.6, Phase 6
// small fix 2): listFiles.action takes orderBy
// filename/filesize/lastOpTime plus descending true/false — the
// same three values the reference exposes as its order_by /
// order_direction settings. Unknown By values fall back to
// filename ascending, matching the reference's defaults. The
// driver keeps filename ascending as its own default (List);
// callers that want another order use ListSorted.
type ListOrder struct {
	By         string // OrderByName | OrderBySize | OrderByModTime
	Descending bool
}

// Server-side sort keys (plan §2.6).
const (
	OrderByName    = "filename"
	OrderBySize    = "filesize"
	OrderByModTime = "lastOpTime"
)

// normalize returns the order with an unknown By replaced by
// the filename default; a known By passes through unchanged.
func (o ListOrder) normalize() ListOrder {
	switch o.By {
	case OrderByName, OrderBySize, OrderByModTime:
		return o
	default:
		return ListOrder{By: OrderByName, Descending: o.Descending}
	}
}

// descendingParam renders the wire value for the order.
func (o ListOrder) descendingParam() string {
	if o.Descending {
		return "true"
	}
	return "false"
}

// listFolder lists one 189 folder by id, consuming pagination
// inside the driver (plan §2.6: pageSize 1000, stop when a page
// returns count==0 or fewer than pageSize items — both
// conditions, matching the reference's getFiles). Folders come
// first, then files. Every child is written into idMap under its
// logical path, and each file's parentId is filled in by the
// driver (the server does not return it). On a family mount the
// endpoint is /family/file/listFiles.action with familyId, and
// the sort keys are 1/2/3 instead of filename/filesize/
// lastOpTime (plan §2.6; family.go familyOrderBy).
func (p *Provider) listFolder(ctx context.Context, folderID, logicalRef string, order ListOrder) ([]domain.Node, error) {
	order = order.normalize()
	listPath := "/listFiles.action"
	q := url.Values{
		"folderId":   {folderID},
		"fileType":   {"0"},
		"mediaAttr":  {"0"},
		"iconOption": {"5"},
		"pageNum":    {"1"},
		"pageSize":   {strconv.Itoa(listPageSize)},
		"orderBy":    {order.By},
		"descending": {order.descendingParam()},
	}
	if p.family {
		listPath = "/family/file/listFiles.action"
		q.Set("familyId", p.familyID)
		q.Set("orderBy", familyOrderBy(order.By))
	} else {
		q.Set("recursive", "0")
	}
	var out []domain.Node
	for pageNum := 1; ; pageNum++ {
		q.Set("pageNum", strconv.Itoa(pageNum))
		var resp Cloud189FilesResp
		if _, err := p.api.get(ctx, listPath, q, &resp); err != nil {
			return nil, err
		}
		for _, f := range resp.FileListAO.FolderList {
			n := p.folderNode(f, logicalRef)
			out = append(out, n)
			p.cacheID(n.Ref, n.StableID)
		}
		for _, f := range resp.FileListAO.FileList {
			f.ParentID = folderID
			n := p.fileNode(f, logicalRef)
			out = append(out, n)
			p.cacheID(n.Ref, n.StableID)
		}
		pageItems := len(resp.FileListAO.FolderList) + len(resp.FileListAO.FileList)
		if resp.FileListAO.Count == 0 || pageItems < listPageSize {
			break
		}
	}
	return out, nil
}

// List returns the direct children of a logical path (""/"/" is
// the root) in the default order (filename ascending); see
// ListSorted for a caller-chosen order. A business error on a
// cached folder id drops the entry and re-walks once, so a folder
// renamed or deleted outside ZyDrive does not stay broken on its
// stale id.
func (p *Provider) List(ctx context.Context, ref string) ([]domain.Node, error) {
	return p.ListSorted(ctx, ref, ListOrder{By: OrderByName})
}

// ListSorted is List with a caller-chosen server-side sort
// (plan §2.6, Phase 6 small fix 2): filename, filesize or
// lastOpTime, ascending or descending. The order applies to the
// folder's own listing only — the resolve walk that finds the
// folder id still lists parents in the default order, because
// its results are matched by name, never shown. The re-walk
// after a business error re-uses the same order.
func (p *Provider) ListSorted(ctx context.Context, ref string, order ListOrder) ([]domain.Node, error) {
	logicalRef := cleanRef(ref)
	id, err := p.resolve(ctx, "List", ref)
	if err != nil {
		return nil, err
	}
	nodes, err := p.listFolder(ctx, id, logicalRef, order)
	if err != nil && isBusinessError(err) {
		p.invalidate(logicalRef)
		if id2, rerr := p.resolve(ctx, "List", ref); rerr == nil {
			nodes, err = p.listFolder(ctx, id2, logicalRef, order)
		} else {
			err = rerr
		}
	}
	if err != nil {
		return nil, p.wrap("List", err)
	}
	return nodes, nil
}

// Stat returns metadata for one logical path. The root is a
// synthetic folder node. Otherwise the walk's node is returned
// directly; when the id came from the cache, a fresh parent
// listing verifies it by id (plan §3.1: match by id, so a file
// renamed outside ZyDrive is still found), and a miss drops the
// entry and re-walks once before reporting not-found.
func (p *Provider) Stat(ctx context.Context, ref string) (domain.Node, error) {
	if cleanRef(ref) == "/" {
		return domain.Node{Ref: "", Path: "/", IsDir: true, Size: -1, StableID: p.rootID()}, nil
	}
	id, node, err := p.resolveNode(ctx, "Stat", ref)
	if err != nil {
		return domain.Node{}, err
	}
	if node != nil {
		return *node, nil
	}
	parentRef, _ := splitParentRef(ref)
	nodes, err := p.List(ctx, parentRef)
	if err != nil {
		return domain.Node{}, err
	}
	for _, n := range nodes {
		if n.StableID == id {
			return n, nil
		}
	}
	p.invalidate(cleanRef(ref))
	if _, node2, err := p.resolveNode(ctx, "Stat", ref); err != nil {
		return domain.Node{}, err
	} else if node2 != nil {
		return *node2, nil
	}
	return domain.Node{}, p.wrap("Stat", fmt.Errorf("cloud189: 找不到 %s: %w", ref, storage.ErrNotFound))
}

// OpenRead streams a file for download: resolve to the file id,
// fetch a fresh direct link, then GET it on the no-total-timeout
// download client (Drime v0.46.0 lesson — a large file
// legitimately streams longer than any fixed timeout). The direct
// link carries its own signature, so no 189 headers are sent
// with the body request, and a 302 hop after the link is
// resolved inside getDownloadURL.
func (p *Provider) OpenRead(ctx context.Context, ref string) (io.ReadCloser, error) {
	id, err := p.resolve(ctx, "OpenRead", ref)
	if err != nil {
		return nil, err
	}
	rc, err := p.openReadByID(ctx, id)
	if err != nil && isBusinessError(err) {
		p.invalidate(cleanRef(ref))
		if id2, rerr := p.resolve(ctx, "OpenRead", ref); rerr == nil {
			rc, err = p.openReadByID(ctx, id2)
		}
	}
	if err != nil {
		return nil, p.wrap("OpenRead", err)
	}
	return rc, nil
}

// OpenReadRange implements storage.RangedReader (Phase 3): the
// fresh direct link is fetched the same way as OpenRead, and the
// Range header goes on the final body GET only — never on the
// getFileDownloadUrl API call that mints the link. A 200 (Range
// ignored) is an error, never a stream of byte 0 — the preview
// proxy falls back to OpenRead + discard on error, so the read
// stays correct, just slower.
func (p *Provider) OpenReadRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	st, err := p.Stat(ctx, ref)
	if err != nil {
		return nil, err
	}
	if st.IsDir {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("cloud189: %q 是文件夹", ref))
	}
	size := st.Size
	if offset < 0 || offset >= size {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("cloud189: offset %d 超出文件大小 %d", offset, size))
	}
	if length <= 0 {
		return nil, p.wrap("OpenReadRange", fmt.Errorf("cloud189: length %d 必须大于 0", length))
	}
	if offset+length > size {
		length = size - offset
	}
	id, err := p.resolve(ctx, "OpenReadRange", ref)
	if err != nil {
		return nil, err
	}
	rc, err := p.openReadRangeByID(ctx, id, offset, length)
	if err != nil && isBusinessError(err) {
		p.invalidate(cleanRef(ref))
		if id2, rerr := p.resolve(ctx, "OpenReadRange", ref); rerr == nil {
			rc, err = p.openReadRangeByID(ctx, id2, offset, length)
		}
	}
	if err != nil {
		return nil, p.wrap("OpenReadRange", err)
	}
	return rc, nil
}

// openReadRangeByID is openReadByID with a Range header on the
// final body GET: exactly [offset, offset+length), 206 or error.
func (p *Provider) openReadRangeByID(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	u, err := p.getDownloadURL(ctx, id)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	resp, err := p.dl.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 下载失败：%w", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("cloud189: 分段下载失败，对方返回 HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := checkPartialRange(resp, offset, length); err != nil {
		_ = resp.Body.Close()
		return nil, err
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
		return fmt.Errorf("cloud189: Content-Range 无法解析：%q", cr)
	}
	if start != offset || end != offset+length-1 {
		return fmt.Errorf("cloud189: Content-Range %q 与请求 %d-%d 不符", cr, offset, offset+length-1)
	}
	return nil
}

var _ storage.RangedReader = (*Provider)(nil)

// openReadByID GETs the body behind a fresh direct link.
func (p *Provider) openReadByID(ctx context.Context, id string) (io.ReadCloser, error) {
	u, err := p.getDownloadURL(ctx, id)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 建请求失败：%w", err)
	}
	req.Header.Set("User-Agent", downloadUserAgent)
	resp, err := p.dl.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloud189: 下载失败：%w", err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("cloud189: 下载失败，对方返回 HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp.Body, nil
}

// Mkdir creates one folder (plan §2.6): POST
// /createFolder.action with folderName + relativePath="" +
// parentFolderId (query params, empty body — the reference POSTs
// with query params only). On a family mount the endpoint is
// /family/file/createFolder.action with familyId + parentId
// (not parentFolderId). The answer's folder id is cached.
// When the call fails, a re-check decides: if the folder now
// exists (same-named folder created by another client, or the
// first call actually succeeded and the answer was lost), Mkdir
// is idempotent and returns nil (Drime's pattern) instead of an
// error.
func (p *Provider) Mkdir(ctx context.Context, ref string) error {
	if cleanRef(ref) == "/" {
		return p.wrap("Mkdir", fmt.Errorf("cloud189: 不能创建根目录"))
	}
	parentRef, name := splitParentRef(ref)
	if name == "" || name == "/" || name == "." {
		return p.wrap("Mkdir", fmt.Errorf("cloud189: 文件夹名无效：%q", ref))
	}
	parentID, err := p.resolve(ctx, "Mkdir", parentRef)
	if err != nil {
		return p.wrap("Mkdir", err)
	}
	query := url.Values{}
	query.Set("folderName", name)
	mkdirPath := "/createFolder.action"
	if p.family {
		mkdirPath = "/family/file/createFolder.action"
		query.Set("familyId", p.familyID)
		query.Set("parentId", parentID)
	} else {
		query.Set("relativePath", "")
		query.Set("parentFolderId", parentID)
	}
	var folder Cloud189Folder
	if _, err := p.api.postQuery(ctx, mkdirPath, query, &folder); err != nil {
		if id, _, serr := p.resolveNode(ctx, "Mkdir", ref); serr == nil && id != "" {
			return nil
		}
		return p.wrap("Mkdir", err)
	}
	if id := string(folder.ID); id != "" {
		p.cacheID(cleanRef(ref), id)
	}
	return nil
}

// Rename renames a file or folder, within one directory or
// across directories (plan §2.6/§2.8). Same directory: one
// renameFile/renameFolder call. Across directories: a MOVE batch
// task, then a rename when the name changes too. The rename
// answer's id is adopted into the idMap (G10: the server may
// mint a new id on rename); when the answer carries no id, the
// destination parent is re-listed to learn it.
func (p *Provider) Rename(ctx context.Context, src, dst string) error {
	srcID, srcNode, err := p.resolveNode(ctx, "Rename", src)
	if err != nil {
		return p.wrap("Rename", err)
	}
	if srcNode == nil {
		n, err := p.Stat(ctx, src)
		if err != nil {
			return p.wrap("Rename", err)
		}
		srcNode = &n
	}
	srcParentRef, srcName := splitParentRef(src)
	dstParentRef, dstName := splitParentRef(dst)
	if dstName == "" || dstName == "/" || dstName == "." {
		return p.wrap("Rename", fmt.Errorf("cloud189: 目标文件名无效：%q", dst))
	}
	srcParentID, err := p.resolve(ctx, "Rename", srcParentRef)
	if err != nil {
		return p.wrap("Rename", err)
	}
	dstParentID, err := p.resolve(ctx, "Rename", dstParentRef)
	if err != nil {
		return p.wrap("Rename", err)
	}
	if srcParentID == dstParentID {
		return p.renameSameDir(ctx, src, dst, srcID, srcNode.IsDir, dstName)
	}
	taskID, err := p.createBatchTask(ctx, batchTaskMove, dstParentID, []BatchTaskInfo{{
		FileID:   srcID,
		FileName: srcName,
		IsFolder: boolInt(srcNode.IsDir),
	}}, map[string]string{"targetFileName": batchTargetName(dstParentRef)})
	if err != nil {
		return err
	}
	if _, err := p.waitBatchTask(ctx, batchTaskMove, taskID); err != nil {
		return err
	}
	// The move kept the id (G10: the reference returns the
	// original object and assumes id stability; the real account
	// is probed in Phase 6); only the name may still change.
	if dstName != srcName {
		return p.renameSameDir(ctx, joinLogicalPath(dstParentRef, srcName), dst, srcID, srcNode.IsDir, dstName)
	}
	p.invalidate(src)
	p.cacheID(cleanRef(dst), srcID)
	return nil
}

// renameSameDir renames src to dst inside one directory via
// renameFile/renameFolder (plan §2.6). The answer's id is
// adopted (G10); an empty answer id falls back to re-listing
// the destination parent.
func (p *Provider) renameSameDir(ctx context.Context, src, dst, id string, isDir bool, newName string) error {
	newID, err := p.renameByID(ctx, id, newName, isDir)
	if err != nil {
		return err
	}
	p.invalidate(src)
	if newID == "" {
		dstParentRef, _ := splitParentRef(dst)
		if id2, _, err := p.findChildID(ctx, dstParentRef, newName); err == nil {
			newID = id2
		}
	}
	if newID != "" {
		p.cacheID(cleanRef(dst), newID)
	}
	return nil
}

// renameByID is POST /renameFile.action (fileId + destFileName)
// or /renameFolder.action (folderId + destFolderName), and
// returns the id the answer carries (possibly a new one — G10).
// On a family mount both calls are GET on
// /family/file/renameFile.action (or renameFolder) with familyId
// (plan §2.6 — the reference switches method for family).
// A same-name collision answers res_code "FileAlreadyExists"
// and maps to "同名文件已存在" (mapAPIError).
func (p *Provider) renameByID(ctx context.Context, id, newName string, isDir bool) (string, error) {
	query := url.Values{}
	endpoint := "/renameFile.action"
	if isDir {
		endpoint = "/renameFolder.action"
		query.Set("folderId", id)
		query.Set("destFolderName", newName)
	} else {
		query.Set("fileId", id)
		query.Set("destFileName", newName)
	}
	var resp RenameResp
	if p.family {
		endpoint = "/family/file" + endpoint
		query.Set("familyId", p.familyID)
		if _, err := p.api.get(ctx, endpoint, query, &resp); err != nil {
			return "", p.wrap("Rename", err)
		}
		return string(resp.ID), nil
	}
	if _, err := p.api.postQuery(ctx, endpoint, query, &resp); err != nil {
		return "", p.wrap("Rename", err)
	}
	return string(resp.ID), nil
}

// Delete moves a file or folder to the recycle bin (plan §2.6):
// one DELETE batch task (Caps.DeleteToTrash=true). Folder
// delete is recursive on the server — the reference sends a
// single DELETE with isFolder and never expands the folder
// itself; the mock models the same behavior and Phase 3's test
// deletes a folder with children to pin it. If the real server
// turns out NOT to be recursive, the driver must expand first
// (Phase 6 probe).
func (p *Provider) Delete(ctx context.Context, ref string) error {
	if cleanRef(ref) == "/" {
		return p.wrap("Delete", fmt.Errorf("cloud189: 不能删除根目录"))
	}
	id, node, err := p.resolveNode(ctx, "Delete", ref)
	if err != nil {
		return p.wrap("Delete", err)
	}
	if node == nil {
		n, err := p.Stat(ctx, ref)
		if err != nil {
			return p.wrap("Delete", err)
		}
		node = &n
	}
	taskID, err := p.createBatchTask(ctx, batchTaskDelete, "", []BatchTaskInfo{{
		FileID:   id,
		FileName: node.Name,
		IsFolder: boolInt(node.IsDir),
	}}, nil)
	if err != nil {
		return err
	}
	if _, err := p.waitBatchTask(ctx, batchTaskDelete, taskID); err != nil {
		return err
	}
	p.invalidate(ref)
	return nil
}
