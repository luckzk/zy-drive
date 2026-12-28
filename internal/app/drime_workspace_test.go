// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/luckzk/zy-drive/internal/domain"
)

// TestDrimeWorkspaceSurvivesRestart: a Drime mount saved with a
// team workspace id must keep asking for THAT workspace's quota
// after a restart — not silently fall back to the personal
// workspace (0) or the account total. The chain under test:
// wizard WorkspaceID -> nonSecretConfig workspace_id ->
// config_json -> LoadMounts rebuild -> Quota workspaceId param.
//
// The mock answers space-usage per workspace (8762 and 0 return
// different numbers) and records the workspaceId it was asked
// for, so a driver that asked for the wrong workspace fails here
// instead of looking right in the UI.
func TestDrimeWorkspaceSurvivesRestart(t *testing.T) {
	var mu sync.Mutex
	var seen []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/user/space-usage" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ws, _ := strconv.Atoi(r.URL.Query().Get("workspaceId"))
		mu.Lock()
		seen = append(seen, ws)
		mu.Unlock()
		used, avail := int64(100_000_000_000), int64(412_000_000_000) // personal (0)
		if ws == 8762 {
			used, avail = 312345678901, 237165364723
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"used": used, "available": avail})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()

	// SkipProbe: the mock has no List handler, and the probe is
	// not what this test exercises — the save + quota path is.
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "Drime 团队",
		Provider:    domain.ProviderDrime,
		AccessToken: "test-token",
		WorkspaceID: "8762",
		APIBase:     srv.URL + "/api/v1",
		SkipProbe:   true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if m.WorkspaceLabel != "工作区 8762" {
		t.Fatalf("WorkspaceLabel after add: got %q, want %q", m.WorkspaceLabel, "工作区 8762")
	}
	quotas := a.MountQuotas(ctx)
	if len(quotas) != 1 {
		t.Fatalf("MountQuotas: got %d entries, want 1", len(quotas))
	}
	if quotas[0].Used != 312345678901 || quotas[0].Total != 549511043624 {
		t.Fatalf("quota before restart: got used=%d total=%d, want 312345678901 / 549511043624", quotas[0].Used, quotas[0].Total)
	}

	// Fresh App on the same DB file, as after a restart.
	b := newTestAppWithDB(t, dbPath)
	if err := b.LoadMounts(); err != nil {
		t.Fatalf("LoadMounts: %v", err)
	}
	loaded := b.ListMounts()
	if len(loaded) != 1 {
		t.Fatalf("ListMounts after restart: got %d mounts, want 1", len(loaded))
	}
	if loaded[0].WorkspaceLabel != "工作区 8762" {
		t.Fatalf("WorkspaceLabel after restart: got %q, want %q", loaded[0].WorkspaceLabel, "工作区 8762")
	}
	quotas = b.MountQuotas(ctx)
	if len(quotas) != 1 {
		t.Fatalf("MountQuotas after restart: got %d entries, want 1", len(quotas))
	}
	if quotas[0].Used != 312345678901 || quotas[0].Total != 549511043624 {
		t.Fatalf("quota after restart: got used=%d total=%d, want 312345678901 / 549511043624", quotas[0].Used, quotas[0].Total)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != 8762 || seen[1] != 8762 {
		t.Fatalf("space-usage workspaceIds: got %v, want [8762 8762]", seen)
	}
}

// TestDrimeWorkspaceLabelPersonal: no workspace id means the
// personal workspace (0) — labelled "个人空间", never blank, so
// the sidebar never shows a quota number with no scope at all.
func TestDrimeWorkspaceLabelPersonal(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "Drime 个人",
		Provider:    domain.ProviderDrime,
		AccessToken: "test-token",
		SkipProbe:   true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if m.WorkspaceLabel != "个人空间" {
		t.Fatalf("WorkspaceLabel: got %q, want %q", m.WorkspaceLabel, "个人空间")
	}
}

