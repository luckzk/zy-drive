// SPDX-License-Identifier: MPL-2.0
package app

import (
	"strings"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/cache"
	"github.com/luckzk/zy-drive/internal/domain"
)

func TestFPDomainNameIsMountName(t *testing.T) {
	m := &domain.Mount{DisplayName: "sp@sdyun", Provider: domain.ProviderOneDrive}
	if got := fpDomainName(m); got != "sp@sdyun" {
		t.Fatalf("fpDomainName = %q, want mount name verbatim", got)
	}
	m.DisplayName = "a/b:c"
	if got := fpDomainName(m); got != "a-b-c" {
		t.Fatalf("fpDomainName sanitize = %q, want a-b-c", got)
	}
	m.DisplayName = "  "
	if got := fpDomainName(m); got != m.Provider.Label() {
		t.Fatalf("fpDomainName empty = %q, want provider label", got)
	}
}

func TestFPDesiredDisplayNamesDedupes(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	mounts := map[string]*domain.Mount{
		"m1": {ID: "m1", DisplayName: "工作", Provider: domain.ProviderOneDrive},
		"m2": {ID: "m2", DisplayName: "工作", Provider: domain.ProviderDropbox},
		"m3": {ID: "m3", DisplayName: "工作", Provider: domain.ProviderOneDrive},
		"m4": {ID: "m4", DisplayName: "个人", Provider: domain.ProviderDrive},
		"m5": {ID: "m5", DisplayName: "个人", Provider: domain.ProviderDrive},
	}
	domains := []*cache.FPDomain{
		{MountID: "m3", State: "on", CreatedAt: t0.Add(2 * time.Hour)},
		{MountID: "m1", State: "on", CreatedAt: t0},
		{MountID: "m2", State: "on", CreatedAt: t0.Add(time.Hour)},
		{MountID: "m4", State: "on", CreatedAt: t0},
		{MountID: "m5", State: "off", CreatedAt: t0},
	}
	got := fpDesiredDisplayNames(domains, mounts)
	want := map[string]string{
		"m1": "工作（" + domain.ProviderOneDrive.Label() + "）",
		"m2": "工作（" + domain.ProviderDropbox.Label() + "）",
		"m3": "工作（" + domain.ProviderOneDrive.Label() + "） 2",
		"m4": "个人", // m5 is off, so no suffix needed
	}
	for id, name := range want {
		if got[id] != name {
			t.Errorf("desired[%s] = %q, want %q", id, got[id], name)
		}
	}
	if _, ok := got["m5"]; ok {
		t.Errorf("off domain should not get a sidebar name, got %q", got["m5"])
	}
}

func TestFPEnableGuideFinderFirst(t *testing.T) {
	guide := fpEnableGuide()
	if !strings.HasPrefix(guide, "在 Finder 边栏「位置」里点这个网盘") {
		t.Fatalf("guide should lead with the Finder path, got %q", guide)
	}
	text := fpStateText("system_disabled", "")
	if !strings.Contains(text, "Finder 边栏") {
		t.Fatalf("system_disabled text should mention Finder sidebar, got %q", text)
	}
}

func TestFPSwitchOffOnError(t *testing.T) {
	// 2026-12-23 user screenshot: enable failed but the
	// switch stayed green. Error/off must read as off so
	// flipping it on again retries.
	for _, state := range []string{"off", "error", "daemon_offline", ""} {
		if fpSwitchOn(state) {
			t.Errorf("fpSwitchOn(%q) = true, want false", state)
		}
	}
	for _, state := range []string{"enabling", "on", "on_readonly", "system_disabled", "auth_expired"} {
		if !fpSwitchOn(state) {
			t.Errorf("fpSwitchOn(%q) = false, want true", state)
		}
	}
}

func TestFPHumanErrorTranslocation(t *testing.T) {
	raw := "The application cannot be used from this location"
	got := fpHumanErrorText(raw)
	if !strings.Contains(got, "应用程序") || strings.Contains(got, "cannot be used") {
		t.Fatalf("translocation error not humanized: %q", got)
	}
	// Old rows store the raw English; rendering must
	// humanize them too.
	if text := fpStateText("error", raw); !strings.Contains(text, "应用程序") {
		t.Fatalf("state text should humanize stored error, got %q", text)
	}
	if got := fpHumanErrorText("别的错误"); got != "别的错误" {
		t.Fatalf("unknown error should pass through, got %q", got)
	}
}

func TestOrphanFPSystemDomains(t *testing.T) {
	known := []*cache.FPDomain{{DomainID: "a"}, {DomainID: "b"}}
	system := []FPSystemDomain{{ID: "a"}, {ID: "x", DisplayName: "hub@inc.mba"}, {ID: ""}, {ID: "b"}}
	got := orphanFPSystemDomains(system, known)
	if len(got) != 1 || got[0].ID != "x" {
		t.Fatalf("orphans = %+v, want only x", got)
	}
}

func TestFPCloudStorageFolderMatches(t *testing.T) {
	cases := map[string]bool{
		"ZyDrive-hub@inc.mba":                    true,
		"ZyDrive-hub@inc.mba (2026-12-24 13/08)": true,
		"ZyDrive-hub@inc.mba2":                   false,
		"hub@inc.mba":                            false,
		"ZyDrive-zk-dropbox":                     false,
	}
	for entry, want := range cases {
		if got := fpCloudStorageFolderMatches(entry, "hub@inc.mba"); got != want {
			t.Errorf("match(%q) = %v, want %v", entry, got, want)
		}
	}
}

func TestFPLocalCopiesExistIn(t *testing.T) {
	entries := []string{"ExpanDrive", "ZyDrive-zk-dropbox", "ZyDrive-hub@inc.mba (2026-12-24 13/08)"}
	if !fpLocalCopiesExistIn(entries, "hub@inc.mba") {
		t.Error("timestamped preserved variant should count as existing copy")
	}
	if !fpLocalCopiesExistIn(entries, "zk-dropbox") {
		t.Error("active root should count as existing copy")
	}
	if fpLocalCopiesExistIn(entries, "sp@sdyun") {
		t.Error("absent drive must read as no copy (button hidden)")
	}
	if fpLocalCopiesExistIn(nil, "hub@inc.mba") || fpLocalCopiesExistIn(entries, "") {
		t.Error("nil entries / empty name must read as no copy")
	}
}

// The extension's own sandbox container must be the staging
// root: without a provisioning profile the app-group
// entitlement is unauthorised and macOS 15+ protects group
// containers, so the extension may not read .done files the
// daemon wrote there (2026-12-24: download done in daemon
// log, Finder never materialised).
func TestFPStagingCandidatesDarwinExtensionContainerFirst(t *testing.T) {
	got := fpStagingCandidatesDarwin("/Users/x")
	if len(got) != 2 {
		t.Fatalf("candidates = %v, want 2", got)
	}
	wantFirst := "/Users/x/Library/Containers/" + fpExtensionID + "/Data"
	if got[0] != wantFirst {
		t.Errorf("first candidate = %q, want extension container %q", got[0], wantFirst)
	}
	if !strings.Contains(got[1], "Group Containers") {
		t.Errorf("second candidate = %q, want group container fallback", got[1])
	}
}
