// SPDX-License-Identifier: MPL-2.0
package box

import "testing"

// TestNodeStableID (v0.25.0 #7): Box Ref stays the path, but the
// Box file ID is exposed as StableID so a rename on another
// computer does not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := boxItem{Type: "file", ID: "987654", Name: "a.txt", Size: 5}.node("a.txt")
	if n.Ref != "a.txt" || n.StableID != "987654" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/987654", n.Ref, n.StableID)
	}
}
