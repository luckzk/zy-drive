// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
	"github.com/luckzk/zy-drive/internal/storage"
)

// 2026-12-26 user report: first open of Settings → 挂载
// sometimes showed only 2 drives. GetFPStatus listed only
// in-memory loaded mounts while startup loads them one by
// one. The row set must come from persisted mounts: a DB
// mount not loaded yet still lists, as a loading row with
// Supported derived from its provider kind.
func TestGetFPStatusListsPersistedUnloadedMounts(t *testing.T) {
	a := newTestAppWithRegistry(t, storage.NewRegistry())
	now := time.Now().UTC()
	save := func(id, name string, kind domain.ProviderKind, sort int) {
		t.Helper()
		if err := a.DB.SaveMount(&domain.Mount{
			ID: id, DisplayName: name, Provider: kind,
			AccountID: secretIDFor(id), Status: domain.MountOK,
			SortOrder: sort, CreatedAt: now, UpdatedAt: now,
		}, map[string]string{}); err != nil {
			t.Fatalf("SaveMount: %v", err)
		}
	}
	save("mnt-od", "od盘", domain.ProviderOneDrive, 1)
	save("mnt-db", "db盘", domain.ProviderDropbox, 2)
	save("mnt-s3", "s3盘", domain.ProviderS3, 3)

	got := a.GetFPStatus()
	if len(got) != 3 {
		t.Fatalf("GetFPStatus: %d rows, want 3 (all persisted mounts)", len(got))
	}
	want := []struct {
		id        string
		supported bool
	}{
		{"mnt-od", true},
		{"mnt-db", true},
		{"mnt-s3", false},
	}
	for i, w := range want {
		if got[i].MountID != w.id {
			t.Fatalf("row %d mount = %s, want %s", i, got[i].MountID, w.id)
		}
		if got[i].Supported != w.supported {
			t.Fatalf("row %d (%s) supported = %v, want %v", i, w.id, got[i].Supported, w.supported)
		}
		if got[i].State != "loading" || got[i].StateText != "网盘加载中…" {
			t.Fatalf("row %d (%s) state = %q/%q, want loading/网盘加载中…", i, w.id, got[i].State, got[i].StateText)
		}
	}
}

// v0.73.66 audit: intent must not render as live state.
// When the system view cannot be obtained, the domain is
// absent from the system list, or the system disconnected
// it, an "on" row degrades to unknown/disconnected in
// every mode (not just the menu-bar light path); an
// "enabling" residue the system already lists enabled
// converges to on instead of pulsing forever.
func TestGetFPStatusDegradesUnconfirmedLiveState(t *testing.T) {
	setup := func(t *testing.T, hook func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error)) *App {
		t.Helper()
		a := newTestAppWithRegistry(t, storage.NewRegistry())
		now := time.Now().UTC()
		m := &domain.Mount{
			ID: "mnt-od", DisplayName: "od盘", Provider: domain.ProviderOneDrive,
			AccountID: secretIDFor("mnt-od"), Status: domain.MountOK,
			Caps:      domain.Caps{SupportsFileProvider: true},
			CreatedAt: now, UpdatedAt: now,
		}
		if err := a.DB.SaveMount(m, map[string]string{}); err != nil {
			t.Fatalf("SaveMount: %v", err)
		}
		a.setHandle(m.ID, MountHandle{Mount: m})
		a.SetFPDomainHook(hook)
		return a
	}
	setDomain := func(t *testing.T, a *App, state string) {
		t.Helper()
		now := time.Now().UTC()
		if err := a.DB.UpsertFPDomain(&cache.FPDomain{
			DomainID: "dom-od", MountID: "mnt-od", DisplayName: "od盘",
			State: state, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("UpsertFPDomain: %v", err)
		}
	}
	cases := []struct {
		name  string
		state string
		hook  func(ctx context.Context, cmd, domainID, displayName string) ([]FPSystemDomain, error)
		want  string
	}{
		{"hook error degrades on to unknown", "on",
			func(context.Context, string, string, string) ([]FPSystemDomain, error) {
				return nil, errors.New("broker down")
			}, "unknown"},
		{"domain absent from system list", "on",
			func(context.Context, string, string, string) ([]FPSystemDomain, error) {
				return []FPSystemDomain{}, nil
			}, "unknown"},
		{"system disconnected", "on",
			func(context.Context, string, string, string) ([]FPSystemDomain, error) {
				return []FPSystemDomain{{ID: "dom-od", UserEnabled: true, Disconnected: true}}, nil
			}, "disconnected"},
		{"confirmed on stays on", "on",
			func(context.Context, string, string, string) ([]FPSystemDomain, error) {
				return []FPSystemDomain{{ID: "dom-od", UserEnabled: true}}, nil
			}, "on"},
		{"enabling residue listed enabled converges", "enabling",
			func(context.Context, string, string, string) ([]FPSystemDomain, error) {
				return []FPSystemDomain{{ID: "dom-od", UserEnabled: true}}, nil
			}, "on"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := setup(t, c.hook)
			setDomain(t, a, c.state)
			got := a.GetFPStatus()
			if len(got) != 1 {
				t.Fatalf("rows = %d, want 1", len(got))
			}
			// Free tier: first enabled mount is writable, so
			// a converged/confirmed on stays "on".
			if got[0].State != c.want {
				t.Fatalf("state = %q (%q), want %q", got[0].State, got[0].StateText, c.want)
			}
		})
	}
}
