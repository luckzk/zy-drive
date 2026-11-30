// SPDX-License-Identifier: MPL-2.0
package dropbox

import "testing"

// TestNodeStableID (v0.25.0 #7): Dropbox Ref stays the path, but
// the server item ID is exposed as StableID so a rename on
// another computer does not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := dbxEntry{Tag: "file", Name: "a.txt", PathDisplay: "/a.txt", ID: "id:xyz", Size: 5}.node()
	if n.Ref != "a.txt" || n.StableID != "id:xyz" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/id:xyz", n.Ref, n.StableID)
	}
}
