// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/cloud189"
)

// cloud189.go — 189 天翼云盘登录管理器（Phase 1，plan §4.1/§4.2a，G5）。
//
// 登录分两步，凭证只在后端内存里流转，前端永远拿不到 token：
//   - 扫码：BeginCloud189QRCode 返回 loginID + uuid，前端把 uuid 画成
//     二维码并轮询 PollCloud189QRCode；扫码确认后会话由后端暂存
//     （held），AddMountWithCredentials 用 loginID 一次性取走。
//   - 密码：BeginCloud189PasswordLogin 走 loginSubmit.do；-133 二次
//     验证时登录参数（lt/reqId/paramId/RSA key，plan §2.2.1）留在
//     pending 里，SubmitCloud189SMSCode 用同一套参数提交短信码，
//     不得销毁重建。
//
// 暂存的会话单次取用、10 分钟过期（G5）；过期后向导必须重新登录。
// 驱动轮换 token 时走 scheme B（plan §4.2）：cfg.OnSessionUpdated
// 回调进 applyCloud189SessionUpdate——有行就直接写回加密 blob，
// 没行（Add 探针期间）就先记在内存里，由 Add/Update/installBundle
// 在落盘前合并进 creds。

// cloud189HeldSessionTTL is how long a confirmed 189 session waits
// in memory for the wizard to save it (G5).
const cloud189HeldSessionTTL = 10 * time.Minute

// cloud189LoginStore holds the in-flight 189 login state. Guarded
// by its own mutex; lazy expiry happens on take, never on a timer
// (G3: no background goroutine for 189).
type cloud189LoginStore struct {
	mu sync.Mutex
	// qr maps loginID -> pending QR login (uuid already handed out).
	qr map[string]*cloud189QRLogin
	// pw maps loginID -> pending password login waiting for the
	// -133 SMS code. The LoginParam must survive between the two
	// calls (plan §2.2.1): same lt/reqId/paramId/RSA key.
	pw map[string]*cloud189PasswordLogin
	// held maps loginID -> confirmed session, single-use.
	held map[string]heldCloud189Session
	// pending maps mountID -> token rotation reported by the
	// driver while the mount row does not exist yet (Add probe).
	// Merged into creds before the blob is saved.
	pending map[string]storage.SessionUpdate
}

type cloud189QRLogin struct {
	qr *cloud189.QRLogin
}

type cloud189PasswordLogin struct {
	pending *cloud189.PasswordLogin
	account string
}

type heldCloud189Session struct {
	sess    cloud189.Session
	expires time.Time
}

// cloud189Logins returns the lazily-created login store.
func (a *App) cloud189Logins() *cloud189LoginStore {
	a.cloud189Mu.Lock()
	defer a.cloud189Mu.Unlock()
	if a.cloud189Login == nil {
		a.cloud189Login = &cloud189LoginStore{
			qr:      map[string]*cloud189QRLogin{},
			pw:      map[string]*cloud189PasswordLogin{},
			held:    map[string]heldCloud189Session{},
			pending: map[string]storage.SessionUpdate{},
		}
	}
	return a.cloud189Login
}

func newCloud189LoginID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("c189-%d", time.Now().UnixNano())
	}
	return "c189-" + hex.EncodeToString(b[:])
}

// Cloud189QRCode is what BeginCloud189QRCode returns: the login id
// the wizard polls with, and the uuid the frontend renders as the
// QR code (Phase 5 draws it; Phase 1 returns the uuid, no PNG).
type Cloud189QRCode struct {
	LoginID string `json:"loginId"`
	UUID    string `json:"uuid"`
}

// Cloud189QRStatus is one PollCloud189QRCode answer. The session is
// never returned: on "confirmed" the wizard saves the mount with
// the loginID and the backend takes the held session.
type Cloud189QRStatus struct {
	Status string `json:"status"` // "waiting" | "scanned" | "confirmed" | "expired"
}

// BeginCloud189QRCode starts a QR login and returns the uuid to
// render. proxyRef is the wizard's per-mount proxy choice ("" =
// global, "direct" = direct, else a proxy-list id).
func (a *App) BeginCloud189QRCode(ctx context.Context, proxyRef string) (*Cloud189QRCode, error) {
	client := cloud189.NewLoginClient(storage.Config{
		Proxy: a.resolveMountProxyConfig(strings.TrimSpace(proxyRef)),
	})
	qr, err := client.BeginQR(ctx)
	if err != nil {
		return nil, err
	}
	loginID := newCloud189LoginID()
	store := a.cloud189Logins()
	store.mu.Lock()
	store.qr[loginID] = &cloud189QRLogin{qr: qr}
	store.mu.Unlock()
	return &Cloud189QRCode{LoginID: loginID, UUID: qr.UUID()}, nil
}