// TestDrimeWorkspaceNamePersistsAndDuplicateBlocked: the picked
// workspace name is stored (sidebar shows "Xypass", not
// "工作区 8822"), summaries expose the workspace id for the
// wizard's already-added marking, and adding the same workspace
// twice is rejected naming the existing mount.
func TestDrimeWorkspaceNamePersistsAndDuplicateBlocked(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	m, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName:   "drime xypass",
		Provider:      domain.ProviderDrime,
		AccessToken:   "test-token",
		WorkspaceID:   "8822",
		WorkspaceName: "Xypass",
		SkipProbe:     true,
	})
	if err != nil {
		t.Fatalf("AddMountWithCredentials: %v", err)
	}
	if m.WorkspaceLabel != "Xypass" || m.WorkspaceID != "8822" {
		t.Fatalf("after add: label=%q id=%q, want Xypass/8822", m.WorkspaceLabel, m.WorkspaceID)
	}
	summaries := a.MountSummaries()
	if len(summaries) != 1 || summaries[0].WorkspaceID != "8822" || summaries[0].WorkspaceLabel != "Xypass" {
		t.Fatalf("summaries: %+v", summaries)
	}
	// Duplicate workspace: blocked, naming the existing mount.
	_, err = a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName:   "again",
		Provider:      domain.ProviderDrime,
		AccessToken:   "test-token",
		WorkspaceID:   "8822",
		WorkspaceName: "Xypass",
		SkipProbe:     true,
	})
	if err == nil || !containsAll(err.Error(), "Xypass", "8822", "drime xypass") {
		t.Fatalf("duplicate add: err=%v, want rejection naming workspace and mount", err)
	}
	// Personal space is a workspace too: first add ok, second blocked
	// even when spelled "" vs "0".
	if _, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "personal", Provider: domain.ProviderDrime,
		AccessToken: "test-token", SkipProbe: true,
	}); err != nil {
		t.Fatalf("add personal: %v", err)
	}
	if _, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "personal2", Provider: domain.ProviderDrime,
		AccessToken: "test-token", WorkspaceID: "0", SkipProbe: true,
	}); err == nil {
		t.Fatal("duplicate personal-space add was not blocked")
	}
	// Name survives restart via the non-secret config.
	b := newTestAppWithDB(t, dbPath)
	if err := b.LoadMounts(); err != nil {
		t.Fatalf("LoadMounts: %v", err)
	}
	for _, loaded := range b.ListMounts() {
		if loaded.ID == m.ID && (loaded.WorkspaceLabel != "Xypass" || loaded.WorkspaceID != "8822") {
			t.Fatalf("after restart: label=%q id=%q, want Xypass/8822", loaded.WorkspaceLabel, loaded.WorkspaceID)
		}
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestDrimeDuplicatePerAccount: the duplicate guard is per
// account — a second Drime account's personal space (also id 0)
// is addable, the same account's is not, and the account id
// persists across restart (config drime_account_id -> Mount /
// MountSummary). Identity here is the wizard-supplied one (the
// workspace-list fetch learned it); SkipProbe keeps the save
// off the network.
func TestDrimeDuplicatePerAccount(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "app.db")
	a := newTestAppWithDB(t, dbPath)
	ctx := context.Background()
	add := func(name, acct, ws string) error {
		_, err := a.AddMountWithCredentials(ctx, AddMountInput{
			DisplayName: name, Provider: domain.ProviderDrime,
			AccessToken: "test-token", WorkspaceID: ws,
			DrimeAccountID: acct, SkipProbe: true,
		})
		return err
	}
	if err := add("账号一 个人", "42", "0"); err != nil {
		t.Fatalf("account 42 personal: %v", err)
	}
	if err := add("账号二 个人", "77", "0"); err != nil {
		t.Fatalf("account 77 personal must be addable: %v", err)
	}
	if err := add("账号一 个人 again", "42", ""); err == nil {
		t.Fatal("same account personal-space duplicate was not blocked")
	}
	if err := add("账号一 团队", "42", "8822"); err != nil {
		t.Fatalf("account 42 team: %v", err)
	}
	if err := add("账号一 团队 again", "42", "8822"); err == nil {
		t.Fatal("same account team-workspace duplicate was not blocked")
	}
	// Identity survives restart and reaches summaries.
	b := newTestAppWithDB(t, dbPath)
	if err := b.LoadMounts(); err != nil {
		t.Fatalf("LoadMounts: %v", err)
	}
	byName := map[string]string{}
	for _, m := range b.ListMounts() {
		byName[m.DisplayName] = m.DrimeAccountID
	}
	if byName["账号一 个人"] != "42" || byName["账号二 个人"] != "77" {
		t.Fatalf("account ids after restart: %v", byName)
	}
	for _, s := range b.MountSummaries() {
		if s.DisplayName == "账号二 个人" && s.DrimeAccountID != "77" {
			t.Fatalf("summary account id: %+v", s)
		}
	}
}

