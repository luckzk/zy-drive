// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

// fpGateTestApp is an App over a temp DB with no license
// manager (free tier). In a dev-tagged test binary the
// ZYDRIVE_PRO_DEV override would entitle everything and
// the free-tier assertions could not hold, so those tests
// skip there (release builds compile the override out).
func fpGateTestApp(t *testing.T) *App {
	t.Helper()
	resetLicenseManager(t)
	if devOverride() {
		t.Skip("dev override entitles Pro; free-tier gate not exercisable")
	}
	return fpHelperTestApp(t)
}

var fpGateBase = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// seedFPDomain inserts one domain row with an explicit
// created_at (the gate ranking key) and state.
func seedFPDomain(t *testing.T, a *App, mountID, state string, created time.Time) {
	t.Helper()
	dom := &cache.FPDomain{
		DomainID: "dom-" + mountID, MountID: mountID,
		DisplayName: mountID, State: state, Token: "tok-" + mountID,
		CreatedAt: created,
	}
	if err := a.DB.UpsertFPDomain(dom); err != nil {
		t.Fatal(err)
	}
}

func setFPDomainState(t *testing.T, a *App, mountID, state string) {
	t.Helper()
	dom, err := a.DB.FPDomainByMount(mountID)
	if err != nil || dom == nil {
		t.Fatalf("domain %s: %v %v", mountID, dom, err)
	}
	dom.State = state
	if err := a.DB.UpsertFPDomain(dom); err != nil {
		t.Fatal(err)
	}
}

// Free tier: enabling mounts 1–3 is allowed, the 4th is
// refused with the human upgrade message; re-enabling an
// already-enabled mount is never blocked.
func TestFPCountGateEnableFreeTier(t *testing.T) {
	a := fpGateTestApp(t)
	for i, id := range []string{"m1", "m2", "m3"} {
		if err := a.checkFPEnableAllowed(id); err != nil {
			t.Fatalf("enable #%d (%s) refused: %v", i+1, id, err)
		}
		seedFPDomain(t, a, id, "on", fpGateBase.Add(time.Duration(i)*time.Minute))
	}
	err := a.checkFPEnableAllowed("m4")
	if err == nil {
		t.Fatal("4th enable must be refused on the free tier")
	}
	for _, want := range []string{"免费版可挂载 3 个", "设置 → Pro", "不限挂载"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("4th-enable error %q missing %q", err, want)
		}
	}
	if err := a.checkFPEnableAllowed("m2"); err != nil {
		t.Fatalf("re-enabling an enabled mount refused: %v", err)
	}
	// An error-state domain still occupies its slot until
	// turned off (enabled = state != "off").
	setFPDomainState(t, a, "m3", "error")
	if err := a.checkFPEnableAllowed("m4"); err == nil {
		t.Fatal("error-state domain must still count toward the 3")
	}
	setFPDomainState(t, a, "m3", "off")
	if err := a.checkFPEnableAllowed("m4"); err != nil {
		t.Fatalf("after turning one off, 4th enable refused: %v", err)
	}
}

// The gate is wired into SetFPEnabled itself, before any
// backend/helper work: the 4th mount's switch-on fails
// with the upgrade message.
func TestFPCountGateSetFPEnabledBlocked(t *testing.T) {
	a := fpGateTestApp(t)
	for i, id := range []string{"m1", "m2", "m3"} {
		seedFPDomain(t, a, id, "on", fpGateBase.Add(time.Duration(i)*time.Minute))
	}
	a.setHandle("m4", MountHandle{Mount: &domain.Mount{
		ID: "m4", DisplayName: "m4", Provider: domain.ProviderOneDrive,
		Status: domain.MountOK,
		Caps:   domain.Caps{SupportsFileProvider: true},
	}})
	err := a.SetFPEnabled(context.Background(), "m4", true)
	if err == nil || !strings.Contains(err.Error(), "免费版可挂载 3 个") {
		t.Fatalf("SetFPEnabled 4th mount err = %v", err)
	}
}

