// SPDX-License-Identifier: MPL-2.0
package drime

import "testing"

// TestNodeStableID (v0.25.0 #7): Drime Ref stays the path, but the
// numeric item ID is exposed as StableID so a rename on another
// computer does not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := entry{ID: 12345, Name: "a.txt", Type: "file", FileSize: 5}.node("a.txt")
	if n.Ref != "a.txt" || n.StableID != "12345" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/12345", n.Ref, n.StableID)
	}
}
