// SPDX-License-Identifier: MPL-2.0
package mega

import "testing"

// TestNodeStableID (v0.25.0 #7): the MEGA node hash is the server
// node handle, so it is exposed as StableID while Ref stays the
// path — a rename on another computer must not break the
// Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := nodeToDomain(&fakeNode{hash: "h9", name: "a.txt", typ: 0, size: 5}, "a.txt")
	if n.Ref != "a.txt" || n.StableID != "h9" {
		t.Fatalf("Ref/StableID = %q/%q, want a.txt/h9", n.Ref, n.StableID)
	}
}
