// SPDX-License-Identifier: MPL-2.0
package pcloud

import "testing"

// TestNodeStableID (v0.25.0 #7): pCloud Ref stays the path, but
// the file ID is exposed as StableID so a rename on another
// computer does not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := pcloudMeta{Name: "a.txt", FileID: 777, Size: 5}.node("a.txt")
	if n.Ref != "a.txt" || n.StableID != "777" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/777", n.Ref, n.StableID)
	}
}