// TestDrimeDuplicateLegacyMountMigration: a mount saved before
// the account id existed (unknown account) must not block a
// known second account, while an incoming save whose account is
// unknown still falls back to the workspace-only guard.
func TestDrimeDuplicateLegacyMountMigration(t *testing.T) {
	a := newTestAppWithDB(t, filepath.Join(t.TempDir(), "app.db"))
	ctx := context.Background()
	add := func(name, acct string) error {
		_, err := a.AddMountWithCredentials(ctx, AddMountInput{
			DisplayName: name, Provider: domain.ProviderDrime,
			AccessToken: "test-token", DrimeAccountID: acct, SkipProbe: true,
		})
		return err
	}
	if err := add("老盘 个人", ""); err != nil {
		t.Fatalf("legacy personal: %v", err)
	}
	if err := add("新账号 个人", "77"); err != nil {
		t.Fatalf("known new account blocked by legacy mount: %v", err)
	}
	if err := add("新账号 个人 again", "77"); err == nil {
		t.Fatal("same known account duplicate was not blocked")
	}
	err := add("未知账号 个人", "")
	if err == nil || !containsAll(err.Error(), "另一个 Drime 账号") {
		t.Fatalf("unknown-account duplicate: err=%v, want block with account hint", err)
	}
}

// mockDrimeAccountServer answers /users/me per token (token-a ->
// account 42, token-b -> 77) plus the root list probe.
func mockDrimeAccountServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/users/me":
			id := 42
			if r.Header.Get("Authorization") == "Bearer token-b" {
				id = 77
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]any{"id": id, "email": "u@example.com"},
			})
		case "/api/v1/drive/file-entries":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{}, "current_page": 1, "last_page": 1, "total": 0,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// TestDrimeAccountResolvedAtProbedSave: a probed save resolves
// the account from the token itself (no wizard-supplied id),
// persists it, and the guard uses it — second account personal
// space in, same account again blocked. Re-authorizing a legacy
// mount backfills its account id and keeps its workspace.
func TestDrimeAccountResolvedAtProbedSave(t *testing.T) {
	srv := mockDrimeAccountServer()
	defer srv.Close()
	a := newTestAppWithDB(t, filepath.Join(t.TempDir(), "app.db"))
	ctx := context.Background()
	add := func(name, token string) (*domain.Mount, error) {
		return a.AddMountWithCredentials(ctx, AddMountInput{
			DisplayName: name, Provider: domain.ProviderDrime,
			AccessToken: token, APIBase: srv.URL + "/api/v1",
		})
	}
	mA, err := add("账号一", "token-a")
	if err != nil {
		t.Fatalf("add account A: %v", err)
	}
	if mA.DrimeAccountID != "42" {
		t.Fatalf("resolved account id: got %q, want 42", mA.DrimeAccountID)
	}
	mB, err := add("账号二", "token-b")
	if err != nil {
		t.Fatalf("second account personal space must be addable: %v", err)
	}
	if mB.DrimeAccountID != "77" {
		t.Fatalf("resolved account id: got %q, want 77", mB.DrimeAccountID)
	}
	if _, err := add("账号一 again", "token-a"); err == nil {
		t.Fatal("same account duplicate was not blocked at probed save")
	}

	// Legacy team mount (no account id) re-authorized with a
	// fresh token: identity backfilled, workspace kept.
	legacy, err := a.AddMountWithCredentials(ctx, AddMountInput{
		DisplayName: "老团队盘", Provider: domain.ProviderDrime,
		AccessToken: "old-token", WorkspaceID: "8822", WorkspaceName: "Xypass",
		SkipProbe: true,
	})
	if err != nil {
		t.Fatalf("add legacy team: %v", err)
	}
	updated, err := a.UpdateMountCredentials(ctx, legacy.ID, AddMountInput{
		DisplayName: "老团队盘", Provider: domain.ProviderDrime,
		AccessToken: "token-a", WorkspaceID: "8822",
		APIBase: srv.URL + "/api/v1",
	})
	if err != nil {
		t.Fatalf("re-auth legacy: %v", err)
	}
	if updated.DrimeAccountID != "42" || updated.WorkspaceID != "8822" || updated.WorkspaceLabel != "Xypass" {
		t.Fatalf("after re-auth: account=%q ws=%q label=%q, want 42/8822/Xypass",
			updated.DrimeAccountID, updated.WorkspaceID, updated.WorkspaceLabel)
	}
}
