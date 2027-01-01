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

	a.stashTokenRotation("mnt-x", "at-1", "rt-1")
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
	a.rememberPendingRotation("rt-0", "at-1", "rt-1")
	a.rememberPendingRotation("rt-1", "at-2", "rt-2")
	in := AddMountInput{AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in)
	if in.AccessToken != "at-2" || in.RefreshToken != "rt-2" {
		t.Errorf("pending upgrade = %q/%q, want at-2/rt-2", in.AccessToken, in.RefreshToken)
	}
	// 落盘后清理：再持旧 RT 不再升级。
	a.clearPendingRotation("rt-2")
	in2 := AddMountInput{AccessToken: "at-0", RefreshToken: "rt-0"}
	a.applyPendingRotation(&in2)
	if in2.RefreshToken != "rt-0" {
		t.Errorf("pending not cleared after persist: %q", in2.RefreshToken)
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
