// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/luckzk/zy-drive/internal/auth"
	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	s3provider "github.com/luckzk/zy-drive/internal/storage/providers/s3"
)

// Account is the stored credential reference for one cloud account.
// It holds no secrets: secrets live encrypted in the secrets table and
// are only decrypted in memory at use time.
type Account struct {
	ID          string              `json:"id"`
	Provider    domain.ProviderKind `json:"provider"`
	DisplayName string              `json:"displayName"`
	Status      domain.MountStatus  `json:"status"`
}

// AddMountInput is the wizard's payload for registering one mount
// with credentials. It is flat on purpose: the generated TypeScript
// RPC client (frontend/src/rpc.ts) mirrors it, and every field is one form input.
// Secrets travel here only in memory, from the user's own Mac UI;
// they are encrypted before anything is written to SQLite.
type AddMountInput struct {
	DisplayName string              `json:"displayName"`
	Provider    domain.ProviderKind `json:"provider"`
	Group       string              `json:"group,omitempty"`
	Endpoint    string              `json:"endpoint,omitempty"`  // S3-compatible endpoint (R2/MinIO/...)
	Region      string              `json:"region,omitempty"`    // S3 region
	Bucket      string              `json:"bucket,omitempty"`    // S3 bucket
	Prefix      string              `json:"prefix,omitempty"`    // S3 key prefix inside the bucket
	PathStyle   bool                `json:"pathStyle,omitempty"` // S3 path-style addressing (MinIO/...)
	AccessKey   string              `json:"accessKey,omitempty"` // S3 AccessKey (secret)
	SecretKey   string              `json:"secretKey,omitempty"` // S3 SecretKey (secret)
	// CloudflareAccountID / CloudflareAPIToken enable R2
	// free-tier monitoring on an R2 mount (v0.72.25): the
	// account id is non-secret, the token (Account Analytics
	// Read) is a secret stored encrypted like the others. On
	// re-auth the dialog prefills the account id and leaves
	// the token blank = keep the saved one; clearing the
	// account id turns monitoring off.
	CloudflareAccountID string `json:"cloudflareAccountId,omitempty"`
	CloudflareAPIToken  string `json:"cloudflareApiToken,omitempty"` // Cloudflare API token (secret)
	// PublicDomain is the S3/R2 image-hosting public-access
	// domain (v0.72.26, custom domain or pub-xxx.r2.dev),
	// non-secret. On re-auth the dialog prefills it; clearing
	// it turns S3 image hosting off for the mount.
	PublicDomain  string `json:"publicDomain,omitempty"`
	AccessToken   string `json:"accessToken,omitempty"`   // OAuth access token (secret)
	RefreshToken  string `json:"refreshToken,omitempty"`  // OAuth refresh token (secret)
	ClientID      string `json:"clientId,omitempty"`      // OAuth app client id (not secret)
	ClientSecret  string `json:"clientSecret,omitempty"`  // OAuth app client secret (secret)
	TokenURL      string `json:"tokenUrl,omitempty"`      // OAuth token endpoint override (tests)
	APIBase       string `json:"apiBase,omitempty"`       // API base override for Dropbox/Drive/cloud189 (tests / proxied deployments; normally empty)
	RootID        string `json:"rootId,omitempty"`        // Drive root folder id, default "root"
	WorkspaceID   string `json:"workspaceId,omitempty"`   // Drime workspace id, default "" = personal workspace (0)
	WorkspaceName string `json:"workspaceName,omitempty"` // Drime workspace display name (non-secret, persisted for the sidebar label)
	// DrimeAccountID is which Drime account the token belongs to
	// (non-secret, from GET /users/me). The wizard supplies the
	// identity it learned fetching the workspace list; the save
	// re-resolves it from the token (resolveDrimeAccount) and
	// persists it, because the duplicate-workspace guard is
	// per account — every account has a personal space id 0.
	DrimeAccountID string `json:"drimeAccountId,omitempty"`
	// SharePoint document-library identity (provider
	// "sharepoint"): DriveID is the library's Graph drive
	// id chosen in the wizard (site → library) and is
	// required — the driver binds to /drives/{driveId}.
	// SiteID/SiteName/DriveName are display/context only.
	// All four persist in the non-secret config as
	// drive_id / site_id / site_name / drive_name. The
	// Extra map below carries the same keys for callers
	// that build the payload generically; an explicit
	// field wins over the map.
	DriveID       string            `json:"driveId,omitempty"`
	SiteID        string            `json:"siteId,omitempty"`
	SiteName      string            `json:"siteName,omitempty"`
	DriveName     string            `json:"driveName,omitempty"`
	Extra         map[string]string `json:"extra,omitempty"`
	LocalPath     string            `json:"localPath,omitempty"`     // local mount: absolute folder path
	MegaEmail     string            `json:"megaEmail,omitempty"`     // MEGA account email
	MegaPassword  string            `json:"megaPassword,omitempty"`  // MEGA account password (never persisted; the exported session is stored instead)
	MegaTwoFactor string            `json:"megaTwoFactor,omitempty"` // MEGA 2FA code (optional, one login only)
	PCloudRegion  string            `json:"pcloudRegion,omitempty"`  // pCloud region: "auto" | "us" | "eu", default "auto"
	// Cloud189LoginID hands a confirmed 189 login to the save
	// (plan §4.1, G5): BeginCloud189QRCode / BeginCloud189Password
	// Login hold the session server-side, and mountConfig takes it
	// here, single-use. The account/password/SMS code are NOT in
	// this input: the password login happens in its own calls
	// first, so no password ever reaches the save path.
	Cloud189LoginID string `json:"cloud189LoginId,omitempty"` // 189 held-session login id (QR or password flow)
	// Cloud189Account pre-fills the non-secret login name for a
	// password login (the wizard knows it before the save); QR
	// logins learn the name from the exported session instead.
	Cloud189Account string `json:"cloud189Account,omitempty"`
	// Cloud189CloudType selects the 189 cloud for the mount:
	// "" (default) = personal cloud, "family" = family cloud
	// (Phase 7). The wizard never sets it — a family mount is
	// created from an existing personal mount
	// (AddCloud189FamilyMount), which fills it in. It is honored
	// by mountConfig + nonSecretConfig so a re-authorization
	// keeps the mount on its own cloud instead of silently
	// falling back to personal. Cloud189FamilyID is the resolved
	// family id ("" = let the driver resolve it via
	// getFamilyList); Cloud189PersonalMountID links a family
	// mount to its source personal mount (same account, the
	// "转存到个人云" destination).
	Cloud189CloudType       string `json:"cloud189CloudType,omitempty"`
	Cloud189FamilyID        string `json:"cloud189FamilyId,omitempty"`
	Cloud189PersonalMountID string `json:"cloud189PersonalMountId,omitempty"`
	// ProxyRef selects this mount's proxy (v0.18.0, per-mount
	// proxy): "" = follow the global proxy setting, "direct" =
	// direct, anything else = a proxy-list entry id. The OAuth
	// code exchange (ExchangeOAuthCode) takes the same value so
	// the exchange travels through the proxy the mount will use.
	ProxyRef string `json:"proxyRef,omitempty"`
	// SkipProbe (C, one-page form): save without a connection
	// probe. The mount is then stored Verified=false ("未验证")
	// and the user re-tests it later from Settings. When false
	// (the default, and the only path the OAuth wizard uses) the
	// probe still gates the save exactly as before.
	SkipProbe bool `json:"skipProbe,omitempty"`
}

// mountCredentials is the encrypted-at-rest credential blob for one
// mount. Only the fields the provider needs are present; everything
// else is omitted. It is JSON-marshal'd, AES-256-GCM encrypted with
// the master key (internal/auth) and stored in the secrets table.
type mountCredentials struct {
	AccessKey string `json:"accessKey,omitempty"`
	SecretKey string `json:"secretKey,omitempty"`
	// CloudflareAPIToken is the R2 free-tier monitoring token
	// (v0.72.25), encrypted at rest like every other secret.
	// It is never exported in Agent bundles: monitoring is a
	// desktop display concern, the Agent only needs the S3
	// keys to run jobs.
	CloudflareAPIToken string `json:"cloudflareApiToken,omitempty"`
	AccessToken        string `json:"accessToken,omitempty"`
	RefreshToken       string `json:"refreshToken,omitempty"`
	ClientSecret       string `json:"clientSecret,omitempty"`
	// MEGA exported session (v0.9.1): the session ID + base64
	// master key, exported after a password login and stored
	// encrypted at rest. Restarts log in with LoginWithKeys —
	// the password itself is NEVER stored.
	MegaSession   string `json:"megaSession,omitempty"`
	MegaMasterKey string `json:"megaMasterKey,omitempty"`
	// 189 session (Phase 1, plan §4.1): the signing keys, device
	// id and user finger, exported after a QR/password login and
	// stored encrypted at rest. AccessToken/RefreshToken above
	// are reused for the 189 tokens. sessionKey/sessionSecret/
	// DEVICEID NEVER go in the plaintext mounts-table Extra.
	Cloud189SessionKey    string `json:"cloud189SessionKey,omitempty"`
	Cloud189SessionSecret string `json:"cloud189SessionSecret,omitempty"`
	// 189 family session (Phase 7): the family signing pair from
	// the same login response. A family mount signs with these;
	// a personal mount ignores them (but still persists them, so
	// a family mount created later needs no fresh login).
	Cloud189FamilySessionKey    string `json:"cloud189FamilySessionKey,omitempty"`
	Cloud189FamilySessionSecret string `json:"cloud189FamilySessionSecret,omitempty"`
	Cloud189DeviceID            string `json:"cloud189DeviceId,omitempty"`
	Cloud189UserFinger          string `json:"cloud189UserFinger,omitempty"`
}

func (c mountCredentials) empty() bool {
	return c == mountCredentials{}
}

// secretIDFor returns the secrets-table id for a mount. It is also
// stored as Mount.AccountID, so the mount always names its own
// credential reference and never a secret value.
func secretIDFor(mountID string) string { return "mount:" + mountID }

// mountRuntime fills the per-mount runtime fields of a driver
// Config: the mount id (resume sessions are keyed by it) and the
// SQLite store they persist in. Call it at every site that builds
// a provider for a SAVED mount (LoadMounts, TestMount,
// UpdateMountCredentials, UpdateMountRoot, ImportBundle, and the
// wizard's AddMountWithCredentials once the id is minted). Probe
// paths for not-yet-saved mounts (TestMountConfig) leave it
// unset — and so does the driver's resume, which is exactly
// right: a probe never uploads. A nil DB (tests) also disables
// resume, never a crash.
//
// For 189 (plan §4.2, scheme B) it also installs the token
// write-back hook: when the driver rotates tokens it reports the
// new values through cfg.OnSessionUpdated, and the app persists
// them (blob write-back when the row exists, in-memory stash
// otherwise).
func (a *App) mountRuntime(cfg *storage.Config, mountID string, provider domain.ProviderKind) {
	cfg.MountID = mountID
	cfg.ResumeStore = a.DB
	if provider == domain.ProviderCloud189 {
		a.attachCloud189SessionHook(cfg, mountID)
	}
	// WP-13 (v0.73.0): persist rotated OAuth tokens back into
	// the encrypted secret blob. OneDrive/Box/Drime rotate
	// refresh tokens on every refresh; without write-back a
	// restart fell back to the stale stored token.
	//
	// The closure tracks THIS provider instance's token
	// chain: the refresh token it started with (read lazily
	// from cfg.Extra on the first refresh — several callers
	// inject the stored refresh token into Extra after
	// mountRuntime, before the provider is built) and each
	// rotated successor. Every report therefore names the
	// token it redeemed, so the stash merge and the blob
	// write-back can refuse a pair from a superseded chain
	// (the still-live old provider after a re-auth switched
	// accounts) instead of overwriting the new credentials.
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	extra := cfg.Extra
	var chainMu sync.Mutex
	chainCurrent := ""
	chainStarted := false
	cfg.OnTokenRefreshed = func(accessToken, refreshToken string) {
		chainMu.Lock()
		if !chainStarted {
			chainCurrent = strings.TrimSpace(extra["refresh_token"])
			chainStarted = true
		}
		base := chainCurrent
		if strings.TrimSpace(refreshToken) != "" {
			chainCurrent = strings.TrimSpace(refreshToken)
		}
		clientID := strings.TrimSpace(extra["client_id"])
		chainMu.Unlock()
		a.applyTokenRefresh(mountID, provider, clientID, base, accessToken, refreshToken)
	}
}

