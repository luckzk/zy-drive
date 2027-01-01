// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// 兑换后错配被拦，前端仍持旧 RT 改选再保存：必须升级到
// 轮换后的新对，不能拿死 RT 再兑换（invalid_grant）。
func TestValidateSharePointRotationSurvivesMismatchRefusal(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	validateMock(t) // rt-old → new/rt-new；其余 RT invalid_grant

	mismatch := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "other-site-lib"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &mismatch); err == nil ||
		!strings.Contains(err.Error(), "对不上") {
		t.Fatalf("mismatch err = %v, want 对不上 refusal", err)
	}
	// 前端手里仍是旧对，改选正确的库再保存。
	retry := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "old", RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "site_name": "项目站", "drive_id": "lib1"},
	}
	if err := a.validateSharePointDriveBelongsToSite(ctx, &retry); err != nil {
		t.Fatalf("retry with old RT after mismatch refused: %v (rotation lost)", err)
	}
	if retry.AccessToken != "new" || retry.RefreshToken != "rt-new" {
		t.Errorf("retry tokens = %q/%q, want upgraded new/rt-new", retry.AccessToken, retry.RefreshToken)
	}
}

// 非 401 的列表失败（403/404/429）不兑换 RT：原失败原因
// 不被兑换错误盖掉，RT 也不无谓轮换。
func TestValidateSharePointNon401DoesNotRedeem(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	var tokenHits atomic.Int32
	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "accessDenied", "message": "raw english"}})
	}))
	t.Cleanup(graph.Close)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
	}))
	t.Cleanup(tokenSrv.Close)
	oldBase, oldTokenURL := sharePointGraphBase, sharePointRefreshTokenURL
	sharePointGraphBase, sharePointRefreshTokenURL = graph.URL, tokenSrv.URL
	t.Cleanup(func() { sharePointGraphBase, sharePointRefreshTokenURL = oldBase, oldTokenURL })

	in := AddMountInput{
		Provider: domain.ProviderSharePoint, AccessToken: "tok", RefreshToken: "rt-old",
		Extra: map[string]string{"site_id": "proj1", "drive_id": "lib1"},
	}
	err := a.validateSharePointDriveBelongsToSite(ctx, &in)
	if err == nil || !strings.Contains(err.Error(), "微软拒绝了这个账号") {
		t.Fatalf("403 err = %v, want original 403 wording", err)
	}
	if strings.Contains(err.Error(), "Refresh Token") {
		t.Errorf("403 err masked by redemption error: %v", err)
	}
	if tokenHits.Load() != 0 {
		t.Errorf("token endpoint hit %d times on 403, want 0 (no needless rotation)", tokenHits.Load())
	}
	if in.RefreshToken != "rt-old" {
		t.Errorf("refresh token mutated on 403: %q", in.RefreshToken)
	}
}