// Pro-entitled: no count limit on enabling, every mount
// writable however many are on.
func TestFPCountGateEntitledUnlimited(t *testing.T) {
	resetLicenseManager(t)
	RegisterLicenseManager(&fakeLicenseManager{status: ProStatus{
		State: ProStateActive, Entitled: true, Tier: "pro-annual",
	}})
	a := fpHelperTestApp(t)
	for i, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		seedFPDomain(t, a, id, "on", fpGateBase.Add(time.Duration(i)*time.Minute))
		if !a.fpMountWritable(id) {
			t.Fatalf("entitled mount %s must be writable", id)
		}
	}
	if err := a.checkFPEnableAllowed("m6"); err != nil {
		t.Fatalf("entitled 6th enable refused: %v", err)
	}
}

// Free tier write ranking: first 3 enabled (earliest
// first-enabled) writable, the 4th read-only; turning
// one of the first 3 off promotes the 4th, turning it
// back on restores its rank and demotes the 4th again.
func TestFPCountGateWritableRankingAndPromotion(t *testing.T) {
	a := fpGateTestApp(t)
	for i, id := range []string{"m1", "m2", "m3", "m4"} {
		seedFPDomain(t, a, id, "on", fpGateBase.Add(time.Duration(i)*time.Minute))
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		if !a.fpMountWritable(id) {
			t.Fatalf("%s in first 3 must be writable", id)
		}
	}
	if a.fpMountWritable("m4") {
		t.Fatal("4th enabled mount must be read-only on the free tier")
	}
	setFPDomainState(t, a, "m2", "off")
	if !a.fpMountWritable("m4") {
		t.Fatal("after m2 off, m4 must be promoted into the writable 3")
	}
	setFPDomainState(t, a, "m2", "on")
	if a.fpMountWritable("m4") || !a.fpMountWritable("m2") {
		t.Fatal("m2 back on must restore its original rank ahead of m4")
	}
	// A mount with no domain / switched off is never writable.
	if a.fpMountWritable("never-enabled") {
		t.Fatal("unknown mount must not be writable")
	}
	setFPDomainState(t, a, "m1", "off")
	if a.fpMountWritable("m1") {
		t.Fatal("switched-off mount must not be writable")
	}
}

// Ranking determinism: identical created_at ties break by
// mount_id, and the result does not depend on input order
// or on how many times it is computed.
func TestFPCountGateRankingDeterministic(t *testing.T) {
	mk := func(id string) *cache.FPDomain {
		return &cache.FPDomain{DomainID: "dom-" + id, MountID: id,
			State: "on", CreatedAt: fpGateBase}
	}
	orders := [][]*cache.FPDomain{
		{mk("m4"), mk("m2"), mk("m1"), mk("m3")},
		{mk("m3"), mk("m1"), mk("m4"), mk("m2")},
		{mk("m1"), mk("m2"), mk("m3"), mk("m4")},
	}
	for i, domains := range orders {
		for repeat := 0; repeat < 3; repeat++ {
			got := freeWritableMountIDs(domains)
			for _, id := range []string{"m1", "m2", "m3"} {
				if !got[id] {
					t.Fatalf("order %d repeat %d: %s must be writable, got %v", i, repeat, id, got)
				}
			}
			if got["m4"] {
				t.Fatalf("order %d repeat %d: m4 must lose the mount_id tie-break, got %v", i, repeat, got)
			}
		}
	}
	// created_at dominates the tie-break: a later mount_id
	// enabled earlier ranks ahead.
	early := &cache.FPDomain{DomainID: "dom-z", MountID: "z9", State: "on",
		CreatedAt: fpGateBase.Add(-time.Hour)}
	domains := []*cache.FPDomain{mk("m1"), mk("m2"), mk("m3"), early}
	if got := freeWritableMountIDs(domains); !got["z9"] || got["m3"] {
		t.Fatalf("earliest-enabled must rank first, got %v", got)
	}
}