// applyTokenRefresh rewrites the mount's secret blob with
// the refreshed token pair, preserving every other field.
// baseRefreshToken is the token the refresh redeemed (the
// reporting provider instance's chain predecessor).
// Best effort and failure-isolated: a write failure only
// means the next load retries the refresh with the old
// token; it must never fail the operation that refreshed.
// When no secret row exists yet (refresh during the Add
// probe) there is nothing to rewrite — the stash above is
// the persistence for that rotation, merged by the save
// path before it stores the blob (or remembered against
// the old refresh token when the save fails).
func (a *App) applyTokenRefresh(mountID string, provider domain.ProviderKind, clientID, baseRefreshToken, accessToken, refreshToken string) {
	// Stash first (tokenrotation.go): during a save probe the
	// secret row may not exist yet (Add) or is about to be
	// overwritten by the pre-probe credentials (Update) — the
	// stash is what lets the save merge the rotated pair
	// instead of persisting a dead refresh token. Outside a
	// save window, or from a chain that did not start at the
	// credentials being saved, the stash refuses the pair.
	a.stashTokenRotation(mountID, baseRefreshToken, accessToken, refreshToken)
	// Chain the pending-by-old-token entries forward: a
	// later save still carrying the redeemed token (a second
	// mount on the same account, a retry) upgrades to this
	// live pair instead of a dead intermediate.
	a.rememberPendingRotation(provider, clientID, baseRefreshToken, accessToken, refreshToken)
	if a.DB == nil || a.secrets == nil {
		return
	}
	// Desktop + resident helper may both refresh the same
	// mount; serialise the blob read-modify-write across
	// processes and re-read inside the lock so a rotated
	// token is never resurrected by a stale writer.
	unlock := a.lockTokenWriteBack()
	defer unlock()
	ct, err := a.DB.LoadSecret(secretIDFor(mountID))
	if err != nil {
		return
	}
	plain, err := a.secrets.Decrypt(ct)
	if err != nil {
		log.Printf("token write-back: mount %s: decrypt failed: %v", mountID, err)
		return
	}
	var creds mountCredentials
	if err := json.Unmarshal(plain, &creds); err != nil {
		log.Printf("token write-back: mount %s: blob corrupt: %v", mountID, err)
		return
	}
	// Generation check: only write back when the blob still
	// holds the token this refresh redeemed (or already
	// holds the rotated successor). If the blob has moved
	// to another chain — a
	// re-auth switched accounts while this provider was
	// still live in the background, or a newer rotation
	// already landed — this pair belongs to the old chain
	// and writing it would resurrect the old account.
	blobRT := strings.TrimSpace(creds.RefreshToken)
	baseRT := strings.TrimSpace(baseRefreshToken)
	newRT := strings.TrimSpace(refreshToken)
	if blobRT != baseRT && blobRT != newRT {
		// Includes blobRT == "" with a non-empty base: an
		// access-token-only save cleared the refresh token,
		// so a chain that still holds one is superseded.
		// (Both empty — a token-only provider minting its
		// first refresh token — passes: blobRT == baseRT.)
		return
	}
	if accessToken != "" {
		creds.AccessToken = accessToken
	}
	if refreshToken != "" {
		creds.RefreshToken = refreshToken
	}
	out, err := json.Marshal(creds)
	if err != nil {
		return
	}
	ct2, err := a.secrets.Encrypt(out)
	if err != nil {
		return
	}
	if err := a.DB.SaveSecret(secretIDFor(mountID), ct2); err != nil {
		log.Printf("token write-back: mount %s: save failed: %v", mountID, err)
	}
}

// AddMount registers a Mount and builds its provider from the registry.
// The provider is constructed from a storage.Config assembled by the
// caller (which decrypted the credentials in memory). The wizard UI
// collects provider-specific fields; this function stays generic.
// In-memory only: AddMountWithCredentials is the persisted entry
// point used by the UI.
func (a *App) AddMount(ctx context.Context, m *domain.Mount, cfg storage.Config) error {
	if m.ID == "" {
		return fmt.Errorf("app: 请先选一个网盘")
	}
	p, err := a.Registry.New(m.Provider, cfg)
	if err != nil {
		return fmt.Errorf("app: add mount %s: %w", m.DisplayName, err)
	}
	// A cheap capability probe: Caps must not panic and must be sane.
	caps := p.Caps()
	_ = caps
	m.Caps = caps
	m.Status = domain.MountOK
	a.setHandle(m.ID, MountHandle{Mount: m, Provider: p})
	return nil
}

// AddMountWithCredentials is the wizard's save path: validate, build
// the provider, probe the root listing, and only then persist the
// mount (metadata + non-secret config in mounts, encrypted
// credentials in secrets). A failed probe saves nothing and returns
// a plain-language error; the caller shows it and offers a retry.
//
// SkipProbe (C, one-page form) changes only the last step: the
// mount is saved WITHOUT a probe — UNLESS the same config passed
// TestMountConfig in the last 5 minutes (the wizard's
// in-component test, step 2): then it is stored Verified=true
// without probing again, so the wizard never tests twice. Any
// other SkipProbe save is marked Verified=false and the user
// re-tests it later from Settings.
// recentAdd is one just-completed Add, for double-click
// dedupe: providers without a duplicate guard (most OAuth
// drives) would otherwise land two mounts from two clicks
// the serial lock merely queued back to back.
type recentAdd struct {
	mountID string
	at      time.Time
}

const recentAddWindow = time.Minute