// 探针轮换 stash：merge 进落盘 blob；失败时按旧 RT 记忆，
// 下次保存升级；链式轮换更新旧入口。
func TestTokenRotationStashAndPendingChain(t *testing.T) {
	a := newTestApp(t)

	a.beginTokenSaveWindow("mnt-x", "rt-0")
	defer a.endTokenSaveWindow("mnt-x")
	a.stashTokenRotation("mnt-x", "rt-0", "at-1", "rt-1")
	p, ok := a.takeTokenRotation("mnt-x")
	if !ok {
		t.Fatal("stash missing")
	}
	creds := mountCredentials{AccessToken: "at-0", RefreshToken: "rt-0"}
	mergeTokenRotation(&creds, p)
	if creds.AccessToken != "at-1" || creds.RefreshToken != "rt-1" {
		t.Errorf("merged creds = %q/%q, want at-1/rt-1", creds.AccessToken, creds.RefreshToken)
	}
	if _, ok := a.takeTokenRotation("mnt-x"); ok {
		t.Error("stash must clear on take")
	}

	// 失败保存记忆 + 链式更新：rt-0→rt-1 后 rt-1→rt-2，
	// 持 rt-0 的重试应直接升到 rt-2。
	a.rememberPendingRotation(domain.ProviderDropbox, "client-x", "rt-0", "at-1", "rt-1")
	a.rememberPendingRotation(domain.ProviderDropbox, "client-x", "rt-1", "at-2", "rt-2")
	in := AddMountInput{Provider: domain.ProviderDropbox, ClientID: "client-x", AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in)
	if in.AccessToken != "at-2" || in.RefreshToken != "rt-2" {
		t.Errorf("pending upgrade = %q/%q, want at-2/rt-2", in.AccessToken, in.RefreshToken)
	}
	// 同一旧 RT 的第二盘：第一盘落盘后 pending 不清，第二
	// 盘持旧 RT 仍能升级（TTL 内）。
	in2 := AddMountInput{Provider: domain.ProviderDropbox, ClientID: "client-x", AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in2)
	if in2.RefreshToken != "rt-2" {
		t.Errorf("second mount pending upgrade = %q, want rt-2", in2.RefreshToken)
	}
	// 换应用/换盘种不静默升级：旧应用的对在新应用下刷不了。
	in3 := AddMountInput{Provider: domain.ProviderDropbox, ClientID: "client-y", AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in3)
	if in3.RefreshToken != "rt-0" {
		t.Errorf("pending upgraded under different client: %q", in3.RefreshToken)
	}
	in4 := AddMountInput{Provider: domain.ProviderBox, ClientID: "client-x", AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in4)
	if in4.RefreshToken != "rt-0" {
		t.Errorf("pending upgraded under different provider: %q", in4.RefreshToken)
	}
}

