// SPDX-License-Identifier: MPL-2.0
package drive

import "testing"

// TestNodeStableID (v0.25.0 #7): the Drive node keeps its file ID
// as both Ref and StableID, so a rename on another computer does
// not break the Inspector re-anchor.
func TestNodeStableID(t *testing.T) {
	n := driveFile{ID: "1a2b3c", Name: "a.txt", MimeType: "text/plain", Size: 5}.node("/a.txt")
	if n.Ref != "1a2b3c" || n.StableID != "1a2b3c" {
		t.Fatalf("Ref/StableID = %q/%q, want 1a2b3c/1a2b3c", n.Ref, n.StableID)
	}
}