// PollCloud189QRCode runs one 20-second poll round for a pending QR
// login. On "confirmed" the session is held for the save step and
// the pending login is dropped; on "expired" it is dropped too.
func (a *App) PollCloud189QRCode(ctx context.Context, loginID string) (*Cloud189QRStatus, error) {
	store := a.cloud189Logins()
	store.mu.Lock()
	rec, ok := store.qr[loginID]
	store.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("app: 扫码登录已过期或被取消，请重新扫码")
	}
	status, sess, err := rec.qr.PollRound(ctx)
	if err != nil {
		store.mu.Lock()
		delete(store.qr, loginID)
		store.mu.Unlock()
		return nil, err
	}
	switch status {
	case cloud189.QRConfirmed:
		store.mu.Lock()
		delete(store.qr, loginID)
		store.held[loginID] = heldCloud189Session{sess: *sess, expires: time.Now().Add(cloud189HeldSessionTTL)}
		store.mu.Unlock()
		return &Cloud189QRStatus{Status: "confirmed"}, nil
	case cloud189.QRExpired:
		store.mu.Lock()
		delete(store.qr, loginID)
		store.mu.Unlock()
		return &Cloud189QRStatus{Status: "expired"}, nil
	case cloud189.QRScanned:
		return &Cloud189QRStatus{Status: "scanned"}, nil
	default:
		return &Cloud189QRStatus{Status: "waiting"}, nil
	}
}

// CancelCloud189QRCode drops a pending QR login (dialog closed,
// user gave up). Dropping a held session or a password login is a
// no-op: those are single-use and expire on their own.
func (a *App) CancelCloud189QRCode(loginID string) {
	store := a.cloud189Logins()
	store.mu.Lock()
	defer store.mu.Unlock()
	delete(store.qr, loginID)
}

// Cloud189PasswordLoginResult is what BeginCloud189PasswordLogin
// returns: the login id, and whether the -133 SMS second
// verification is needed before the session exists.
type Cloud189PasswordLoginResult struct {
	LoginID string `json:"loginId"`
	NeedSMS bool   `json:"needSms"`
}

// BeginCloud189PasswordLogin runs loginSubmit.do. On success the
// session is held under the loginID (NeedSMS=false). On -133 the
// login params stay in the store and the wizard must ask for the
// SMS code and call SubmitCloud189SMSCode with the same loginID.
func (a *App) BeginCloud189PasswordLogin(ctx context.Context, account, password, proxyRef string) (*Cloud189PasswordLoginResult, error) {
	if strings.TrimSpace(account) == "" || strings.TrimSpace(password) == "" {
		return nil, fmt.Errorf("app: 天翼云盘需要填账号和密码")
	}
	client := cloud189.NewLoginClient(storage.Config{
		Proxy: a.resolveMountProxyConfig(strings.TrimSpace(proxyRef)),
	})
	pending, sess, err := client.LoginPassword(ctx, strings.TrimSpace(account), password)
	loginID := newCloud189LoginID()
	store := a.cloud189Logins()
	if err != nil {
		if pending != nil {
			// -133: keep the pending login (same lt/reqId/
			// paramId/RSA key) for the SMS submit.
			store.mu.Lock()
			store.pw[loginID] = &cloud189PasswordLogin{pending: pending, account: strings.TrimSpace(account)}
			store.mu.Unlock()
			return &Cloud189PasswordLoginResult{LoginID: loginID, NeedSMS: true}, nil
		}
		return nil, err
	}
	store.mu.Lock()
	store.held[loginID] = heldCloud189Session{sess: *sess, expires: time.Now().Add(cloud189HeldSessionTTL)}
	store.mu.Unlock()
	return &Cloud189PasswordLoginResult{LoginID: loginID, NeedSMS: false}, nil
}

