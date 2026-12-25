// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/agentapi"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
	"github.com/luckzk/zy-drive/internal/storage/providers/cloud189"
)

// mock189AppServer is a minimal 189 mock for the app-layer G1
// test: getUserInfo (the driver's own probe) and getSessionForPC
// (the refresh). It does NOT verify signatures — the driver's
// signing tests already cover that.
type mock189AppServer struct {
	mu                   sync.Mutex
	userInfoFirstInvalid bool // first probe returns the session-invalid body, then 200
	userInfoCalls        int
	listFail             bool // listFiles.action answers res_code 1
	familyListEmpty      bool // getFamilyList.action answers an empty list (no family space)
}

func (m *mock189AppServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/getUserInfo.action":
		m.mu.Lock()
		n := m.userInfoCalls
		m.userInfoCalls++
		m.mu.Unlock()
		if m.userInfoFirstInvalid && n == 0 {
			_, _ = w.Write([]byte(`{"res_code": 0, "res_message": "userSessionBO is null"}`))
			return
		}
		_, _ = w.Write([]byte(`{"res_code": 0}`))
	case "/getSessionForPC.action":
		// Real shape (snapshot UserSessionResp): only the
		// signing keys rotate here — no accessToken in this
		// response. The token pair only rotates on the
		// refresh-token path (refreshToken.do).
		_, _ = w.Write([]byte(`{"res_code":0,"sessionKey":"SK-2","sessionSecret":"SS-2-0123456789abcdef"}`))
	case "/listFiles.action":
		// Phase 2: the save probe (probeRoot -> List) lists the
		// root; an empty root is the healthy answer.
		if m.listFail {
			_, _ = w.Write([]byte(`{"res_code": 1, "res_message": "folder not found"}`))
			return
		}
		_, _ = w.Write([]byte(`{"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`))
	case "/family/file/listFiles.action":
		// Phase 7: the family mount's save probe lists the
		// family root; an empty root is the healthy answer.
		_, _ = w.Write([]byte(`{"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`))
	case "/family/manage/getFamilyList.action":
		// Phase 7: one family whose remarkName ("test") is
		// contained in the test login name ("test@189.cn"),
		// so the driver's pick rule resolves it. Empty when
		// the account has no family space.
		if m.familyListEmpty {
			_, _ = w.Write([]byte(`{"res_code":0,"familyInfoResp":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"res_code":0,"familyInfoResp":[{"familyId":777001,"remarkName":"test"},{"familyId":777002,"remarkName":"爸妈家"}]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func registerCloud189ForTest(t *testing.T, a *App) {
	t.Helper()
	defer func() { _ = recover() }()
	a.Registry.Register(domain.ProviderCloud189, cloud189.New)
}

func mock189Bases(srv *httptest.Server) map[string]string {
	return map[string]string{
		"cloud189_api_base":    srv.URL,
		"cloud189_auth_base":   srv.URL,
		"cloud189_web_base":    srv.URL,
		"cloud189_upload_base": srv.URL,
	}
}

// TestCloud189FieldChain is the G1 test (plan §4.1): a held session
// flows mountConfig -> cfg.Extra -> driver restore, a rotation
// reported during the probe is stashed and merged, and the export
// reads the LIVE session. The mount-table config never carries a
// session key.
func TestCloud189FieldChain(t *testing.T) {
	a := newTestApp(t)
	registerCloud189ForTest(t, a)
	srv := httptest.NewServer(&mock189AppServer{userInfoFirstInvalid: true})
	defer srv.Close()
	ctx := context.Background()

	// 1. A held session, as if a QR/password login just confirmed.
	loginID := "c189-test-chain"
	store := a.cloud189Logins()
	store.mu.Lock()
	store.held[loginID] = heldCloud189Session{
		sess: cloud189.Session{
			AccessToken: "AT-1", RefreshToken: "RT-1",
			SessionKey: "SK-1", SessionSecret: "SS-1-0123456789abcdef",
			DeviceID: "DEV-1", UserFinger: "1234567890", LoginName: "18900001111",
		},
		expires: time.Now().Add(10 * time.Minute),
	}
	store.mu.Unlock()

	in := AddMountInput{
		Provider: domain.ProviderCloud189, DisplayName: "天翼",
		Cloud189LoginID: loginID, Cloud189Account: "18900001111",
	}
	cfg, creds, err := a.mountConfig(ctx, in)
	if err != nil {
		t.Fatalf("mountConfig: %v", err)
	}

	// 2. All six fields reach cfg.Extra and the credential blob.
	wantExtra := map[string]string{
		"refresh_token":           "RT-1",
		"cloud189_session_key":    "SK-1",
		"cloud189_session_secret": "SS-1-0123456789abcdef",
		"cloud189_device_id":      "DEV-1",
		"cloud189_user_finger":    "1234567890",
		"cloud189_login_name":     "18900001111",
	}
	for k, v := range wantExtra {
		if cfg.Extra[k] != v {
			t.Fatalf("cfg.Extra[%q] = %q, want %q", k, cfg.Extra[k], v)
		}
	}
	if cfg.Token != "AT-1" {
		t.Fatalf("cfg.Token = %q, want AT-1", cfg.Token)
	}
	if creds.AccessToken != "AT-1" || creds.RefreshToken != "RT-1" ||
		creds.Cloud189SessionKey != "SK-1" || creds.Cloud189SessionSecret != "SS-1-0123456789abcdef" ||
		creds.Cloud189DeviceID != "DEV-1" || creds.Cloud189UserFinger != "1234567890" {
		t.Fatalf("creds lost session fields: %+v", creds)
	}

	// 3. The non-secret config carries ONLY the login name.
	ns := a.nonSecretConfig(in)
	if ns["cloud189_login_name"] != "18900001111" {
		t.Fatalf("nonSecretConfig login name = %q", ns["cloud189_login_name"])
	}
	for _, k := range []string{"cloud189_session_key", "cloud189_session_secret", "cloud189_device_id", "refresh_token"} {
		if _, ok := ns[k]; ok {
			t.Fatalf("non-secret config must not carry %s", k)
		}
	}

	// 4. Add-path simulation: inject the mock bases, install the
	// hook via mountRuntime, build the provider. The first probe
	// is session-invalid, so the driver refreshes and the hook
	// stashes the rotation (no row exists yet).
	for k, v := range mock189Bases(srv) {
		cfg.Extra[k] = v
	}
	mountID := "mnt-test-chain"
	a.mountRuntime(&cfg, mountID, domain.ProviderCloud189)
	p, err := a.Registry.New(domain.ProviderCloud189, cfg)
	if err != nil {
		t.Fatalf("Registry.New: %v", err)
	}

	// 5. The stash holds the rotated session keys; the token pair
	// is unchanged (getSessionForPC only rotates the signing
	// keys — the snapshot's UserSessionResp has no accessToken;
	// the pair only rotates on the refresh-token path).
	u, ok := a.takeCloud189SessionUpdate(mountID)
	if !ok {
		t.Fatalf("expected a stashed session update from the probe refresh")
	}
	if u["access_token"] != "AT-1" || u["refresh_token"] != "RT-1" ||
		u["cloud189_session_key"] != "SK-2" || u["cloud189_session_secret"] != "SS-2-0123456789abcdef" {
		t.Fatalf("stashed update wrong: %v", u)
	}
	mergeCloud189SessionUpdate(&creds, u)
	if creds.AccessToken != "AT-1" || creds.RefreshToken != "RT-1" ||
		creds.Cloud189SessionKey != "SK-2" || creds.Cloud189SessionSecret != "SS-2-0123456789abcdef" {
		t.Fatalf("merged creds wrong: %+v", creds)
	}

	// 6. Export reads the LIVE (rotated) session from the driver.
	sess, err := exportCloud189Session(ctx, p, &creds)
	if err != nil {
		t.Fatalf("exportCloud189Session: %v", err)
	}
	if sess.AccessToken != "AT-1" || sess.SessionKey != "SK-2" {
		t.Fatalf("exported session is not the live one: %+v", sess)
	}

	// 7. The loginID is spent: single-use.
	if _, ok := a.takeHeldCloud189Session(loginID); ok {
		t.Fatalf("held session must be single-use")
	}
}

// TestCloud189TestMountConfigProbesList: the Add/TestMount save
// probe (probeRoot -> List) works once List lands (Phase 2): a
// held session + APIBase override reaches the mock root, and a
// failing list fails the probe instead of saving a dead mount.
func TestCloud189TestMountConfigProbesList(t *testing.T) {
	a := newTestApp(t)
	registerCloud189ForTest(t, a)
	srv := httptest.NewServer(&mock189AppServer{})
	defer srv.Close()
	ctx := context.Background()

	hold := func(loginID string) {
		store := a.cloud189Logins()
		store.mu.Lock()
		store.held[loginID] = heldCloud189Session{
			sess: cloud189.Session{
				AccessToken: "AT-1", RefreshToken: "RT-1",
				SessionKey: "SK-1", SessionSecret: "SS-1-0123456789abcdef",
				DeviceID: "DEV-1", UserFinger: "1234567890", LoginName: "18900001111",
			},
			expires: time.Now().Add(10 * time.Minute),
		}
		store.mu.Unlock()
	}
	hold("c189-probe-ok")
	if err := a.TestMountConfig(ctx, AddMountInput{
		Provider: domain.ProviderCloud189, DisplayName: "天翼",
		Cloud189LoginID: "c189-probe-ok", Cloud189Account: "18900001111",
		APIBase: srv.URL,
	}); err != nil {
		t.Fatalf("TestMountConfig with a working list: %v", err)
	}

	// A failing list fails the probe.
	failSrv := httptest.NewServer(&mock189AppServer{listFail: true})
	defer failSrv.Close()
	hold("c189-probe-fail")
	if err := a.TestMountConfig(ctx, AddMountInput{
		Provider: domain.ProviderCloud189, DisplayName: "天翼",
		Cloud189LoginID: "c189-probe-fail", Cloud189Account: "18900001111",
		APIBase: failSrv.URL,
	}); err == nil {
		t.Fatal("TestMountConfig with a failing list must fail")
	}
}

// TestCloud189MountConfigWithoutLogin: saving without a held
// session fails with a plain-language re-login prompt.
func TestCloud189MountConfigWithoutLogin(t *testing.T) {
	a := newTestApp(t)
	_, _, err := a.mountConfig(context.Background(), AddMountInput{
		Provider: domain.ProviderCloud189, DisplayName: "天翼",
	})
	if err == nil || !strings.Contains(err.Error(), "重新扫码") {
		t.Fatalf("err = %v, want a re-login prompt", err)
	}
}

// TestCloud189BundleRoundTrip: a bundle carrying the 189 session
// imports through the real installBundle path — the blob holds the
// session, the persisted config holds no session key, and the live
// handle is a cloud189 driver.
func TestCloud189BundleRoundTrip(t *testing.T) {
	a := newTestApp(t)
	registerCloud189ForTest(t, a)
	srv := httptest.NewServer(&mock189AppServer{})
	defer srv.Close()

	cfgMap := map[string]string{"cloud189_login_name": "18900001111"}
	for k, v := range mock189Bases(srv) {
		cfgMap[k] = v
	}
	m := domain.Mount{
		ID: "mnt-bundle-1", DisplayName: "天翼", Provider: domain.ProviderCloud189,
		AccountID: secretIDFor("mnt-bundle-1"), RootRef: "", Status: domain.MountOK,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	bundle := &agentapi.Bundle{
		Mounts: []agentapi.BundleMount{{
			Mount: m, Config: cfgMap,
			Credentials: agentapi.BundleCredentials{
				AccessToken: "AT-1", RefreshToken: "RT-1",
				Cloud189SessionKey: "SK-1", Cloud189SessionSecret: "SS-1-0123456789abcdef",
				Cloud189DeviceID: "DEV-1", Cloud189UserFinger: "1234567890",
			},
		}},
	}
	if _, err := a.ImportBundlePlain(bundle); err != nil {
		t.Fatalf("ImportBundlePlain: %v", err)
	}
	creds, found, err := a.decryptMountCreds(secretIDFor("mnt-bundle-1"))
	if err != nil || !found {
		t.Fatalf("blob: found=%v err=%v", found, err)
	}
	if creds.AccessToken != "AT-1" || creds.RefreshToken != "RT-1" ||
		creds.Cloud189SessionKey != "SK-1" || creds.Cloud189SessionSecret != "SS-1-0123456789abcdef" ||
		creds.Cloud189DeviceID != "DEV-1" || creds.Cloud189UserFinger != "1234567890" {
		t.Fatalf("imported blob lost session fields: %+v", creds)
	}
	persisted, err := a.persistedConfig("mnt-bundle-1")
	if err != nil {
		t.Fatalf("persistedConfig: %v", err)
	}
	for _, k := range []string{"cloud189_session_key", "cloud189_session_secret", "cloud189_device_id", "refresh_token"} {
		if _, ok := persisted[k]; ok {
			t.Fatalf("persisted config must not carry %s", k)
		}
	}
	if persisted["cloud189_login_name"] != "18900001111" {
		t.Fatalf("persisted login name = %q", persisted["cloud189_login_name"])
	}
	h, ok := a.Mount("mnt-bundle-1")
	if !ok || h.Provider == nil {
		t.Fatalf("live handle missing after import")
	}
	if _, ok := h.Provider.(*cloud189.Provider); !ok {
		t.Fatalf("live provider is %T, want *cloud189.Provider", h.Provider)
	}
}

// TestCloud189HeldSessionSingleUseAndExpiry: a held session can be
// taken once; an expired one can never be taken.
func TestCloud189HeldSessionSingleUseAndExpiry(t *testing.T) {
	a := newTestApp(t)
	store := a.cloud189Logins()
	store.mu.Lock()
	store.held["c189-one"] = heldCloud189Session{
		sess: cloud189.Session{AccessToken: "AT-1"}, expires: time.Now().Add(time.Minute),
	}
	store.held["c189-old"] = heldCloud189Session{
		sess: cloud189.Session{AccessToken: "AT-2"}, expires: time.Now().Add(-time.Minute),
	}
	store.mu.Unlock()
	if sess, ok := a.takeHeldCloud189Session("c189-one"); !ok || sess.AccessToken != "AT-1" {
		t.Fatalf("first take = %v/%v, want AT-1", sess, ok)
	}
	if _, ok := a.takeHeldCloud189Session("c189-one"); ok {
		t.Fatalf("second take must fail (single-use)")
	}
	if _, ok := a.takeHeldCloud189Session("c189-old"); ok {
		t.Fatalf("expired held session must not be taken")
	}
	if _, ok := a.takeHeldCloud189Session("c189-missing"); ok {
		t.Fatalf("unknown loginID must not yield a session")
	}
}

// TestCloud189SessionUpdateMerge: rotations apply per key, an
// empty value clears (dead refresh token), unknown keys are
// ignored.
func TestCloud189SessionUpdateMerge(t *testing.T) {
	creds := mountCredentials{
		AccessToken: "AT-1", RefreshToken: "RT-1",
		Cloud189SessionKey: "SK-1", Cloud189SessionSecret: "SS-1",
		Cloud189DeviceID: "DEV-1", Cloud189UserFinger: "F-1",
	}
	mergeCloud189SessionUpdate(&creds, storage.SessionUpdate{
		"access_token": "AT-2", "refresh_token": "RT-2",
		"cloud189_session_key": "SK-2", "cloud189_session_secret": "SS-2",
		"cloud189_device_id": "DEV-2", "cloud189_user_finger": "F-2",
	})
	if creds.AccessToken != "AT-2" || creds.RefreshToken != "RT-2" ||
		creds.Cloud189SessionKey != "SK-2" || creds.Cloud189SessionSecret != "SS-2" ||
		creds.Cloud189DeviceID != "DEV-2" || creds.Cloud189UserFinger != "F-2" {
		t.Fatalf("merged creds wrong: %+v", creds)
	}
	mergeCloud189SessionUpdate(&creds, storage.SessionUpdate{"refresh_token": ""})
	if creds.RefreshToken != "" {
		t.Fatalf("empty refresh_token must clear the stored value, got %q", creds.RefreshToken)
	}
	mergeCloud189SessionUpdate(&creds, storage.SessionUpdate{"mega_session_id": "X"})
	if creds.AccessToken != "AT-2" {
		t.Fatalf("unknown key must not touch the blob")
	}
}

// TestCloud189SessionUpdateStash: without a mount row the hook
// stashes the rotation in memory; the take clears it, and two
// rotations merge with later values winning per key.
func TestCloud189SessionUpdateStash(t *testing.T) {
	a := newTestApp(t)
	a.applyCloud189SessionUpdate("mnt-stash", storage.SessionUpdate{"access_token": "AT-9"})
	u, ok := a.takeCloud189SessionUpdate("mnt-stash")
	if !ok || u["access_token"] != "AT-9" {
		t.Fatalf("stash take = %v/%v", u, ok)
	}
	if _, ok := a.takeCloud189SessionUpdate("mnt-stash"); ok {
		t.Fatalf("stash must clear on take")
	}
	a.applyCloud189SessionUpdate("mnt-stash", storage.SessionUpdate{"access_token": "AT-1", "refresh_token": "RT-1"})
	a.applyCloud189SessionUpdate("mnt-stash", storage.SessionUpdate{"access_token": "AT-2"})
	u, ok = a.takeCloud189SessionUpdate("mnt-stash")
	if !ok || u["access_token"] != "AT-2" || u["refresh_token"] != "RT-1" {
		t.Fatalf("merged stash wrong: %v", u)
	}
}

// --- Family cloud (Phase 7) ---

// hold189FamilySession stages a held 189 login whose session
// already carries the family signing pair (the real login
// response carries both pairs together), then saves the personal
// mount. bases patches the persisted config with the mock bases:
// nonSecretConfig does not persist the test APIBase override
// (the wizard never sets it), so without this the family add
// would build its provider against the real 189 endpoints.
func hold189FamilySession(t *testing.T, a *App, srv *httptest.Server) *domain.Mount {
	t.Helper()
	ctx := context.Background()
	loginID := "c189-test-family"
	store := a.cloud189Logins()
	store.mu.Lock()
	store.held[loginID] = heldCloud189Session{
		sess: cloud189.Session{
			AccessToken: "AT-1", RefreshToken: "RT-1",
			SessionKey: "SK-1", SessionSecret: "SS-1-0123456789abcdef",
			FamilySessionKey: "SK-FAM", FamilySessionSecret: "SS-FAM-0123456789abcdef",
			DeviceID: "DEV-1", UserFinger: "1234567890", LoginName: "test@189.cn",
		},
		expires: time.Now().Add(10 * time.Minute),
	}
	store.mu.Unlock()
	src, err := a.AddMountWithCredentials(ctx, AddMountInput{
		Provider: domain.ProviderCloud189, DisplayName: "天翼云盘",
		Cloud189LoginID: loginID, Cloud189Account: "test@189.cn",
		APIBase: srv.URL,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials (personal): %v", err)
	}
	if src.FamilyCloud {
		t.Fatalf("personal mount must not be flagged family: %+v", src)
	}
	cfg, err := a.persistedConfig(src.ID)
	if err != nil {
		t.Fatalf("persistedConfig: %v", err)
	}
	for k, v := range mock189Bases(srv) {
		cfg[k] = v
	}
	if err := a.DB.SaveMount(src, cfg); err != nil {
		t.Fatalf("SaveMount (patch bases): %v", err)
	}
	return src
}

// TestAddCloud189FamilyMount is the Phase 7 app test: a family
// mount is created from a saved personal mount (no fresh login),
// keeps the link + resolved family id in its non-secret config,
// lists the family root through the family provider, and a
// second add for the same source (or from the family mount
// itself) is refused.
func TestAddCloud189FamilyMount(t *testing.T) {
	a := newTestApp(t)
	registerCloud189ForTest(t, a)
	srv := httptest.NewServer(&mock189AppServer{})
	defer srv.Close()
	ctx := context.Background()

	src := hold189FamilySession(t, a, srv)

	fam, err := a.AddCloud189FamilyMount(ctx, src.ID, "777001")
	if err != nil {
		t.Fatalf("AddCloud189FamilyMount: %v", err)
	}
	if !fam.FamilyCloud || fam.FamilySourceMountID != src.ID {
		t.Fatalf("family link wrong: familyCloud=%v source=%q", fam.FamilyCloud, fam.FamilySourceMountID)
	}
	if fam.DisplayName != src.DisplayName+"（家庭云·test）" {
		t.Fatalf("family display name = %q", fam.DisplayName)
	}
	if fam.Provider != domain.ProviderCloud189 || fam.Group != src.Group {
		t.Fatalf("family mount wrong provider/group: %+v", fam)
	}
	cfg, err := a.persistedConfig(fam.ID)
	if err != nil {
		t.Fatalf("persistedConfig (family): %v", err)
	}
	if cfg["cloud189_cloud_type"] != "family" || cfg["cloud189_family_id"] != "777001" || cfg["cloud189_personal_mount_id"] != src.ID {
		t.Fatalf("family non-secret config wrong: %v", cfg)
	}
	// The family mount's live provider lists the FAMILY root
	// (the mock's /family/file/listFiles.action), not personal.
	fh, ok := a.Mount(fam.ID)
	if !ok {
		t.Fatalf("family mount not loaded")
	}
	if _, err := fh.Provider.List(ctx, ""); err != nil {
		t.Fatalf("family provider List root: %v", err)
	}
	// One mount per family: the same family again is refused,
	// but the account's other family can still be added.
	if _, err := a.AddCloud189FamilyMount(ctx, src.ID, "777001"); err == nil || !strings.Contains(err.Error(), "已经添加过了") {
		t.Fatalf("second add of same family must fail with 已经添加过了, got %v", err)
	}
	families, err := a.ListCloud189Families(ctx, src.ID)
	if err != nil {
		t.Fatalf("ListCloud189Families: %v", err)
	}
	if len(families) != 2 || !families[0].Added || families[0].MountID != fam.ID || families[1].Added || families[1].Name != "爸妈家" {
		t.Fatalf("family list wrong: %+v", families)
	}
	fam2, err := a.AddCloud189FamilyMount(ctx, src.ID, "777002")
	if err != nil {
		t.Fatalf("AddCloud189FamilyMount (second family): %v", err)
	}
	if fam2.DisplayName != src.DisplayName+"（家庭云·爸妈家）" {
		t.Fatalf("second family display name = %q", fam2.DisplayName)
	}
	cfg2, err := a.persistedConfig(fam2.ID)
	if err != nil {
		t.Fatalf("persistedConfig (second family): %v", err)
	}
	if cfg2["cloud189_family_id"] != "777002" {
		t.Fatalf("second family id config wrong: %v", cfg2)
	}
	// A family mount renames like any other mount (display name
	// only, credentials untouched).
	renamed, err := a.UpdateMountMeta(fam2.ID, "爸妈的家庭云", fam2.Group)
	if err != nil {
		t.Fatalf("UpdateMountMeta (family): %v", err)
	}
	if renamed.DisplayName != "爸妈的家庭云" || !renamed.FamilyCloud {
		t.Fatalf("renamed family mount wrong: %+v", renamed)
	}
	// A family mount cannot spawn another family mount.
	if _, err := a.AddCloud189FamilyMount(ctx, fam.ID, ""); err == nil || !strings.Contains(err.Error(), "已经是家庭云挂载") {
		t.Fatalf("add from a family mount must fail, got %v", err)
	}
	// Non-189 mounts cannot spawn a family mount either.
	if _, err := a.AddCloud189FamilyMount(ctx, "mnt-nope", ""); err == nil || !strings.Contains(err.Error(), "找不到这个网盘") || strings.Contains(err.Error(), "mnt-nope") {
		t.Fatalf("add from unknown mount must fail in plain language, got %v", err)
	}
}

// TestAddCloud189FamilyMountNoSpace: the account has no family
// cloud — the driver fails at New with the plain-language
// sentence, the mount is never saved, and nothing is left
// behind.
func TestAddCloud189FamilyMountNoSpace(t *testing.T) {
	a := newTestApp(t)
	registerCloud189ForTest(t, a)
	srv := httptest.NewServer(&mock189AppServer{familyListEmpty: true})
	defer srv.Close()
	ctx := context.Background()

	src := hold189FamilySession(t, a, srv)
	if _, err := a.AddCloud189FamilyMount(ctx, src.ID, ""); err == nil || !strings.Contains(err.Error(), "没有家庭云空间") {
		t.Fatalf("no-space add must fail with 没有家庭云空间, got %v", err)
	}
	rows, err := a.DB.ListMounts()
	if err != nil {
		t.Fatalf("ListMounts: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("no-space add must not save a mount, got %d rows", len(rows))
	}
}
