// SPDX-License-Identifier: MPL-2.0
package app

// Adjacent-surface audit 2026-12-25: local-copy folder
// matching must not claim a sibling drive's active root,
// and a stale resident helper must be visible as such.

import (
	"strings"
	"testing"

	"github.com/luckzk/zy-drive/internal/version"
)

func TestFPLocalCopyMatchesSiblingActiveRoot(t *testing.T) {
	// Drive "hub" off, sibling "hub (备份)" still mounted:
	// its active root is not hub's preserved copy.
	if fpLocalCopyFolderMatches("ZyDrive-hub (备份)", "hub") {
		t.Fatal("sibling active root matched as hub local copy")
	}
	if fpLocalCopyFolderMatches("ZyDrive-hub (备份) (2026-12-24 13/08)", "hub") {
		t.Fatal("sibling preserved copy matched as hub local copy")
	}
	if !fpLocalCopyFolderMatches("ZyDrive-hub (2026-12-24 13/08)", "hub") {
		t.Fatal("own preserved copy must still match")
	}
	if fpLocalCopyFolderMatches("ZyDrive-工作（OneDrive） (备份)", "工作") {
		t.Fatal("suffixed sibling active root matched")
	}
}

func TestFPHelperLiveModeTextOutdated(t *testing.T) {
	mode, text := fpHelperLiveModeText("v0.0.1-old")
	if mode != "helper_outdated" {
		t.Fatalf("mode = %q, want helper_outdated", mode)
	}
	if !strings.Contains(text, "旧版本") || !strings.Contains(text, "重启") {
		t.Fatalf("state text must name the downgrade and remedy: %q", text)
	}
	mode, _ = fpHelperLiveModeText(version.AppVersion)
	if mode != "helper" {
		t.Fatalf("current helper mode = %q, want helper", mode)
	}
}
