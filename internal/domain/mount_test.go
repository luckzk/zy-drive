// SPDX-License-Identifier: MPL-2.0
package domain

import "testing"

// v0.29.0: one human name per provider kind, shared by every
// display. Keep in sync with frontend/src/lib/format.ts.
func TestProviderKindLabel(t *testing.T) {
	cases := map[ProviderKind]string{
		ProviderS3:         "S3/R2",
		ProviderDropbox:    "Dropbox",
		ProviderDrive:      "Google Drive",
		ProviderOneDrive:   "OneDrive",
		ProviderSharePoint: "SharePoint",
		ProviderDrime:      "Drime",
		ProviderBox:        "Box",
		ProviderPCloud:     "pCloud",
		ProviderMega:       "MEGA",
		ProviderLocal:      "本地文件夹",
		ProviderFacebook:   "Facebook",
		ProviderInstagram:  "Instagram",
	}
	for kind, want := range cases {
		if got := kind.Label(); got != want {
			t.Errorf("ProviderKind(%q).Label() = %q, want %q", kind, got, want)
		}
	}
	if got := ProviderKind("weird-kind").Label(); got != "weird-kind" {
		t.Errorf("unknown kind Label() = %q, want the raw kind back", got)
	}
}