// SubmitCloud189SMSCode completes a -133 password login with the
// SMS code, reusing the stored login params. A wrong code leaves
// the pending login in place so the user can retry; a success
// holds the session under the same loginID.
func (a *App) SubmitCloud189SMSCode(ctx context.Context, loginID, code string) error {
	if strings.TrimSpace(code) == "" {
		return fmt.Errorf("app: 请填写短信验证码")
	}
	store := a.cloud189Logins()
	store.mu.Lock()
	rec, ok := store.pw[loginID]
	store.mu.Unlock()
	if !ok {
		return fmt.Errorf("app: 短信验证已过期，请重新登录")
	}
	sess, err := rec.pending.SubmitSMS(ctx, strings.TrimSpace(code))
	if err != nil {
		return err
	}
	store.mu.Lock()
	delete(store.pw, loginID)
	store.held[loginID] = heldCloud189Session{sess: *sess, expires: time.Now().Add(cloud189HeldSessionTTL)}
	store.mu.Unlock()
	return nil
}

// takeHeldCloud189Session takes a confirmed session by loginID.
// Single-use: the entry is dropped whether or not it expired, so
// a held session can never be saved twice (G5).
func (a *App) takeHeldCloud189Session(loginID string) (cloud189.Session, bool) {
	store := a.cloud189Logins()
	store.mu.Lock()
	defer store.mu.Unlock()
	rec, ok := store.held[loginID]
	if !ok {
		return cloud189.Session{}, false
	}
	delete(store.held, loginID)
	if time.Now().After(rec.expires) {
		return cloud189.Session{}, false
	}
	return rec.sess, true
}

// exportCloud189Session stores a 189 provider's exported session
// into the credential blob (in place of the password, which is
// never persisted — same rule as exportMegaSession). Called after
// a successful probe in AddMountWithCredentials and
// UpdateMountCredentials: the login just succeeded, so the export
// is a local read of the live session — if it fails, the mount is
// NOT saved, because without a stored session it could never
// survive a restart. It also returns the session so the caller
// can patch nonSecretConfig["cloud189_login_name"] from
// sess.LoginName (QR logins learn the name only here).
func exportCloud189Session(ctx context.Context, p storage.Provider, creds *mountCredentials) (cloud189.Session, error) {
	se, ok := p.(interface {
		ExportCloud189Session(context.Context) (cloud189.Session, error)
	})
	if !ok {
		return cloud189.Session{}, fmt.Errorf("app: 天翼云盘驱动不支持导出会话")
	}
	sess, err := se.ExportCloud189Session(ctx)
	if err != nil {
		return cloud189.Session{}, fmt.Errorf("app: 天翼云盘登录成功了，但没能保存会话（%v），请重试", err)
	}
	creds.AccessToken = sess.AccessToken
	creds.RefreshToken = sess.RefreshToken
	creds.Cloud189SessionKey = sess.SessionKey
	creds.Cloud189SessionSecret = sess.SessionSecret
	creds.Cloud189FamilySessionKey = sess.FamilySessionKey
	creds.Cloud189FamilySessionSecret = sess.FamilySessionSecret
	creds.Cloud189DeviceID = sess.DeviceID
	creds.Cloud189UserFinger = sess.UserFinger
	return sess, nil
}

// attachCloud189SessionHook installs the scheme-B token write-back
// (plan §4.2) on a 189 driver config: when the driver rotates
// tokens it reports the new values here. It is installed inside
// mountRuntime, the single choke point for saved-mount builds.
func (a *App) attachCloud189SessionHook(cfg *storage.Config, mountID string) {
	cfg.OnSessionUpdated = func(u storage.SessionUpdate) {
		a.applyCloud189SessionUpdate(mountID, u)
	}
}