// addInputFingerprint hashes the input exactly as submitted
// (before pending-rotation upgrades rewrite its tokens, so
// the second click fingerprints identically to the first).
// Hash only — the input carries secrets.
func addInputFingerprint(in AddMountInput) string {
	raw, err := json.Marshal(in)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (a *App) recentAddMount(fingerprint string) (*domain.Mount, bool) {
	if fingerprint == "" {
		return nil, false
	}
	a.recentAddsMu.Lock()
	defer a.recentAddsMu.Unlock()
	for k, r := range a.recentAdds {
		if time.Since(r.at) > recentAddWindow {
			delete(a.recentAdds, k)
		}
	}
	r, ok := a.recentAdds[fingerprint]
	if !ok {
		return nil, false
	}
	h, ok := a.Mount(r.mountID)
	if !ok {
		return nil, false // deleted since: a fresh add is real
	}
	return h.Mount, true
}

func (a *App) rememberRecentAdd(fingerprint, mountID string) {
	if fingerprint == "" {
		return
	}
	a.recentAddsMu.Lock()
	defer a.recentAddsMu.Unlock()
	if a.recentAdds == nil {
		a.recentAdds = map[string]recentAdd{}
	}
	a.recentAdds[fingerprint] = recentAdd{mountID: mountID, at: time.Now()}
}

func (a *App) AddMountWithCredentials(ctx context.Context, in AddMountInput) (*domain.Mount, error) {
	// Serialise saves (double-click TOCTOU: duplicate guard
	// and persist are a validate+probe apart).
	a.mountSaveMu.Lock()
	defer a.mountSaveMu.Unlock()
	// Double-click dedupe: the identical input landing again
	// within a minute of a successful add is the same click,
	// not a second mount — return the mount it created.
	fingerprint := addInputFingerprint(in)
	if m, ok := a.recentAddMount(fingerprint); ok {
		return m, nil
	}
	// A previous failed save may already have redeemed this
	// refresh token into a rotated pair the frontend does
	// not hold — upgrade before validating/probing.
	a.applyPendingRotation(&in)
	if strings.TrimSpace(in.DisplayName) == "" {
		return nil, fmt.Errorf("app: 请给网盘起个名字")
	}
	switch in.Provider {
	case domain.ProviderS3, domain.ProviderDropbox, domain.ProviderDrive, domain.ProviderDrime, domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderBox, domain.ProviderPCloud, domain.ProviderMega, domain.ProviderCloud189, domain.ProviderLocal:
	default:
		return nil, fmt.Errorf("app: %s 还在 V0.2 接入，现在加不了", in.Provider)
	}
	// Local mounts carry no credentials; cloud mounts need the master
	// key store to encrypt theirs.
	if in.Provider != domain.ProviderLocal && a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	a.resolveDrimeAccount(ctx, &in)
	if err := a.checkDrimeWorkspaceFree(in, ""); err != nil {
		return nil, err
	}
	if err := a.checkSharePointDriveFree(in, ""); err != nil {
		return nil, err
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &in); err != nil {
		return nil, err
	}
	cfg, creds, err := a.mountConfig(ctx, in)
	if err != nil {
		return nil, err
	}
	// Mint the id BEFORE building the provider: the driver needs
	// it (MountID + ResumeStore) to persist per-mount state such
	// as Drime resume sessions, and the probe builds the very
	// provider that becomes the live one after save.
	now := time.Now().UTC()
	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, fmt.Errorf("app: add mount: %w", err)
	}
	id := "mnt-" + hex.EncodeToString(idBytes[:])
	// Probe window: only a rotation chained from these
	// credentials may stash for the merge below.
	a.beginTokenSaveWindow(id, creds.RefreshToken)
	defer a.endTokenSaveWindow(id)
	a.mountRuntime(&cfg, id, in.Provider)
	// Probe first (unless the caller explicitly asked to save
	// unverified): one cheap List of the root. S3 lists the bucket
	// root, Dropbox/Drive list their root folder, local lists the
	// chosen directory. Any auth/network/path failure aborts here,
	// before anything is persisted.
	verified := false
	p, err := a.Registry.New(in.Provider, cfg)
	if err != nil {
		a.rememberProbeRotation(id, in.Provider, in.ClientID, creds.RefreshToken)
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	if in.SkipProbe {
		// Saved without a fresh probe on purpose: the provider
		// is built (bad config still fails here) but never
		// probed — unless the same config was just tested OK
		// in-component (see TestMountConfig): then the earlier
		// probe is what verifies it.
		verified = a.testedRecently(in.Provider, cfg, creds)
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := probeRoot(probeCtx, p); err != nil {
			log.Printf("accounts: add mount probe provider=%s: %v", in.Provider, err)
			// The probe may have rotated the refresh token
			// before failing; the frontend still holds the
			// old one, so remember the pair for its retry.
			a.rememberProbeRotation(id, in.Provider, in.ClientID, creds.RefreshToken)
			return nil, humanProbeError(in.Provider, err)
		}
		verified = true
	}
	m := &domain.Mount{
		ID:             id,
		DisplayName:    strings.TrimSpace(in.DisplayName),
		Provider:       in.Provider,
		AccountID:      secretIDFor(id),
		RootRef:        rootRefFor(in),
		RootLabel:      rootLabelFor(in),
		WorkspaceLabel: workspaceLabelFor(in),
		WorkspaceID:    workspaceIDFor(in),
		DrimeAccountID: strings.TrimSpace(in.DrimeAccountID),
		EndpointHost:   endpointHost(in.Endpoint),
		// R2 monitoring edit state (v0.72.25): account id for
		// the dialog to prefill, token presence only.
		CloudflareAccountID: strings.TrimSpace(in.CloudflareAccountID),
		HasCloudflareToken:  strings.TrimSpace(in.CloudflareAPIToken) != "",
		PublicDomain:        strings.TrimSpace(in.PublicDomain),
		Group:               strings.TrimSpace(in.Group),
		ProxyRef:            strings.TrimSpace(in.ProxyRef),
		Caps:                p.Caps(),
		Status:              domain.MountOK,
		Verified:            verified,
		// Fresh mounts default live search on (§21,
		// v0.21.0) — the same as a missing "search_live"
		// key at load, so the switch the Settings page
		// shows agrees with the persisted default without
		// a restart.
		SearchLive: true,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	// New mounts go at the end of their group (sort_order =
	// max+1 there; the first mount in a group gets 0). The same
	// value is what upsertMount persists, so memory and SQLite
	// agree without a reload. Computed and inserted under the
	// write lock so two concurrent adds cannot take the same slot.
	a.mountsMu.Lock()
	sortOrder := -1
	for _, h := range a.mounts {
		if h.Mount.Group == m.Group && h.Mount.SortOrder > sortOrder {
			sortOrder = h.Mount.SortOrder
		}
	}
	m.SortOrder = sortOrder + 1
	a.mountsMu.Unlock()
	// MEGA: the probe just logged in with the password — export
	// the session now and store THAT, never the password (see
	// exportMegaSession). A failed export aborts the save.
	if in.Provider == domain.ProviderMega {
		if err := exportMegaSession(ctx, p, &creds); err != nil {
			return nil, err
		}
	}
	// 189: the probe just logged in with the held session — export
	// it now so the stored blob holds the LIVE session (the probe
	// may have rotated tokens; the export reads them from the
	// driver, never from the pre-probe input). A failed export
	// aborts the save. The login name (QR logins only learn it
	// here) goes into the non-secret config for the re-auth
	// dialog to prefill.
	nonSecret := a.nonSecretConfig(in)
	if in.Provider == domain.ProviderCloud189 {
		sess, err := exportCloud189Session(ctx, p, &creds)
		if err != nil {
			return nil, err
		}
		if sess.LoginName != "" {
			nonSecret["cloud189_login_name"] = sess.LoginName
		}
	}
	// 189: merge any token rotation the driver reported during
	// the probe (scheme B, plan §4.2) — the stash was filled by
	// the hook while the row did not exist yet; without this the
	// blob would keep the pre-rotation tokens.
	if in.Provider == domain.ProviderCloud189 {
		if u, ok := a.takeCloud189SessionUpdate(id); ok {
			mergeCloud189SessionUpdate(&creds, u)
		}
	}
	// OAuth: same merge for a refresh-token rotation the
	// driver reported during the probe — no secret row
	// existed to write back into, and the pre-probe blob
	// would persist a dead refresh token.
	if p, ok := a.takeTokenRotation(id); ok {
		mergeTokenRotation(&creds, p)
	}
	// Persist: mount row first, then the encrypted credential blob.
	// A mount without its secret can never be rebuilt, so if the
	// secret write fails the mount row is removed again.
	if a.DB != nil {
		// Family identity (Phase 7): the wizard never creates a
		// family mount, but the flag is filled from the config
		// anyway so a future path that does cannot forget it.
		m.FamilyCloud = familyCloudFromConfig(nonSecret)
		m.FamilySourceMountID = familySourceMountIDFromConfig(nonSecret)
		if err := a.DB.SaveMount(m, nonSecret); err != nil {
			a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
			return nil, err
		}
		if !creds.empty() {
			plain, err := json.Marshal(creds)
			if err != nil {
				_ = a.DB.DeleteMount(id)
				a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
				return nil, fmt.Errorf("app: add mount: %w", err)
			}
			ct, err := a.secrets.Encrypt(plain)
			if err != nil {
				_ = a.DB.DeleteMount(id)
				a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
				return nil, fmt.Errorf("app: 加密凭证失败：%w", err)
			}
			if err := a.DB.SaveSecret(secretIDFor(id), ct); err != nil {
				_ = a.DB.DeleteMount(id)
				a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
				return nil, err
			}
		}
	}
	a.setHandle(id, MountHandle{Mount: m, Provider: p})
	a.rememberRecentAdd(fingerprint, id)
	return m, nil
}

// mountConfig turns wizard input into a driver Config (in-memory
// secrets) plus the credential blob to encrypt at rest. Validation
// errors are plain-language: they are shown verbatim in the wizard.
// ctx is carried for the providers whose config build touches the
// network (189 takes a held session here; the login itself already
// happened in BeginCloud189QRCode / BeginCloud189PasswordLogin).
func (a *App) mountConfig(ctx context.Context, in AddMountInput) (storage.Config, mountCredentials, error) {
	_ = ctx
	var creds mountCredentials
	cfg := storage.Config{Extra: map[string]string{}}
	switch in.Provider {
	case domain.ProviderS3:
		bucket := strings.TrimSpace(in.Bucket)
		prefix := strings.Trim(strings.TrimSpace(in.Prefix), "/")
		if err := validateS3BucketPrefix(bucket, prefix); err != nil {
			return cfg, creds, err
		}
		if strings.TrimSpace(in.AccessKey) == "" || strings.TrimSpace(in.SecretKey) == "" {
			return cfg, creds, fmt.Errorf("app: S3 需要填 AccessKey 和 SecretKey")
		}
		cfg.Endpoint = strings.TrimSpace(in.Endpoint)
		cfg.Region = strings.TrimSpace(in.Region)
		cfg.AccessKey = in.AccessKey
		cfg.SecretKey = in.SecretKey
		creds.AccessKey = in.AccessKey
		creds.SecretKey = in.SecretKey
		// R2 free-tier monitoring (v0.72.25): account id is
		// non-secret config, the token travels in Extra in
		// memory only and persists in the encrypted blob.
		// One without the other cannot query anything, so a
		// half-filled pair is a plain-language error here —
		// except on re-auth with a blank token, where
		// UpdateMountCredentials merges the saved token back
		// in before this validation would matter (it patches
		// the input first; see there).
		cfID := strings.TrimSpace(in.CloudflareAccountID)
		cfToken := strings.TrimSpace(in.CloudflareAPIToken)
		if (cfID == "") != (cfToken == "") {
			return cfg, creds, fmt.Errorf("app: R2 免费额度监控需要 Cloudflare Account ID 和 API Token 都填；不想监控就都留空")
		}
		if cfID != "" {
			cfg.Extra["cloudflare_account_id"] = cfID
			cfg.Extra["cloudflare_api_token"] = cfToken
			creds.CloudflareAPIToken = cfToken
		}
		if pd := strings.TrimSpace(in.PublicDomain); pd != "" {
			cfg.Extra["public_domain"] = pd
		}
		cfg.Extra["bucket"] = bucket
		cfg.Extra["prefix"] = prefix
		if in.PathStyle {
			cfg.Extra["pathStyle"] = "true"
		}
	case domain.ProviderDropbox, domain.ProviderDrive, domain.ProviderDrime, domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderBox, domain.ProviderPCloud:
		if strings.TrimSpace(in.AccessToken) == "" && strings.TrimSpace(in.RefreshToken) == "" {
			return cfg, creds, fmt.Errorf("app: 需要填 Access Token 或 Refresh Token（用授权码换取，或直接粘贴）")
		}
		cfg.Token = in.AccessToken
		creds.AccessToken = in.AccessToken
		creds.RefreshToken = in.RefreshToken
		creds.ClientSecret = in.ClientSecret
		cfg.Extra["refresh_token"] = in.RefreshToken
		cfg.Extra["client_id"] = strings.TrimSpace(in.ClientID)
		cfg.Extra["client_secret"] = in.ClientSecret
		if strings.TrimSpace(in.APIBase) != "" {
			cfg.Extra["api_base"] = strings.TrimSpace(in.APIBase)
		}
		if strings.TrimSpace(in.TokenURL) != "" {
			cfg.Extra["token_url"] = strings.TrimSpace(in.TokenURL)
		}
		if in.Provider == domain.ProviderDrive && strings.TrimSpace(in.RootID) != "" {
			cfg.Extra["rootId"] = strings.TrimSpace(in.RootID)
		}
		if in.Provider == domain.ProviderDrime && strings.TrimSpace(in.WorkspaceID) != "" {
			cfg.Extra["workspace_id"] = strings.TrimSpace(in.WorkspaceID)
		}
		if in.Provider == domain.ProviderSharePoint {
			driveID := sharePointDriveID(in)
			if driveID == "" {
				return cfg, creds, fmt.Errorf("app: 还没选文档库：请先选站点，再选要添加的文档库")
			}
			cfg.Extra["drive_id"] = driveID
			if v := sharePointField(in, "site_id", in.SiteID); v != "" {
				cfg.Extra["site_id"] = v
			}
			if v := sharePointField(in, "site_name", in.SiteName); v != "" {
				cfg.Extra["site_name"] = v
			}
			if v := sharePointField(in, "drive_name", in.DriveName); v != "" {
				cfg.Extra["drive_name"] = v
			}
		}
		if in.Provider == domain.ProviderPCloud {
			// The region is the user's choice ("auto" | "us" |
			// "eu"); the driver resolves the host from it
			// ("auto" = probe both hosts on first use).
			region := strings.ToLower(strings.TrimSpace(in.PCloudRegion))
			if region == "" {
				region = "auto"
			}
			cfg.Extra["pcloud_region"] = region
			switch region {
			case "us":
				cfg.Extra["pcloud_host"] = "api.pcloud.com"
			case "eu":
				cfg.Extra["pcloud_host"] = "eapi.pcloud.com"
			default:
				cfg.Extra["pcloud_host"] = ""
			}
		}
	case domain.ProviderMega:
		// MEGA logs in with email + password (optionally a 2FA
		// code). The password is in-memory only: after the
		// probe, AddMountWithCredentials / UpdateMountCredentials
		// export the session and store THAT (see
		// exportMegaSession) — the password never reaches disk.
		if strings.TrimSpace(in.MegaEmail) == "" || strings.TrimSpace(in.MegaPassword) == "" {
			return cfg, creds, fmt.Errorf("app: MEGA 需要填邮箱和密码")
		}
		cfg.Extra["mega_email"] = strings.TrimSpace(in.MegaEmail)
		cfg.Extra["mega_password"] = in.MegaPassword
		if strings.TrimSpace(in.MegaTwoFactor) != "" {
			cfg.Extra["mega_twofactor"] = strings.TrimSpace(in.MegaTwoFactor)
		}
	case domain.ProviderCloud189:
		// 189 (plan §4.1, G5): the login already happened
		// (QR or password) and the session is held server-side
		// under in.Cloud189LoginID. Take it here, single-use:
		// the wizard must log in again for the next save.
		// The password never reaches this input — only the
		// loginID does — so nothing secret is ever logged or
		// persisted from here except the session itself.
		sess, ok := a.takeHeldCloud189Session(strings.TrimSpace(in.Cloud189LoginID))
		if !ok {
			return cfg, creds, fmt.Errorf("app: 天翼云盘登录已过期或不存在，请重新扫码/登录后再保存")
		}
		cfg.Token = sess.AccessToken
		creds.AccessToken = sess.AccessToken
		creds.RefreshToken = sess.RefreshToken
		creds.Cloud189SessionKey = sess.SessionKey
		creds.Cloud189SessionSecret = sess.SessionSecret
		creds.Cloud189FamilySessionKey = sess.FamilySessionKey
		creds.Cloud189FamilySessionSecret = sess.FamilySessionSecret
		creds.Cloud189DeviceID = sess.DeviceID
		creds.Cloud189UserFinger = sess.UserFinger
		cfg.Extra["refresh_token"] = sess.RefreshToken
		cfg.Extra["cloud189_session_key"] = sess.SessionKey
		cfg.Extra["cloud189_session_secret"] = sess.SessionSecret
		cfg.Extra["cloud189_family_session_key"] = sess.FamilySessionKey
		cfg.Extra["cloud189_family_session_secret"] = sess.FamilySessionSecret
		cfg.Extra["cloud189_device_id"] = sess.DeviceID
		cfg.Extra["cloud189_user_finger"] = sess.UserFinger
		if sess.LoginName != "" {
			cfg.Extra["cloud189_login_name"] = sess.LoginName
		}
		// Family identity (Phase 7): a re-authorization of a
		// family mount carries the cloud type + resolved family
		// id + source-mount link through the input, so the
		// probe builds a family provider and the save keeps
		// the mount on its own cloud. The wizard never sets
		// these (it only creates personal mounts).
		if strings.TrimSpace(in.Cloud189CloudType) == "family" {
			cfg.Extra["cloud189_cloud_type"] = "family"
		}
		if fid := strings.TrimSpace(in.Cloud189FamilyID); fid != "" {
			cfg.Extra["cloud189_family_id"] = fid
		}
		if src := strings.TrimSpace(in.Cloud189PersonalMountID); src != "" {
			cfg.Extra["cloud189_personal_mount_id"] = src
		}
		if base := strings.TrimSpace(in.APIBase); base != "" {
			// Test/proxy override, same purpose as APIBase
			// for Dropbox/Drive: point all four 189 bases
			// at one URL (the wizard never sets it).
			for _, k := range []string{"cloud189_api_base", "cloud189_auth_base", "cloud189_web_base", "cloud189_upload_base"} {
				cfg.Extra[k] = base
			}
		}
	case domain.ProviderLocal:
		abs, err := filepath.Abs(strings.TrimSpace(in.LocalPath))
		if err != nil || strings.TrimSpace(in.LocalPath) == "" {
			return cfg, creds, fmt.Errorf("app: 本地文件夹需要填一个绝对路径，例如 /Users/zy/照片")
		}
		info, err := os.Stat(abs)
		if err != nil {
			return cfg, creds, fmt.Errorf("app: 本地文件夹不存在：%s", abs)
		}
		if !info.IsDir() {
			return cfg, creds, fmt.Errorf("app: 本地路径不是文件夹：%s", abs)
		}
		cfg.Extra["root"] = abs
	}
	// A mount authorized through the one-click builtin flow may
	// carry no client_id (the wizard never stored it): fill the
	// builtin ID so the first token refresh after the access
	// token expires does not fail with invalid_client.
	a.fillBuiltinClientID(in.Provider, cfg.Extra)
	// Per-mount proxy (v0.18.0): the driver (and its token
	// refresher) is built on this config, so the proxy travels
	// with the mount from the probe on. It is also part of the
	// test memo key (testMemoKey hashes the whole Config), so a
	// proxy change voids a passed probe memo.
	cfg.Proxy = a.resolveMountProxyConfig(strings.TrimSpace(in.ProxyRef))
	return cfg, creds, nil
}

// exportMegaSession stores a MEGA provider's exported session
// into the credential blob (in place of the password, which is
// never persisted). It is called after a successful probe in
// AddMountWithCredentials and UpdateMountCredentials: the login
// just succeeded, so the export is a local read of the session
// ID + master key — if it fails, the mount is NOT saved, because
// without a stored session it could never survive a restart
// (the password is not stored, so there would be nothing to log
// in with next time).
func exportMegaSession(ctx context.Context, p storage.Provider, creds *mountCredentials) error {
	se, ok := p.(storage.SessionExporter)
	if !ok {
		return fmt.Errorf("app: MEGA 驱动不支持导出会话")
	}
	sid, secret, err := se.ExportSession(ctx)
	if err != nil {
		return fmt.Errorf("app: MEGA 登录成功了，但没能保存会话，请重试")
	}
	creds.MegaSession = sid
	creds.MegaMasterKey = secret
	return nil
}

// nonSecretConfig is the per-mount driver config that is safe to
// store in plaintext in the mounts table. It never contains a token,
// key or client secret.
func (a *App) nonSecretConfig(in AddMountInput) map[string]string {
	cfg := map[string]string{}
	switch in.Provider {
	case domain.ProviderS3:
		cfg["endpoint"] = strings.TrimSpace(in.Endpoint)
		cfg["region"] = strings.TrimSpace(in.Region)
		cfg["bucket"] = strings.TrimSpace(in.Bucket)
		cfg["prefix"] = strings.Trim(strings.TrimSpace(in.Prefix), "/")
		if in.PathStyle {
			cfg["pathStyle"] = "true"
		}
		// R2 monitoring account id (non-secret). The token
		// never lands here — encrypted blob only.
		if cfID := strings.TrimSpace(in.CloudflareAccountID); cfID != "" {
			cfg["cloudflare_account_id"] = cfID
		}
		if pd := strings.TrimSpace(in.PublicDomain); pd != "" {
			cfg["public_domain"] = pd
		}
	case domain.ProviderDropbox, domain.ProviderDrive, domain.ProviderDrime, domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderBox, domain.ProviderPCloud:
		cfg["client_id"] = strings.TrimSpace(in.ClientID)
		if strings.TrimSpace(in.TokenURL) != "" {
			cfg["token_url"] = strings.TrimSpace(in.TokenURL)
		}
		if strings.TrimSpace(in.APIBase) != "" {
			cfg["api_base"] = strings.TrimSpace(in.APIBase)
		}
		if in.Provider == domain.ProviderDrive && strings.TrimSpace(in.RootID) != "" {
			cfg["rootId"] = strings.TrimSpace(in.RootID)
		}
		if in.Provider == domain.ProviderDrime {
			cfg["workspace_id"] = drimeWorkspaceID(in.WorkspaceID)
			if name := strings.TrimSpace(in.WorkspaceName); name != "" {
				cfg["workspace_name"] = name
			}
			if acct := strings.TrimSpace(in.DrimeAccountID); acct != "" {
				cfg["drime_account_id"] = acct
			}
		}
		if in.Provider == domain.ProviderSharePoint {
			// Library identity is non-secret config: the
			// driver rebinds to drive_id on every load, and
			// site/drive names label the mount in Settings.
			if v := sharePointDriveID(in); v != "" {
				cfg["drive_id"] = v
			}
			if v := sharePointField(in, "site_id", in.SiteID); v != "" {
				cfg["site_id"] = v
			}
			if v := sharePointField(in, "site_name", in.SiteName); v != "" {
				cfg["site_name"] = v
			}
			if v := sharePointField(in, "drive_name", in.DriveName); v != "" {
				cfg["drive_name"] = v
			}
		}
		if in.Provider == domain.ProviderPCloud {
			// The region (the user's choice) and the resolved
			// host (what the driver reads) are both non-secret.
			region := strings.ToLower(strings.TrimSpace(in.PCloudRegion))
			if region == "" {
				region = "auto"
			}
			cfg["pcloud_region"] = region
			switch region {
			case "us":
				cfg["pcloud_host"] = "api.pcloud.com"
			case "eu":
				cfg["pcloud_host"] = "eapi.pcloud.com"
			default:
				cfg["pcloud_host"] = ""
			}
		}
	case domain.ProviderMega:
		// The email is an identifier, not a secret (like a
		// client_id): it is stored so the re-auth dialog can
		// prefill it. The password and the 2FA code are never
		// stored — only the exported session (in the secrets
		// blob) survives a restart.
		cfg["mega_email"] = strings.TrimSpace(in.MegaEmail)
	case domain.ProviderCloud189:
		// The login name is an identifier, not a secret: it is
		// stored so the re-auth dialog can prefill it. A password
		// login knows it from the input; a QR login learns it
		// from the exported session, and Add/Update patch this
		// key after the export (see exportCloud189Session).
		// sessionKey/secret/DEVICEID NEVER land here.
		if name := strings.TrimSpace(in.Cloud189Account); name != "" {
			cfg["cloud189_login_name"] = name
		}
		// Family identity (Phase 7): the cloud type + family
		// id + source-mount link are non-secret config, so a
		// re-authorization keeps the mount on its own cloud.
		if strings.TrimSpace(in.Cloud189CloudType) == "family" {
			cfg["cloud189_cloud_type"] = "family"
		}
		if fid := strings.TrimSpace(in.Cloud189FamilyID); fid != "" {
			cfg["cloud189_family_id"] = fid
		}
		if src := strings.TrimSpace(in.Cloud189PersonalMountID); src != "" {
			cfg["cloud189_personal_mount_id"] = src
		}
	case domain.ProviderLocal:
		abs, _ := filepath.Abs(strings.TrimSpace(in.LocalPath))
		cfg["root"] = abs
	}
	// Same builtin fill as mountConfig: a mount authorized
	// through the one-click flow stores the builtin Client ID,
	// so a later refresh does not fail with invalid_client.
	a.fillBuiltinClientID(in.Provider, cfg)
	// Per-mount proxy (v0.18.0): persisted in the config map as
	// "proxy_ref" — no new mounts-table column. "" (follow
	// global) is omitted: absence means the same thing, and old
	// rows without the key keep working.
	if ref := strings.TrimSpace(in.ProxyRef); ref != "" {
		cfg["proxy_ref"] = ref
	}
	return cfg
}

// validateS3BucketPrefix rejects the two bucket/prefix mistakes
// that both produce the same symptom (an empty-looking bucket root):
// a bucket name containing "/" and a prefix that repeats the bucket
// name ("mybucket" or "mybucket/..."). Both the wizard (frontend)
// and mountConfig / UpdateMountRoot (backend) call this, so a bad
// value cannot slip in from either side.
func validateS3BucketPrefix(bucket, prefix string) error {
	if bucket == "" {
		return fmt.Errorf("app: S3 需要填桶名（Bucket）")
	}
	if strings.Contains(bucket, "/") {
		return fmt.Errorf("app: 桶名里不能有 /：桶名就是 %q 这样一个名字，桶里面的子文件夹请填到“桶内前缀”里", bucket)
	}
	if prefix == bucket {
		return fmt.Errorf("app: 桶内前缀不能就是桶名本身：前缀是桶里面的子文件夹，例如 photos/2024；想挂整个桶就把前缀留空")
	}
	if strings.HasPrefix(prefix, bucket+"/") {
		return fmt.Errorf("app: 桶内前缀不要把桶名再填一遍：前缀是桶里面的子文件夹，例如 photos/2024；想挂整个桶就把前缀留空")
	}
	return nil
}

// rootRefFor is the driver ref of the mount root. S3, Dropbox and
// Drive all use "" (provider root); local uses the absolute path.
// S3 used to return the bucket (or bucket/prefix) here, which the
// browse/sync/upload code then passed to p.List as a key prefix —
// the bucket root showed an empty "bucket" folder instead of its
// real files, and uploads landed under bucket/bucket/ (2026-11-25).
func rootRefFor(in AddMountInput) string {
	switch in.Provider {
	case domain.ProviderLocal:
		abs, _ := filepath.Abs(strings.TrimSpace(in.LocalPath))
		return abs
	default:
		return ""
	}
}

// drimeWorkspaceID normalizes a Drime workspace id: "" (the
// wizard's untouched default) is the personal space, id 0.
func drimeWorkspaceID(id string) string {
	if id = strings.TrimSpace(id); id != "" {
		return id
	}
	return "0"
}

// workspaceIDFor is the normalized Drime workspace id of an
// AddMountInput ("0" = personal space); "" for non-Drime mounts.
func workspaceIDFor(in AddMountInput) string {
	if in.Provider != domain.ProviderDrime {
		return ""
	}
	return drimeWorkspaceID(in.WorkspaceID)
}

// workspaceIDFromConfig is workspaceIDFor over a persisted
// non-secret config map (LoadMounts / summaries path). Old rows
// without workspace_id are personal-space mounts.
func workspaceIDFromConfig(provider domain.ProviderKind, cfg map[string]string) string {
	if provider != domain.ProviderDrime {
		return ""
	}
	return drimeWorkspaceID(cfg["workspace_id"])
}

// drimeAccountIDFromConfig is the persisted Drime account id of
// a mount ("" for non-Drime mounts and for Drime mounts saved
// before the identity was recorded — see drimeDuplicate for how
// the guard treats those).
func drimeAccountIDFromConfig(provider domain.ProviderKind, cfg map[string]string) string {
	if provider != domain.ProviderDrime {
		return ""
	}
	return strings.TrimSpace(cfg["drime_account_id"])
}

// workspaceLabelFor is the display label of the Drime workspace an
// AddMountInput binds to: the workspace name the wizard picked
// ("Xypass"), "个人空间" for workspace 0, and "工作区 <id>" when
// no name is known (manual id entry). "" for non-Drime mounts.
// The label is display only, but it is also the quota's scope —
// the Drime quota endpoint returns the usage of exactly this
// workspace, so the UI always shows the label next to the numbers.
func workspaceLabelFor(in AddMountInput) string {
	if in.Provider != domain.ProviderDrime {
		return ""
	}
	if name := strings.TrimSpace(in.WorkspaceName); name != "" {
		return name
	}
	if id := drimeWorkspaceID(in.WorkspaceID); id != "0" {
		return "工作区 " + id
	}
	return "个人空间"
}

// workspaceLabelFromConfig is workspaceLabelFor over a persisted
// non-secret config map (LoadMounts path). Mounts saved before
// workspace_name existed fall back to "工作区 <id>".
func workspaceLabelFromConfig(provider domain.ProviderKind, cfg map[string]string) string {
	if provider != domain.ProviderDrime {
		return ""
	}
	if name := strings.TrimSpace(cfg["workspace_name"]); name != "" {
		return name
	}
	if id := drimeWorkspaceID(cfg["workspace_id"]); id != "0" {
		return "工作区 " + id
	}
	return "个人空间"
}

// checkDrimeWorkspaceFree rejects adding (or re-authorizing onto)
// a Drime workspace that another mount of the SAME account
// already binds: one account + workspace = one mount, duplicates
// only confuse the sidebar and split caches. A different
// account's same-id workspace (every personal space is id 0) is
// a different space and stays addable. excludeID is the mount being re-authorized (""
// on add). Persisted rows are the truth (a mount may not be
// loaded into memory yet); in-memory handles cover DB-less use.
func (a *App) checkDrimeWorkspaceFree(in AddMountInput, excludeID string) error {
	if in.Provider != domain.ProviderDrime {
		return nil
	}
	want := drimeWorkspaceID(in.WorkspaceID)
	label := workspaceLabelFor(in)
	// Per account (drimeDuplicate): a second account's personal
	// space is not a duplicate of the first account's. When the
	// incoming account is unknown the old workspace-only判定
	// blocks, and the error says how to unblock a genuinely
	// different account (get the identity lookup to succeed).
	dupErr := func(name string) error {
		if strings.TrimSpace(in.DrimeAccountID) == "" {
			return fmt.Errorf("app: 工作区「%s」（ID %s）已经添加为网盘「%s」了，不能重复添加。如果这是另一个 Drime 账号的空间，请联网后在向导里重新获取工作区列表再保存，以便确认账号", label, want, name)
		}
		return fmt.Errorf("app: 工作区「%s」（ID %s）已经添加为网盘「%s」了，不能重复添加", label, want, name)
	}
	if a.DB != nil {
		if persisted, err := a.DB.ListMounts(); err == nil {
			for _, pm := range persisted {
				if pm.Mount.ID == excludeID || pm.Mount.Provider != domain.ProviderDrime {
					continue
				}
				if drimeDuplicate(want, in.DrimeAccountID,
					workspaceIDFromConfig(pm.Mount.Provider, pm.Config),
					drimeAccountIDFromConfig(pm.Mount.Provider, pm.Config)) {
					return dupErr(pm.Mount.DisplayName)
				}
			}
			return nil
		}
	}
	a.mountsMu.RLock()
	defer a.mountsMu.RUnlock()
	for id, h := range a.mounts {
		if id == excludeID || h.Mount == nil || h.Mount.Provider != domain.ProviderDrime {
			continue
		}
		if drimeDuplicate(want, in.DrimeAccountID, drimeWorkspaceID(h.Mount.WorkspaceID), h.Mount.DrimeAccountID) {
			return dupErr(h.Mount.DisplayName)
		}
	}
	return nil
}

// familyCloudFromConfig reports whether a persisted 189 mount
// serves the family cloud (Phase 7): the stored non-secret
// config carries cloud189_cloud_type=family. Any other value
// (including a typo) is personal — the driver applies the same
// rule, so the flag and the driver can never disagree.
func familyCloudFromConfig(cfg map[string]string) bool {
	return strings.TrimSpace(cfg["cloud189_cloud_type"]) == "family"
}

// familySourceMountIDFromConfig returns the personal 189 mount
// a family mount was created from (Phase 7): the stored
// non-secret config's cloud189_personal_mount_id. "" on personal
// mounts (and on family mounts created before the link existed —
// those cannot transfer until re-created, the transfer method
// reports it instead of guessing a sibling).
func familySourceMountIDFromConfig(cfg map[string]string) string {
	return strings.TrimSpace(cfg["cloud189_personal_mount_id"])
}

// endpointHost returns the host part of an endpoint URL ("" when
// empty or unparseable). Display only: the sidebar picks the R2
// (Cloudflare) or AWS S3 brand mark from it. The host is the public
// endpoint URL, never a credential.
func endpointHost(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// rootLabelFor is the display root shown in Settings: S3 shows the
// bucket (or bucket/prefix), local shows the absolute path,
// Dropbox/Drive show nothing. Display only — never pass it to a
// driver as a ref.
func rootLabelFor(in AddMountInput) string {
	switch in.Provider {
	case domain.ProviderS3:
		bucket := strings.TrimSpace(in.Bucket)
		if prefix := strings.Trim(strings.TrimSpace(in.Prefix), "/"); prefix != "" {
			return bucket + "/" + prefix
		}
		return bucket
	case domain.ProviderLocal:
		abs, _ := filepath.Abs(strings.TrimSpace(in.LocalPath))
		return abs
	case domain.ProviderSharePoint:
		return sharePointRootLabel(sharePointField(in, "site_name", in.SiteName),
			sharePointField(in, "drive_name", in.DriveName))
	default:
		return ""
	}
}

// healedRoot recomputes the (RootRef, RootLabel) a persisted mount
// should have from its stored non-secret config. ok is false when
// the config does not carry enough to recompute (e.g. an S3 row
// without a bucket): the caller then leaves the row untouched.
func healedRoot(provider domain.ProviderKind, cfg map[string]string) (rootRef, rootLabel string, ok bool) {
	switch provider {
	case domain.ProviderS3:
		bucket := strings.TrimSpace(cfg["bucket"])
		if bucket == "" {
			return "", "", false
		}
		prefix := strings.Trim(strings.TrimSpace(cfg["prefix"]), "/")
		label := bucket
		if prefix != "" {
			label = bucket + "/" + prefix
		}
		return "", label, true
	case domain.ProviderLocal:
		root := strings.TrimSpace(cfg["root"])
		if root == "" {
			return "", "", false
		}
		return root, root, true
	case domain.ProviderSharePoint:
		return "", sharePointRootLabel(cfg["site_name"], cfg["drive_name"]), true
	default:
		return "", "", true
	}
}

// ListMounts returns the registered mounts in creation order.
// During a background LoadMountsAsync it returns the mounts
// loaded so far — the caller polls MountsLoading for completion.
func (a *App) ListMounts() []*domain.Mount {
	a.mountsMu.RLock()
	defer a.mountsMu.RUnlock()
	return a.listMountsLocked()
}

// MountSummaries returns one lightweight summary per persisted
// mount, in sidebar order — straight from SQLite, no provider
// construction, no network (v0.40.0): the sidebar renders
// loading skeletons from these while the real mounts are still
// loading, so each group shows its real count from the start.
// A nil DB (or a read failure, logged) yields no summaries and
// the sidebar falls back to today's behaviour.
func (a *App) MountSummaries() []*domain.MountSummary {
	if a.DB == nil {
		return nil
	}
	persisted, err := a.DB.ListMounts()
	if err != nil {
		log.Printf("mounts: summaries: %v", err)
		return nil
	}
	out := make([]*domain.MountSummary, 0, len(persisted))
	for _, pm := range persisted {
		out = append(out, &domain.MountSummary{
			ID:             pm.Mount.ID,
			DisplayName:    pm.Mount.DisplayName,
			Provider:       pm.Mount.Provider,
			Group:          pm.Mount.Group,
			SortOrder:      pm.Mount.SortOrder,
			WorkspaceLabel: workspaceLabelFromConfig(pm.Mount.Provider, pm.Config),
			WorkspaceID:    workspaceIDFromConfig(pm.Mount.Provider, pm.Config),
			DrimeAccountID: drimeAccountIDFromConfig(pm.Mount.Provider, pm.Config),
			EndpointHost:   endpointHost(pm.Config["endpoint"]),
			Verified:       pm.Mount.Verified,
		})
	}
	return out
}

// RemoveMount unregisters a mount and deletes its local records
// (mount row, cached listings, encrypted credential blob). It never
// deletes cloud data: the files stay where they are. The rest of
// the group closes ranks, in memory and in SQLite, so sort_order
// stays dense.
func (a *App) RemoveMount(id string) error {
	h, ok := a.Mount(id)
	if !ok {
		return errUnknownMount
	}
	group, sortOrder := h.Mount.Group, h.Mount.SortOrder
	// Gallery sources of this drive (rows go with DeleteMount
	// in the DB transaction): remember ids to drop their
	// thumbnail cache buckets afterwards.
	var gallerySourceIDs []string
	if a.DB != nil {
		if rows, err := a.DB.ListGallerySources(); err == nil {
			for _, r := range rows {
				if r.MountID == id {
					gallerySourceIDs = append(gallerySourceIDs, r.ID)
				}
			}
		}
	}
	a.fpOnMountRemoved(id)
	a.mountsMu.Lock()
	delete(a.mounts, id)
	a.mountsMu.Unlock()
	if a.DB != nil {
		if err := a.DB.DeleteMount(id); err != nil {
			return err
		}
		// Best effort: a local mount has no secret row.
		_ = a.DB.DeleteSecret(secretIDFor(id))
	}
	if len(gallerySourceIDs) > 0 {
		if svc, err := a.galleryThumbs(); err == nil {
			for _, sid := range gallerySourceIDs {
				svc.deleteBucket(galleryThumbBucket(sid))
			}
		}
	}
	// Close ranks in memory under the write lock: SortOrder is
	// mutated in place, so no ListMounts reader may run
	// concurrently (it takes the read lock).
	a.mountsMu.Lock()
	for _, h2 := range a.mounts {
		if h2.Mount.Group == group && h2.Mount.SortOrder > sortOrder {
			h2.Mount.SortOrder--
		}
	}
	a.mountsMu.Unlock()
	return nil
}

// UpdateMountRoot changes only an S3 mount's bucket/prefix — never
// its credentials. It rebuilds the driver from the stored endpoint /
// region / credentials plus the new bucket/prefix, probes List("")
// against the new root, and only then swaps the live provider and
// persists. A failed probe (or validation) changes nothing: the old
// bucket/prefix and the old provider stay in place, and the caller
// gets a plain-language error.
func (a *App) UpdateMountRoot(ctx context.Context, id, bucket, prefix string) (*domain.Mount, error) {
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	if h.Mount.Provider != domain.ProviderS3 {
		return nil, fmt.Errorf("app: 只有 S3 网盘能改桶 / 前缀")
	}
	bucket = strings.TrimSpace(bucket)
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if err := validateS3BucketPrefix(bucket, prefix); err != nil {
		return nil, err
	}
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库还没初始化，改不了桶 / 前缀")
	}
	cfgMap, err := a.persistedConfig(id)
	if err != nil {
		return nil, err
	}
	newCfg := map[string]string{}
	for k, v := range cfgMap {
		newCfg[k] = v
	}
	newCfg["bucket"] = bucket
	newCfg["prefix"] = prefix
	cfg := storage.Config{
		Endpoint: newCfg["endpoint"],
		Region:   newCfg["region"],
		// Clone: the token injected below must never ride
		// into the persisted config map (newCfg is saved).
		Extra: maps.Clone(newCfg),
	}
	// The mount keeps its own proxy (v0.18.0): the rebuilt driver
	// must travel through it, not the global setting.
	cfg.Proxy = a.resolveMountProxyConfig(newCfg["proxy_ref"])
	a.mountRuntime(&cfg, id, domain.ProviderS3)
	if a.secrets != nil {
		creds, found, err := a.decryptMountCreds(h.Mount.AccountID)
		if err != nil {
			return nil, fmt.Errorf("app: 读保存的凭证失败：%w", err)
		}
		if found {
			cfg.AccessKey = creds.AccessKey
			cfg.SecretKey = creds.SecretKey
			if creds.CloudflareAPIToken != "" {
				cfg.Extra["cloudflare_api_token"] = creds.CloudflareAPIToken
			}
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := a.Registry.New(domain.ProviderS3, cfg)
	if err != nil {
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	if _, err := p.List(probeCtx, ""); err != nil {
		log.Printf("accounts: change bucket mount=%s: %v", id, err)
		return nil, humanProbeError(domain.ProviderS3, err)
	}
	label := bucket
	if prefix != "" {
		label = bucket + "/" + prefix
	}
	// Copy-on-write: the shared *domain.Mount is never mutated in
	// place, so a concurrent ListMounts reader cannot see a
	// half-updated mount.
	m := *h.Mount
	m.RootRef = ""
	m.RootLabel = label
	m.LoadError = ""
	m.UpdatedAt = time.Now().UTC()
	a.setHandle(id, MountHandle{Mount: &m, Provider: p})
	if err := a.DB.SaveMount(&m, newCfg); err != nil {
		return nil, err
	}
	return &m, nil
}

// credentialsEmpty reports whether the input carries no NEW
// credentials for its provider. Empty means "keep the stored
// ones", never "clear them": only a fully supplied replacement
// counts as a credential change. A half-filled form (new MEGA
// email, no password) is NOT empty — it takes the normal path
// and fails validation, so a half replacement can never silently
// keep the old account while the user thinks they switched.
func credentialsEmpty(in AddMountInput) bool {
	switch in.Provider {
	case domain.ProviderS3:
		return strings.TrimSpace(in.AccessKey) == "" && strings.TrimSpace(in.SecretKey) == ""
	case domain.ProviderDropbox, domain.ProviderDrive, domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderBox, domain.ProviderPCloud, domain.ProviderDrime:
		return strings.TrimSpace(in.AccessToken) == "" && strings.TrimSpace(in.RefreshToken) == ""
	case domain.ProviderMega:
		return strings.TrimSpace(in.MegaEmail) == "" && strings.TrimSpace(in.MegaPassword) == ""
	case domain.ProviderCloud189:
		// 189 hands a fresh login in with the loginID; no
		// loginID means no new session was produced.
		return strings.TrimSpace(in.Cloud189LoginID) == ""
	default:
		return true
	}
}

// updateMountCredentialsKeepCreds is the UpdateMountCredentials
// path for an edit that carries no new credentials (v0.65.0:
// rename-only saves used to fail here because mountConfig
// demanded fresh credentials). The stored credentials are
// re-used to build the provider and probe the root; the stored
// secret blob is left exactly as it was — only the name/group/
// proxy and the health fields change. A failed probe (dead or
// expired stored session) changes nothing and the error tells
// the user to re-enter credentials; the mount keeps working with
// the old ones until they do. The 189 rotation stash is merged
// the same way the normal path does, so a session rotated during
// the probe is not lost.
func (a *App) updateMountCredentialsKeepCreds(ctx context.Context, id string, in AddMountInput) (*domain.Mount, error) {
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	cfgMap, err := a.persistedConfig(id)
	if err != nil {
		return nil, err
	}
	// The wizard prefills the proxy from the mount, so the input
	// value is the user's choice even when it is "" (follow the
	// global setting) — apply it to the stored config copy
	// before rebuilding, so a proxy change in the same edit
	// takes effect. Every other driver field comes from the
	// stored row: the input's bucket/prefix/workspace are empty
	// in re-auth mode (never prefilled), and an empty value
	// must never clobber the stored root.
	if proxyRef := strings.TrimSpace(in.ProxyRef); proxyRef != cfgMap["proxy_ref"] {
		cfgMap = maps.Clone(cfgMap)
		cfgMap["proxy_ref"] = proxyRef
	}
	// R2 monitoring (v0.72.25) is editable on this path too:
	// adding a Cloudflare token to an existing R2 mount must
	// not demand re-typing the S3 keys. The dialog prefills
	// the account id, so the input value is the user's choice
	// (clearing it turns monitoring off); a blank token keeps
	// the saved one.
	cfAccountID := strings.TrimSpace(in.CloudflareAccountID)
	publicDomain := strings.TrimSpace(in.PublicDomain)
	if in.Provider == domain.ProviderS3 &&
		(cfAccountID != cfgMap["cloudflare_account_id"] || publicDomain != cfgMap["public_domain"]) {
		cfgMap = maps.Clone(cfgMap)
		if cfAccountID == "" {
			delete(cfgMap, "cloudflare_account_id")
		} else {
			cfgMap["cloudflare_account_id"] = cfAccountID
		}
		if publicDomain == "" {
			delete(cfgMap, "public_domain")
		} else {
			cfgMap["public_domain"] = publicDomain
		}
	}
	cfg, creds, found, err := a.storedConfig(id, cfgMap)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("app: 这个网盘没有保存的凭证，请重新填写凭证后再保存")
	}
	// Probe window over the stored credentials: clears any
	// stale stash, so a rename-only save merges nothing but
	// a rotation this probe itself chained from them.
	a.beginTokenSaveWindow(id, creds.RefreshToken)
	defer a.endTokenSaveWindow(id)
	secretDirty := false
	if in.Provider == domain.ProviderS3 {
		if cfToken := strings.TrimSpace(in.CloudflareAPIToken); cfToken != "" && cfToken != creds.CloudflareAPIToken {
			creds.CloudflareAPIToken = cfToken
			secretDirty = true
		}
		if cfAccountID == "" && creds.CloudflareAPIToken != "" {
			creds.CloudflareAPIToken = ""
			secretDirty = true
		}
		if cfAccountID != "" && creds.CloudflareAPIToken == "" {
			return nil, fmt.Errorf("app: R2 免费额度监控需要 Cloudflare Account ID 和 API Token 都填；不想监控就都留空")
		}
		if cfg.Extra == nil {
			cfg.Extra = map[string]string{}
		}
		if creds.CloudflareAPIToken != "" {
			cfg.Extra["cloudflare_api_token"] = creds.CloudflareAPIToken
		} else {
			delete(cfg.Extra, "cloudflare_api_token")
		}
	}
	p, err := a.Registry.New(in.Provider, cfg)
	if err != nil {
		if errors.Is(err, storage.ErrSessionExpired) {
			return nil, fmt.Errorf("app: 保存的会话已过期，请重新填写凭证后再保存")
		}
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	verified := false
	if in.SkipProbe {
		verified = a.testedRecently(in.Provider, cfg, creds)
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := probeRoot(probeCtx, p); err != nil {
			log.Printf("accounts: keep-creds probe provider=%s: %v", in.Provider, err)
			return nil, humanProbeError(in.Provider, err)
		}
		verified = true
	}
	// Copy-on-write: the shared *domain.Mount is never mutated
	// in place. Root/labels stay exactly as stored — the input
	// carries no root for this path.
	m := *h.Mount
	if name := strings.TrimSpace(in.DisplayName); name != "" {
		m.DisplayName = name
	}
	m.Group = strings.TrimSpace(in.Group)
	m.ProxyRef = strings.TrimSpace(in.ProxyRef)
	if in.Provider == domain.ProviderS3 {
		m.CloudflareAccountID = cfAccountID
		m.HasCloudflareToken = creds.CloudflareAPIToken != ""
		m.PublicDomain = publicDomain
	}
	m.Caps = p.Caps()
	m.Status = domain.MountOK
	m.LoadError = ""
	m.Verified = verified
	m.UpdatedAt = time.Now().UTC()
	if a.DB != nil {
		// 189: a session rotated during the probe must be
		// persisted, like the normal path does. S3: a changed
		// Cloudflare monitoring token (secretDirty) likewise.
		// Every other edit keeps the old blob untouched.
		if in.Provider == domain.ProviderCloud189 {
			if u, ok := a.takeCloud189SessionUpdate(id); ok {
				mergeCloud189SessionUpdate(&creds, u)
				secretDirty = true
			}
		}
		// OAuth rotation during the probe: the hook already
		// wrote it into the blob; merge + rewrite anyway so
		// the persisted pair is the rotated one even if that
		// best-effort write-back failed.
		if p, ok := a.takeTokenRotation(id); ok && mergeTokenRotation(&creds, p) {
			secretDirty = true
		}
		if secretDirty {
			plain, err := json.Marshal(creds)
			if err != nil {
				return nil, fmt.Errorf("app: 重新授权：%w", err)
			}
			ct, err := a.secrets.Encrypt(plain)
			if err != nil {
				return nil, fmt.Errorf("app: 加密凭证失败：%w", err)
			}
			if err := a.DB.SaveMountAndSecret(&m, cfgMap, secretIDFor(id), ct); err != nil {
				return nil, err
			}
			a.setHandle(id, MountHandle{Mount: &m, Provider: p})
			return &m, nil
		}
		if err := a.DB.SaveMount(&m, cfgMap); err != nil {
			return nil, err
		}
	}
	a.setHandle(id, MountHandle{Mount: &m, Provider: p})
	return &m, nil
}

// UpdateMountCredentials re-authorizes an existing mount IN PLACE
// (V0.9.0, item 3): when a token expires or the user switches
// accounts, the new credentials are validated and probed first; only
// on success are the live provider, the encrypted credential blob
// and the non-secret config swapped — in one SQLite transaction.
// The mount ID, sync jobs, group, cached baselines and (for the
// same account) cached listings all survive: the user never has to
// delete-and-re-add the mount, and no task silently re-points.
// A failed probe changes nothing: the old provider and the old
// credentials stay exactly as they were.
//
// The wizard prefills name/group from the mount, so a re-auth that
// only swaps the token round-trips them unchanged; an explicit new
// name/group in the input is applied. For S3 the bucket/prefix in
// the input also take effect (re-auth doubles as a root change);
// for Drime the workspace id in the input takes effect.
//
// v0.65.0: an input with NO new credentials no longer fails
// validation — it takes the keep-credentials path above
// (updateMountCredentialsKeepCreds), which re-probes with the
// stored credentials and only updates name/group/proxy. Renaming
// a mount never demands re-typing a password again.
func (a *App) UpdateMountCredentials(ctx context.Context, id string, in AddMountInput) (*domain.Mount, error) {
	a.mountSaveMu.Lock()
	defer a.mountSaveMu.Unlock()
	a.applyPendingRotation(&in)
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	if in.Provider != h.Mount.Provider {
		return nil, fmt.Errorf("app: 这个网盘的类型和所选凭证类型对不上，不能这样重新授权")
	}
	if in.Provider == domain.ProviderLocal {
		return nil, fmt.Errorf("app: 本地文件夹没有凭证可以更新")
	}
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	// No new credentials in the input: keep the stored ones.
	if credentialsEmpty(in) {
		return a.updateMountCredentialsKeepCreds(ctx, id, in)
	}
	// Re-auth without picking from the list (manual id / untouched
	// form) carries no workspace name: keep the stored name when
	// the workspace itself did not change, so the sidebar label
	// does not regress from "Xypass" to "工作区 8822".
	if in.Provider == domain.ProviderDrime && strings.TrimSpace(in.WorkspaceName) == "" {
		if cfgMap, err := a.persistedConfig(id); err == nil &&
			workspaceIDFromConfig(in.Provider, cfgMap) == drimeWorkspaceID(in.WorkspaceID) {
			in.WorkspaceName = cfgMap["workspace_name"]
		}
	}
	a.resolveDrimeAccount(ctx, &in)
	if err := a.checkDrimeWorkspaceFree(in, id); err != nil {
		return nil, err
	}
	// SharePoint re-auth: the wizard input may carry no
	// library identity (token-only re-authorization) —
	// restore it from the stored config so the mount stays
	// bound to the same document library instead of failing
	// validation or silently rebinding. An explicit new
	// drive_id in the input wins (and is duplicate-checked).
	if in.Provider == domain.ProviderSharePoint && sharePointDriveID(in) == "" {
		if cfgMap, err := a.persistedConfig(id); err == nil {
			in.DriveID = strings.TrimSpace(cfgMap["drive_id"])
			if strings.TrimSpace(in.SiteID) == "" {
				in.SiteID = strings.TrimSpace(cfgMap["site_id"])
			}
			if strings.TrimSpace(in.SiteName) == "" {
				in.SiteName = strings.TrimSpace(cfgMap["site_name"])
			}
			if strings.TrimSpace(in.DriveName) == "" {
				in.DriveName = strings.TrimSpace(cfgMap["drive_name"])
			}
		}
	}
	if err := a.checkSharePointDriveFree(in, id); err != nil {
		return nil, err
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &in); err != nil {
		return nil, err
	}
	// 189 family mount (Phase 7): a re-authorization keeps the
	// mount on its own cloud — the wizard input never carries
	// the cloud type, so it is restored from the stored mount
	// before mountConfig builds the probe config. Without this
	// the probe would build a personal provider and the save
	// would drop cloud189_cloud_type from the config, silently
	// turning the family mount into a personal one.
	if in.Provider == domain.ProviderCloud189 && h.Mount.FamilyCloud {
		in.Cloud189CloudType = "family"
		if cfgMap, err := a.persistedConfig(id); err == nil {
			if fid := strings.TrimSpace(cfgMap["cloud189_family_id"]); fid != "" {
				in.Cloud189FamilyID = fid
			}
			if src := strings.TrimSpace(cfgMap["cloud189_personal_mount_id"]); src != "" {
				in.Cloud189PersonalMountID = src
			}
		}
	}
	// R2 monitoring (v0.72.25): the dialog prefills the
	// account id and leaves the token blank = keep the saved
	// one, so merge it back before mountConfig's pair
	// validation. Clearing the account id turns monitoring
	// off (both stay empty, the new blob drops the token).
	if in.Provider == domain.ProviderS3 &&
		strings.TrimSpace(in.CloudflareAccountID) != "" &&
		strings.TrimSpace(in.CloudflareAPIToken) == "" {
		if saved, found, err := a.decryptMountCreds(h.Mount.AccountID); err == nil && found {
			in.CloudflareAPIToken = saved.CloudflareAPIToken
		}
	}
	cfg, creds, err := a.mountConfig(ctx, in)
	if err != nil {
		return nil, err
	}
	// Probe window: clears any stash from before this save
	// (e.g. the old account's runtime refresh) and admits
	// only rotations chained from the new credentials, so
	// re-authorizing onto another account can never merge
	// the old account's pair over it.
	a.beginTokenSaveWindow(id, creds.RefreshToken)
	defer a.endTokenSaveWindow(id)
	a.mountRuntime(&cfg, id, in.Provider)
	p, err := a.Registry.New(in.Provider, cfg)
	if err != nil {
		a.rememberProbeRotation(id, in.Provider, in.ClientID, creds.RefreshToken)
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	verified := false
	if in.SkipProbe {
		verified = a.testedRecently(in.Provider, cfg, creds)
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := probeRoot(probeCtx, p); err != nil {
			log.Printf("accounts: reauthorize probe provider=%s: %v", in.Provider, err)
			a.rememberProbeRotation(id, in.Provider, in.ClientID, creds.RefreshToken)
			return nil, humanProbeError(in.Provider, err)
		}
		verified = true
	}
	// MEGA: the probe just logged in with the password — export
	// the session now and store THAT, never the password (see
	// exportMegaSession). A failed export aborts the re-auth.
	if in.Provider == domain.ProviderMega {
		if err := exportMegaSession(ctx, p, &creds); err != nil {
			return nil, err
		}
	}
	// 189: same export rule as Add (live session, login name
	// patch), plus the scheme-B merge: the hook may already have
	// written the rotated blob during the probe, but the marshal
	// below would overwrite it with the pre-rotation creds —
	// merging the stash first keeps the fresh values.
	nonSecret := a.nonSecretConfig(in)
	if in.Provider == domain.ProviderCloud189 {
		sess, err := exportCloud189Session(ctx, p, &creds)
		if err != nil {
			return nil, err
		}
		if sess.LoginName != "" {
			nonSecret["cloud189_login_name"] = sess.LoginName
		}
		if u, ok := a.takeCloud189SessionUpdate(id); ok {
			mergeCloud189SessionUpdate(&creds, u)
		}
	}
	// OAuth: merge a probe-time refresh-token rotation
	// before marshaling — the hook may already have written
	// the rotated pair into the blob during the probe, and
	// the marshal below would overwrite it with the
	// pre-rotation (now dead) refresh token.
	if p, ok := a.takeTokenRotation(id); ok {
		mergeTokenRotation(&creds, p)
	}
	plain, err := json.Marshal(creds)
	if err != nil {
		a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
		return nil, fmt.Errorf("app: 重新授权：%w", err)
	}
	ct, err := a.secrets.Encrypt(plain)
	if err != nil {
		a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
		return nil, fmt.Errorf("app: 加密凭证失败：%w", err)
	}
	m := *h.Mount
	if name := strings.TrimSpace(in.DisplayName); name != "" {
		m.DisplayName = name
	}
	m.Group = strings.TrimSpace(in.Group)
	m.ProxyRef = strings.TrimSpace(in.ProxyRef)
	m.RootRef = rootRefFor(in)
	m.RootLabel = rootLabelFor(in)
	m.WorkspaceLabel = workspaceLabelFor(in)
	m.WorkspaceID = workspaceIDFor(in)
	// The account identity follows the NEW token: known identity
	// replaces (and backfills legacy mounts); unknown clears
	// rather than keeping the old account's id on a token that
	// may belong to someone else.
	m.DrimeAccountID = strings.TrimSpace(in.DrimeAccountID)
	m.EndpointHost = endpointHost(in.Endpoint)
	m.CloudflareAccountID = strings.TrimSpace(in.CloudflareAccountID)
	m.HasCloudflareToken = strings.TrimSpace(in.CloudflareAPIToken) != ""
	m.PublicDomain = strings.TrimSpace(in.PublicDomain)
	m.Caps = p.Caps()
	m.Status = domain.MountOK
	m.LoadError = ""
	m.Verified = verified
	m.UpdatedAt = time.Now().UTC()
	if a.DB != nil {
		if err := a.DB.SaveMountAndSecret(&m, nonSecret, secretIDFor(id), ct); err != nil {
			a.rememberPendingRotation(in.Provider, in.ClientID, in.RefreshToken, creds.AccessToken, creds.RefreshToken)
			return nil, err
		}
	}
	a.setHandle(id, MountHandle{Mount: &m, Provider: p})
	return &m, nil
}

// persistedConfig returns the stored non-secret config of one mount.
func (a *App) persistedConfig(id string) (map[string]string, error) {
	persisted, err := a.DB.ListMounts()
	if err != nil {
		return nil, err
	}
	for _, pm := range persisted {
		if pm.Mount.ID == id {
			cfg := pm.Config
			if cfg == nil {
				cfg = map[string]string{}
			}
			return cfg, nil
		}
	}
	return nil, errUnknownMount
}

// decryptMountCreds decrypts one mount's stored credential blob.
// found is false when the mount has no secret row (local mounts).
func (a *App) decryptMountCreds(accountID string) (mountCredentials, bool, error) {
	var creds mountCredentials
	ct, err := a.DB.LoadSecret(accountID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return creds, false, nil
		}
		return creds, false, err
	}
	plain, err := a.secrets.Decrypt(ct)
	if err != nil {
		return creds, false, err
	}
	if err := json.Unmarshal(plain, &creds); err != nil {
		return creds, false, err
	}
	return creds, true, nil
}

// UpdateMountGroup changes a mount's sidebar group, in memory and in
// SQLite, so the group survives a restart together with the mount.
// The mount is appended at the end of the new group; moving to the
// same group is a no-op. (Drag-sort uses MoveMount, which places
// the mount at an exact index instead.)
func (a *App) UpdateMountGroup(id, group string) error {
	h, ok := a.Mount(id)
	if !ok {
		return errUnknownMount
	}
	if h.Mount.Group == group {
		return nil
	}
	// Copy-on-write under the write lock (see RemoveMount): the
	// group/slot computation and the swap are one critical
	// section, so two concurrent moves cannot take the same slot.
	a.mountsMu.Lock()
	sortOrder := -1
	for _, h2 := range a.mounts {
		if h2.Mount.Group == group && h2.Mount.SortOrder > sortOrder {
			sortOrder = h2.Mount.SortOrder
		}
	}
	m := *h.Mount
	m.Group = group
	m.SortOrder = sortOrder + 1
	m.UpdatedAt = time.Now().UTC()
	a.mounts[id] = MountHandle{Mount: &m, Provider: h.Provider}
	a.mountsMu.Unlock()
	if a.DB != nil {
		return a.DB.UpdateMountGroup(id, group)
	}
	return nil
}

// UpdateMountMeta renames a mount and/or moves it to another group
// (v0.65.0, the rename-only path): name + group only, no
// credential is read, written or validated, no probe runs, and the
// cached listings/cursors survive — renaming is a metadata edit,
// not a re-authorization. A mount whose session expired can still
// be renamed; re-entering credentials stays a separate, explicit
// step (Settings → 重新授权). Changing the group appends the mount
// at the end of the new group, like UpdateMountGroup; changing
// nothing is a no-op. The returned mount is the updated row.
func (a *App) UpdateMountMeta(id, displayName, group string) (*domain.Mount, error) {
	name := strings.TrimSpace(displayName)
	if name == "" {
		return nil, fmt.Errorf("app: 请给网盘起个名字")
	}
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	group = strings.TrimSpace(group)
	if name == h.Mount.DisplayName && group == h.Mount.Group {
		return h.Mount, nil
	}
	// Copy-on-write under the write lock (see UpdateMountGroup):
	// the group/slot computation and the swap are one critical
	// section, so two concurrent moves cannot take the same slot.
	groupChanged := group != h.Mount.Group
	a.mountsMu.Lock()
	sortOrder := h.Mount.SortOrder
	if groupChanged {
		sortOrder = -1
		for _, h2 := range a.mounts {
			if h2.Mount.Group == group && h2.Mount.SortOrder > sortOrder {
				sortOrder = h2.Mount.SortOrder
			}
		}
		sortOrder++
	}
	m := *h.Mount
	m.DisplayName = name
	m.Group = group
	m.SortOrder = sortOrder
	m.UpdatedAt = time.Now().UTC()
	a.mounts[id] = MountHandle{Mount: &m, Provider: h.Provider}
	a.mountsMu.Unlock()
	if a.DB != nil {
		if err := a.DB.UpdateMountMeta(id, name, group, groupChanged); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

// MoveMount moves a mount to the index-th position of group
// (0-based, clamped to [0, len(group)]), in memory and in SQLite.
// Inside a group the displaced mounts shift down: dragging the
// 8th mount to the 4th position pushes the old 4th..7th to
// 5th..8th. Across groups the source group closes ranks and the
// target group makes room; moving to an empty group is index 0.
// Moving to the same position is a no-op: nothing is written and
// UpdatedAt is untouched.
func (a *App) MoveMount(ctx context.Context, id, group string, index int) (*domain.Mount, error) {
	_ = ctx
	// The whole read-compute-renumber runs under the write lock:
	// renumbering mutates Group/SortOrder in place, and the
	// member snapshot must not change mid-move (a background
	// load finishing, or a concurrent move). The DB write happens
	// after the unlock — it is quick SQLite, and the in-memory
	// order is already final either way.
	a.mountsMu.Lock()
	h, ok := a.mounts[id]
	if !ok {
		a.mountsMu.Unlock()
		return nil, errUnknownMount
	}
	// Current members per group, in sort_order order.
	members := map[string][]*domain.Mount{}
	for _, m := range a.listMountsLocked() {
		members[m.Group] = append(members[m.Group], m)
	}
	srcGroup := h.Mount.Group
	src := members[srcGroup]
	cur := -1
	for i, m := range src {
		if m.ID == id {
			cur = i
			break
		}
	}
	if cur < 0 {
		a.mountsMu.Unlock()
		return nil, fmt.Errorf("app: 这个网盘不在它的分组里，请刷新后再试")
	}
	dst := members[group]
	if group == srcGroup {
		dst = append(dst[:cur:cur], dst[cur+1:]...)
	}
	if index < 0 {
		index = 0
	}
	if index > len(dst) {
		index = len(dst)
	}
	if group == srcGroup && index == cur {
		a.mountsMu.Unlock()
		return h.Mount, nil
	}
	newDst := make([]*domain.Mount, 0, len(dst)+1)
	newDst = append(newDst, dst[:index]...)
	newDst = append(newDst, h.Mount)
	newDst = append(newDst, dst[index:]...)
	// Renumber the affected groups densely 0..n-1; collect the
	// rows whose (group, sort_order) actually changed.
	now := time.Now().UTC()
	var orders []cache.MountOrder
	renumber := func(g string, list []*domain.Mount) {
		for i, m := range list {
			if m.Group != g || m.SortOrder != i {
				m.Group = g
				m.SortOrder = i
				m.UpdatedAt = now
				orders = append(orders, cache.MountOrder{ID: m.ID, Group: g, SortOrder: i})
			}
		}
	}
	if group == srcGroup {
		renumber(group, newDst)
	} else {
		newSrc := append(src[:cur:cur], src[cur+1:]...)
		renumber(srcGroup, newSrc)
		renumber(group, newDst)
	}
	a.mountsMu.Unlock()
	if a.DB != nil {
		if err := a.DB.UpdateMountOrders(orders); err != nil {
			return nil, err
		}
	}
	return h.Mount, nil
}

// probeRoot is the one cheap connection probe every save/test
// path shares: a single List of the provider root. It never
// persists anything.
func probeRoot(ctx context.Context, p storage.Provider) error {
	_, err := p.List(ctx, "")
	return err
}

// TestMountConfig probes a not-yet-saved mount's config (C,
// one-page form "测试连接"): it validates, builds the provider
// and lists the root, but persists nothing. The caller shows the
// plain-language error and still offers "保存" — saving is the
// user's choice, the test is only information.
func (a *App) TestMountConfig(ctx context.Context, in AddMountInput) error {
	// Same serial lock as saves: the test probe can redeem
	// (rotate) the refresh token, and two concurrent
	// redemptions of one token — test vs save, test vs
	// test — can strand one side on a dead token.
	a.mountSaveMu.Lock()
	defer a.mountSaveMu.Unlock()
	// No display-name check here: a connectivity probe does not
	// need a name — the wizard's in-component test (step 2) runs
	// right after the token exchange, possibly before the user
	// typed a name, and a name error there would read as a
	// connection failure. The name is still required at save
	// (AddMountWithCredentials) and by the wizard's Next gating.
	switch in.Provider {
	case domain.ProviderS3, domain.ProviderDropbox, domain.ProviderDrive, domain.ProviderDrime, domain.ProviderOneDrive, domain.ProviderSharePoint, domain.ProviderBox, domain.ProviderPCloud, domain.ProviderMega, domain.ProviderCloud189, domain.ProviderLocal:
	default:
		return fmt.Errorf("app: %s 还在 V0.2 接入，现在加不了", in.Provider)
	}
	a.applyPendingRotation(&in)
	cfg, creds, err := a.mountConfig(ctx, in)
	if err != nil {
		return err
	}
	// A rotation during the test probe must not be lost:
	// nothing is persisted here and the frontend still holds
	// the old refresh token, so remember the pair against it
	// for the save that follows.
	oldRefreshToken := creds.RefreshToken
	cfg.OnTokenRefreshed = func(accessToken, refreshToken string) {
		a.rememberPendingRotation(in.Provider, in.ClientID, oldRefreshToken, accessToken, refreshToken)
	}
	p, err := a.Registry.New(in.Provider, cfg)
	if err != nil {
		return fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := probeRoot(probeCtx, p); err != nil {
		log.Printf("accounts: test mount config probe provider=%s: %v", in.Provider, err)
		return humanProbeError(in.Provider, err)
	}
	// Remember the pass: a save of this exact config within 5
	// minutes is stored Verified without probing again.
	a.rememberTested(in.Provider, cfg, creds)
	return nil
}

// ListS3Buckets lists the buckets an S3 AccessKey can see, for the
// add-mount wizard's bucket picker (v0.41.0). The bucket is NOT
// part of the call — ListBuckets is service-level — so this
// deliberately does NOT go through mountConfig (which requires a
// bucket). The key/secret are used for this one call only: never
// logged, never persisted. A key scoped to a single bucket usually
// cannot list buckets (403): the error says so in plain words and
// the wizard keeps manual bucket entry as the fallback.
func (a *App) ListS3Buckets(ctx context.Context, in AddMountInput) ([]string, error) {
	if in.Provider != domain.ProviderS3 {
		return nil, fmt.Errorf("app: 只有 S3 能列 bucket")
	}
	if strings.TrimSpace(in.AccessKey) == "" || strings.TrimSpace(in.SecretKey) == "" {
		return nil, fmt.Errorf("app: 请先填 AccessKey 和 SecretKey")
	}
	cfg := storage.Config{
		Endpoint:  strings.TrimSpace(in.Endpoint),
		Region:    strings.TrimSpace(in.Region),
		AccessKey: in.AccessKey,
		SecretKey: in.SecretKey,
		Extra:     map[string]string{},
	}
	if in.PathStyle {
		cfg.Extra["pathStyle"] = "true"
	}
	cfg.Proxy = a.resolveMountProxyConfig(strings.TrimSpace(in.ProxyRef))
	client, err := s3provider.NewClient(cfg)
	if err != nil {
		log.Printf("accounts: list s3 buckets new client: %v", err)
		return nil, humanListBucketsError(err)
	}
	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := client.ListBuckets(listCtx, &s3.ListBucketsInput{})
	if err != nil {
		log.Printf("accounts: list s3 buckets endpoint=%s region=%s: %v", cfg.Endpoint, cfg.Region, err)
		return nil, humanListBucketsError(err)
	}
	names := make([]string, 0, len(out.Buckets))
	for _, b := range out.Buckets {
		if b.Name != nil && *b.Name != "" {
			names = append(names, *b.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// humanListBucketsError turns a ListBuckets failure into plain
// language for the bucket picker. A 403 here usually means the key
// is scoped to one bucket and cannot list — the wizard keeps manual
// entry, so the message says so instead of reading as a dead end.
// InvalidAccessKeyId / SignatureDoesNotMatch are checked first:
// they are wrong-key failures, not permission failures.
func humanListBucketsError(err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "InvalidAccessKeyId"), strings.Contains(msg, "SignatureDoesNotMatch"):
		return fmt.Errorf("app: AccessKey 或 SecretKey 不对，请检查后重试")
	case strings.Contains(msg, "403"), strings.Contains(msg, "AccessDenied"):
		return fmt.Errorf("app: 这个 key 没有列出 bucket 的权限（常见于只授权了单个 bucket 的 key），可以直接在下面手输桶名")
	case strings.Contains(msg, "401"), strings.Contains(msg, "unauthorized"):
		return fmt.Errorf("app: 授权失败：AccessKey 或 SecretKey 不对，请检查后重试")
	case strings.Contains(msg, "no such host"):
		return fmt.Errorf("app: 找不到这个主机：检查 Endpoint 地址是否写对")
	case strings.Contains(msg, "connection refused"):
		return fmt.Errorf("app: 连接被拒绝：对方服务没在运行，或地址/端口不对")
	case strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "Client.Timeout"),
		strings.Contains(msg, "deadline exceeded"):
		return fmt.Errorf("app: 连接超时：网络不通或对方没有响应")
	default:
		return fmt.Errorf("app: 没能列出 bucket，请检查填写的信息后重试，也可以直接手输桶名")
	}
}

// testMemoKey hashes the probe inputs (provider + driver config
// incl. credentials). DisplayName/Group are deliberately NOT part
// of the key: renaming after a passed test must not void it.
func testMemoKey(provider domain.ProviderKind, cfg storage.Config, creds mountCredentials) string {
	canon, _ := json.Marshal(struct {
		Provider domain.ProviderKind `json:"provider"`
		Config   storage.Config      `json:"config"`
		Creds    mountCredentials    `json:"creds"`
	}{provider, cfg, creds})
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

func (a *App) rememberTested(provider domain.ProviderKind, cfg storage.Config, creds mountCredentials) {
	a.testedMu.Lock()
	defer a.testedMu.Unlock()
	if a.testedOK == nil {
		a.testedOK = map[string]time.Time{}
	}
	a.testedOK[testMemoKey(provider, cfg, creds)] = time.Now()
}

// testedRecently reports whether this exact config passed
// TestMountConfig within the last 5 minutes.
func (a *App) testedRecently(provider domain.ProviderKind, cfg storage.Config, creds mountCredentials) bool {
	a.testedMu.Lock()
	defer a.testedMu.Unlock()
	at, ok := a.testedOK[testMemoKey(provider, cfg, creds)]
	return ok && time.Since(at) <= 5*time.Minute
}

// storedConfig rebuilds the driver config for a SAVED mount from
// its persisted non-secret config map plus the decrypted credential
// blob — the same assembly LoadMounts uses at startup (see
// buildPersistedMount). found is false when the mount has no secret
// row (local mounts, or a row saved before secrets existed). The
// caller decides whether to probe: TestMount and UpdateMountProxy
// probe through buildSavedMountProvider, the UpdateMountCredentials
// keep-credentials path probes with the stored session itself.
func (a *App) storedConfig(id string, cfgMap map[string]string) (storage.Config, mountCredentials, bool, error) {
	h, ok := a.Mount(id)
	if !ok {
		return storage.Config{}, mountCredentials{}, false, errUnknownMount
	}
	cfg := storage.Config{
		Endpoint: cfgMap["endpoint"],
		Region:   cfgMap["region"],
		// Clone: secrets injected into Extra below (refresh
		// token, client secret, Cloudflare token, sessions)
		// must never mutate the caller's map — several
		// callers save that map back as the mount's plaintext
		// config.
		Extra: maps.Clone(cfgMap),
	}
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	cfg.Proxy = a.resolveMountProxyConfig(cfgMap["proxy_ref"])
	a.mountRuntime(&cfg, id, h.Mount.Provider)
	var creds mountCredentials
	found := false
	if a.secrets != nil {
		var err error
		creds, found, err = a.decryptMountCreds(h.Mount.AccountID)
		if err != nil {
			return cfg, creds, false, fmt.Errorf("app: 读保存的凭证失败：%w", err)
		}
		if found {
			cfg.AccessKey = creds.AccessKey
			cfg.SecretKey = creds.SecretKey
			cfg.Token = creds.AccessToken
			cfg.Extra["refresh_token"] = creds.RefreshToken
			cfg.Extra["client_secret"] = creds.ClientSecret
			// R2 monitoring token (v0.72.25): memory only,
			// never in the plaintext config map.
			if creds.CloudflareAPIToken != "" {
				cfg.Extra["cloudflare_api_token"] = creds.CloudflareAPIToken
			}
			// MEGA: the stored session (never the password).
			if creds.MegaSession != "" {
				cfg.Extra["mega_session_id"] = creds.MegaSession
			}
			if creds.MegaMasterKey != "" {
				cfg.Extra["mega_master_key"] = creds.MegaMasterKey
			}
			// 189: the stored session (never the password).
			// sessionKey/secret/DEVICEID travel here, in the
			// encrypted blob — never in the plaintext config map.
			if creds.Cloud189SessionKey != "" {
				cfg.Extra["cloud189_session_key"] = creds.Cloud189SessionKey
			}
			if creds.Cloud189SessionSecret != "" {
				cfg.Extra["cloud189_session_secret"] = creds.Cloud189SessionSecret
			}
			if creds.Cloud189FamilySessionKey != "" {
				cfg.Extra["cloud189_family_session_key"] = creds.Cloud189FamilySessionKey
			}
			if creds.Cloud189FamilySessionSecret != "" {
				cfg.Extra["cloud189_family_session_secret"] = creds.Cloud189FamilySessionSecret
			}
			if creds.Cloud189DeviceID != "" {
				cfg.Extra["cloud189_device_id"] = creds.Cloud189DeviceID
			}
			if creds.Cloud189UserFinger != "" {
				cfg.Extra["cloud189_user_finger"] = creds.Cloud189UserFinger
			}
		}
	}
	return cfg, creds, found, nil
}

// buildSavedMountProvider rebuilds a saved mount's provider from a
// config map (persisted non-secret config, optionally with keys
// overridden by the caller) plus the decrypted credentials, and
// probes the root. It is the rebuild path TestMount and
// UpdateMountProxy share: the caller swaps the live handle only on
// success, so a failed rebuild leaves the old provider untouched.
// The mount's own proxy (cfgMap["proxy_ref"], v0.18.0) is resolved
// into cfg.Proxy here, so the rebuilt driver — and its token
// refresher — travel through the mount's proxy.
func (a *App) buildSavedMountProvider(ctx context.Context, id string, cfgMap map[string]string) (storage.Provider, error) {
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	cfg, _, _, err := a.storedConfig(id, cfgMap)
	if err != nil {
		return nil, err
	}
	p, err := a.Registry.New(h.Mount.Provider, cfg)
	if err != nil {
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := probeRoot(probeCtx, p); err != nil {
		log.Printf("accounts: test mount probe mount=%s provider=%s: %v", id, h.Mount.Provider, err)
		return nil, humanProbeError(h.Mount.Provider, err)
	}
	return p, nil
}

// TestMount re-probes a saved mount (C, Settings → "重新测试"):
// it rebuilds the provider from the stored config + credentials
// and lists the root. On success the mount is marked
// Verified=true and persisted; on failure nothing changes — the
// mount stays "未验证" and the caller gets the plain-language
// error. It never deletes the mount or its credentials. A
// successful test also clears LoadError (v0.18.0): the mount is
// healthy again, so the old load failure must not linger.
func (a *App) TestMount(ctx context.Context, id string) (*domain.Mount, error) {
	h, ok := a.Mount(id)
	if !ok {
		return nil, errUnknownMount
	}
	if a.DB == nil {
		return nil, fmt.Errorf("app: 本地数据库还没初始化，测不了这个网盘")
	}
	cfgMap, err := a.persistedConfig(id)
	if err != nil {
		return nil, err
	}
	p, err := a.buildSavedMountProvider(ctx, id, cfgMap)
	if err != nil {
		return nil, err
	}
	// Copy-on-write: the shared *domain.Mount is never mutated in
	// place, so a concurrent ListMounts reader cannot see a
	// half-updated mount.
	m := *h.Mount
	m.Caps = p.Caps()
	m.Status = domain.MountOK
	m.LoadError = ""
	m.Verified = true
	m.UpdatedAt = time.Now().UTC()
	a.setHandle(id, MountHandle{Mount: &m, Provider: p})
	if err := a.DB.SaveMount(&m, cfgMap); err != nil {
		return nil, err
	}
	return &m, nil
}

// humanProbeError turns a probe failure into plain language for the
// wizard. It never includes a credential value: probe errors carry
// none, but the mapping only uses status/substring signals.
func humanProbeError(provider domain.ProviderKind, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "rate limited (429)"):
		return fmt.Errorf("app: 对方限流了：请等一会儿再试，不要频繁重试——Drime 限流后可能封一段时间，越试越久")
	case strings.Contains(msg, "401"), strings.Contains(msg, "invalid_access_token"),
		strings.Contains(msg, "invalid_token"), strings.Contains(msg, "unauthorized"),
		strings.Contains(msg, "token expired"), strings.Contains(msg, "invalid_grant"):
		return fmt.Errorf("app: 授权失败：token 无效或已过期，请重新授权后再试")
	case strings.Contains(msg, "403"), strings.Contains(msg, "SignatureDoesNotMatch"),
		strings.Contains(msg, "InvalidAccessKeyId"), strings.Contains(msg, "AccessDenied"):
		if provider == domain.ProviderS3 {
			return fmt.Errorf("app: S3 拒绝访问：AccessKey/SecretKey 不对，或该账号没有这个桶的权限")
		}
		return fmt.Errorf("app: 没有权限：请检查账号授权范围是否包含读取文件")
	case strings.Contains(msg, "404"), strings.Contains(msg, "NoSuchBucket"),
		strings.Contains(msg, "not_found"), strings.Contains(msg, "path/not_found"),
		strings.Contains(msg, "itemNotFound"):
		if provider == domain.ProviderS3 {
			return fmt.Errorf("app: 找不到这个桶：检查桶名和区域/Endpoint 是否写对")
		}
		return fmt.Errorf("app: 找不到这个位置：检查路径或文件夹是否写对")
	case strings.Contains(msg, "quotaLimitReached"), strings.Contains(msg, "storageQuotaExceeded"),
		strings.Contains(msg, "insufficientStorage"), strings.Contains(msg, "QuotaExceeded"):
		return fmt.Errorf("app: 空间不足：这个网盘的可用空间不够了，请先清理文件或扩容后再试")
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "no such file or directory"),
		strings.Contains(msg, "does not exist"):
		if provider == domain.ProviderLocal {
			return fmt.Errorf("app: 本地文件夹不存在，请检查路径")
		}
		return fmt.Errorf("app: 找不到这个主机：检查 Endpoint 地址是否写对")
	case strings.Contains(msg, "connection refused"):
		return fmt.Errorf("app: 连接被拒绝：对方服务没在运行，或地址/端口不对")
	case strings.Contains(msg, "i/o timeout"), strings.Contains(msg, "Client.Timeout"),
		strings.Contains(msg, "deadline exceeded"):
		return fmt.Errorf("app: 连接超时：网络不通或对方没有响应")
	default:
		// No raw detail: probe errors carry bare HTTP statuses
		// and English text; the wizard shows plain language only.
		return fmt.Errorf("app: 连接测试失败，请检查填写的信息后重试")
	}
}

// SetSecrets attaches the master-key store used to encrypt mount
// credentials at rest. Called once at startup from the config dir's
// master.key; tests attach a throwaway store instead.
func (a *App) SetSecrets(s *auth.SecretsStore) {
	a.secrets = s
	// v0.71.0: seal vault local records + migrate legacy rows.
	a.installVaultLocalCodec()
}