// 探针中驱动刷新轮换：Add 落盘的必须是新 RT（此前密钥行
// 不存在，轮换被丢弃，存的是死 RT）。
func TestAddMountProbeRotationPersisted(t *testing.T) {
	reg := storage.NewRegistry()
	reg.Register(domain.ProviderDropbox, func(cfg storage.Config) (storage.Provider, error) {
		return &rotatingProbeProvider{onRefreshed: cfg.OnTokenRefreshed}, nil
	})
	a := newTestAppWithRegistry(t, reg)
	m, err := a.AddMountWithCredentials(context.Background(), AddMountInput{
		DisplayName: "轮换盘", Provider: domain.ProviderDropbox,
		AccessToken: "at-old", RefreshToken: "rt-old",
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	creds, found, err := a.decryptMountCreds(m.AccountID)
	if err != nil || !found {
		t.Fatalf("decryptMountCreds found=%v err=%v", found, err)
	}
	if creds.AccessToken != "at-new" || creds.RefreshToken != "rt-new" {
		t.Errorf("persisted creds = %q/%q, want rotated at-new/rt-new", creds.AccessToken, creds.RefreshToken)
	}
}

type rotatingProbeProvider struct {
	stubProvider
	onRefreshed func(accessToken, refreshToken string)
}

func (p *rotatingProbeProvider) List(context.Context, string) ([]domain.Node, error) {
	if p.onRefreshed != nil {
		p.onRefreshed("at-new", "rt-new")
	}
	return nil, nil
}

// 陈旧暂存不得覆盖新凭证（v0.73.63 审计）：运行时刷新不
// stash；保存窗口只收与被保存凭证同链的轮换；merge 拒
// 异链；过期暂存不发放。
func TestStaleRotationStashRefused(t *testing.T) {
	a := newTestApp(t)

	// 窗口外（运行时刷新）：不 stash。
	a.stashTokenRotation("mnt-x", "rt-a", "at-a2", "rt-a2")
	if _, ok := a.takeTokenRotation("mnt-x"); ok {
		t.Error("runtime refresh stashed outside a save window")
	}
	// 窗口内但异链（旧账号 provider 后台刷新）：不 stash。
	a.beginTokenSaveWindow("mnt-x", "rt-b")
	a.stashTokenRotation("mnt-x", "rt-a", "at-a2", "rt-a2")
	if _, ok := a.takeTokenRotation("mnt-x"); ok {
		t.Error("old-chain refresh stashed inside new save window")
	}
	// 同链两段轮换：rt-b→rt-b2→rt-b3，merge 认原 base。
	a.stashTokenRotation("mnt-x", "rt-b", "at-b2", "rt-b2")
	a.stashTokenRotation("mnt-x", "rt-b2", "at-b3", "rt-b3")
	p, ok := a.takeTokenRotation("mnt-x")
	if !ok {
		t.Fatal("chained stash missing")
	}
	creds := mountCredentials{AccessToken: "at-b", RefreshToken: "rt-b"}
	if !mergeTokenRotation(&creds, p) || creds.RefreshToken != "rt-b3" {
		t.Errorf("chained merge = %q, want rt-b3", creds.RefreshToken)
	}
	// merge 拒异链：stash 的 base 不是 blob 的 RT。
	other := mountCredentials{AccessToken: "at-c", RefreshToken: "rt-c"}
	if mergeTokenRotation(&other, p) || other.RefreshToken != "rt-c" {
		t.Errorf("merge accepted foreign chain: %q", other.RefreshToken)
	}
	// 保存开始清陈旧暂存：窗口重开后旧 stash 不在。
	a.stashTokenRotation("mnt-x", "rt-b", "at-b2", "rt-b2")
	a.endTokenSaveWindow("mnt-x")
	a.beginTokenSaveWindow("mnt-x", "rt-b")
	defer a.endTokenSaveWindow("mnt-x")
	if _, ok := a.takeTokenRotation("mnt-x"); ok {
		t.Error("stale stash survived save-window reopen")
	}
	// 过期暂存不发放。
	a.stashTokenRotation("mnt-x", "rt-b", "at-b2", "rt-b2")
	a.tokenRotationMu.Lock()
	stale := a.tokenRotations["mnt-x"]
	stale.at = stale.at.Add(-2 * pendingTokenRotationTTL)
	a.tokenRotations["mnt-x"] = stale
	a.tokenRotationMu.Unlock()
	if _, ok := a.takeTokenRotation("mnt-x"); ok {
		t.Error("expired stash handed out")
	}
}

// chainProbeProvider 只在探针时按脚本回调：onList 非空时
// 先跑它（模拟旧 provider 后台刷新/探针轮换）。
type chainProbeProvider struct {
	stubProvider
	onList func()
}

func (p *chainProbeProvider) List(context.Context, string) ([]domain.Node, error) {
	if p.onList != nil {
		p.onList()
	}
	return nil, nil
}

// 刷新后重授权换账号：旧账号运行时轮换（保存前+探针期
// 各一次）都不得覆盖新账号凭证；只粘 AT 保存同理。
func TestReauthSwitchAccountNotOverwrittenByStaleRotation(t *testing.T) {
	var a *App
	var mountID string
	reg := storage.NewRegistry()
	reg.Register(domain.ProviderDropbox, func(cfg storage.Config) (storage.Provider, error) {
		prov := &chainProbeProvider{}
		// 新账号探针期，旧 provider 后台刷新一次。
		if cfg.Extra["refresh_token"] == "rt-b" {
			prov.onList = func() {
				a.applyTokenRefresh(mountID, domain.ProviderDropbox, "", "rt-a", "at-a3", "rt-a3")
			}
		}
		return prov, nil
	})
	a = newTestAppWithRegistry(t, reg)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "旧账号", Provider: domain.ProviderDropbox,
		AccessToken: "at-a", RefreshToken: "rt-a",
	})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	mountID = m.ID
	// 保存前旧账号运行时刷新轮换。
	a.applyTokenRefresh(mountID, domain.ProviderDropbox, "", "rt-a", "at-a2", "rt-a2")
	// 重授权换新账号（新 AT 有效，探针不刷新）。
	if _, err := a.UpdateMountCredentials(ctx, mountID, AddMountInput{
		DisplayName: "新账号", Provider: domain.ProviderDropbox,
		AccessToken: "at-b", RefreshToken: "rt-b",
	}); err != nil {
		t.Fatalf("reauth switch: %v", err)
	}
	creds, found, err := a.decryptMountCreds(m.AccountID)
	if err != nil || !found {
		t.Fatalf("decrypt found=%v err=%v", found, err)
	}
	if creds.AccessToken != "at-b" || creds.RefreshToken != "rt-b" {
		t.Errorf("persisted after switch = %q/%q, want at-b/rt-b (stale rotation overwrote)", creds.AccessToken, creds.RefreshToken)
	}
	// 落盘后旧 provider 再后台刷新：write-back 换代校验
	// 必须挡住，blob 仍是新账号。
	a.applyTokenRefresh(mountID, domain.ProviderDropbox, "", "rt-a3", "at-a4", "rt-a4")
	creds, _, _ = a.decryptMountCreds(m.AccountID)
	if creds.AccessToken != "at-b" || creds.RefreshToken != "rt-b" {
		t.Errorf("blob after old-provider write-back = %q/%q, want at-b/rt-b", creds.AccessToken, creds.RefreshToken)
	}
	// 只粘 AT 保存：不合并任何陈旧暂存。
	if _, err := a.UpdateMountCredentials(ctx, mountID, AddMountInput{
		DisplayName: "新账号", Provider: domain.ProviderDropbox,
		AccessToken: "at-only",
	}); err != nil {
		t.Fatalf("paste-AT-only save: %v", err)
	}
	creds, _, _ = a.decryptMountCreds(m.AccountID)
	if creds.AccessToken != "at-only" || creds.RefreshToken != "" {
		t.Errorf("persisted AT-only = %q/%q, want at-only/\"\"", creds.AccessToken, creds.RefreshToken)
	}
	// 改名保存（keepCreds）：blob 原样，不被陈旧暂存改写。
	a.applyTokenRefresh(mountID, domain.ProviderDropbox, "", "rt-z", "at-z", "rt-z2")
	if _, err := a.UpdateMountCredentials(ctx, mountID, AddMountInput{
		DisplayName: "改个名", Provider: domain.ProviderDropbox,
	}); err != nil {
		t.Fatalf("rename save: %v", err)
	}
	creds, _, _ = a.decryptMountCreds(m.AccountID)
	if creds.AccessToken != "at-only" || creds.RefreshToken != "" {
		t.Errorf("blob after rename = %q/%q, want at-only/\"\"", creds.AccessToken, creds.RefreshToken)
	}
}

// 双击 Add 去重：同一输入连落两次只建一个盘，第二次
// 返回第一个盘（无重复守卫的盘种）。
func TestAddMountDoubleClickDeduped(t *testing.T) {
	reg := storage.NewRegistry()
	reg.Register(domain.ProviderDropbox, func(cfg storage.Config) (storage.Provider, error) {
		return &chainProbeProvider{}, nil
	})
	a := newTestAppWithRegistry(t, reg)
	in := AddMountInput{
		DisplayName: "双击盘", Provider: domain.ProviderDropbox,
		AccessToken: "at-1", RefreshToken: "rt-1",
	}
	m1, err := a.AddMountWithCredentials(context.Background(), in)
	if err != nil {
		t.Fatalf("first add: %v", err)
	}
	m2, err := a.AddMountWithCredentials(context.Background(), in)
	if err != nil {
		t.Fatalf("second add: %v", err)
	}
	if m1.ID != m2.ID {
		t.Errorf("double-click created two mounts: %s vs %s", m1.ID, m2.ID)
	}
	if got := len(a.ListMounts()); got != 1 {
		t.Errorf("mount count = %d, want 1", got)
	}
}