// applyCloud189SessionUpdate persists a driver-reported token
// rotation (scheme B, plan §4.2). The update is always stashed in
// memory first (keyed by mount id) so Add/Update/installBundle can
// merge it before saving the blob — that covers the
// refresh-during-probe race, when the mount row does not exist
// yet. When the row already exists (load / re-auth / a later
// refresh) the blob is also written back right away. Best effort:
// a failure here only means the next load retries the refresh;
// it must never fail the operation that triggered it.
func (a *App) applyCloud189SessionUpdate(mountID string, u storage.SessionUpdate) {
	store := a.cloud189Logins()
	store.mu.Lock()
	cur := store.pending[mountID]
	if cur == nil {
		cur = storage.SessionUpdate{}
	}
	for k, v := range u {
		cur[k] = v
	}
	store.pending[mountID] = cur
	store.mu.Unlock()
	if a.DB == nil || a.secrets == nil {
		return
	}
	ct, err := a.DB.LoadSecret(secretIDFor(mountID))
	if err != nil {
		// No row yet (Add path) or unreadable: the stash above
		// is the persistence for this rotation.
		return
	}
	plain, err := a.secrets.Decrypt(ct)
	if err != nil {
		log.Printf("cloud189: session update for mount %s: decrypt failed: %v", mountID, err)
		return
	}
	var creds mountCredentials
	if err := json.Unmarshal(plain, &creds); err != nil {
		log.Printf("cloud189: session update for mount %s: blob corrupt: %v", mountID, err)
		return
	}
	mergeCloud189SessionUpdate(&creds, u)
	out, err := json.Marshal(creds)
	if err != nil {
		log.Printf("cloud189: session update for mount %s: marshal failed: %v", mountID, err)
		return
	}
	ct2, err := a.secrets.Encrypt(out)
	if err != nil {
		log.Printf("cloud189: session update for mount %s: encrypt failed: %v", mountID, err)
		return
	}
	if err := a.DB.SaveSecret(secretIDFor(mountID), ct2); err != nil {
		log.Printf("cloud189: session update for mount %s: save failed: %v", mountID, err)
	}
}

// takeCloud189SessionUpdate takes (and clears) the stashed token
// rotation for one mount, for the Add/Update/installBundle merge.
func (a *App) takeCloud189SessionUpdate(mountID string) (storage.SessionUpdate, bool) {
	store := a.cloud189Logins()
	store.mu.Lock()
	defer store.mu.Unlock()
	u, ok := store.pending[mountID]
	if ok {
		delete(store.pending, mountID)
	}
	return u, ok
}

// mergeCloud189SessionUpdate applies a driver-reported rotation to
// a credential blob. An empty value clears the stored value
// (the driver reports refresh_token="" when the refresh token is
// dead — the next load then prompts a re-login instead of
// retrying a dead token forever).
func mergeCloud189SessionUpdate(creds *mountCredentials, u storage.SessionUpdate) {
	for k, v := range u {
		switch k {
		case "access_token":
			creds.AccessToken = v
		case "refresh_token":
			creds.RefreshToken = v
		case "cloud189_session_key":
			creds.Cloud189SessionKey = v
		case "cloud189_session_secret":
			creds.Cloud189SessionSecret = v
		case "cloud189_family_session_key":
			creds.Cloud189FamilySessionKey = v
		case "cloud189_family_session_secret":
			creds.Cloud189FamilySessionSecret = v
		case "cloud189_device_id":
			creds.Cloud189DeviceID = v
		case "cloud189_user_finger":
			creds.Cloud189UserFinger = v
		}
	}
}

// --- Family cloud (Phase 7, docs/189-family-cloud.md) ---
//
// A family mount is a SECOND mount of the same 189 account, not a
// mode switch: mounts are the unit of browse state, quota polling,
// sync tasks and Agent bundles. It is created from an existing
// personal mount (sidebar → "添加家庭云") and needs NO fresh
// login — the family signing pair arrived in the same login
// response as the personal pair, and the personal mount's stored
// session already persists it. Free feature (user decision
// 2026-12-04): no Pro gate anywhere on this path.

// Cloud189Family is one family of a 189 account, as listed for
// the add-family dialog: the family id + display name, plus
// whether that family already has a mount from this source.
type Cloud189Family struct {
	FamilyID  string `json:"familyId"`
	Name      string `json:"name"`
	Added     bool   `json:"added"`
	MountID   string `json:"mountId,omitempty"`
	MountName string `json:"mountName,omitempty"`
}

// cloud189FamilyLister is the driver method listing the
// account's families (getFamilyList).
type cloud189FamilyLister interface {
	GetFamilyList(ctx context.Context) ([]cloud189.FamilyInfoResp, error)
}

