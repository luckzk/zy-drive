// SPDX-License-Identifier: MPL-2.0
package mount

import (
	"errors"
	"strings"
	"testing"
)

// v0.29.0: the darwin scan reads all /Library/Filesystems
// entries before deciding, FUSE-T wins the label when both
// drivers are present, and FUSE-T is also detected through its
// real install paths (there is no fuse-t.fs to scan for). The
// FUSE-T-only rows are the load-bearing ones: go-fuse v2.12.1
// has no FUSE-T mount path, so mounting cannot proceed even
// though FUSE-T is installed — and the message must say so,
// never "no FUSE driver".
func TestClassifyDriverEntries(t *testing.T) {
	cases := []struct {
		name     string
		entries  []string
		fuseTLib bool
		wantKind string
		wantInst bool
		wantDet  string // "" = Detail must be empty; "fuseT" = the FUSE-T-only note; "guide" = the install guidance
	}{
		{"both drivers prefer fuse-t", []string{"macfuse.fs", "fuse-t.fs"}, false, "fuse-t", true, ""},
		{"both drivers, either order", []string{"fuse-t.fs", "macfuse.fs", "apfs.fs"}, false, "fuse-t", true, ""},
		{"macfuse only", []string{"macfuse.fs"}, false, "macfuse", true, ""},
		{"osxfuse only", []string{"osxfuse.fs"}, false, "macfuse", true, ""},
		{"fuse-t only via dir entry cannot mount", []string{"fuse-t.fs"}, false, "fuse-t", false, "fuseT"},
		{"fuse-t only via lib path cannot mount", []string{"apfs.fs"}, true, "fuse-t", false, "fuseT"},
		{"fuse-t lib + macfuse mounts", []string{"macfuse.fs"}, true, "fuse-t", true, ""},
		{"nothing fuse", []string{"apfs.fs", "exfat.fs"}, false, "missing", false, "guide"},
		{"empty dir", nil, false, "missing", false, "guide"},
		{"unknown fuse flavour", []string{"myfuse.fs"}, false, "fuse", true, ""},
		{"case insensitive", []string{"MacFUSE.fs", "FUSE-T.fs"}, false, "fuse-t", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyDriverEntries(tc.entries, tc.fuseTLib)
			if got.Kind != tc.wantKind || got.Installed != tc.wantInst {
				t.Fatalf("classifyDriverEntries(%v, %v) = %+v, want kind=%q installed=%v", tc.entries, tc.fuseTLib, got, tc.wantKind, tc.wantInst)
			}
			switch tc.wantDet {
			case "":
				if got.Detail != "" {
					t.Fatalf("classifyDriverEntries(%v, %v) Detail = %q, want empty", tc.entries, tc.fuseTLib, got.Detail)
				}
			case "fuseT":
				if got.Detail != fuseTOnlyNote {
					t.Fatalf("classifyDriverEntries(%v, %v) Detail = %q, want fuseTOnlyNote", tc.entries, tc.fuseTLib, got.Detail)
				}
			case "guide":
				if got.Detail != driverInstallGuidance {
					t.Fatalf("classifyDriverEntries(%v, %v) Detail = %q, want driverInstallGuidance", tc.entries, tc.fuseTLib, got.Detail)
				}
			}
		})
	}
}

func TestClassifyMountErrorNoFuseUtility(t *testing.T) {
	human, missing := ClassifyMountError(errors.New("no FUSE mount utility found"))
	if !missing {
		t.Fatalf("ClassifyMountError(no fuse utility) missing=false, want true")
	}
	if human != fuseTOnlyNote {
		t.Fatalf("ClassifyMountError(no fuse utility) = %q, want fuseTOnlyNote", human)
	}
	// The FUSE-T-only note must name macFUSE as the fix, never
	// claim no driver is installed.
	if strings.Contains(human, "没有装 FUSE 驱动") {
		t.Fatalf("FUSE-T-only note must not say no driver is installed: %q", human)
	}
	if !strings.Contains(human, "brew install --cask macfuse") || !strings.Contains(human, "Benjamin Fleischer") {
		t.Fatalf("FUSE-T-only note must give the macFUSE install + approval steps: %q", human)
	}
	if !strings.Contains(driverInstallGuidance, "不用进恢复模式") {
		t.Fatalf("driverInstallGuidance should say Recovery Mode is not needed: %q", driverInstallGuidance)
	}
	if strings.Contains(driverInstallGuidance, "需进恢复模式") {
		t.Fatalf("driverInstallGuidance still tells the user to enter Recovery Mode: %q", driverInstallGuidance)
	}
}
