// SPDX-License-Identifier: MPL-2.0
package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeLicenseManager is a scripted LicenseManager for the
// seam tests; the real one lives in the private pro module.
type fakeLicenseManager struct {
	status     ProStatus
	activate   func(ticket string) (ProStatus, error)
	deactivate func() (ProStatus, error)
	refresh    func() (ProStatus, error)
}

func (f *fakeLicenseManager) Status() ProStatus { return f.status }
func (f *fakeLicenseManager) Activate(_ context.Context, ticket string) (ProStatus, error) {
	if f.activate != nil {
		return f.activate(ticket)
	}
	return f.status, nil
}
func (f *fakeLicenseManager) Deactivate(context.Context) (ProStatus, error) {
	if f.deactivate != nil {
		return f.deactivate()
	}
	return f.status, nil
}
func (f *fakeLicenseManager) RefreshNow(context.Context) (ProStatus, error) {
	if f.refresh != nil {
		return f.refresh()
	}
	return f.status, nil
}

// resetLicenseManager unregisters after the test so the
// package-global seam never leaks state between tests.
func resetLicenseManager(t *testing.T) {
	t.Helper()
	RegisterLicenseManager(nil)
	t.Cleanup(func() { RegisterLicenseManager(nil) })
}

func TestProGateUnavailableWithoutManager(t *testing.T) {
	resetLicenseManager(t)
	st := LicenseStatus()
	if st.State != ProStateUnavailable || st.Entitled {
		t.Fatalf("unregistered status = %+v, want unavailable/not entitled", st)
	}
	// In a dev-tagged test binary ZYDRIVE_PRO_DEV may be set
	// by the developer; the gate assertion only holds when
	// the override is off (always true in release builds).
	if !devOverride() && ProEntitled() {
		t.Fatal("unregistered manager must not entitle")
	}
	svc := &DesktopService{}
	if got := svc.LicenseStatus(); got.State != ProStateUnavailable {
		t.Fatalf("bind LicenseStatus = %+v", got)
	}
	for name, call := range map[string]func() (ProStatus, error){
		"activate":   func() (ProStatus, error) { return svc.ActivateLicense(context.Background(), "ticket") },
		"deactivate": func() (ProStatus, error) { return svc.DeactivateLicense(context.Background()) },
		"refresh":    func() (ProStatus, error) { return svc.RefreshLicense(context.Background()) },
	} {
		st, err := call()
		if err == nil || !strings.Contains(err.Error(), "此构建不含 Pro 激活") {
			t.Fatalf("%s without manager: status=%+v err=%v", name, st, err)
		}
		if st.State != ProStateUnavailable {
			t.Fatalf("%s without manager: state = %q", name, st.State)
		}
	}
}

// The env unlock exists only in dev-tagged builds: with
// ZYDRIVE_PRO_DEV=1 set, a release build still reports
// not-entitled and the fp-helper plist carries no variable.
func TestProDevEnvSealedOutsideDevBuild(t *testing.T) {
	resetLicenseManager(t)
	t.Setenv("ZYDRIVE_PRO_DEV", "1")
	plist := fpHelperPlist("/bin/zydrive-fpdaemon", "/cfg", "/cfg/logs/fp-helper.log")
	if devOverride() {
		if !ProEntitled() || !strings.Contains(plist, "ZYDRIVE_PRO_DEV") {
			t.Fatal("dev build: override on, plist must pass the variable")
		}
		return
	}
	if ProEntitled() {
		t.Fatal("release build must ignore ZYDRIVE_PRO_DEV")
	}
	if strings.Contains(plist, "ZYDRIVE_PRO_DEV") {
		t.Fatal("release build plist must not carry ZYDRIVE_PRO_DEV")
	}
}

func TestProGateRegisteredManager(t *testing.T) {
	resetLicenseManager(t)
	fake := &fakeLicenseManager{status: ProStatus{
		State: ProStateActive, Entitled: true, Tier: "pro-annual",
		LicenseExpiresAt: 1893456000,
	}}
	RegisterLicenseManager(fake)
	if st := LicenseStatus(); st.State != ProStateActive || !st.Entitled || st.Tier != "pro-annual" {
		t.Fatalf("registered status = %+v", st)
	}
	if !ProEntitled() {
		t.Fatal("entitled manager must open the gate")
	}

	fake.status = ProStatus{State: ProStateExpired, Entitled: false, Tier: "pro-annual"}
	if st := LicenseStatus(); st.State != ProStateExpired {
		t.Fatalf("expired status = %+v", st)
	}
	if !devOverride() && ProEntitled() {
		t.Fatal("expired manager must close the gate")
	}

	// Actions delegate, ticket is trimmed, empty ticket is a
	// human error that never reaches the manager.
	var gotTicket string
	fake.activate = func(ticket string) (ProStatus, error) {
		gotTicket = ticket
		return ProStatus{State: ProStateTrial, Entitled: true}, nil
	}
	st, err := activateLicense(context.Background(), "  ticket-123 \n")
	if err != nil || st.State != ProStateTrial || gotTicket != "ticket-123" {
		t.Fatalf("activate: status=%+v err=%v ticket=%q", st, err, gotTicket)
	}
	if _, err := activateLicense(context.Background(), "   "); err == nil ||
		!strings.Contains(err.Error(), "请先粘贴激活票据") {
		t.Fatalf("empty ticket err = %v", err)
	}
	fake.refresh = func() (ProStatus, error) {
		return ProStatus{}, errors.New("network down")
	}
	if _, err := refreshLicense(context.Background()); err == nil {
		t.Fatal("refresh error must propagate")
	}
	fake.deactivate = func() (ProStatus, error) {
		return ProStatus{State: ProStateNotActivated}, nil
	}
	if st, err := deactivateLicense(context.Background()); err != nil || st.State != ProStateNotActivated {
		t.Fatalf("deactivate: status=%+v err=%v", st, err)
	}
}