// familyMountIDs maps family id -> existing family mount for
// one personal source mount. The id comes from the mount's
// persisted config, falling back to the live provider (older
// mounts saved before the id was persisted).
func (a *App) familyMountIDs(sourceMountID string) map[string]*domain.Mount {
	out := map[string]*domain.Mount{}
	// Snapshot under mountsMu first: iterating a.mounts bare
	// races a concurrent mount add/remove (Go fatal throw:
	// concurrent map iteration and map write). The per-mount
	// config/provider reads below run outside the lock.
	a.mountsMu.RLock()
	handles := make([]MountHandle, 0, len(a.mounts))
	for _, h := range a.mounts {
		handles = append(handles, h)
	}
	a.mountsMu.RUnlock()
	for _, h := range handles {
		if h.Mount.FamilySourceMountID != sourceMountID {
			continue
		}
		fid := ""
		if cfg, err := a.persistedConfig(h.Mount.ID); err == nil {
			fid = strings.TrimSpace(cfg["cloud189_family_id"])
		}
		if fid == "" {
			if f, ok := h.Provider.(interface{ FamilyID() string }); ok {
				fid = f.FamilyID()
			}
		}
		if fid != "" {
			out[fid] = h.Mount
		}
	}
	return out
}

// buildCloud189FamilyProvider builds a throwaway (or to-be-live)
// family provider from a personal mount's stored config +
// credentials. familyID "" lets the driver pick (remark match,
// else first). mountID is the runtime id for the session hook /
// resume store.
func (a *App) buildCloud189FamilyProvider(sourceMountID, mountID, familyID string) (storage.Provider, map[string]string, mountCredentials, error) {
	srcCfg, err := a.persistedConfig(sourceMountID)
	if err != nil {
		return nil, nil, mountCredentials{}, err
	}
	// Copy: storedConfig aliases the map into cfg.Extra, and the
	// family keys must not leak into the source's config copy.
	cfgMap := map[string]string{}
	for k, v := range srcCfg {
		cfgMap[k] = v
	}
	cfg, creds, _, err := a.storedConfig(sourceMountID, cfgMap)
	if err != nil {
		return nil, nil, mountCredentials{}, err
	}
	cfg.Extra["cloud189_cloud_type"] = "family"
	if familyID != "" {
		cfg.Extra["cloud189_family_id"] = familyID
	} else {
		delete(cfg.Extra, "cloud189_family_id")
	}
	a.mountRuntime(&cfg, mountID, domain.ProviderCloud189)
	p, err := a.Registry.New(domain.ProviderCloud189, cfg)
	if err != nil {
		return nil, nil, mountCredentials{}, err
	}
	return p, srcCfg, creds, nil
}

// ListCloud189Families lists every family of the account behind
// a personal 189 mount, marking the ones already added as
// mounts from this source. An account can belong to several
// families; each becomes its own mount.
func (a *App) ListCloud189Families(ctx context.Context, sourceMountID string) ([]Cloud189Family, error) {
	src, ok := a.Mount(sourceMountID)
	if !ok {
		return nil, fmt.Errorf("app: unknown mount %q", sourceMountID)
	}
	if src.Mount.Provider != domain.ProviderCloud189 || src.Mount.FamilyCloud {
		return nil, fmt.Errorf("app: 家庭云只能从天翼云盘个人挂载添加")
	}
	p, _, _, err := a.buildCloud189FamilyProvider(sourceMountID, sourceMountID, "")
	if err != nil {
		return nil, err
	}
	lister, ok := p.(cloud189FamilyLister)
	if !ok {
		return nil, fmt.Errorf("app: 天翼云盘驱动不支持列出家庭")
	}
	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	infos, err := lister.GetFamilyList(listCtx)
	if err != nil {
		return nil, humanProbeError(domain.ProviderCloud189, err)
	}
	if len(infos) == 0 {
		return nil, fmt.Errorf("app: 该账号没有家庭云空间，请先在天翼云盘 App 里确认已开通家庭云")
	}
	added := a.familyMountIDs(sourceMountID)
	out := make([]Cloud189Family, 0, len(infos))
	for _, info := range infos {
		fid := strconv.FormatInt(info.FamilyID, 10)
		f := Cloud189Family{FamilyID: fid, Name: strings.TrimSpace(info.RemarkName)}
		if m, ok := added[fid]; ok {
			f.Added = true
			f.MountID = m.ID
			f.MountName = m.DisplayName
		}
		out = append(out, f)
	}
	return out, nil
}

// familyMountDisplayName titles a family mount with its family
// name so several families of one account stay tellable apart.
func familyMountDisplayName(sourceName, familyName string) string {
	if familyName == "" {
		return sourceName + "（家庭云）"
	}
	return sourceName + "（家庭云·" + familyName + "）"
}

