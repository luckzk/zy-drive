// SPDX-License-Identifier: MPL-2.0
//go:build dev

package app

import (
	"strings"
	"testing"
)

// Dev-tagged builds only: ZYDRIVE_PRO_DEV=1 unlocks the gate
// and is the only case where the fp-helper plist carries the
// variable. Release builds compile this file (and the
// override itself) out; run with `go test -tags dev`.
func TestProDevOverride(t *testing.T) {
	resetLicenseManager(t)
	t.Setenv("ZYDRIVE_PRO_DEV", "1")
	if !devOverride() {
		t.Fatal("dev build + ZYDRIVE_PRO_DEV=1 must override")
	}
	if !ProEntitled() {
		t.Fatal("dev override must open the gate without a manager")
	}
	// Status stays honest: the override unlocks features, it
	// does not fabricate a license.
	if st := LicenseStatus(); st.State != ProStateUnavailable {
		t.Fatalf("dev override status = %+v, want unavailable", st)
	}
	plist := fpHelperPlist("/bin/zydrive-fpdaemon", "/cfg", "/cfg/logs/fp-helper.log")
	if !strings.Contains(plist, "ZYDRIVE_PRO_DEV") {
		t.Fatal("dev build plist must pass ZYDRIVE_PRO_DEV to the helper")
	}

	t.Setenv("ZYDRIVE_PRO_DEV", "0")
	if devOverride() || ProEntitled() {
		t.Fatal("ZYDRIVE_PRO_DEV=0 must not override")
	}
	plist = fpHelperPlist("/bin/zydrive-fpdaemon", "/cfg", "/cfg/logs/fp-helper.log")
	if strings.Contains(plist, "ZYDRIVE_PRO_DEV") {
		t.Fatal("plist must not carry ZYDRIVE_PRO_DEV when override is off")
	}
}