// AddCloud189FamilyMount creates a family mount for one family
// of an existing personal 189 mount: same account, same
// credentials, family cloud. familyID selects the family (from
// ListCloud189Families); "" keeps the driver's pick rule. The
// new mount is named "<个人挂载名>（家庭云·<家庭名>）", in the
// same group and with the same proxy. One mount per family: a
// second add of the same family is refused, other families of
// the same account can still be added.
func (a *App) AddCloud189FamilyMount(ctx context.Context, sourceMountID, familyID string) (*domain.Mount, error) {
	src, ok := a.Mount(sourceMountID)
	if !ok {
		return nil, fmt.Errorf("app: unknown mount %q", sourceMountID)
	}
	if src.Mount.Provider != domain.ProviderCloud189 {
		return nil, fmt.Errorf("app: 家庭云只能从天翼云盘挂载添加")
	}
	if src.Mount.FamilyCloud {
		return nil, fmt.Errorf("app: 这已经是家庭云挂载，不能再添加一次")
	}
	familyID = strings.TrimSpace(familyID)
	if familyID != "" {
		if m, ok := a.familyMountIDs(sourceMountID)[familyID]; ok {
			return nil, fmt.Errorf("app: 这个家庭已经添加过了（%s）", m.DisplayName)
		}
	}
	if a.secrets == nil {
		return nil, fmt.Errorf("app: 凭证存储还没初始化（主密钥缺失），请重启应用再试")
	}
	// Mint the id BEFORE building the provider (same rule as
	// AddMountWithCredentials: the driver needs MountID for its
	// resume store, and the probe builds the provider that
	// becomes the live one after save).
	now := time.Now().UTC()
	var idBytes [8]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return nil, fmt.Errorf("app: add mount: %w", err)
	}
	id := "mnt-" + hex.EncodeToString(idBytes[:])
	p, srcCfg, creds, err := a.buildCloud189FamilyProvider(sourceMountID, id, familyID)
	if err != nil {
		return nil, fmt.Errorf("app: 创建驱动失败：%w", err)
	}
	// Resolve the family name for the mount title, and refuse a
	// familyID the account does not belong to.
	familyName := ""
	resolvedID := familyID
	if f, ok := p.(interface{ FamilyID() string }); ok && f.FamilyID() != "" {
		resolvedID = f.FamilyID()
	}
	if lister, ok := p.(cloud189FamilyLister); ok {
		listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		infos, lerr := lister.GetFamilyList(listCtx)
		cancel()
		if lerr == nil {
			found := false
			for _, info := range infos {
				if strconv.FormatInt(info.FamilyID, 10) == resolvedID {
					familyName = strings.TrimSpace(info.RemarkName)
					found = true
					break
				}
			}
			if familyID != "" && !found {
				return nil, fmt.Errorf("app: 这个账号不在所选家庭里，请刷新家庭列表再试")
			}
		}
	}
	if resolvedID != "" {
		if m, ok := a.familyMountIDs(sourceMountID)[resolvedID]; ok {
			return nil, fmt.Errorf("app: 这个家庭已经添加过了（%s）", m.DisplayName)
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := probeRoot(probeCtx, p); err != nil {
		log.Printf("accounts: add family mount probe source=%s: %v", sourceMountID, err)
		return nil, humanProbeError(domain.ProviderCloud189, err)
	}
	// Export the live session (the probe may have rotated
	// tokens) so the stored blob holds the live values,
	// including the family pair; then merge any rotation the
	// driver reported during the probe (scheme B).
	if _, err := exportCloud189Session(ctx, p, &creds); err != nil {
		return nil, err
	}
	if u, ok := a.takeCloud189SessionUpdate(id); ok {
		mergeCloud189SessionUpdate(&creds, u)
	}
	// Non-secret config: the source's config (proxy, login
	// name) plus the family identity. The resolved family id
	// is read off the built provider, so later loads skip the
	// getFamilyList call.
	nonSecret := map[string]string{}
	for k, v := range srcCfg {
		nonSecret[k] = v
	}
	nonSecret["cloud189_cloud_type"] = "family"
	nonSecret["cloud189_personal_mount_id"] = sourceMountID
	if f, ok := p.(interface{ FamilyID() string }); ok {
		if fid := f.FamilyID(); fid != "" {
			nonSecret["cloud189_family_id"] = fid
		}
	}
	m := &domain.Mount{
		ID:                  id,
		DisplayName:         familyMountDisplayName(src.Mount.DisplayName, familyName),
		Provider:            domain.ProviderCloud189,
		AccountID:           secretIDFor(id),
		RootRef:             "",
		WorkspaceLabel:      "",
		FamilyCloud:         true,
		FamilySourceMountID: sourceMountID,
		Group:               src.Mount.Group,
		ProxyRef:            src.Mount.ProxyRef,
		Caps:                p.Caps(),
		Status:              domain.MountOK,
		Verified:            true,
		SearchLive:          true,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	a.mountsMu.Lock()
	sortOrder := -1
	for _, h := range a.mounts {
		if h.Mount.Group == m.Group && h.Mount.SortOrder > sortOrder {
			sortOrder = h.Mount.SortOrder
		}
	}
	m.SortOrder = sortOrder + 1
	a.mountsMu.Unlock()
	if a.DB != nil {
		if err := a.DB.SaveMount(m, nonSecret); err != nil {
			return nil, err
		}
		if !creds.empty() {
			plain, err := json.Marshal(creds)
			if err != nil {
				_ = a.DB.DeleteMount(id)
				return nil, fmt.Errorf("app: add mount: %w", err)
			}
			ct, err := a.secrets.Encrypt(plain)
			if err != nil {
				_ = a.DB.DeleteMount(id)
				return nil, fmt.Errorf("app: 加密凭证失败：%w", err)
			}
			if err := a.DB.SaveSecret(secretIDFor(id), ct); err != nil {
				_ = a.DB.DeleteMount(id)
				return nil, err
			}
		}
	}
	a.setHandle(id, MountHandle{Mount: m, Provider: p})
	return m, nil
}

// cloud189FamilyTransferer is the driver method a family
// provider exposes for the server-side transfer (see
// internal/storage/providers/cloud189/family.go): copy one
// family item into a personal-cloud folder by its id.
type cloud189FamilyTransferer interface {
	TransferToPersonal(ctx context.Context, srcRef, dstPersonalFolderID string, overwrite bool) (string, error)
}

// TransferCloud189FamilyToPersonal copies one file or folder
// from a family mount into a folder of its linked personal
// mount, server-side (no download, no local disk). dstRef is a
// personal-cloud logical path ("" = personal root). Conflicts
// never overwrite: a same-named file in the destination is kept
// alongside (dealWay 2), matching the driver's never-overwrite
// policy. Returns the new personal file id ("" when the server
// did not report one). The reverse direction
// (personal→family) has no server-side endpoint in the frozen
// reference — use a sync task or "复制到…" between the two
// mounts, which downloads and re-uploads.
func (a *App) TransferCloud189FamilyToPersonal(ctx context.Context, familyMountID, srcRef, dstRef string) (string, error) {
	fh, ok := a.Mount(familyMountID)
	if !ok {
		return "", fmt.Errorf("app: unknown mount %q", familyMountID)
	}
	if fh.Mount.Provider != domain.ProviderCloud189 || !fh.Mount.FamilyCloud {
		return "", fmt.Errorf("app: 转存只能从家庭云挂载发起")
	}
	srcID := strings.TrimSpace(fh.Mount.FamilySourceMountID)
	if srcID == "" {
		return "", fmt.Errorf("app: 找不到这个家庭云挂载对应的个人云挂载，请删掉重加")
	}
	ph, ok := a.Mount(srcID)
	if !ok {
		return "", fmt.Errorf("app: 对应的个人云挂载找不到了，请先检查它还在不在")
	}
	fp, ok := fh.Provider.(cloud189FamilyTransferer)
	if !ok {
		return "", fmt.Errorf("app: 天翼云盘驱动不支持家庭云转存")
	}
	// The destination folder id is a PERSONAL-cloud id: resolve
	// it on the personal mount (Stat returns it as StableID).
	dstNode, err := ph.Provider.Stat(ctx, dstRef)
	if err != nil {
		return "", fmt.Errorf("app: 个人云里找不到目标文件夹 %q：%w", dstRef, err)
	}
	if !dstNode.IsDir {
		return "", fmt.Errorf("app: %q 不是文件夹", dstRef)
	}
	return fp.TransferToPersonal(ctx, srcRef, dstNode.StableID, false)
}
